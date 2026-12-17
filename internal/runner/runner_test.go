package runner

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/charmbracelet/x/ansi"
	"github.com/cruffinoni/update-all/internal/askpass"
	"github.com/cruffinoni/update-all/internal/updater"
	"golang.org/x/sync/errgroup"
)

// TestMain lets the test binary act as sudo's askpass helper when the runner
// executes it through the session's helper link.
func TestMain(m *testing.M) {
	if askpass.IsHelper(os.Args[0]) {
		os.Exit(askpass.HelperMain(os.Args[0], os.Stdout, os.Stderr))
	}
	os.Exit(m.Run())
}

func TestExecuteCapturesCommandOutputAndExitCode(t *testing.T) {
	u := updater.Updater{Label: "TEST", Description: "fixture", Commands: []string{"printf 'hello\\n'"}, Check: func(context.Context) error { return nil }, ErrorLines: 3}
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
	u := updater.Updater{Label: "TEST", Commands: []string{"exit 4", "exit 9"}, Check: func(context.Context) error { return nil }}
	got := Execute(u, &Broker{}, func(string) {})
	if got.ExitCode != 4 {
		t.Fatalf("exit code = %d, want first failure 4", got.ExitCode)
	}
}

func TestExecuteAutoAnswersInteractivePrompt(t *testing.T) {
	u := updater.Updater{Label: "BREW", Commands: []string{`printf 'Proceed? [Y/n]'; read answer; printf 'answer=%s\\n' "$answer"`}, Check: func(context.Context) error { return nil }, AutoAnswer: true}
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

func TestExecuteAutoAnswersPromptOnCompletedLine(t *testing.T) {
	u := updater.Updater{Label: "BREW", Commands: []string{`echo "==> Do you want to proceed with the upgrade? [y/n]"; if IFS= read -rn1 -t 2 answer; then printf 'answer=%s\n' "$answer"; else printf 'no answer\n'; exit 1; fi`}, Check: func(context.Context) error { return nil }, AutoAnswer: true}
	got := Execute(u, &Broker{}, func(string) {})
	if !got.Succeeded || !strings.Contains(got.Output, "answer=y") {
		t.Fatalf("prompt on a completed line was not answered: output=%q exit=%d", got.Output, got.ExitCode)
	}
}

func TestExecuteAppliesUpdaterEnv(t *testing.T) {
	t.Setenv("UPDATE_ALL_TEST_ENV", "from-host")
	u := updater.Updater{Label: "ENV", Commands: []string{`printf 'value=%s\n' "$UPDATE_ALL_TEST_ENV"`}, Env: []string{"UPDATE_ALL_TEST_ENV=from-catalog"}, Check: func(context.Context) error { return nil }}
	got := Execute(u, &Broker{}, func(string) {})
	if !got.Succeeded || !strings.Contains(got.Output, "value=from-catalog") {
		t.Fatalf("updater env did not override the host env: output=%q exit=%d", got.Output, got.ExitCode)
	}
}

func TestExecuteSendsCachedSudoPassword(t *testing.T) {
	for _, tc := range []struct {
		name   string
		prompt string
	}{
		{"password", "Password: "},
		{"linux-default", "[sudo] password for alice: "},
		{"sudo-rs", "[sudo: authenticate] Password: "},
		{"macos-bsd", "Password: "},
		{"domain-user", `[sudo] password for CORP\alice: `},
	} {
		t.Run(tc.name, func(t *testing.T) {
			broker := &Broker{prompt: func(context.Context, string) (string, error) { return "s3cret", nil }}
			u := updater.Updater{
				Label:     "SUDO",
				NeedsSudo: true,
				Commands:  []string{`printf '%s' "$SUDO_PROMPT_SOURCE"; IFS= read -r pw; printf '\nreceived:%s\n' "$pw"`},
				Env:       []string{"SUDO_PROMPT_SOURCE=" + tc.prompt},
				Check:     func(context.Context) error { return nil },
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
		})
	}
}

func TestExecuteOverridesSudoPrompt(t *testing.T) {
	u := updater.Updater{
		Label:     "SUDO",
		NeedsSudo: true,
		Commands:  []string{`printf 'prompt=%s\n' "$SUDO_PROMPT"`},
		Check:     func(context.Context) error { return nil },
	}
	got := Execute(u, &Broker{}, func(string) {})
	if !got.Succeeded || !strings.Contains(got.Output, "prompt=Password: ") {
		t.Fatalf("SUDO_PROMPT was not normalized: %+v", got)
	}
}

func TestBrokerCachesAndReprompts(t *testing.T) {
	var reasons []string
	broker := &Broker{prompt: func(_ context.Context, reason string) (string, error) {
		reasons = append(reasons, reason)
		if len(reasons) == 1 {
			return "first", nil
		}
		return "second", nil
	}}
	first, err := broker.get(t.Context(), "initial", false)
	if err != nil || first != "first" {
		t.Fatalf("first get = %q, %v", first, err)
	}
	cached, err := broker.get(t.Context(), "ignored", false)
	if err != nil || cached != "first" {
		t.Fatalf("cached get = %q, %v", cached, err)
	}
	if len(reasons) != 1 {
		t.Fatalf("prompted %d times, want 1", len(reasons))
	}
	replaced, err := broker.get(t.Context(), "rejected", true)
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
		{"[sudo] password for alice: ", "prompt", true},
		{"[sudo] password for alice:", "prompt", true},
		{"[sudo] password for CORP\\alice: ", "prompt", true},
		{"[sudo] password for alice@example.com: ", "prompt", true},
		{"[sudo: authenticate] Password: ", "prompt", true},
		{"Password for alice: ", "prompt", true},
		{"alice's password: ", "prompt", true},
		{"[sudo] Mot de passe pour alice : ", "prompt", true},
		{"Password：", "prompt", true},
		{"installing packages\n", "prompt", false},
		{"Changing password for alice.\n", "prompt", false},
		{"Password: hunter2\n", "prompt", false},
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
			home := t.TempDir()
			profile := "export PATH=\"" + dir + ":/usr/bin:/bin:/usr/sbin:/sbin\"\n"
			for _, name := range []string{".bash_profile", ".profile"} {
				if err := os.WriteFile(filepath.Join(home, name), []byte(profile), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			t.Setenv("HOME", home)
			t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
			err := VerifySudo(&Broker{prompt: func(context.Context, string) (string, error) { return "secret", nil }}, func(string) {})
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

func TestPrintSummaryColorsStates(t *testing.T) {
	results := []Result{
		{Label: "BREW", Succeeded: true, Duration: time.Second, Output: "Upgrading 2 formulae"},
		{Label: "NPM", ExitCode: 1, Duration: 2 * time.Second, Output: "boom"},
		{Label: "APT", Cancelled: true, Duration: 3 * time.Second},
	}
	var plain, colored bytes.Buffer
	PrintSummary(&plain, results, time.Minute, false)
	PrintSummary(&colored, results, time.Minute, true)

	if strings.Contains(plain.String(), "\x1b[") {
		t.Fatalf("plain summary contains escapes:\n%s", plain.String())
	}
	for _, want := range []string{
		"\x1b[32m✓\x1b[0m", "\x1b[31m✗\x1b[0m", "\x1b[33m⊘\x1b[0m",
		"\x1b[32m1 succeeded\x1b[0m", "\x1b[31m1 failed\x1b[0m", "\x1b[33m1 cancelled\x1b[0m",
	} {
		if !strings.Contains(colored.String(), want) {
			t.Fatalf("colored summary missing %q:\n%s", want, colored.String())
		}
	}
	if want, got := plain.String(), ansi.Strip(colored.String()); want != got {
		t.Fatalf("color changed layout:\nplain:\n%s\nstripped:\n%s", want, got)
	}
}

func TestPrintSummaryKeepsCleanRunGreen(t *testing.T) {
	var out bytes.Buffer
	PrintSummary(&out, []Result{{Label: "BREW", Succeeded: true}}, time.Second, true)
	for _, want := range []string{"\x1b[32m0 failed\x1b[0m", "\x1b[32m1 succeeded\x1b[0m"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("clean summary missing %q:\n%s", want, out.String())
		}
	}
	if strings.Contains(out.String(), "\x1b[31m") {
		t.Fatalf("clean summary contains red:\n%s", out.String())
	}
}

func TestPrintFailuresShowsFailedCommandOutput(t *testing.T) {
	result := Result{
		Label:      "BREW",
		ExitCode:   1,
		ErrorLines: 2,
		Output:     "earlier\nnoise from doctor\nmore noise\n",
		Failure:    &CommandFailure{Command: "brew upgrade --cask --greedy", ExitCode: 1, Output: "line1\nerror: boom\n"},
	}
	var out bytes.Buffer
	PrintFailures(&out, []Result{result}, false)
	text := out.String()
	if !strings.Contains(text, "✗ BREW — exit 1 · brew upgrade --cask --greedy") {
		t.Fatalf("failure header does not name the failed command:\n%s", text)
	}
	if !strings.Contains(text, "error: boom") {
		t.Fatalf("failure tail missing the failing command output:\n%s", text)
	}
	if strings.Contains(text, "noise from doctor") {
		t.Fatalf("failure tail fell back to the combined output:\n%s", text)
	}
}

func TestExecuteContextRecordsFirstFailedCommand(t *testing.T) {
	u := updater.Updater{
		Label:    "BREW",
		Commands: []string{"echo first output; exit 3", "echo later noise; exit 0", "echo even later"},
		Check:    func(context.Context) error { return nil },
	}
	got := ExecuteContext(t.Context(), u, &Broker{}, nil)
	if got.Failure == nil {
		t.Fatalf("result has no failure record: %+v", got)
	}
	if got.Failure.Command != "echo first output; exit 3" || got.Failure.ExitCode != 3 {
		t.Fatalf("failure = %+v, want the first command with exit 3", got.Failure)
	}
	if strings.Contains(got.Failure.Output, "later noise") {
		t.Fatalf("failure output contains a later command: %q", got.Failure.Output)
	}
}

func TestPrintFailuresColorsHeaderOnly(t *testing.T) {
	var out bytes.Buffer
	PrintFailures(&out, []Result{{Label: "BREW", ExitCode: 1, Output: "step\nerror: boom", ErrorLines: 1}}, true)
	if !strings.Contains(out.String(), "\x1b[31m✗ BREW — exit 1\x1b[0m") {
		t.Fatalf("failure header not red:\n%q", out.String())
	}
	if !strings.Contains(out.String(), "\n  error: boom\n") {
		t.Fatalf("error tail missing or recolored:\n%q", out.String())
	}
}

func TestBrewNoteReportsHomebrew7CaskUpgrade(t *testing.T) {
	output := "==> Upgrading miniconda\n  py314_26.9.4-1 -> py314_26.10.0-0\n🍺  miniconda was successfully upgraded!\n"
	if got := (Result{Label: "BREW", Output: output, Succeeded: true}).Note(); got != "1 cask upgraded" {
		t.Fatalf("Note() = %q, want %q", got, "1 cask upgraded")
	}
}

func TestBrewNoteCountsSuccessLines(t *testing.T) {
	output := "🍺  miniconda was successfully upgraded!\n🍺  another-cask was successfully upgraded!\n"
	if got := (Result{Label: "BREW", Output: output, Succeeded: true}).Note(); got != "2 casks upgraded" {
		t.Fatalf("Note() = %q, want %q", got, "2 casks upgraded")
	}
}

func TestBrewNotePrefersUpgradeCounts(t *testing.T) {
	output := "Upgrading 3 outdated packages\n🍺  miniconda was successfully upgraded!\n"
	if got := (Result{Label: "BREW", Output: output, Succeeded: true}).Note(); got != "3 packages" {
		t.Fatalf("Note() = %q, want %q", got, "3 packages")
	}
}

func TestNoteDedupesRepeatedBrewCounts(t *testing.T) {
	result := Result{Label: "BREW", Output: strings.Repeat("Upgrading 2 formulae\n", 5)}
	if got := result.Note(); got != "2 formulae" {
		t.Fatalf("Note() = %q, want %q", got, "2 formulae")
	}
}

// acceptPeer stands in for the privileged-sudo check so the askpass protocol
// can be exercised without running sudo.
func acceptPeer(askpass.Peer, int) error { return nil }

// executeHooked runs an updater with explicit askpass hooks.
func executeHooked(u updater.Updater, broker *Broker, emit func(string), hooks askpassHooks) Result {
	return executeContext(context.Background(), u, broker, SinkFunc(func(event Event) {
		switch event.Kind {
		case EventCommand:
			emit("$ " + event.Text)
		case EventLine:
			emit(event.Text)
		}
	}), hooks)
}

func askpassUpdater(commands ...string) updater.Updater {
	return updater.Updater{
		Label:       "BREW",
		Commands:    commands,
		Check:       func(context.Context) error { return nil },
		SudoAskpass: func(string) bool { return true },
	}
}

func TestAskpassDeliversPasswordAndRedacts(t *testing.T) {
	t.Setenv("SUDO_ASKPASS", "")
	var prompts atomic.Int32
	broker := &Broker{prompt: func(context.Context, string) (string, error) {
		prompts.Add(1)
		return "s3cret", nil
	}}
	u := askpassUpdater(`pw="$("$SUDO_ASKPASS" 'Password:')"; printf 'got:%s\n' "$pw"`)

	got := executeHooked(u, broker, func(string) {}, askpassHooks{verify: acceptPeer})
	if !got.Succeeded {
		t.Fatalf("askpass command failed: %+v", got)
	}
	if prompts.Load() != 1 {
		t.Fatalf("prompt called %d times, want 1", prompts.Load())
	}
	if !strings.Contains(got.Output, "got:********") {
		t.Fatalf("password was not delivered or redacted: %q", got.Output)
	}
	if strings.Contains(got.Output, "s3cret") {
		t.Fatalf("password leaked into output: %q", got.Output)
	}
}

func TestAskpassPromptsForEachRequest(t *testing.T) {
	t.Setenv("SUDO_ASKPASS", "")
	passwords := []string{"first-secret", "second-secret"}
	var prompts atomic.Int32
	broker := &Broker{prompt: func(context.Context, string) (string, error) {
		index := int(prompts.Add(1)) - 1
		return passwords[index], nil
	}}
	u := askpassUpdater(`a="$("$SUDO_ASKPASS")"; b="$("$SUDO_ASKPASS")"; printf 'a=%s b=%s\n' "$a" "$b"`)

	got := executeHooked(u, broker, func(string) {}, askpassHooks{verify: acceptPeer})
	if !got.Succeeded {
		t.Fatalf("askpass command failed: %+v", got)
	}
	if prompts.Load() != 2 {
		t.Fatalf("prompt called %d times, want 2", prompts.Load())
	}
	for _, secret := range passwords {
		if strings.Contains(got.Output, secret) {
			t.Fatalf("password %q leaked into output: %q", secret, got.Output)
		}
	}
	if !strings.Contains(got.Output, "a=******** b=********") {
		t.Fatalf("passwords were not delivered or redacted: %q", got.Output)
	}
}

func TestAskpassTextDoesNotPrompt(t *testing.T) {
	t.Setenv("SUDO_ASKPASS", "")
	var prompts atomic.Int32
	broker := &Broker{prompt: func(context.Context, string) (string, error) {
		prompts.Add(1)
		return "s3cret", nil
	}}
	u := askpassUpdater(`printf 'Password: '`)

	got := executeHooked(u, broker, func(string) {}, askpassHooks{})
	if !got.Succeeded {
		t.Fatalf("command failed: %+v", got)
	}
	if prompts.Load() != 0 {
		t.Fatalf("printed Password text triggered %d prompts", prompts.Load())
	}
}

func TestAskpassRejectsUnprivilegedCaller(t *testing.T) {
	t.Setenv("SUDO_ASKPASS", "")
	var prompts atomic.Int32
	broker := &Broker{prompt: func(context.Context, string) (string, error) {
		prompts.Add(1)
		return "s3cret", nil
	}}
	u := askpassUpdater(`if "$SUDO_ASKPASS" 'Password:' >/dev/null 2>&1; then printf 'granted\n'; else printf 'denied\n'; fi`)

	got := executeHooked(u, broker, func(string) {}, askpassHooks{})
	if !strings.Contains(got.Output, "denied") || strings.Contains(got.Output, "granted") {
		t.Fatalf("unprivileged caller was served: %q", got.Output)
	}
	if prompts.Load() != 0 {
		t.Fatalf("unprivileged caller triggered %d prompts", prompts.Load())
	}
}

func TestAskpassFailureExplainsFallback(t *testing.T) {
	t.Setenv("SUDO_ASKPASS", "")
	u := askpassUpdater(`echo "sudo: a password is required" >&2; exit 1`)

	got := executeHooked(u, &Broker{}, func(string) {}, askpassHooks{})
	if got.Succeeded {
		t.Fatalf("command unexpectedly succeeded: %+v", got)
	}
	if !strings.Contains(got.Output, "Run the failing brew command directly in your terminal") {
		t.Fatalf("missing recovery hint: %q", got.Output)
	}
}

func TestAskpassSuccessHasNoHint(t *testing.T) {
	t.Setenv("SUDO_ASKPASS", "")
	u := askpassUpdater(`echo upgraded`)

	got := executeHooked(u, &Broker{}, func(string) {}, askpassHooks{})
	if !got.Succeeded {
		t.Fatalf("command failed: %+v", got)
	}
	if strings.Contains(got.Output, "hint:") {
		t.Fatalf("successful run carries a recovery hint: %q", got.Output)
	}
}

func TestAskpassRespectsUserHelper(t *testing.T) {
	dir := t.TempDir()
	helper := filepath.Join(dir, "askpass")
	if err := os.WriteFile(helper, []byte("#!/bin/sh\nprintf 'from-user-helper\\n'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SUDO_ASKPASS", helper)

	var prompts atomic.Int32
	broker := &Broker{prompt: func(context.Context, string) (string, error) {
		prompts.Add(1)
		return "unused", nil
	}}
	u := askpassUpdater(`"$SUDO_ASKPASS" >/dev/null; printf 'helper-ran\n'`)
	hooks := askpassHooks{promptTTY: func() bool { return false }}

	got := executeHooked(u, broker, func(string) {}, hooks)
	if !got.Succeeded || prompts.Load() != 0 {
		t.Fatalf("user askpass helper was not used: %+v prompts=%d", got, prompts.Load())
	}
	if !strings.Contains(got.Output, "helper-ran") {
		t.Fatalf("command did not run with the user helper: %q", got.Output)
	}
}

func TestKeepAskpassUsesUserHelper(t *testing.T) {
	dir := t.TempDir()
	helper := filepath.Join(dir, "askpass")
	if err := os.WriteFile(helper, []byte("#!/bin/sh\nprintf 'from-user-helper\\n'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SUDO_ASKPASS", helper)

	u := askpassUpdater(`"$SUDO_ASKPASS" >/dev/null; printf 'helper-ran\n'`)
	hooks := askpassHooks{
		promptTTY:   func() bool { return true },
		keepAskpass: func() bool { return true },
	}

	got := executeHooked(u, &Broker{}, func(string) {}, hooks)
	if !got.Succeeded || !strings.Contains(got.Output, "helper-ran") {
		t.Fatalf("user helper was not kept: %+v", got)
	}
}

func TestSudoAskpassReasonShowsDetail(t *testing.T) {
	for _, tc := range []struct{ detail, want string }{
		{"", "administrator access"},
		{"brew upgrade --cask --greedy", "brew upgrade --cask --greedy"},
		{"/usr/bin/xargs -0 -- /bin/rm -r -f --", "/usr/bin/xargs"},
	} {
		got := sudoAskpassReason(tc.detail)
		if !strings.Contains(got, tc.want) {
			t.Errorf("sudoAskpassReason(%q) = %q, want it to contain %q", tc.detail, got, tc.want)
		}
	}
}

func TestAskpassHintLocalizedSudoFailure(t *testing.T) {
	t.Setenv("SUDO_ASKPASS", "")
	u := askpassUpdater("echo 'sudo: mot de passe requis' >&2; echo 'Error: cask: Failure while executing; `/usr/bin/sudo -A -E -- /bin/rm` exited with 1.' >&2; exit 1")

	got := executeHooked(u, &Broker{}, func(string) {}, askpassHooks{})
	if !strings.Contains(got.Output, "hint: Homebrew needed sudo") {
		t.Fatalf("localized sudo failure did not produce the hint: %q", got.Output)
	}
}

func TestAskpassHintAfterServedPassword(t *testing.T) {
	t.Setenv("SUDO_ASKPASS", "")
	broker := &Broker{prompt: func(context.Context, string) (string, error) { return "pw", nil }}
	u := askpassUpdater("\"$SUDO_ASKPASS\" >/dev/null; echo 'Error: cask: Failure while executing; `/usr/bin/sudo -A -E -- /bin/rm` exited with 1.' >&2; exit 1")

	got := executeHooked(u, broker, func(string) {}, askpassHooks{verify: acceptPeer})
	if !strings.Contains(got.Output, "after a password was supplied") {
		t.Fatalf("served-password failure did not explain itself: %q", got.Output)
	}
}

func TestAskpassHintExplainsVerificationFailure(t *testing.T) {
	t.Setenv("SUDO_ASKPASS", "")
	u := askpassUpdater(`if "$SUDO_ASKPASS" 'Password:' >/dev/null 2>&1; then printf 'granted\n'; else echo "sudo: a password is required" >&2; exit 1; fi`)
	hooks := askpassHooks{verify: func(askpass.Peer, int) error {
		return errors.New("sudo is outside the command session")
	}}

	got := executeHooked(u, &Broker{prompt: func(context.Context, string) (string, error) {
		return "unused", nil
	}}, func(string) {}, hooks)
	if got.Succeeded {
		t.Fatalf("command unexpectedly succeeded: %+v", got)
	}
	for _, want := range []string{"reason: sudo is outside the command session", "Run the failing brew command directly"} {
		if !strings.Contains(got.Output, want) {
			t.Fatalf("output missing %q: %q", want, got.Output)
		}
	}
}

func TestAskpassOverridesUserHelperWhenItCanPrompt(t *testing.T) {
	t.Setenv("SUDO_ASKPASS", "/nonexistent/user-askpass")

	var prompts atomic.Int32
	broker := &Broker{prompt: func(context.Context, string) (string, error) {
		prompts.Add(1)
		return "s3cret", nil
	}}
	u := askpassUpdater(`pw="$("$SUDO_ASKPASS" 'Password:')"; printf 'got:%s\n' "$pw"`)
	hooks := askpassHooks{verify: acceptPeer, promptTTY: func() bool { return true }}

	got := executeHooked(u, broker, func(string) {}, hooks)
	if !got.Succeeded {
		t.Fatalf("askpass command failed: %+v", got)
	}
	if prompts.Load() != 1 {
		t.Fatalf("prompt called %d times, want 1", prompts.Load())
	}
	if !strings.Contains(got.Output, "got:********") || strings.Contains(got.Output, "s3cret") {
		t.Fatalf("built-in helper was not used or did not redact: %q", got.Output)
	}
}

func TestAskpassPromptStopsWithCommand(t *testing.T) {
	t.Setenv("SUDO_ASKPASS", "")
	ctx, cancel := context.WithCancel(t.Context())
	prompted := make(chan struct{})
	broker := &Broker{prompt: func(promptCtx context.Context, _ string) (string, error) {
		close(prompted)
		<-promptCtx.Done()
		return "", promptCtx.Err()
	}}
	u := askpassUpdater(`"$SUDO_ASKPASS" 'Password:'; exit 0`)
	hooks := askpassHooks{verify: acceptPeer}

	var result Result
	var run errgroup.Group
	run.Go(func() error {
		result = executeContext(ctx, u, broker, nil, hooks)
		return nil
	})
	started, stopStart := context.WithTimeout(t.Context(), 5*time.Second)
	defer stopStart()
	select {
	case <-prompted:
	case <-started.Done():
		t.Fatal("askpass prompt never started")
	}
	cancel()

	finished := make(chan struct{})
	var wait errgroup.Group
	wait.Go(func() error {
		_ = run.Wait()
		close(finished)
		return nil
	})
	stalled, stopWait := context.WithTimeout(t.Context(), 10*time.Second)
	defer stopWait()
	select {
	case <-finished:
	case <-stalled.Done():
		t.Fatal("cancelling the run did not stop the askpass prompt")
	}
	if !result.Cancelled {
		t.Fatalf("result = %+v, want cancelled", result)
	}
}

func TestBrokerAskReusesVerifiedPasswordOnce(t *testing.T) {
	var prompts atomic.Int32
	broker := &Broker{
		password: "cached",
		prompt: func(context.Context, string) (string, error) {
			prompts.Add(1)
			return "fresh", nil
		},
	}
	first, err := broker.ask(t.Context(), "reason")
	if err != nil || first != "cached" {
		t.Fatalf("first ask = %q, %v; want the verified password", first, err)
	}
	second, err := broker.ask(t.Context(), "reason")
	if err != nil || second != "fresh" {
		t.Fatalf("second ask = %q, %v; want a fresh prompt", second, err)
	}
	if prompts.Load() != 1 {
		t.Fatalf("prompt called %d times, want 1", prompts.Load())
	}
}

func TestBrokerAskWithoutCachePrompts(t *testing.T) {
	var prompts atomic.Int32
	broker := &Broker{prompt: func(context.Context, string) (string, error) {
		prompts.Add(1)
		return "fresh", nil
	}}
	if reuse, err := broker.ask(t.Context(), "reason"); err != nil || reuse != "fresh" {
		t.Fatalf("ask = %q, %v", reuse, err)
	}
	if prompts.Load() != 1 {
		t.Fatalf("prompt called %d times, want 1", prompts.Load())
	}
}
