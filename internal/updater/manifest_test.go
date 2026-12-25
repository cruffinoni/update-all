package updater

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

const validManifest = `version: 1
name: Test Updater
description: Test package updates
check: |
  exit 0
update: |
  echo updated
`

func writeManifest(t *testing.T, dir, name, content string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestParseManifestDefaults(t *testing.T) {
	u, err := parseManifest("test", "test.yaml", []byte(validManifest), true, "")
	if err != nil {
		t.Fatal(err)
	}
	if u.Label != "test" || u.Name != "Test Updater" || u.Description != "Test package updates" {
		t.Fatalf("identity = label:%q name:%q description:%q", u.Label, u.Name, u.Description)
	}
	if !u.Sequential || u.RequiresOS || u.StopOnError || u.UsesSudo() {
		t.Fatalf("default execution = %+v", u)
	}
	if u.Shell != ShellBash || u.ErrorLines != defaultErrorLines {
		t.Fatalf("defaults shell=%v errorLines=%d", u.Shell, u.ErrorLines)
	}
	if len(u.Steps) != 1 || strings.TrimSpace(u.Steps[0].Run) != "echo updated" || u.Steps[0].Prompt != PromptDefault {
		t.Fatalf("steps = %+v", u.Steps)
	}
	if u.Env != nil {
		t.Fatalf("env = %v, want nil", u.Env)
	}
}

func TestParseManifestExecutionAndSteps(t *testing.T) {
	data := `version: 1
name: Full
description: Full plugin
check: exit 0
execution:
  mode: parallel
  order: 25
  requires_os: true
  shell: login
  continue_on_error: false
  error_lines: 7
  env:
    ZED: last
    ALPHA: first
update:
  - run: echo one
    prompt: auto
  - run: echo two
    platforms: [darwin, linux]
`
	u, err := parseManifest("full", "full.yaml", []byte(data), true, "/tmp/plugins")
	if err != nil {
		t.Fatal(err)
	}
	if u.Sequential || !u.RequiresOS || !u.StopOnError {
		t.Fatalf("execution settings = %+v", u)
	}
	if u.Order != 25 || u.Shell != ShellLogin || u.ErrorLines != 7 || u.Dir != "/tmp/plugins" {
		t.Fatalf("settings order=%d shell=%v lines=%d dir=%q", u.Order, u.Shell, u.ErrorLines, u.Dir)
	}
	if !slices.Equal(u.Env, []string{"ALPHA=first", "ZED=last"}) {
		t.Fatalf("env = %v", u.Env)
	}
	if len(u.Steps) != 2 || u.Steps[0].Prompt != PromptAuto || !slices.Equal(u.Steps[1].Platforms, []string{"darwin", "linux"}) {
		t.Fatalf("steps = %+v", u.Steps)
	}
}

func TestParseManifestRejectsInvalidDocuments(t *testing.T) {
	tests := []struct {
		name string
		data string
		want string
	}{
		{"missing version", strings.Replace(validManifest, "version: 1\n", "", 1), "version is required"},
		{"unsupported version", strings.Replace(validManifest, "version: 1", "version: 2", 1), "unsupported manifest version"},
		{"version not integer", strings.Replace(validManifest, "version: 1", "version: one", 1), "version must be an integer"},
		{"missing name", strings.Replace(validManifest, "name: Test Updater\n", "", 1), "name is required"},
		{"empty name", strings.Replace(validManifest, "name: Test Updater", "name: '  '", 1), "name must not be empty"},
		{"missing description", strings.Replace(validManifest, "description: Test package updates\n", "", 1), "description is required"},
		{"empty description", strings.Replace(validManifest, "description: Test package updates", "description: ''", 1), "description must not be empty"},
		{"missing check", strings.Replace(validManifest, "check: |\n  exit 0\n", "", 1), "check is required"},
		{"empty check", strings.Replace(validManifest, "check: |\n  exit 0", "check: |\n  ", 1), "check must not be empty"},
		{"missing update", strings.Replace(validManifest, "update: |\n  echo updated\n", "", 1), "update is required"},
		{"empty update", strings.Replace(validManifest, "update: |\n  echo updated", "update: |\n  ", 1), "update must not be empty"},
		{"empty update list", strings.Replace(validManifest, "update: |\n  echo updated", "update: []", 1), "at least one step"},
		{"unknown field", validManifest + "extra: true\n", `unknown field "extra"`},
		{"duplicate field", validManifest + "name: Again\n", `duplicate field "name"`},
		{"execution unknown field", validManifest + "execution:\n  bogus: 1\n", `unknown field "bogus"`},
		{"invalid mode", validManifest + "execution:\n  mode: phased\n", "execution.mode"},
		{"invalid order", validManifest + "execution:\n  order: 0\n", "execution.order"},
		{"invalid shell", validManifest + "execution:\n  shell: zsh\n", "execution.shell"},
		{"invalid error lines", validManifest + "execution:\n  error_lines: 0\n", "execution.error_lines"},
		{"invalid env", validManifest + "execution:\n  env: [A=1]\n", "execution.env must be a mapping"},
		{"empty env key", validManifest + "execution:\n  env:\n    '': value\n", "key"},
		{"step missing run", strings.Replace(validManifest, "update: |\n  echo updated", "update:\n  - platforms: [linux]", 1), "update[0].run is required"},
		{"step unknown field", strings.Replace(validManifest, "update: |\n  echo updated", "update:\n  - run: echo ok\n    cwd: /tmp", 1), `unknown field "cwd"`},
		{"step invalid prompt", strings.Replace(validManifest, "update: |\n  echo updated", "update:\n  - run: echo ok\n    prompt: magic", 1), "prompt"},
		{"invalid platform", strings.Replace(validManifest, "update: |\n  echo updated", "update:\n  - run: echo ok\n    platforms: [darwim]", 1), "not a GOOS name"},
		{"multiple documents", validManifest + "---\n" + validManifest, "exactly one YAML document"},
		{"root sequence", "- version: 1\n", "mapping"},
		{"empty document", "", "empty"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := parseManifest("test", "test.yaml", []byte(tt.data), true, "")
			if err == nil {
				t.Fatalf("parseManifest() succeeded, want error containing %q", tt.want)
			}
			if !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("error = %q, want it to contain %q", err, tt.want)
			}
		})
	}
}

