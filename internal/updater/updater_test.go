package updater

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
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

func TestSpecCheckReportsUnavailable(t *testing.T) {
	if err := (Spec{Executable: "update-all-no-such-tool"}).Check(t.Context()); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("Check() error = %v, want ErrUnavailable", err)
	}
}

func TestSpecCheckReportsPlatformMismatch(t *testing.T) {
	spec := Spec{Executable: "mas", Platforms: []string{"plan9"}}
	if err := spec.Check(t.Context()); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("Check() error = %v, want ErrUnavailable", err)
	}
}

func TestSpecCheckReportsProbeTimeout(t *testing.T) {
	fakeBash(t, "sleep 30")
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()

	if err := (Spec{Executable: "npm", LoginShell: true}).Check(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Check() error = %v, want DeadlineExceeded", err)
	}
}

func TestSpecCheckReportsCancellation(t *testing.T) {
	fakeBash(t, "sleep 30")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	if err := (Spec{Executable: "npm", LoginShell: true}).Check(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("Check() error = %v, want Canceled", err)
	}
}

func builtinBySlug(t *testing.T, slug string) Updater {
	t.Helper()
	all, err := Builtins()
	if err != nil {
		t.Fatal(err)
	}
	for _, u := range all {
		if u.Label == slug {
			return u
		}
	}
	t.Fatalf("built-in updater %q not found", slug)
	return Updater{}
}

// stepScripts returns the Run scripts of u's steps.
func (u Updater) stepScripts() []string {
	scripts := make([]string, 0, len(u.Steps))
	for _, step := range u.Steps {
		scripts = append(scripts, step.Run)
	}
	return scripts
}

