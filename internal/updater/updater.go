// Package updater defines updater manifests and tool availability and version
// probes.
package updater

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"syscall"
	"time"
)

// probeTimeout bounds shell-based availability and version probes.
const probeTimeout = 5 * time.Second

// ErrUnavailable reports that a tool is not installed or not applicable on the
// current platform.
var ErrUnavailable = errors.New("tool unavailable")

// PromptMode selects how the runner handles interactive input for a step.
type PromptMode uint8

const (
	// PromptDefault runs the step without interactive prompt handling.
	PromptDefault PromptMode = iota
	// PromptAuto answers yes/no questions through a PTY.
	PromptAuto
	// PromptSudo answers sudo password prompts through the broker.
	PromptSudo
	// PromptAskpass routes sudo through update-all's askpass helper.
	PromptAskpass
)

// ShellMode selects how a manifest script is invoked through Bash.
type ShellMode uint8

const (
	// ShellBash runs a non-login Bash process.
	ShellBash ShellMode = iota
	// ShellLogin runs a login Bash process.
	ShellLogin
)

// Spec describes how to detect a tool and read its version.
type Spec struct {
	Executable  string
	VersionArgs []string
	Platforms   []string
	LoginShell  bool
}

// Step is one Bash script executed as part of an updater. Platforms restricts
// the step to the listed GOOS values. Prompt overrides the updater's default
// prompt handling for the step.
type Step struct {
	Run       string
	Platforms []string
	Prompt    PromptMode
}

// Updater is one labeled update job with availability check and shell steps.
// Label is the stable slug used by selectors and runner events. Name is the
// display name for reports and the dashboard.
type Updater struct {
	Label       string
	Name        string
	Description string
	Steps       []Step
	// Env holds KEY=value entries added to every step's environment.
	Env []string
	// Check returns nil when the tool is available, ErrUnavailable when it is
	// not installed, and a probe error when the check itself fails.
	Check       func(context.Context) error
	Sequential  bool
	RequiresOS  bool
	Order       int
	NeedsSudo   bool
	StopOnError bool
	ErrorLines  int
	Shell       ShellMode
	Dir         string
}

// shellCommand builds a login-shell command whose process group is killed when
// ctx is cancelled, including children that outlive the shell.
func shellCommand(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "bash", args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	cmd.WaitDelay = 200 * time.Millisecond
	return cmd
}

// shellArgv returns the Bash invocation for mode and script. Interactive mode
// disables echo on the command line before running the script.
func shellArgv(mode ShellMode, script string, interactive bool) []string {
	flag := "-c"
	if mode == ShellLogin {
		flag = "-lc"
	}
	if interactive {
		script = "stty -echo 2>/dev/null; " + script
	}
	return []string{flag, script}
}

// loginShellPrefix loads NVM when the user installed Node tooling through it.
func loginShellPrefix() string {
	return `export NVM_DIR="$HOME/.nvm"; [ -s "$NVM_DIR/nvm.sh" ] && . "$NVM_DIR/nvm.sh" >/dev/null 2>&1; `
}

// loginShellProbe reports whether name resolves inside a login shell. It
// returns ErrUnavailable when the command is absent, the probe context error
// when the shell does not answer in time, and the shell error otherwise.
func loginShellProbe(ctx context.Context, name string) error {
	probeCtx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	cmd := shellCommand(probeCtx, "-lc", loginShellPrefix()+`command -v "$1"`, "update-all", name)
	err := cmd.Run()
	if err == nil {
		return nil
	}
	if probeCtx.Err() != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return probeCtx.Err()
	}
	if _, ok := errors.AsType[*exec.ExitError](err); ok {
		return ErrUnavailable
	}
	return err
}

// Check reports whether the spec's executable is available. It returns nil when
// it is, ErrUnavailable when it is absent or not applicable, and a probe error
// when the check cannot be completed.
func (s Spec) Check(ctx context.Context) error {
	if len(s.Platforms) > 0 {
		ok := false
		for _, platform := range s.Platforms {
			if runtime.GOOS == platform {
				ok = true
			}
		}
		if !ok {
			return ErrUnavailable
		}
	}
	if s.LoginShell {
		return loginShellProbe(ctx, s.Executable)
	}
	if _, err := exec.LookPath(s.Executable); err != nil {
		return ErrUnavailable
	}
	return nil
}

// AvailableContext reports whether the spec's executable exists on the current
// platform, bounding shell probes with ctx.
func (s Spec) AvailableContext(ctx context.Context) bool {
	return s.Check(ctx) == nil
}

// Available reports whether the spec's executable exists.
func (s Spec) Available() bool {
	return s.AvailableContext(context.Background())
}

// AvailableContext reports whether the named tool is installed, bounding shell
// probes with ctx.
func AvailableContext(ctx context.Context, name string) bool {
	return (Spec{Executable: name}).AvailableContext(ctx)
}

// Available reports whether the named tool is installed.
func Available(name string) bool {
	return AvailableContext(context.Background(), name)
}

// WithEnv returns the process environment with overrides applied, replacing
// existing keys so an updater's values win over inherited ones.
func WithEnv(overrides []string) []string {
	if len(overrides) == 0 {
		return nil
	}
	keys := make(map[string]bool, len(overrides))
	for _, entry := range overrides {
		if key, _, found := strings.Cut(entry, "="); found {
			keys[key] = true
		}
	}
	env := make([]string, 0, len(overrides))
	for _, entry := range os.Environ() {
		if key, _, found := strings.Cut(entry, "="); found && keys[key] {
			continue
		}
		env = append(env, entry)
	}
	return append(env, overrides...)
}

// VersionSpecs returns the tools whose versions are printed after a run.
func VersionSpecs() []Spec {
	return []Spec{
		{Executable: "brew", VersionArgs: []string{"--version"}},
		{Executable: "node", VersionArgs: []string{"-v"}},
		{Executable: "npm", VersionArgs: []string{"-v"}, LoginShell: true},
		{Executable: "pnpm", VersionArgs: []string{"-v"}, LoginShell: true},
		{Executable: "yarn", VersionArgs: []string{"-v"}, LoginShell: true},
		{Executable: "rustc", VersionArgs: []string{"-V"}},
		{Executable: "go", VersionArgs: []string{"version"}},
		{Executable: "python3", VersionArgs: []string{"--version"}},
		{Executable: "code", VersionArgs: []string{"--version"}, Platforms: []string{"darwin"}},
		{Executable: "claude", VersionArgs: []string{"--version"}},
	}
}

// VersionCommandContext builds a cancellable version command.
func (s Spec) VersionCommandContext(ctx context.Context) *exec.Cmd {
	args := append([]string{s.Executable}, s.VersionArgs...)
	if s.LoginShell {
		return shellCommand(ctx, "-lc", loginShellPrefix()+strings.Join(args, " "))
	}
	return exec.CommandContext(ctx, args[0], args[1:]...)
}

// VersionCommand builds the command that prints the spec's version.
func (s Spec) VersionCommand() *exec.Cmd {
	return s.VersionCommandContext(context.Background())
}

// DisplayName returns Name when set, otherwise the slug Label.
func (u Updater) DisplayName() string {
	if u.Name != "" {
		return u.Name
	}
	return u.Label
}

// String formats the updater as its display name and description.
func (u Updater) String() string {
	return fmt.Sprintf("%s: %s", u.DisplayName(), u.Description)
}

// UsesSudo reports whether any step requests the sudo broker.
func (u Updater) UsesSudo() bool {
	if u.NeedsSudo {
		return true
	}
	for _, step := range u.Steps {
		if step.Prompt == PromptSudo {
			return true
		}
	}
	return false
}
