//go:build smoke

package smoke

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/charmbracelet/x/ansi"
	"github.com/creack/pty"
	"golang.org/x/sync/errgroup"
)

const (
	brewScript = `mode="${SMOKE_BREW_MODE:-success}"
case "$1" in
  update)
    echo "==> Updating Homebrew..."
    if [ "$mode" = "slow" ]; then sleep 0.2; fi
    ;;
  upgrade)
    echo "==> Upgrading 2 formulae"
    case "$mode" in
      fail) echo "error: boom" >&2; exit 1 ;;
      lines) i=0; while [ "$i" -lt 7 ]; do echo "line $i"; i=$((i+1)); done; sleep 0.3 ;;
      ansi) printf '\033[31mred\033[0m\007\n'; sleep 0.3 ;;
      slow) sleep 30 ;;
      silent) if [ ! -f "$HOME/.brew-silent" ]; then : > "$HOME/.brew-silent"; sleep 11; fi; echo "quiet done" ;;
      huge) i=0; while [ "$i" -lt 5000 ]; do echo "line $i"; i=$((i+1)); done; sleep 0.5 ;;
      sudo)
        if [ "${2:-}" = "--cask" ]; then
          echo "==> Removing files:"
          if pw="$("$SUDO_ASKPASS" 'Password:')"; then
            printf '%s' "$pw" > "${SMOKE_BREW_SUDO_FILE:-/dev/null}"
            echo "askpass:$pw"
          else
            echo "sudo: a password is required" >&2
            exit 1
          fi
        fi
        ;;
      *) sleep 0.2; echo "foo 1.0 -> 1.1" ;;
    esac
    ;;
  autoremove) echo "==> Autoremoving" ;;
  cleanup) echo "==> Cleaning" ;;
  doctor) echo "ready" ;;
  --version) echo "Homebrew 4.6.2" ;;
  *) echo "brew $*" ;;
esac`

	stubbornBrewScript = `case "$1" in
  update) echo "==> Updating Homebrew..." ;;
  upgrade)
    trap '' INT TERM HUP
    echo "==> Upgrading 2 formulae"
    while true; do sleep 1; done
    ;;
  --version) echo "Homebrew 4.6.2" ;;
  *) echo "brew $*" ;;
esac`

	resizeBrewScript = `case "$1" in
  update) echo "==> Updating Homebrew..." ;;
  upgrade) echo "==> Upgrading 2 formulae"; sleep 1; echo "foo 1.0 -> 1.1" ;;
  --version) echo "Homebrew 4.6.2" ;;
  *) echo "brew $*" ;;
esac`

	// askBrewScript mimics Homebrew 6, which blocks on a confirmation prompt
	// unless HOMEBREW_NO_ASK is set.
	askBrewScript = `case "$1" in
  update) echo "==> Updating Homebrew..." ;;
  upgrade)
    if [ "${HOMEBREW_NO_ASK:-}" != "1" ]; then
      echo "error: brew asked for confirmation and blocked" >&2
      exit 1
    fi
    echo "==> Upgrading 2 formulae"
    ;;
  autoremove) echo "==> Autoremoving" ;;
  cleanup) echo "==> Cleaning" ;;
  doctor) echo "ready" ;;
  --version) echo "Homebrew 6.0.0" ;;
  *) echo "brew $*" ;;
esac`

	nodeVersionScript = `echo "v24.18.0"`
	nodeTimeoutScript = `if [ "$1" = "-v" ]; then exec sleep 10; fi
echo "v24.18.0"`
	npmVersionScript    = `echo "12.2.3"`
	pnpmVersionScript   = `echo "12.26.0"`
	yarnVersionScript   = `echo "1.22.22"`
	rustcVersionScript  = `echo "rustc 1.100.0"`
	goVersionScript     = `echo "go version go1.27.2 linux/amd64"`
	pythonVersionScript = `echo "Python 3.12.3"`
	claudeVersionScript = `echo "2.1.337 (Claude Code)"`
	codeVersionScript   = `echo "1.99.0"`

	sudoScript = `printf '[sudo] password for tester: '
IFS= read -r pw
if [ "$pw" = "${SMOKE_SUDO_PASSWORD:-secret}" ]; then
  if [ "${SMOKE_SUDO_ECHO:-0}" = "1" ]; then echo "got:$pw"; fi
  if [ "$1" = "-k" ]; then exit 0; fi
  exec "$@"
fi
echo "Sorry, try again." >&2
if [ "${SMOKE_SUDO_REPROMPT:-0}" = "1" ]; then
  printf '[sudo] password for tester: '
  IFS= read -r pw
  if [ "$pw" = "${SMOKE_SUDO_PASSWORD:-secret}" ]; then exit 0; fi
fi
exit 1`

	tailscaleScript = `echo "tailscale update"
echo "updated"
sleep 1`
	hermesScript = `echo "hermes update"
echo "updated"
sleep 1`

	aptScript = `case "$1" in
  update) echo "Reading package lists..." ;;
  full-upgrade) echo "Calculating upgrade..."; echo "0 upgraded, 0 newly installed" ;;
  autoremove) echo "0 upgraded, 0 newly installed" ;;
  clean) echo "Cleaning package cache" ;;
  *) echo "apt $*" ;;
esac`

	npmSlowScript = `trap 'echo done > "$SMOKE_NPM_DONE"; exit 0' INT TERM
echo "npm ready"
echo $$ > "$SMOKE_NPM_PID"
while true; do sleep 1; done`

	pnpmSlowScript = `trap 'echo done > "$SMOKE_PNPM_DONE"; exit 0' INT TERM
echo "pnpm ready"
echo $$ > "$SMOKE_PNPM_PID"
while true; do sleep 1; done`
)