// runManifestCheck runs check with a fake yarn earlier on PATH. The check uses
// a login Bash, so write a profile that keeps the fake directory reachable.
func runManifestCheck(t *testing.T, check func(context.Context) error, script string) error {
	t.Helper()
	bin := t.TempDir()
	path := filepath.Join(bin, "yarn")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	for _, name := range []string{".bash_profile", ".profile", ".bash_login"} {
		profile := "export PATH=\"" + bin + ":$PATH\"\n"
		if err := os.WriteFile(filepath.Join(home, name), []byte(profile), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("HOME", home)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return check(t.Context())
}

func TestBuiltinManifestsMatchExecutionContract(t *testing.T) {
	all, err := Builtins()
	if err != nil {
		t.Fatal(err)
	}
	var slugs, sequential, sudo []string
	for _, u := range all {
		slugs = append(slugs, u.Label)
		if u.Name == "" || u.Description == "" || u.Check == nil || len(u.Steps) == 0 {
			t.Fatalf("incomplete updater %q: %+v", u.Label, u)
		}
		if u.Sequential {
			sequential = append(sequential, u.Label)
		}
		if u.UsesSudo() {
			sudo = append(sudo, u.Label)
		}
	}
	want := []string{"brew", "apt", "snap", "flatpak", "mas", "npm", "pnpm", "yarn", "pipx", "rust", "cargo", "asdf", "mise", "tailscale", "hermes", "claude", "omz"}
	if !reflect.DeepEqual(slugs, want) {
		t.Fatalf("slugs = %v, want %v", slugs, want)
	}
	if !reflect.DeepEqual(sequential, []string{"brew", "apt"}) {
		t.Fatalf("sequential = %v, want [brew apt]", sequential)
	}
	if !reflect.DeepEqual(sudo, []string{"apt", "snap", "tailscale"}) {
		t.Fatalf("sudo updaters = %v, want [apt snap tailscale]", sudo)
	}
	for _, slug := range []string{"snap"} {
		if !builtinBySlug(t, slug).RequiresOS {
			t.Fatalf("%s must require --os", slug)
		}
	}
	if y := builtinBySlug(t, "yarn"); y.RequiresOS {
		t.Fatal("yarn must not require --os")
	}
}

func TestBrewManifestPreservesPromptsAndEnvironment(t *testing.T) {
	brew := builtinBySlug(t, "brew")
	if !slices.Contains(brew.Env, "HOMEBREW_NO_ASK=1") {
		t.Fatalf("brew env = %v, want HOMEBREW_NO_ASK=1", brew.Env)
	}
	if brew.ErrorLines != 30 || !brew.Sequential || brew.UsesSudo() {
		t.Fatalf("brew settings = %+v", brew)
	}
	for _, step := range brew.Steps {
		if strings.Contains(step.Run, "HOMEBREW_NO_ASK") {
			t.Fatalf("HOMEBREW_NO_ASK belongs in env, not command %q", step.Run)
		}
	}
	var darwinUpgrade, linuxUpgrade, cask *Step
	for index := range brew.Steps {
		step := &brew.Steps[index]
		switch step.Run {
		case "brew upgrade":
			if slices.Contains(step.Platforms, "darwin") {
				darwinUpgrade = step
			}
			if slices.Contains(step.Platforms, "linux") {
				linuxUpgrade = step
			}
		case "brew upgrade --cask --greedy":
			cask = step
		}
	}
	if darwinUpgrade == nil || darwinUpgrade.Prompt != PromptAskpass {
		t.Fatalf("darwin brew upgrade step = %+v, want askpass", darwinUpgrade)
	}
	if linuxUpgrade == nil || linuxUpgrade.Prompt != PromptAuto {
		t.Fatalf("linux brew upgrade step = %+v, want auto-answer", linuxUpgrade)
	}
	if cask == nil || cask.Prompt != PromptAskpass || !slices.Equal(cask.Platforms, []string{"darwin"}) {
		t.Fatalf("brew cask step = %+v, want darwin askpass", cask)
	}
}

func TestHermesManifestNeverUsesSudo(t *testing.T) {
	hermes := builtinBySlug(t, "hermes")
	if hermes.UsesSudo() {
		t.Fatal("Hermes updater must not request sudo")
	}
	for _, step := range hermes.Steps {
		if strings.Contains(step.Run, "sudo") {
			t.Fatalf("Hermes command must not use sudo: %q", step.Run)
		}
	}
}

func TestNodeManifestsLoadNVMAndYarnRequiresV1(t *testing.T) {
	for _, slug := range []string{"npm", "pnpm", "yarn"} {
		u := builtinBySlug(t, slug)
		if !strings.Contains(strings.Join(u.stepScripts(), "\n"), `NVM_DIR="$HOME/.nvm"`) {
			t.Fatalf("%s update does not load NVM: %v", slug, u.stepScripts())
		}
	}
	yarn := builtinBySlug(t, "yarn")
	check := runManifestCheck(t, yarn.Check, "echo 2.0.0")
	if !errors.Is(check, ErrUnavailable) {
		t.Fatalf("yarn 2 check error = %v, want ErrUnavailable", check)
	}
	check = runManifestCheck(t, yarn.Check, "echo 1.22.22")
	if check != nil {
		t.Fatalf("yarn 1 check error = %v, want nil", check)
	}
}

func TestOmzManifestFallsBackToGitPull(t *testing.T) {
	omz := builtinBySlug(t, "omz")
	script := strings.Join(omz.stepScripts(), "\n")
	if !strings.Contains(script, "tools/upgrade.sh") || !strings.Contains(script, "git -C \"$HOME/.oh-my-zsh\" pull --rebase --autostash") {
		t.Fatalf("omz update missing upgrade script or git fallback: %q", script)
	}
}

func TestMasUpdateStepIsDarwinOnly(t *testing.T) {
	mas := builtinBySlug(t, "mas")
	if len(mas.Steps) != 1 || !slices.Equal(mas.Steps[0].Platforms, []string{"darwin"}) {
		t.Fatalf("mas steps = %+v, want one darwin-only step", mas.Steps)
	}
}

func TestBuiltinChecksIgnoreLoginProfiles(t *testing.T) {
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, ".bash_profile"), []byte("exit 2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "brew"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".profile"), []byte("exit 2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	if err := builtinBySlug(t, "brew").Check(t.Context()); err != nil {
		t.Fatalf("brew check consulted login profile: %v", err)
	}
}
