package updater

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

// fakeBash installs a fake bash at the front of PATH for probe tests.
func fakeBash(t *testing.T, body string) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "bash")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func TestLoginShellProbeHonorsContext(t *testing.T) {
	fakeBash(t, "sleep 30")
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()

	start := time.Now()
	if (Spec{Executable: "npm", LoginShell: true}).AvailableContext(ctx) {
		t.Fatal("blocked login shell reported available")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("probe took %s, want a bounded return", elapsed)
	}
}

func TestLoginShellProbeHonorsCancellation(t *testing.T) {
	fakeBash(t, "sleep 30")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	start := time.Now()
	if (Spec{Executable: "npm", LoginShell: true}).AvailableContext(ctx) {
		t.Fatal("cancelled login shell reported available")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("probe took %s after cancellation", elapsed)
	}
}

func TestLoginShellProbeKillsChildren(t *testing.T) {
	fakeBash(t, "sleep 30 &\nwait")
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()

	start := time.Now()
	if (Spec{Executable: "npm", LoginShell: true}).AvailableContext(ctx) {
		t.Fatal("blocked login shell with child reported available")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("probe took %s with an inherited child", elapsed)
	}
}

func TestLoginShellProbeSucceeds(t *testing.T) {
	fakeBash(t, "exit 0")
	if !(Spec{Executable: "npm", LoginShell: true}).AvailableContext(t.Context()) {
		t.Fatal("successful login shell probe reported unavailable")
	}
}

func TestYarnProbeBoundsAndDetectsV1(t *testing.T) {
	fakeBash(t, "sleep 30")
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	if err := yarnV1Present(ctx); err == nil {
		t.Fatal("blocked yarn probe reported version 1")
	}

	fakeBash(t, "echo 1.22.0")
	if err := yarnV1Present(t.Context()); err != nil {
		t.Fatalf("yarn 1 probe did not detect version 1: %v", err)
	}
}

func TestCatalogLabelsAndExecutionPasses(t *testing.T) {
	all := All()
	want := []string{"BREW", "APT", "SNAP", "FLATPAK", "MAS", "NPM", "PNPM", "YARN", "PIPX", "RUST", "CARGO", "ASDF", "MISE", "TAILSCALE", "HERMES", "CLAUDE", "OMZ"}
	got := make([]string, 0, len(all))
	var sequential []string
	for _, item := range all {
		got = append(got, item.Label)
		if item.Sequential {
			sequential = append(sequential, item.Label)
		}
		if item.Check == nil || len(item.Commands) == 0 || item.Description == "" {
			t.Fatalf("incomplete updater %q", item.Label)
		}
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("labels = %v, want %v", got, want)
	}
	if !reflect.DeepEqual(sequential, []string{"BREW", "APT"}) {
		t.Fatalf("sequential = %v", sequential)
	}
}

func TestBrewCommands(t *testing.T) {
	commands := brewCommands()
	if len(commands) < 5 || commands[0] != "brew update" || commands[len(commands)-1] != "brew doctor || true" {
		t.Fatalf("unexpected brew commands: %v", commands)
	}
}

func TestBrewDisablesInteractiveAsk(t *testing.T) {
	for _, item := range All() {
		if item.Label != "BREW" {
			continue
		}
		if !slices.Contains(item.Env, "HOMEBREW_NO_ASK=1") {
			t.Fatalf("BREW env = %v, want HOMEBREW_NO_ASK=1 so brew upgrade never blocks on its y/n prompt", item.Env)
		}
		for _, command := range item.Commands {
			if strings.Contains(command, "HOMEBREW_NO_ASK") {
				t.Fatalf("HOMEBREW_NO_ASK belongs in Env, not the command line: %q", command)
			}
		}
		return
	}
	t.Fatal("BREW updater not found")
}

func TestBrewSudoAskpassFollowsPlatform(t *testing.T) {
	for _, item := range All() {
		if item.Label != "BREW" {
			continue
		}
		if runtime.GOOS != "darwin" {
			if item.SudoAskpass != nil {
				t.Fatal("non-macOS Homebrew upgrades must keep the default execution mode")
			}
			return
		}
		if item.SudoAskpass == nil {
			t.Fatal("macOS Homebrew upgrades must route sudo through the askpass helper")
		}
		for _, command := range item.Commands {
			if !strings.HasPrefix(command, "brew upgrade") {
				continue
			}
			if !item.SudoAskpass(command) {
				t.Fatalf("upgrade command %q does not use the askpass mode", command)
			}
		}
		return
	}
	t.Fatal("BREW updater not found")
}

func TestHermesUpdaterRunsWithoutSudo(t *testing.T) {
	for _, item := range All() {
		if item.Label != "HERMES" {
			continue
		}
		if item.NeedsSudo {
			t.Fatal("Hermes updater must not request sudo")
		}
		for _, command := range item.Commands {
			if strings.Contains(command, "sudo") {
				t.Fatalf("Hermes command must not use sudo: %q", command)
			}
		}
		return
	}
	t.Fatal("Hermes updater not found")
}

func TestCheckReportsUnavailable(t *testing.T) {
	if err := (Spec{Executable: "update-all-no-such-tool"}).Check(t.Context()); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("Check() error = %v, want ErrUnavailable", err)
	}
}

func TestCheckReportsPlatformMismatch(t *testing.T) {
	spec := Spec{Executable: "mas", Platforms: []string{"plan9"}}
	if err := spec.Check(t.Context()); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("Check() error = %v, want ErrUnavailable", err)
	}
}

func TestCheckReportsProbeTimeout(t *testing.T) {
	fakeBash(t, "sleep 30")
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()

	if err := (Spec{Executable: "npm", LoginShell: true}).Check(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Check() error = %v, want DeadlineExceeded", err)
	}
}

func TestCheckReportsCancellation(t *testing.T) {
	fakeBash(t, "sleep 30")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	if err := (Spec{Executable: "npm", LoginShell: true}).Check(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("Check() error = %v, want Canceled", err)
	}
}