func repoRoot(t *testing.T) string {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Clean(filepath.Join(wd, "..", ".."))
}

func buildCLI(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "update-all")
	// askpassstub relaxes the privileged-sudo check: the suite cannot run a
	// setuid-root sudo, so fake tools answer through the same helper protocol.
	cmd := exec.Command("go", "build", "-tags", "askpassstub", "-o", bin, "github.com/cruffinoni/update-all/cmd/update-all")
	cmd.Dir = repoRoot(t)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build CLI: %v\n%s", err, out)
	}
	return bin
}

func fakeBin(t *testing.T, tools map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, body := range tools {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
			t.Fatalf("write fake %s: %v", name, err)
		}
	}
	return dir
}

func writePluginManifest(t *testing.T, dir, name, content string) {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write plugin manifest %s: %v", name, err)
	}
}

// writeShellProfiles makes login shells keep the fake tool directory first.
// macOS /etc/profile rebuilds PATH, which would otherwise hide the fixtures.
func writeShellProfiles(t *testing.T, home, fakeBinPath string) {
	t.Helper()
	profile := "export PATH=\"" + fakeBinPath + ":$PATH\"\n"
	for _, name := range []string{".bash_profile", ".profile"} {
		if err := os.WriteFile(filepath.Join(home, name), []byte(profile), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
}

func baseEnv(fakeBinPath, home string) map[string]string {
	return map[string]string{
		"PATH":                      fakeBinPath + string(os.PathListSeparator) + os.Getenv("PATH"),
		"HOME":                      home,
		"TERM":                      "xterm-256color",
		"UPDATE_ALL_NO_SELF_UPDATE": "1",
		"UPDATE_ALL_ASKPASS_STUB":   "1",
		"GOTELEMETRY":               "off",
		"LANG":                      "C.UTF-8",
		"TMPDIR":                    os.TempDir(),
	}
}

func versionTools() map[string]string {
	return map[string]string{
		"brew":    brewScript,
		"node":    nodeVersionScript,
		"npm":     npmVersionScript,
		"pnpm":    pnpmVersionScript,
		"yarn":    yarnVersionScript,
		"rustc":   rustcVersionScript,
		"go":      goVersionScript,
		"python3": pythonVersionScript,
		"claude":  claudeVersionScript,
		"code":    codeVersionScript,
	}
}

type capture struct {
	mu        sync.Mutex
	buf       bytes.Buffer
	markers   []string
	seen      map[string]bool
	remaining int
	ready     <-chan struct{}
	cancel    context.CancelFunc
	once      sync.Once
}

func newCapture(markers ...string) *capture {
	c := &capture{markers: markers, seen: map[string]bool{}, remaining: len(markers)}
	if len(markers) > 0 {
		ctx, cancel := context.WithCancel(context.Background())
		c.ready = ctx.Done()
		c.cancel = cancel
	}
	return c
}

func (c *capture) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.buf.Write(p)
	if c.ready == nil || c.remaining == 0 {
		return len(p), nil
	}
	text := c.buf.String()
	for _, marker := range c.markers {
		if !c.seen[marker] && strings.Contains(text, marker) {
			c.seen[marker] = true
			c.remaining--
		}
	}
	if c.remaining == 0 {
		c.once.Do(c.cancel)
	}
	return len(p), nil
}

func (c *capture) String() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.String()
}

type runConfig struct {
	args        []string
	tools       map[string]string
	env         map[string]string
	markers     []string
	input       string
	signal      os.Signal
	signals     []os.Signal
	signalGap   time.Duration
	resize      *pty.Winsize
	resizeDelay time.Duration
	timeout     time.Duration
	rows        uint16
	cols        uint16
	zeroSize    bool
	nonTTY      bool
	detach      bool
}

type runResult struct {
	output   string
	exitCode int
}

func exitCode(err error) int {
	if err == nil {
		return 0
	}
	if exit, ok := errors.AsType[*exec.ExitError](err); ok {
		return exit.ExitCode()
	}
	return -1
}

func plain(s string) string {
	s = ansi.Strip(s)
	return strings.ReplaceAll(s, "\r", "")
}

