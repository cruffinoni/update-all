package runner

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cruffinoni/update-all/internal/updater"
	"golang.org/x/sync/errgroup"
)

func TestExecuteCapturesCommandOutputAndExitCode(t *testing.T) {
	u := updater.Updater{Label: "TEST", Description: "fixture", Commands: []string{"printf 'hello\\n'"}, Check: func() bool { return true }, ErrorLines: 3}
	var lines []string
	got := Execute(u, &Broker{}, func(line string) { lines = append(lines, line) })
	if !got.Succeeded || got.ExitCode != 0 {
		t.Fatalf("result = %+v", got)
	}
	if !strings.Contains(got.Output, "hello") || len(lines) != 2 {
		t.Fatalf("output=%q lines=%v", got.Output, lines)
	}
}

func TestExecuteKeepsFirstNonzeroStatus(t *testing.T) {
	u := updater.Updater{Label: "TEST", Commands: []string{"exit 4", "exit 9"}, Check: func() bool { return true }}
	got := Execute(u, &Broker{}, func(string) {})
	if got.ExitCode != 4 {
		t.Fatalf("exit code = %d, want first failure 4", got.ExitCode)
	}
}

func TestExecuteAutoAnswersInteractivePrompt(t *testing.T) {
	u := updater.Updater{Label: "BREW", Commands: []string{`printf 'Proceed? [Y/n]'; read answer; printf 'answer=%s\\n' "$answer"`}, Check: func() bool { return true }, AutoAnswer: true}
	got := Execute(u, &Broker{}, func(string) {})
	if !got.Succeeded {
		t.Fatalf("command failed: %+v", got)
	}
	if !strings.Contains(got.Output, "answer=y") {
		t.Fatalf("prompt was not answered: %q", got.Output)
	}
	if strings.Contains(got.Output, "\r\ny\r\n") {
		t.Fatalf("PTY echoed its response: %q", got.Output)
	}
}

func TestExecuteSendsCachedSudoPassword(t *testing.T) {
	broker := &Broker{prompt: func(string) (string, error) { return "s3cret", nil }}
	u := updater.Updater{
		Label:     "SUDO",
		NeedsSudo: true,
		Commands:  []string{`printf 'Password: '; IFS= read -r pw; printf '\nreceived:%s\n' "$pw"`},
		Check:     func() bool { return true },
	}
	got := Execute(u, broker, func(string) {})
	if !got.Succeeded {
		t.Fatalf("command failed: %+v", got)
	}
	if !strings.Contains(got.Output, "received:********") {
		t.Fatalf("password was not sent or redacted: %q", got.Output)
	}
	if strings.Contains(got.Output, "s3cret") {
		t.Fatalf("password leaked into output: %q", got.Output)
	}
}

func TestBrokerCachesAndReprompts(t *testing.T) {
	var reasons []string
	broker := &Broker{prompt: func(reason string) (string, error) {
		reasons = append(reasons, reason)
		if len(reasons) == 1 {
			return "first", nil
		}
		return "second", nil
	}}
	first, err := broker.get("initial", false)
	if err != nil || first != "first" {
		t.Fatalf("first get = %q, %v", first, err)
	}
	cached, err := broker.get("ignored", false)
	if err != nil || cached != "first" {
		t.Fatalf("cached get = %q, %v", cached, err)
	}
	if len(reasons) != 1 {
		t.Fatalf("prompted %d times, want 1", len(reasons))
	}
	replaced, err := broker.get("rejected", true)
	if err != nil || replaced != "second" {
		t.Fatalf("reprompt get = %q, %v", replaced, err)
	}
	if len(reasons) != 2 || reasons[1] != "rejected" {
		t.Fatalf("reasons = %v", reasons)
	}
	if got := broker.cached(); got != "second" {
		t.Fatalf("cached password = %q, want second", got)
	}
}

func TestSudoPromptDetection(t *testing.T) {
	for _, tc := range []struct {
		text string
		re   string
		want bool
	}{
		{"Password: ", "prompt", true},
		{"[sudo: authenticate] Password: ", "prompt", true},
		{"installing packages\n", "prompt", false},
		{"Sorry, try again.", "rejected", true},
		{"authentication failed", "rejected", true},
		{"Proceed? [Y/n] ", "ask", true},
		{"Continue? ", "question", true},
	} {
		var got bool
		switch tc.re {
		case "prompt":
			got = sudoPromptRE.MatchString(tc.text)
		case "rejected":
			got = rejectedRE.MatchString(tc.text)
		case "ask":
			got = askTokenRE.MatchString(tc.text)
		case "question":
			got = questionRE.MatchString(tc.text)
		}
		if got != tc.want {
			t.Errorf("%s match %q = %v, want %v", tc.re, tc.text, got, tc.want)
		}
	}
}