func TestExternalManifestRejectsPrivilegedPrompts(t *testing.T) {
	for _, prompt := range []string{"sudo", "askpass"} {
		data := strings.Replace(validManifest, "update: |\n  echo updated", "update:\n  - run: echo ok\n    prompt: "+prompt, 1)
		if _, err := parseManifest("test", "test.yaml", []byte(data), true, ""); err == nil || !strings.Contains(err.Error(), "only available to embedded manifests") {
			t.Fatalf("external prompt %q error = %v, want embedded-only rejection", prompt, err)
		}
		if _, err := parseManifest("test", "test.yaml", []byte(data), false, ""); err != nil {
			t.Fatalf("embedded prompt %q rejected: %v", prompt, err)
		}
	}
}

func TestLoadDirDiscoversSortsAndValidates(t *testing.T) {
	dir := t.TempDir()
	writeManifest(t, dir, "zeta.yaml", strings.Replace(validManifest, "name: Test Updater", "name: Zeta", 1))
	writeManifest(t, dir, "alpha.yaml", strings.Replace(validManifest, "update: |", "execution:\n  order: 20\nupdate: |", 1))
	writeManifest(t, dir, "bravo.yaml", strings.Replace(validManifest, "update: |", "execution:\n  order: 10\nupdate: |", 1))
	writeManifest(t, dir, "notes.txt", "ignored")
	if err := os.Mkdir(filepath.Join(dir, "nested.yaml"), 0o755); err != nil {
		t.Fatal(err)
	}

	updaters, err := LoadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	labels := make([]string, 0, len(updaters))
	for _, u := range updaters {
		labels = append(labels, u.Label)
	}
	if !slices.Equal(labels, []string{"bravo", "alpha", "zeta"}) {
		t.Fatalf("labels = %v, want [bravo alpha zeta]", labels)
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, u := range updaters {
		if u.Dir != abs {
			t.Fatalf("%s dir = %q, want %q", u.Label, u.Dir, abs)
		}
	}
}

func TestLoadDirNormalizesCaseAndRejectsDuplicateSlug(t *testing.T) {
	dir := t.TempDir()
	writeManifest(t, dir, "TOOL.yaml", validManifest)
	updaters, err := LoadDir(dir)
	if err != nil {
		t.Fatalf("LoadDir() single case-variant error = %v", err)
	}
	if len(updaters) != 1 {
		t.Fatalf("single case-variant updaters = %d, want 1", len(updaters))
	}
	if updaters[0].Label != "tool" {
		t.Fatalf("single case-variant label = %q, want tool", updaters[0].Label)
	}

	writeManifest(t, dir, "tool.yaml", validManifest)
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) == 1 {
		updaters, err = LoadDir(dir)
		if err != nil {
			t.Fatalf("LoadDir() on case-insensitive filesystem = %v", err)
		}
		if len(updaters) != 1 || updaters[0].Label != "tool" {
			t.Fatalf("case-insensitive load updaters = %v, want one tool", updaters)
		}
		return
	}
	_, err = LoadDir(dir)
	if err == nil || !strings.Contains(err.Error(), `duplicate slug "tool"`) {
		t.Fatalf("LoadDir() error = %v, want duplicate slug", err)
	}
}