func runCLI(t *testing.T, cfg runConfig) runResult {
	t.Helper()
	bin := buildCLI(t)
	fake := fakeBin(t, cfg.tools)
	home := t.TempDir()
	writeShellProfiles(t, home, fake)
	env := baseEnv(fake, home)
	for key, value := range cfg.env {
		env[key] = value
	}
	envList := make([]string, 0, len(env))
	for key, value := range env {
		envList = append(envList, key+"="+value)
	}
	timeout := cfg.timeout
	if timeout == 0 {
		timeout = 10 * time.Second
	}
	if cfg.nonTTY {
		ctx, cancel := context.WithTimeout(t.Context(), timeout)
		defer cancel()
		cmd := exec.CommandContext(ctx, bin, cfg.args...)
		cmd.Dir = repoRoot(t)
		if cfg.detach {
			cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		}
		cmd.Env = envList
		var out bytes.Buffer
		cmd.Stdout = &out
		cmd.Stderr = &out
		err := cmd.Run()
		if ctx.Err() != nil {
			t.Fatalf("non-TTY run timed out after %s\n%s", timeout, plain(out.String()))
		}
		return runResult{output: out.String(), exitCode: exitCode(err)}
	}
	rows, cols := cfg.rows, cfg.cols
	if !cfg.zeroSize {
		if rows == 0 {
			rows = 24
		}
		if cols == 0 {
			cols = 80
		}
	}
	cmd := exec.Command(bin, cfg.args...)
	cmd.Dir = repoRoot(t)
	cmd.Env = envList
	ptmx, err := pty.StartWithSize(cmd, &pty.Winsize{Rows: rows, Cols: cols})
	if err != nil {
		t.Fatalf("start PTY: %v", err)
	}
	cap := newCapture(cfg.markers...)
	var reader errgroup.Group
	reader.Go(func() error {
		_, _ = io.Copy(cap, ptmx)
		return nil
	})
	ctx, cancel := context.WithTimeout(t.Context(), timeout)
	defer cancel()
	if len(cfg.markers) > 0 {
		select {
		case <-cap.ready:
		case <-ctx.Done():
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			_ = ptmx.Close()
			_ = reader.Wait()
			t.Fatalf("timed out waiting for markers %v\n%s", cfg.markers, plain(cap.String()))
		}
	}
	if cfg.resize != nil {
		if err := pty.Setsize(ptmx, cfg.resize); err != nil {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			_ = ptmx.Close()
			_ = reader.Wait()
			t.Fatalf("resize PTY: %v", err)
		}
		delay := cfg.resizeDelay
		if delay == 0 {
			delay = 250 * time.Millisecond
		}
		select {
		case <-ctx.Done():
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			_ = ptmx.Close()
			_ = reader.Wait()
			t.Fatalf("timed out after resize\n%s", plain(cap.String()))
		case <-time.After(delay):
		}
	}
	if cfg.input != "" {
		_, _ = ptmx.Write([]byte(cfg.input))
	}
	signals := cfg.signals
	if cfg.signal != nil {
		signals = append([]os.Signal{cfg.signal}, signals...)
	}
	for index, sig := range signals {
		if index > 0 {
			gap := cfg.signalGap
			if gap == 0 {
				gap = 150 * time.Millisecond
			}
			select {
			case <-ctx.Done():
				_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
				_ = ptmx.Close()
				_ = reader.Wait()
				t.Fatalf("timed out between signals\n%s", plain(cap.String()))
			case <-time.After(gap):
			}
		}
		_ = cmd.Process.Signal(sig)
	}
	done := make(chan struct{})
	var waitErr error
	var waiter errgroup.Group
	waiter.Go(func() error {
		waitErr = cmd.Wait()
		close(done)
		return nil
	})
	select {
	case <-done:
	case <-ctx.Done():
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		<-done
		_ = ptmx.Close()
		_ = reader.Wait()
		t.Fatalf("timed out after %s\n%s", timeout, plain(cap.String()))
	}
	_ = ptmx.Close()
	_ = reader.Wait()
	return runResult{output: cap.String(), exitCode: exitCode(waitErr)}
}

func requireExit(t *testing.T, got runResult, want int) {
	t.Helper()
	if got.exitCode != want {
		t.Fatalf("exit code = %d, want %d\n%s", got.exitCode, want, plain(got.output))
	}
}

func requireContains(t *testing.T, text string, wants ...string) {
	t.Helper()
	for _, want := range wants {
		if !strings.Contains(text, want) {
			t.Fatalf("output missing %q:\n%s", want, plain(text))
		}
	}
}

func requireNotContains(t *testing.T, text string, unwanted ...string) {
	t.Helper()
	for _, item := range unwanted {
		if strings.Contains(text, item) {
			t.Fatalf("output unexpectedly contains %q:\n%s", item, plain(text))
		}
	}
}

func TestDashboardHappyPath(t *testing.T) {
	tools := versionTools()
	tools["brew"] = brewScript
	res := runCLI(t, runConfig{args: []string{"--only", "BREW"}, tools: tools})
	requireExit(t, res, 0)
	requireContains(t, res.output, "\x1b[?25l", "\x1b[?25h")
	text := plain(res.output)
	requireContains(t, text, "update-all", "BREW", "Upgrading 2 formulae", "succeeded", "Versions", "Homebrew 4.6.2")
	requireNotContains(t, text, "$ brew update")
}

func TestPlainMode(t *testing.T) {
	tools := versionTools()
	tools["brew"] = brewScript
	res := runCLI(t, runConfig{args: []string{"--only", "BREW", "--plain"}, tools: tools})
	requireExit(t, res, 0)
	requireNotContains(t, res.output, "\x1b[?25l")
	text := plain(res.output)
	requireContains(t, text, "$ brew update", "==> Upgrading 2 formulae", "succeeded", "Versions")
}

func TestBrewAskModeDisabled(t *testing.T) {
	tools := versionTools()
	tools["brew"] = askBrewScript
	res := runCLI(t, runConfig{args: []string{"--only", "BREW", "--plain"}, tools: tools})
	requireExit(t, res, 0)
	text := plain(res.output)
	requireContains(t, text, "==> Upgrading 2 formulae", "succeeded")
	requireNotContains(t, text, "asked for confirmation")
}

