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
      *) sleep 0.2; echo "foo 1.0 -> 1.1" ;;
    esac
    ;;
  autoremove) echo "==> Autoremoving" ;;
  cleanup) echo "==> Cleaning" ;;
  doctor) echo "ready" ;;
  --version) echo "Homebrew 4.6.2" ;;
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

	sudoScript = `printf 'Password: '
IFS= read -r pw
if [ "$pw" = "${SMOKE_SUDO_PASSWORD:-secret}" ]; then
  if [ "${SMOKE_SUDO_ECHO:-0}" = "1" ]; then echo "got:$pw"; fi
  if [ "$1" = "-k" ]; then exit 0; fi
  exec "$@"
fi
echo "Sorry, try again." >&2
if [ "${SMOKE_SUDO_REPROMPT:-0}" = "1" ]; then
  printf 'Password: '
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
	cmd := exec.Command("go", "build", "-o", bin, "github.com/cruffinoni/update-all/cmd/update-all")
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

func baseEnv(fakeBinPath, home string) map[string]string {
	return map[string]string{
		"PATH":                      fakeBinPath + string(os.PathListSeparator) + os.Getenv("PATH"),
		"HOME":                      home,
		"TERM":                      "xterm-256color",
		"UPDATE_ALL_NO_SELF_UPDATE": "1",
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
	args    []string
	tools   map[string]string
	env     map[string]string
	markers []string
	input   string
	signal  os.Signal
	timeout time.Duration
	rows    uint16
	cols    uint16
	nonTTY  bool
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
		cmd := exec.Command(bin, cfg.args...)
		cmd.Dir = repoRoot(t)
		cmd.Env = envList
		var out bytes.Buffer
		cmd.Stdout = &out
		cmd.Stderr = &out
		err := cmd.Run()
		return runResult{output: out.String(), exitCode: exitCode(err)}
	}
	rows, cols := cfg.rows, cfg.cols
	if rows == 0 {
		rows = 24
	}
	if cols == 0 {
		cols = 80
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
	if cfg.input != "" {
		_, _ = ptmx.Write([]byte(cfg.input))
	}
	if cfg.signal != nil {
		_ = cmd.Process.Signal(cfg.signal)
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
		markers: []string{"Password:"},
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
		markers: []string{"Password:"},
		input:   "wrong\n",
		timeout: 10 * time.Second,
	})
	requireExit(t, res, 1)
	text := plain(res.output)
	requireContains(t, text, "sudo authentication failed")
	requireNotContains(t, text, "tailscale update")
}

func TestSudoPasswordRedaction(t *testing.T) {
	tools := versionTools()
	tools["sudo"] = sudoScript
	tools["tailscale"] = tailscaleScript
	res := runCLI(t, runConfig{
		args:    []string{"--only", "TAILSCALE", "--plain"},
		tools:   tools,
		env:     map[string]string{"SMOKE_SUDO_ECHO": "1"},
		markers: []string{"Password:"},
		input:   "secret\n",
		timeout: 10 * time.Second,
	})
	requireExit(t, res, 0)
	text := plain(res.output)
	requireContains(t, text, "got:********")
	requireNotContains(t, text, "secret")
}

func TestSudoReprompt(t *testing.T) {
	tools := versionTools()
	tools["sudo"] = sudoScript
	tools["tailscale"] = tailscaleScript
	res := runCLI(t, runConfig{
		args:    []string{"--only", "TAILSCALE"},
		tools:   tools,
		env:     map[string]string{"SMOKE_SUDO_REPROMPT": "1"},
		markers: []string{"Password:"},
		input:   "wrong\nsecret\n",
		timeout: 10 * time.Second,
	})
	requireExit(t, res, 0)
	text := plain(res.output)
	requireContains(t, text, "sudo verified", "tailscale update")
	if count := strings.Count(text, "Password:"); count < 2 {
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
		markers: []string{"Password:"},
		input:   "secret\n",
		timeout: 10 * time.Second,
	})
	requireExit(t, res, 0)
	requireContains(t, plain(res.output), "APT", "OS", "succeeded")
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