func TestRedactHidesCachedPassword(t *testing.T) {
	broker := &Broker{password: "hunter2"}
	if got := redact("password=hunter2", broker); got != "password=********" {
		t.Fatalf("redacted = %q", got)
	}
	if got := redact("no secret here", broker); got != "no secret here" {
		t.Fatalf("redacted unrelated text = %q", got)
	}
	if got := redact("hunter2", nil); got != "hunter2" {
		t.Fatalf("nil broker redacted = %q", got)
	}
}

func TestFmtDuration(t *testing.T) {
	for _, tc := range []struct {
		seconds int
		want    string
	}{{0, "0 s"}, {45, "45 s"}, {90, "1 min 30 s"}, {3600, "1 h"}, {3660, "1 h 1 min"}} {
		got := fmtDuration(time.Duration(tc.seconds) * time.Second)
		if got != tc.want {
			t.Errorf("fmtDuration(%ds) = %q, want %q", tc.seconds, got, tc.want)
		}
	}
}

func TestVerifySudoWithFakeSudo(t *testing.T) {
	for _, tc := range []struct {
		name    string
		body    string
		wantErr string
	}{
		{"accepted", "exit 0", ""},
		{"rejected", "echo 'Sorry, try again.' >&2\nexit 1", "sudo rejected"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			sudo := filepath.Join(dir, "sudo")
			if err := os.WriteFile(sudo, []byte("#!/bin/sh\n"+tc.body+"\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
			err := VerifySudo(&Broker{prompt: func(string) (string, error) { return "secret", nil }}, func(string) {})
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("VerifySudo() = %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("VerifySudo() = %v, want error containing %q", err, tc.wantErr)
			}
		})
	}
}

func TestExecuteContextPreCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	u := updater.Updater{Label: "TEST", Commands: []string{"printf 'should not run\\n'"}}
	got := ExecuteContext(ctx, u, &Broker{}, nil)
	if !got.Cancelled || got.ExitCode != 130 {
		t.Fatalf("result = %+v, want cancelled exit 130", got)
	}
	if got.Output != "" {
		t.Fatalf("cancelled run executed a command: %q", got.Output)
	}
}

func TestExecuteContextCancelsRunningCommand(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	ready := make(chan struct{})
	var once sync.Once
	sink := SinkFunc(func(event Event) {
		if event.Kind == EventLine && strings.Contains(event.Text, "ready") {
			once.Do(func() { close(ready) })
		}
	})
	u := updater.Updater{Label: "SLOW", Commands: []string{"printf 'ready\\n'; sleep 30"}}
	var result Result
	var group errgroup.Group
	group.Go(func() error {
		result = ExecuteContext(ctx, u, &Broker{}, sink)
		return nil
	})
	select {
	case <-ready:
	case <-t.Context().Done():
		t.Fatal("timed out waiting for command output")
	}
	cancel()
	_ = group.Wait()
	if !result.Cancelled || result.ExitCode != 130 {
		t.Fatalf("result = %+v, want cancelled exit 130", result)
	}
}

func TestPlainSinkPrefixesParallelJobs(t *testing.T) {
	var out bytes.Buffer
	sink := NewPlainSink(&out)
	sink.SetParallel([]string{"NPM"})
	sink.Observe(Event{Kind: EventCommand, Label: "NPM", Text: "npm update -g"})
	sink.Observe(Event{Kind: EventLine, Label: "NPM", Text: "changed 3"})
	sink.Observe(Event{Kind: EventLine, Label: "BREW", Text: "brew done"})
	want := "[NPM] $ npm update -g\n[NPM] changed 3\nbrew done\n"
	if got := out.String(); got != want {
		t.Fatalf("plain output = %q, want %q", got, want)
	}
}

func TestVersionLineTimesOut(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	line, timedOut, err := versionLine(ctx, updater.Spec{Executable: "bash", VersionArgs: []string{"-c", "sleep 5"}})
	if !timedOut || line != "" || err == nil {
		t.Fatalf("versionLine() = %q, timedOut=%v, err=%v", line, timedOut, err)
	}
}