func TestLogFileCapturesFullOutput(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "run.log")
	tools := versionTools()
	tools["brew"] = brewScript
	res := runCLI(t, runConfig{
		args:  []string{"--only", "BREW", "--plain", "--log-file", logPath},
		tools: tools,
	})
	requireExit(t, res, 0)
	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read log: %v", err)
	}
	requireContains(t, string(data), "[BREW] $ brew update", "[BREW] ==> Upgrading 2 formulae", "[BREW] === done exit=0")
	info, err := os.Stat(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("log mode = %o, want 600", perm)
	}
}

func TestBrewRoutineRunNeverPrompts(t *testing.T) {
	tools := versionTools()
	tools["brew"] = brewScript
	res := runCLI(t, runConfig{args: []string{"--only", "BREW"}, tools: tools, timeout: 15 * time.Second})
	requireExit(t, res, 0)
	requireNotContains(t, plain(res.output), "sudo password:")
}

func TestBrewSudoPrompt(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("Homebrew cask removals use sudo on macOS only")
	}
	passwordFile := filepath.Join(t.TempDir(), "askpass")
	tools := versionTools()
	tools["brew"] = brewScript
	res := runCLI(t, runConfig{
		args:  []string{"--only", "BREW"},
		tools: tools,
		env: map[string]string{
			"SMOKE_BREW_MODE":      "sudo",
			"SMOKE_BREW_SUDO_FILE": passwordFile,
		},
		markers: []string{"sudo password:"},
		input:   "secret\n",
		timeout: 20 * time.Second,
	})
	requireExit(t, res, 0)
	// The dashboard only paints the live tail while a job runs, so a fast
	// command can finish before the echoed line is ever rendered. Verify the
	// delivered password through the side channel instead.
	delivered, err := os.ReadFile(passwordFile)
	if err != nil {
		t.Fatalf("askpass password was not delivered: %v", err)
	}
	if got := string(delivered); got != "secret" {
		t.Fatalf("delivered password = %q, want secret", got)
	}
	text := plain(res.output)
	requireContains(t, text, "succeeded")
	requireNotContains(t, text, "secret")
	requireContains(t, res.output, "\x1b[?25h")
}

func TestBrewSudoPromptPlain(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("Homebrew cask removals use sudo on macOS only")
	}
	tools := versionTools()
	tools["brew"] = brewScript
	res := runCLI(t, runConfig{
		args:    []string{"--only", "BREW", "--plain"},
		tools:   tools,
		env:     map[string]string{"SMOKE_BREW_MODE": "sudo"},
		markers: []string{"sudo password:"},
		input:   "secret\n",
		timeout: 20 * time.Second,
	})
	requireExit(t, res, 0)
	text := plain(res.output)
	requireContains(t, text, "askpass:********", "succeeded")
	requireNotContains(t, text, "secret")
}

func TestBrewSudoWithoutTerminal(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("Homebrew cask removals use sudo on macOS only")
	}
	tools := versionTools()
	tools["brew"] = brewScript
	res := runCLI(t, runConfig{
		args:    []string{"--only", "BREW"},
		tools:   tools,
		env:     map[string]string{"SMOKE_BREW_MODE": "sudo"},
		nonTTY:  true,
		detach:  true,
		timeout: 20 * time.Second,
	})
	requireExit(t, res, 1)
	text := plain(res.output)
	requireContains(t, text, "sudo: a password is required", "Run the failing brew command directly in your terminal")
	requireNotContains(t, text, "askpass:********")
}

func TestCancelDuringBrewSudoPrompt(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("Homebrew cask removals use sudo on macOS only")
	}
	tools := versionTools()
	tools["brew"] = brewScript
	res := runCLI(t, runConfig{
		args:    []string{"--only", "BREW"},
		tools:   tools,
		env:     map[string]string{"SMOKE_BREW_MODE": "sudo"},
		markers: []string{"sudo password:"},
		signal:  os.Interrupt,
		timeout: 20 * time.Second,
	})
	requireExit(t, res, 130)
	text := plain(res.output)
	requireContains(t, text, "Run cancelled.")
	requireNotContains(t, text, "hint:")
	requireContains(t, res.output, "\x1b[?25h")
}

func TestNonTTYFallback(t *testing.T) {
	tools := versionTools()
	tools["brew"] = brewScript
	res := runCLI(t, runConfig{args: []string{"--only", "BREW"}, tools: tools, nonTTY: true})
	requireExit(t, res, 0)
	requireNotContains(t, res.output, "\x1b[?25l")
	requireContains(t, plain(res.output), "$ brew update", "succeeded", "Versions")
}

func TestCIAndDumbFallback(t *testing.T) {
	for _, tc := range []struct {
		name string
		env  map[string]string
	}{
		{"ci", map[string]string{"CI": "true"}},
		{"dumb", map[string]string{"TERM": "dumb"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tools := versionTools()
			tools["brew"] = brewScript
			res := runCLI(t, runConfig{args: []string{"--only", "BREW"}, tools: tools, env: tc.env})
			requireExit(t, res, 0)
			requireNotContains(t, res.output, "\x1b[?25l")
			requireContains(t, plain(res.output), "$ brew update", "succeeded")
		})
	}
}

func TestNoColorDashboard(t *testing.T) {
	tools := versionTools()
	tools["brew"] = brewScript
	res := runCLI(t, runConfig{args: []string{"--only", "BREW"}, tools: tools, env: map[string]string{"NO_COLOR": "1"}})
	requireExit(t, res, 0)
	requireContains(t, res.output, "\x1b[?25l", "\x1b[?25h")
	requireNotContains(t, res.output, "\x1b[36m", "\x1b[2m", "\x1b[32m")
}

