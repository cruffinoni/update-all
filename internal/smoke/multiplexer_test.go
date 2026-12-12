//go:build smoke

package smoke

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// requireMultiplexer locates name, skipping unless CI requires the tool.
func requireMultiplexer(t *testing.T, name string) string {
	t.Helper()
	path, err := exec.LookPath(name)
	if err != nil {
		if os.Getenv("SMOKE_REQUIRE_MULTIPLEXERS") != "" {
			t.Fatalf("%s is required by SMOKE_REQUIRE_MULTIPLEXERS but was not found", name)
		}
		t.Skipf("%s is not installed", name)
	}
	return path
}

// multiplexerWrapper writes a shell script that runs the CLI with fake tools
// and reports its exit status, for use as a multiplexer pane command.
func multiplexerWrapper(t *testing.T, tools map[string]string) string {
	t.Helper()
	bin := buildCLI(t)
	fake := fakeBin(t, tools)
	home := t.TempDir()
	writeShellProfiles(t, home, fake)
	script := fmt.Sprintf(`#!/bin/sh
PATH=%s:$PATH
export PATH
HOME=%s
export HOME
TERM=xterm-256color
export TERM
UPDATE_ALL_NO_SELF_UPDATE=1
export UPDATE_ALL_NO_SELF_UPDATE
GOTELEMETRY=off
export GOTELEMETRY
%s --only BREW
echo EXIT:$?
`, shellQuote(fake), shellQuote(home), shellQuote(bin))
	path := filepath.Join(t.TempDir(), "run.sh")
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func multiplexerName(t *testing.T) string {
	t.Helper()
	return "update-all-smoke-" + strconv.Itoa(os.Getpid()) + "-" + strconv.FormatInt(time.Now().UnixNano(), 36)
}

func TestTmuxDashboard(t *testing.T) {
	tmux := requireMultiplexer(t, "tmux")
	wrapper := multiplexerWrapper(t, map[string]string{"brew": brewScript})
	socket := multiplexerName(t)
	session := "main"
	config := filepath.Join(t.TempDir(), "tmux.conf")
	if err := os.WriteFile(config, []byte("set-option -g remain-on-exit on\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) (string, error) {
		cmd := exec.Command(tmux, append([]string{"-L", socket, "-f", config}, args...)...)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	t.Cleanup(func() { _, _ = run("kill-server") })

	if out, err := run("new-session", "-d", "-s", session, "-x", "80", "-y", "24", wrapper); err != nil {
		t.Fatalf("start tmux session: %v\n%s", err, out)
	}

	var pane string
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		pane, _ = run("capture-pane", "-p", "-t", session)
		if strings.Contains(pane, "EXIT:") {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !strings.Contains(pane, "EXIT:") {
		t.Fatalf("tmux pane never finished:\n%s", plain(pane))
	}
	text := plain(pane)
	requireContains(t, text, "EXIT:0", "succeeded")
}

func TestScreenDashboard(t *testing.T) {
	screen := requireMultiplexer(t, "screen")
	wrapper := multiplexerWrapper(t, map[string]string{"brew": brewScript})
	name := multiplexerName(t)
	logfile := filepath.Join(t.TempDir(), "screen.log")

	screenDir := filepath.Join(t.TempDir(), "screen")
	if err := os.MkdirAll(screenDir, 0o700); err != nil {
		t.Fatal(err)
	}
	env := append(os.Environ(), "SCREENDIR="+screenDir)
	cmd := exec.Command(screen, "-L", "-Logfile", logfile, "-dmS", name, wrapper)
	cmd.Env = env
	if out, err := cmd.CombinedOutput(); err != nil {
		if os.Getenv("SMOKE_REQUIRE_MULTIPLEXERS") == "" && strings.Contains(string(out), "Unknown option Logfile") {
			t.Skipf("screen does not support -Logfile: %s", out)
		}
		t.Fatalf("start screen session: %v\n%s", err, out)
	}
	t.Cleanup(func() {
		quit := exec.Command(screen, "-S", name, "-X", "quit")
		quit.Env = env
		_ = quit.Run()
	})

	var logged []byte
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if data, err := os.ReadFile(logfile); err == nil {
			logged = data
			if strings.Contains(string(data), "EXIT:") {
				break
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !strings.Contains(string(logged), "EXIT:") {
		t.Fatalf("screen log never finished:\n%s", plain(string(logged)))
	}
	text := plain(string(logged))
	requireContains(t, text, "EXIT:0", "succeeded")
}
