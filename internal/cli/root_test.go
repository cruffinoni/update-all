package cli

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cruffinoni/goreleasekit/release"
	"github.com/cruffinoni/update-all/internal/config"
	"github.com/cruffinoni/update-all/internal/selfupdate"
	"github.com/cruffinoni/update-all/internal/updater"
)

func TestVersionAndHelp(t *testing.T) {
	for _, args := range [][]string{{"--version"}, {"--help"}} {
		cmd := NewRoot("9.8.7")
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SetArgs(args)
		if err := cmd.Execute(); err != nil {
			t.Fatal(err)
		}
		if args[0] == "--version" && !strings.Contains(out.String(), "update-all 9.8.7") {
			t.Fatalf("version output=%q", out.String())
		}
		if args[0] == "--help" && (!strings.Contains(out.String(), "update") || !strings.Contains(out.String(), "--jobs") || !strings.Contains(out.String(), "--plain") || !strings.Contains(out.String(), "completion") || !strings.Contains(out.String(), "help")) {
			t.Fatalf("help output missing commands or flags: %q", out.String())
		}
	}
}

func TestRemovedFeaturesAreAbsent(t *testing.T) {
	cmd := NewRoot("9.8.7")
	for _, name := range []string{"force", "background", "no-background", "no-color", "no-colors", "install-agent"} {
		if cmd.Flags().Lookup(name) != nil {
			t.Errorf("removed flag --%s is still registered", name)
		}
	}
	for _, subcommand := range cmd.Commands() {
		if subcommand.Name() == "logs" {
			t.Error("removed logs command is still registered")
		}
	}
}

func TestUpdateCommandWithoutRelease(t *testing.T) {
	previous := updateSelf
	plain := true
	updateSelf = func(_ context.Context, _ string, gotPlain bool) (bool, error) {
		plain = gotPlain
		return false, release.ErrNoRelease
	}
	t.Cleanup(func() { updateSelf = previous })

	cmd := NewRoot("9.8.7")
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs([]string{"update"})
	err := cmd.Execute()
	if !errors.Is(err, release.ErrNoRelease) {
		t.Fatalf("Execute() error = %v, want release.ErrNoRelease", err)
	}
	if code := ExitCode(err); code != 1 {
		t.Fatalf("ExitCode() = %d, want 1", code)
	}
	if plain {
		t.Fatal("explicit update requested plain progress")
	}
	if strings.Contains(out.String(), "already up to date") || strings.Contains(out.String(), "updated successfully") {
		t.Fatalf("unexpected success output: %q", out.String())
	}
}

func TestAutomaticSelfUpdatePassesPlainMode(t *testing.T) {
	previousRelease := isReleaseBuild
	isReleaseBuild = func() bool { return true }
	t.Cleanup(func() { isReleaseBuild = previousRelease })

	previousTerminal := selfUpdateTerminal
	selfUpdateTerminal = func() bool { return true }
	t.Cleanup(func() { selfUpdateTerminal = previousTerminal })

	previousAsk := askSelfUpdate
	askSelfUpdate = func(context.Context, string) (bool, string) { return true, "" }
	t.Cleanup(func() { askSelfUpdate = previousAsk })

	previousUpdate := updateSelf
	called := false
	gotPlain := false
	updateSelf = func(_ context.Context, _ string, plain bool) (bool, error) {
		called = true
		gotPlain = plain
		return false, nil
	}
	t.Cleanup(func() { updateSelf = previousUpdate })
	t.Setenv(selfupdate.SkipEnv, "")

	if err := runSelfUpdate(t.Context(), "3.0.0", true); err != nil {
		t.Fatal(err)
	}
	if !called || !gotPlain {
		t.Fatalf("runSelfUpdate() called=%t plain=%t, want called=true plain=true", called, gotPlain)
	}
}

func TestFilterOnlySkipAndOS(t *testing.T) {
	all := []updater.Updater{{Label: "APT", RequiresOS: true}, {Label: "BREW"}, {Label: "NPM"}}
	got := filter(all, config.Options{Only: "APT,BREW", Skip: "APT", OS: true})
	if len(got) != 1 || got[0].Label != "BREW" {
		t.Fatalf("filtered labels=%v", got)
	}
	got = filter(all, config.Options{})
	if len(got) != 2 || got[0].Label != "BREW" || got[1].Label != "NPM" {
		t.Fatalf("default labels=%v", got)
	}
}

func TestFilterUsesCaseInsensitiveSlugs(t *testing.T) {
	all := []updater.Updater{{Label: "brew"}, {Label: "npm"}, {Label: "apt", RequiresOS: true}}
	got := filter(all, config.Options{Only: "BREW,Apt", Skip: "APT", OS: true})
	if len(got) != 1 || got[0].Label != "brew" {
		t.Fatalf("filtered labels=%v, want [brew]", got)
	}
}

func TestOSUpdaterPreservesLoginShell(t *testing.T) {
	u := newOSUpdater([]string{"sudo apt full-upgrade -y", "sudo apt autoremove -y"})
	if u.Shell != updater.ShellLogin {
		t.Fatalf("OS updater shell = %v, want login shell", u.Shell)
	}
	if !u.UsesSudo() || !u.Sequential || len(u.Steps) != 2 {
		t.Fatalf("OS updater = %+v, want sequential sudo steps", u)
	}
	for _, step := range u.Steps {
		if step.Prompt != updater.PromptSudo {
			t.Fatalf("OS step %q prompt = %v, want sudo", step.Run, step.Prompt)
		}
	}
}

func TestInvalidPluginDirFailsBeforeRunning(t *testing.T) {
	cmd := NewRoot("9.8.7")
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs([]string{"--plugin-dir", filepath.Join(t.TempDir(), "missing"), "--only", "nope"})
	err := cmd.Execute()
	if err == nil || !strings.Contains(err.Error(), "plugin directory") {
		t.Fatalf("Execute() error = %v, want plugin directory error", err)
	}
	if code := ExitCode(err); code != 1 {
		t.Fatalf("ExitCode() = %d, want 1", code)
	}
}

func TestSelfUpdateCheckOnlyForReleaseBuilds(t *testing.T) {
	tests := []struct {
		name     string
		release  bool
		terminal bool
		skipEnv  string
		want     bool
	}{
		{"release build on a terminal", true, true, "", true},
		{"development build", false, true, "", false},
		{"snapshot build", false, true, "", false},
		{"skip environment", true, true, "1", false},
		{"non-interactive", true, false, "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := selfUpdateCheckEnabled(tt.release, tt.terminal, tt.skipEnv)
			if got != tt.want {
				t.Fatalf("selfUpdateCheckEnabled(%t, %t, %q) = %t, want %t",
					tt.release, tt.terminal, tt.skipEnv, got, tt.want)
			}
		})
	}
}

// TestTestBinaryIsNotAReleaseBuild checks the wiring to buildinfo: a plain
// go test build injects no linker version, so it must be classified as a
// development build and never trigger an update check.
func TestTestBinaryIsNotAReleaseBuild(t *testing.T) {
	if isReleaseBuild() {
		t.Fatal("test binary must not be classified as a release build")
	}
}