func TestPlainFlagOverridesEnvironment(t *testing.T) {
	tools := versionTools()
	tools["brew"] = brewScript
	res := runCLI(t, runConfig{args: []string{"--only", "BREW", "--plain=false"}, tools: tools, env: map[string]string{"UPDATE_ALL_PLAIN": "true"}})
	requireExit(t, res, 0)
	requireContains(t, res.output, "\x1b[?25l")
}

func TestTailCap(t *testing.T) {
	tools := versionTools()
	tools["brew"] = brewScript
	res := runCLI(t, runConfig{args: []string{"--only", "BREW"}, tools: tools, env: map[string]string{"SMOKE_BREW_MODE": "lines"}})
	requireExit(t, res, 0)
	text := plain(res.output)
	requireContains(t, text, "line 6")
	requireNotContains(t, text, "line 0", "line 1")
}

func TestFailureReport(t *testing.T) {
	tools := versionTools()
	tools["brew"] = brewScript
	res := runCLI(t, runConfig{args: []string{"--only", "BREW"}, tools: tools, env: map[string]string{"SMOKE_BREW_MODE": "fail"}})
	requireExit(t, res, 1)
	requireContains(t, plain(res.output), "error: boom", "✗ BREW", "1 failed")
}

func TestCancelSingleJob(t *testing.T) {
	tools := versionTools()
	tools["brew"] = brewScript
	res := runCLI(t, runConfig{
		args:    []string{"--only", "BREW"},
		tools:   tools,
		env:     map[string]string{"SMOKE_BREW_MODE": "slow"},
		markers: []string{"Upgrading 2 formulae"},
		signal:  os.Interrupt,
		timeout: 10 * time.Second,
	})
	requireExit(t, res, 130)
	text := plain(res.output)
	requireContains(t, text, "Run cancelled.")
	requireNotContains(t, text, "Versions")
	requireContains(t, res.output, "\x1b[?25h")
}

func TestCancelSIGTERM(t *testing.T) {
	testCancelSignal(t, syscall.SIGTERM)
}

func TestCancelSIGHUP(t *testing.T) {
	testCancelSignal(t, syscall.SIGHUP)
}

func testCancelSignal(t *testing.T, sig os.Signal) {
	t.Helper()
	tools := versionTools()
	tools["brew"] = brewScript
	res := runCLI(t, runConfig{
		args:    []string{"--only", "BREW"},
		tools:   tools,
		env:     map[string]string{"SMOKE_BREW_MODE": "slow"},
		markers: []string{"Upgrading 2 formulae"},
		signal:  sig,
		timeout: 10 * time.Second,
	})
	requireExit(t, res, 130)
	text := plain(res.output)
	requireContains(t, text, "Run cancelled.")
	requireNotContains(t, text, "Versions")
	requireContains(t, res.output, "\x1b[?25h")
}

func TestCancelParallelJobs(t *testing.T) {
	dir := t.TempDir()
	npmDone := filepath.Join(dir, "npm.done")
	pnpmDone := filepath.Join(dir, "pnpm.done")
	tools := versionTools()
	tools["npm"] = npmSlowScript
	tools["pnpm"] = pnpmSlowScript
	res := runCLI(t, runConfig{
		args:  []string{"--only", "NPM,PNPM", "--jobs", "2"},
		tools: tools,
		env: map[string]string{
			"SMOKE_NPM_DONE":  npmDone,
			"SMOKE_NPM_PID":   filepath.Join(dir, "npm.pid"),
			"SMOKE_PNPM_DONE": pnpmDone,
			"SMOKE_PNPM_PID":  filepath.Join(dir, "pnpm.pid"),
		},
		markers: []string{"npm ready", "pnpm ready"},
		signal:  os.Interrupt,
		timeout: 10 * time.Second,
	})
	requireExit(t, res, 130)
	requireContains(t, plain(res.output), "Run cancelled.")
	for _, path := range []string{npmDone, pnpmDone} {
		data, err := os.ReadFile(path)
		if err != nil || strings.TrimSpace(string(data)) != "done" {
			t.Fatalf("cancellation did not reach %s: %v %q", path, err, data)
		}
	}
}

func TestSudoSuccess(t *testing.T) {
	tools := versionTools()
	tools["sudo"] = sudoScript
	tools["tailscale"] = tailscaleScript
	res := runCLI(t, runConfig{
		args:    []string{"--only", "TAILSCALE"},
		tools:   tools,
		markers: []string{"sudo password:"},
		input:   "secret\n",
		timeout: 10 * time.Second,
	})
	requireExit(t, res, 0)
	text := plain(res.output)
	requireContains(t, text, "sudo verified", "tailscale update")
	requireContains(t, res.output, "\x1b[?25l", "\x1b[?25h")
}

func TestSudoFailure(t *testing.T) {
	tools := versionTools()
	tools["sudo"] = sudoScript
	tools["tailscale"] = tailscaleScript
	res := runCLI(t, runConfig{
		args:    []string{"--only", "TAILSCALE"},
		tools:   tools,
		markers: []string{"sudo password:"},
		input:   "wrong\n",
		timeout: 10 * time.Second,
	})
	requireExit(t, res, 1)
	text := plain(res.output)
	requireContains(t, text, "sudo authentication failed")
	requireNotContains(t, text, "tailscale update")
}