func TestLoadDirRejectsInvalidSlug(t *testing.T) {
	dir := t.TempDir()
	writeManifest(t, dir, "bad name.yaml", validManifest)
	if _, err := LoadDir(dir); err == nil || !strings.Contains(err.Error(), "invalid slug") {
		t.Fatalf("LoadDir() error = %v, want invalid slug", err)
	}
}

func TestLoadRejectsBuiltinSlugCollision(t *testing.T) {
	dir := t.TempDir()
	writeManifest(t, dir, "brew.yaml", strings.Replace(validManifest, "name: Test Updater", "name: Other Brew", 1))
	_, err := Load(dir)
	if err == nil || !strings.Contains(err.Error(), "conflicts with built-in") {
		t.Fatalf("Load() error = %v, want built-in collision", err)
	}
}

func TestLoadResolvesMissingPluginDirectory(t *testing.T) {
	if _, err := Load(filepath.Join(t.TempDir(), "missing")); err == nil || !strings.Contains(err.Error(), "plugin directory") {
		t.Fatalf("Load(missing) error = %v, want plugin directory error", err)
	}
}

func TestLoadDoesNotRunManifestScripts(t *testing.T) {
	dir := t.TempDir()
	sentinel := filepath.Join(dir, "ran")
	data := strings.Replace(validManifest, "check: |\n  exit 0", "check: |\n  touch ran\n  exit 0", 1)
	data = strings.Replace(data, "update: |\n  echo updated", "update: |\n  touch ran\n  echo updated", 1)
	writeManifest(t, dir, "probe.yaml", data)
	if _, err := Load(dir); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(sentinel); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("manifest load executed scripts: stat error=%v", err)
	}
}

func TestManifestCheckUsesDirectoryAndEnvironment(t *testing.T) {
	dir := t.TempDir()
	writeManifest(t, dir, "marker.txt", "present")
	data := `version: 1
name: Local
description: Local check
check: |
  [ -f marker.txt ] && [ "$PLUGIN_ENV" = "configured" ] && ! shopt -q login_shell
execution:
  env:
    PLUGIN_ENV: configured
update: echo ok
`
	writeManifest(t, dir, "local.yaml", data)
	updaters, err := LoadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(updaters) != 1 {
		t.Fatalf("updaters = %d, want 1", len(updaters))
	}
	if updaters[0].Shell != ShellBash {
		t.Fatalf("external default shell = %v, want bash", updaters[0].Shell)
	}
	if err := updaters[0].Check(t.Context()); err != nil {
		t.Fatalf("Check() in plugin directory = %v", err)
	}
}

func TestLoadCombinesExplicitAndUnspecifiedExternalOrdering(t *testing.T) {
	dir := t.TempDir()
	early := strings.Replace(validManifest, "update: |", "execution:\n  order: 5\nupdate: |", 1)
	writeManifest(t, dir, "early.yaml", strings.Replace(early, "name: Test Updater", "name: Early", 1))
	writeManifest(t, dir, "late.yaml", strings.Replace(validManifest, "name: Test Updater", "name: Late", 1))
	updaters, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(updaters) != 19 {
		t.Fatalf("updaters = %d, want 19", len(updaters))
	}
	if updaters[0].Label != "early" || updaters[len(updaters)-2].Label != "omz" || updaters[len(updaters)-1].Label != "late" {
		t.Fatalf("order = first:%q penultimate:%q last:%q", updaters[0].Label, updaters[len(updaters)-2].Label, updaters[len(updaters)-1].Label)
	}
}