func TestSudoPasswordRedaction(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "run.log")
	tools := versionTools()
	tools["sudo"] = sudoScript
	tools["tailscale"] = tailscaleScript
	res := runCLI(t, runConfig{
		args:    []string{"--only", "TAILSCALE", "--plain", "--log-file", logPath},
		tools:   tools,
		env:     map[string]string{"SMOKE_SUDO_ECHO": "1"},
		markers: []string{"sudo password:"},
		input:   "secret\n",
		timeout: 10 * time.Second,
	})
	requireExit(t, res, 0)
	text := plain(res.output)
	requireContains(t, text, "got:********")
	requireNotContains(t, text, "secret")
	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read log: %v", err)
	}
	requireContains(t, string(data), "got:********")
	requireNotContains(t, string(data), "secret")
}

func TestSudoReprompt(t *testing.T) {
	tools := versionTools()
	tools["sudo"] = sudoScript
	tools["tailscale"] = tailscaleScript
	res := runCLI(t, runConfig{
		args:    []string{"--only", "TAILSCALE"},
		tools:   tools,
		env:     map[string]string{"SMOKE_SUDO_REPROMPT": "1"},
		markers: []string{"sudo password:"},
		input:   "wrong\nsecret\n",
		timeout: 10 * time.Second,
	})
	requireExit(t, res, 0)
	text := plain(res.output)
	requireContains(t, text, "sudo verified", "tailscale update")
	if count := strings.Count(text, "password for tester:"); count < 2 {
		t.Fatalf("expected a second sudo prompt, got %d:\n%s", count, text)
	}
}

func TestHermesNoSudo(t *testing.T) {
	tools := versionTools()
	tools["hermes"] = hermesScript
	res := runCLI(t, runConfig{args: []string{"--only", "HERMES"}, tools: tools})
	requireExit(t, res, 0)
	text := plain(res.output)
	requireContains(t, text, "hermes update")
	requireNotContains(t, text, "sudo password required")
}

func TestVersionTimeout(t *testing.T) {
	tools := versionTools()
	tools["brew"] = brewScript
	tools["node"] = nodeTimeoutScript
	res := runCLI(t, runConfig{args: []string{"--only", "BREW"}, tools: tools, timeout: 15 * time.Second})
	requireExit(t, res, 0)
	requireContains(t, plain(res.output), "Versions", "node --version timed out")
}

func TestANSIOutputSanitized(t *testing.T) {
	tools := versionTools()
	tools["brew"] = brewScript
	res := runCLI(t, runConfig{args: []string{"--only", "BREW"}, tools: tools, env: map[string]string{"SMOKE_BREW_MODE": "ansi"}})
	requireExit(t, res, 0)
	requireContains(t, plain(res.output), "red")
	requireNotContains(t, res.output, "\x1b[31m", "\x07")
}

func TestUnknownLabel(t *testing.T) {
	tools := versionTools()
	res := runCLI(t, runConfig{args: []string{"--only", "NOPE"}, tools: tools})
	requireExit(t, res, 0)
	requireContains(t, res.output, "\x1b[?25l", "\x1b[?25h")
	requireNotContains(t, plain(res.output), "$ brew update")
}

func TestOSLinux(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux APT/OS pass")
	}
	tools := versionTools()
	tools["apt"] = aptScript
	tools["sudo"] = sudoScript
	res := runCLI(t, runConfig{
		args:    []string{"--os", "--only", "APT"},
		tools:   tools,
		markers: []string{"sudo password:"},
		input:   "secret\n",
		timeout: 10 * time.Second,
	})
	requireExit(t, res, 0)
	requireContains(t, plain(res.output), "APT", "OS", "succeeded")
}

func TestSecondInterruptForcesExit(t *testing.T) {
	tools := versionTools()
	tools["brew"] = stubbornBrewScript
	res := runCLI(t, runConfig{
		args:      []string{"--only", "BREW"},
		tools:     tools,
		markers:   []string{"Upgrading 2 formulae"},
		signals:   []os.Signal{os.Interrupt, os.Interrupt},
		signalGap: 250 * time.Millisecond,
		timeout:   10 * time.Second,
	})
	requireExit(t, res, 130)
	requireContains(t, res.output, "\x1b[?25h")
}

func TestCancelDuringSudoPrompt(t *testing.T) {
	tools := versionTools()
	tools["sudo"] = sudoScript
	tools["tailscale"] = tailscaleScript
	res := runCLI(t, runConfig{
		args:    []string{"--only", "TAILSCALE"},
		tools:   tools,
		markers: []string{"sudo password:"},
		signal:  os.Interrupt,
		timeout: 10 * time.Second,
	})
	requireExit(t, res, 130)
	text := plain(res.output)
	requireContains(t, text, "Run cancelled.")
	requireNotContains(t, text, "tailscale update")
	requireContains(t, res.output, "\x1b[?25h")
}

func TestResizeKeepsDashboard(t *testing.T) {
	tools := versionTools()
	tools["brew"] = resizeBrewScript
	res := runCLI(t, runConfig{
		args:    []string{"--only", "BREW"},
		tools:   tools,
		markers: []string{"Upgrading 2 formulae"},
		resize:  &pty.Winsize{Rows: 10, Cols: 40},
		timeout: 10 * time.Second,
	})
	requireExit(t, res, 0)
	text := plain(res.output)
	requireContains(t, text, "BREW", "succeeded")
	requireContains(t, res.output, "\x1b[?25l", "\x1b[?25h")
}

func TestZeroSizePTY(t *testing.T) {
	tools := versionTools()
	tools["brew"] = brewScript
	res := runCLI(t, runConfig{
		args:     []string{"--only", "BREW"},
		tools:    tools,
		zeroSize: true,
		timeout:  10 * time.Second,
	})
	requireExit(t, res, 0)
	requireNotContains(t, res.output, "\x1b[?25l")
	text := plain(res.output)
	requireContains(t, text, "$ brew update", "succeeded")
}

func TestSilenceNotice(t *testing.T) {
	tools := versionTools()
	tools["brew"] = brewScript
	res := runCLI(t, runConfig{
		args:    []string{"--only", "BREW"},
		tools:   tools,
		env:     map[string]string{"SMOKE_BREW_MODE": "silent"},
		markers: []string{"Upgrading 2 formulae"},
		timeout: 20 * time.Second,
	})
	requireExit(t, res, 0)
	text := plain(res.output)
	requireContains(t, text, "⏸", "succeeded")
}

func TestJobOrderingStable(t *testing.T) {
	tools := versionTools()
	tools["npm"] = `if [ "$1" = "-v" ]; then echo "12.2.3"; exit 0; fi
echo "npm done"`
	tools["pnpm"] = `if [ "$1" = "-v" ]; then echo "12.26.0"; exit 0; fi
sleep 0.4
echo "pnpm done"`
	res := runCLI(t, runConfig{
		args:    []string{"--only", "NPM,PNPM", "--jobs", "2"},
		tools:   tools,
		timeout: 10 * time.Second,
	})
	requireExit(t, res, 0)
	text := plain(res.output)
	index := strings.LastIndex(text, "Tool")
	if index < 0 {
		t.Fatalf("summary missing:\n%s", text)
	}
	var labels []string
	for _, line := range strings.Split(text[index:], "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 && (fields[1] == "NPM" || fields[1] == "PNPM") {
			labels = append(labels, fields[1])
		}
	}
	if len(labels) != 2 || labels[0] != "NPM" || labels[1] != "PNPM" {
		t.Fatalf("summary order = %v, want [NPM PNPM]", labels)
	}
}

func TestHugeOutput(t *testing.T) {
	tools := versionTools()
	tools["brew"] = brewScript
	res := runCLI(t, runConfig{
		args:  []string{"--only", "BREW"},
		tools: tools,
		env:   map[string]string{"SMOKE_BREW_MODE": "huge"},
		// The dashboard keeps the last lines of a running job, so the largest
		// line number proves output continued past the cap.
		markers: []string{"line 4999"},
		timeout: 20 * time.Second,
	})
	requireExit(t, res, 0)
	requireContains(t, plain(res.output), "succeeded")
}

func TestHelpAndCompletion(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"help", []string{"--help"}, "Usage:"},
		{"completion", []string{"completion", "bash"}, "__start_update-all"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := runCLI(t, runConfig{args: tc.args, nonTTY: true})
			requireExit(t, res, 0)
			requireContains(t, res.output, tc.want)
		})
	}
}

func TestNarrowTerminal(t *testing.T) {
	tools := versionTools()
	tools["brew"] = brewScript
	res := runCLI(t, runConfig{args: []string{"--only", "BREW"}, tools: tools, cols: 40})
	requireExit(t, res, 0)
	requireContains(t, res.output, "\x1b[?25l", "\x1b[?25h")
	requireContains(t, plain(res.output), "BREW", "succeeded")
}

func TestShortTerminal(t *testing.T) {
	tools := versionTools()
	tools["brew"] = brewScript
	res := runCLI(t, runConfig{args: []string{"--only", "BREW"}, tools: tools, rows: 6})
	requireExit(t, res, 0)
	requireContains(t, res.output, "\x1b[?25l", "\x1b[?25h")
	requireContains(t, plain(res.output), "BREW", "succeeded")
}

func TestExternalPluginPlain(t *testing.T) {
	pluginDir := t.TempDir()
	writePluginManifest(t, pluginDir, "custom.yaml", `version: 1
name: CUSTOM
description: External custom updater
check: command -v custom-tool >/dev/null 2>&1
update: echo "custom plugin updated"
`)
	tools := versionTools()
	tools["brew"] = brewScript
	tools["custom-tool"] = `echo "custom tool"`
	res := runCLI(t, runConfig{
		args:  []string{"--plugin-dir", pluginDir, "--only", "custom", "--plain"},
		tools: tools,
	})
	requireExit(t, res, 0)
	text := plain(res.output)
	requireContains(t, text, "$ echo \"custom plugin updated\"", "custom plugin updated", "CUSTOM", "succeeded")
	requireNotContains(t, text, "$ brew update", "Upgrading 2 formulae")
}

func TestExternalPluginRejectsSudoPrompt(t *testing.T) {
	pluginDir := t.TempDir()
	writePluginManifest(t, pluginDir, "custom.yaml", `version: 1
name: CUSTOM
description: Privileged external updater
check: touch check-ran
update:
  - run: touch update-ran
    prompt: sudo
`)
	res := runCLI(t, runConfig{
		args:   []string{"--plugin-dir", pluginDir, "--only", "custom", "--plain"},
		tools:  versionTools(),
		nonTTY: true,
	})
	requireExit(t, res, 1)
	requireContains(t, plain(res.output), "only available to embedded manifests", "sudo")
	for _, name := range []string{"check-ran", "update-ran"} {
		if _, err := os.Stat(filepath.Join(pluginDir, name)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("rejected plugin ran script marker %s: stat error=%v", name, err)
		}
	}
}