func TestLoadSortsEqualOrderBySlug(t *testing.T) {
	dir := t.TempDir()
	writeManifest(t, dir, "bravo.yaml", strings.Replace(validManifest, "update: |", "execution:\n  order: 10\nupdate: |", 1))
	writeManifest(t, dir, "alpha.yaml", strings.Replace(validManifest, "update: |", "execution:\n  order: 10\nupdate: |", 1))
	writeManifest(t, dir, "charlie.yaml", validManifest)
	updaters, err := LoadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	labels := make([]string, 0, len(updaters))
	for _, u := range updaters {
		labels = append(labels, u.Label)
	}
	if !slices.Equal(labels, []string{"alpha", "bravo", "charlie"}) {
		t.Fatalf("labels = %v, want [alpha bravo charlie]", labels)
	}
}

func TestManifestCheckSanitizesAndBoundsOutput(t *testing.T) {
	dir := t.TempDir()
	data := `version: 1
name: Noisy
description: Noisy check
check: |
  printf '\033[31mred\033[0m\nsecond\a\n'
  printf 'x%.0s' {1..2000}
  exit 3
update: echo ok
`
	writeManifest(t, dir, "noisy.yaml", data)
	updaters, err := LoadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	checkErr := updaters[0].Check(t.Context())
	if checkErr == nil || errors.Is(checkErr, ErrUnavailable) {
		t.Fatalf("Check() error = %v, want probe failure", checkErr)
	}
	text := checkErr.Error()
	if !strings.Contains(text, "red second") {
		t.Fatalf("sanitized output = %q, want collapsed text", text)
	}
	if strings.ContainsAny(text, "\x1b\a\r\n") {
		t.Fatalf("output retained control characters: %q", text)
	}
	prefix := "check exited 3: "
	if runes := []rune(strings.TrimPrefix(text, prefix)); len(runes) > checkOutputLimit+1 {
		t.Fatalf("output length = %d runes, want bounded to %d", len(runes), checkOutputLimit+1)
	}
}

func TestManifestCheckExitSemanticsAndCancellation(t *testing.T) {
	parent := func() (context.Context, context.CancelFunc) {
		return context.WithCancel(t.Context())
	}
	tests := []struct {
		name     string
		check    string
		setupCtx func() (context.Context, context.CancelFunc)
		wantErr  error
		wantText string
	}{
		{"success", "exit 0", parent, nil, ""},
		{"unavailable", "exit 1", parent, ErrUnavailable, ""},
		{"probe failure", "echo broken >&2\nexit 3", parent, nil, "check exited 3: broken"},
		{"timeout", "sleep 30", func() (context.Context, context.CancelFunc) {
			return context.WithTimeout(t.Context(), 100*time.Millisecond)
		}, context.DeadlineExceeded, ""},
		{"cancelled", "sleep 30", func() (context.Context, context.CancelFunc) {
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			return ctx, cancel
		}, context.Canceled, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			data := `version: 1
name: Probe
description: Probe check
check: |
  ` + strings.ReplaceAll(tt.check, "\n", "\n  ") + `
update: echo ok
`
			writeManifest(t, dir, "probe.yaml", data)
			updaters, err := LoadDir(dir)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := tt.setupCtx()
			defer cancel()
			checkErr := updaters[0].Check(ctx)
			if tt.wantErr != nil && !errors.Is(checkErr, tt.wantErr) {
				t.Fatalf("Check() error = %v, want %v", checkErr, tt.wantErr)
			}
			if tt.wantErr == nil && tt.wantText == "" && checkErr != nil {
				t.Fatalf("Check() error = %v, want nil", checkErr)
			}
			if tt.wantText != "" && (checkErr == nil || !strings.Contains(checkErr.Error(), tt.wantText)) {
				t.Fatalf("Check() error = %v, want text %q", checkErr, tt.wantText)
			}
			if tt.wantErr != nil && errors.Is(checkErr, ErrUnavailable) != errors.Is(tt.wantErr, ErrUnavailable) {
				t.Fatalf("Check() error = %v, ErrUnavailable mismatch", checkErr)
			}
		})
	}
}