func TestExternalPluginUnavailableSkips(t *testing.T) {
	pluginDir := t.TempDir()
	writePluginManifest(t, pluginDir, "custom.yaml", `version: 1
name: CUSTOM
description: Unavailable external updater
check: exit 1
update: touch update-ran && echo "custom plugin should not run"
`)
	res := runCLI(t, runConfig{
		args:  []string{"--plugin-dir", pluginDir, "--only", "custom", "--plain"},
		tools: versionTools(),
	})
	requireExit(t, res, 0)
	text := plain(res.output)
	requireNotContains(t, text, "custom plugin should not run", "$ echo", "CUSTOM", "succeeded")
	if _, err := os.Stat(filepath.Join(pluginDir, "update-ran")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unavailable plugin ran its update: stat error=%v", err)
	}
}

func TestExternalPluginFailureReport(t *testing.T) {
	pluginDir := t.TempDir()
	writePluginManifest(t, pluginDir, "custom.yaml", `version: 1
name: CUSTOM
description: Failing external updater
check: exit 0
update: |
  echo "custom update failed" >&2
  exit 7
`)
	res := runCLI(t, runConfig{
		args:  []string{"--plugin-dir", pluginDir, "--only", "custom", "--plain"},
		tools: versionTools(),
	})
	requireExit(t, res, 1)
	requireContains(t, plain(res.output), "custom update failed", "✗ CUSTOM", "exit 7", "1 failed")
}

func TestExternalPluginSequentialOrderBeforeParallel(t *testing.T) {
	pluginDir := t.TempDir()
	writePluginManifest(t, pluginDir, "later.yaml", `version: 1
name: LATER
description: Later sequential updater
check: exit 0
execution:
  order: 20
update: echo later >> order.log
`)
	writePluginManifest(t, pluginDir, "earlier.yaml", `version: 1
name: EARLIER
description: Earlier sequential updater
check: exit 0
execution:
  order: 10
update: echo earlier >> order.log
`)
	writePluginManifest(t, pluginDir, "parallel.yaml", `version: 1
name: PARALLEL
description: Parallel updater after sequential updaters
check: exit 0
execution:
  mode: parallel
  order: 30
update: |
  test "$(sed -n 1p order.log)" = "earlier" || exit 9
  test "$(sed -n 2p order.log)" = "later" || exit 9
  test "$(wc -l < order.log)" -eq 2 || exit 9
  echo "parallel ran after sequential"
`)
	res := runCLI(t, runConfig{
		args:   []string{"--plugin-dir", pluginDir, "--only", "earlier,later,parallel", "--jobs", "2", "--plain"},
		tools:  versionTools(),
		nonTTY: true,
	})
	requireExit(t, res, 0)
	requireContains(t, plain(res.output), "parallel ran after sequential", "succeeded")
	data, err := os.ReadFile(filepath.Join(pluginDir, "order.log"))
	if err != nil {
		t.Fatal(err)
	}
	if got := string(data); got != "earlier\nlater\n" {
		t.Fatalf("sequential order = %q, want earlier/later", got)
	}
}

func TestExternalPluginSequentialFailureDoesNotBlockParallel(t *testing.T) {
	pluginDir := t.TempDir()
	writePluginManifest(t, pluginDir, "failing.yaml", `version: 1
name: FAILING
description: Failing sequential updater
check: exit 0
execution:
  order: 10
update: |
  echo "sequential boom"
  touch seq.failed
  exit 9
`)
	writePluginManifest(t, pluginDir, "parallel.yaml", `version: 1
name: AFTER
description: Parallel updater after failed sequential updater
check: exit 0
execution:
  mode: parallel
  order: 20
update: |
  test -f seq.failed || exit 8
  echo "parallel ran after failure"
`)
	res := runCLI(t, runConfig{
		args:   []string{"--plugin-dir", pluginDir, "--only", "failing,parallel", "--jobs", "2", "--plain"},
		tools:  versionTools(),
		nonTTY: true,
	})
	requireExit(t, res, 1)
	text := plain(res.output)
	requireContains(t, text, "sequential boom", "parallel ran after failure", "✗ FAILING", "1 failed")
	if _, err := os.Stat(filepath.Join(pluginDir, "seq.failed")); err != nil {
		t.Fatalf("sequential failure marker missing: %v", err)
	}
}

func TestExternalPluginFilteringSkipsChecks(t *testing.T) {
	pluginDir := t.TempDir()
	writePluginManifest(t, pluginDir, "chosen.yaml", `version: 1
name: CHOSEN
description: Selected updater
check: exit 0
update: echo chosen-ran
`)
	writePluginManifest(t, pluginDir, "unselected.yaml", `version: 1
name: UNSELECTED
description: Filtered-out updater
check: |
  touch check-ran
  exit 0
update: touch update-ran
`)
	res := runCLI(t, runConfig{
		args:   []string{"--plugin-dir", pluginDir, "--only", "chosen", "--plain"},
		tools:  versionTools(),
		nonTTY: true,
	})
	requireExit(t, res, 0)
	requireContains(t, plain(res.output), "chosen-ran", "CHOSEN")
	for _, name := range []string{"check-ran", "update-ran"} {
		if _, err := os.Stat(filepath.Join(pluginDir, name)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("filtered-out plugin ran %s: stat error=%v", name, err)
		}
	}
}
