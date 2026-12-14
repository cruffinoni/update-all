// Package updater defines the catalog of tools that update-all can update.
package updater

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// probeTimeout bounds shell-based availability and version probes.
const probeTimeout = 5 * time.Second

// ErrUnavailable reports that a tool is not installed or not applicable on the
// current platform.
var ErrUnavailable = errors.New("tool unavailable")

// Spec describes how to detect a tool and read its version.
type Spec struct {
	Executable  string
	VersionArgs []string
	Platforms   []string
	LoginShell  bool
}

// Updater is one labeled update step with an availability check and shell
// commands. Check returns nil when the tool is available, ErrUnavailable when
// it is not installed, and a probe error when the check itself fails.
type Updater struct {
	Label       string
	Description string
	Commands    []string
	// Env holds KEY=value entries added to the updater's environment. It lets a
	// catalog entry opt out of an interactive prompt without changing the
	// command line shown in reports.
	Env        []string
	Check      func(context.Context) error
	Sequential bool
	RequiresOS bool
	NeedsSudo  bool
	// SudoAskpass reports whether a command may invoke sudo itself. Such
	// commands run in a dedicated session without a controlling terminal where
	// sudo reads the password from update-all's askpass helper instead.
	SudoAskpass func(cmdline string) bool
	ErrorLines  int
	AutoAnswer  bool
}

var commandSpecs = map[string]Spec{
	"brew": {Executable: "brew", VersionArgs: []string{"--version"}}, "apt": {Executable: "apt"},
	"snap": {Executable: "snap"}, "flatpak": {Executable: "flatpak"},
	"mas":            {Executable: "mas", Platforms: []string{"darwin"}},
	"softwareupdate": {Executable: "softwareupdate", Platforms: []string{"darwin"}},
	"npm":            {Executable: "npm", VersionArgs: []string{"-v"}, LoginShell: true},
	"pnpm":           {Executable: "pnpm", VersionArgs: []string{"-v"}, LoginShell: true},
	"yarn":           {Executable: "yarn", VersionArgs: []string{"-v"}, LoginShell: true},
	"pipx":           {Executable: "pipx"}, "rustup": {Executable: "rustup"},
	"cargo-install-update": {Executable: "cargo-install-update"}, "asdf": {Executable: "asdf"},
	"mise": {Executable: "mise"}, "tailscale": {Executable: "tailscale"},
	"hermes": {Executable: "hermes"}, "claude": {Executable: "claude", VersionArgs: []string{"--version"}},
	"code": {Executable: "code", VersionArgs: []string{"--version"}, Platforms: []string{"darwin"}},
}

// shellPrefix loads NVM when the user installed Node tooling through it.
func shellPrefix() string {
	return `export NVM_DIR="$HOME/.nvm"; [ -s "$NVM_DIR/nvm.sh" ] && . "$NVM_DIR/nvm.sh" >/dev/null 2>&1; `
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

// loginShellProbe reports whether name resolves inside a login shell. It
// returns ErrUnavailable when the command is absent, the probe context error
// when the shell does not answer in time, and the shell error otherwise.
func loginShellProbe(ctx context.Context, name string) error {
	probeCtx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	cmd := shellCommand(probeCtx, "-lc", "export NVM_DIR=\"$HOME/.nvm\"; [ -s \"$NVM_DIR/nvm.sh\" ] && . \"$NVM_DIR/nvm.sh\" >/dev/null 2>&1; command -v \"$1\"", "update-all", name)
	err := cmd.Run()
	if err == nil {
		return nil
	}
	if probeCtx.Err() != nil {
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

// AvailableContext reports whether the named tool from the catalog is
// installed, bounding shell probes with ctx.
func AvailableContext(ctx context.Context, name string) bool {
	spec, ok := commandSpecs[name]
	return ok && spec.AvailableContext(ctx)
}

// Available reports whether the named tool from the catalog is installed.
func Available(name string) bool {
	return AvailableContext(context.Background(), name)
}

// brewCommands returns the Homebrew update commands for the current platform.
func brewCommands() []string {
	commands := []string{"brew update", "brew upgrade"}
	if runtime.GOOS == "darwin" {
		commands = append(commands, "brew upgrade --cask --greedy")
	}
	return append(commands, "brew autoremove", "brew cleanup --prune=all", "brew doctor || true")
}

// brewSudoAskpass reports whether a Homebrew command can ask for a password on
// its own. Only macOS cask upgrades remove files through sudo; Linux upgrades
// keep the default execution mode so their behavior is unchanged.
func brewSudoAskpass() func(string) bool {
	if runtime.GOOS != "darwin" {
		return nil
	}
	return func(cmdline string) bool {
		return strings.HasPrefix(cmdline, "brew upgrade")
	}
}

// yarnV1Present reports whether the installed Yarn is version 1, or why that
// cannot be determined.
func yarnV1Present(ctx context.Context) error {
	if err := commandSpecs["yarn"].Check(ctx); err != nil {
		if errors.Is(err, ErrUnavailable) {
			return ErrUnavailable
		}
		return err
	}
	probeCtx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	cmd := shellCommand(probeCtx, "-lc", shellPrefix()+"yarn --version")
	var output bytes.Buffer
	cmd.Stdout = &output
	if err := cmd.Run(); err != nil {
		if probeCtx.Err() != nil {
			return probeCtx.Err()
		}
		if _, ok := errors.AsType[*exec.ExitError](err); ok {
			return ErrUnavailable
		}
		return err
	}
	parts := strings.Split(strings.TrimSpace(output.String()), ".")
	major, err := strconv.Atoi(parts[0])
	if err != nil || major != 1 {
		return ErrUnavailable
	}
	return nil
}

// All returns the updater catalog in execution order.
func All() []Updater {
	return []Updater{
		{Label: "BREW", Description: "Homebrew formulae & casks", Check: commandSpecs["brew"].Check, Sequential: true, Commands: brewCommands(), Env: []string{"HOMEBREW_NO_ASK=1"}, ErrorLines: 30, AutoAnswer: true, SudoAskpass: brewSudoAskpass()},
		{Label: "APT", Description: "APT system packages", Check: commandSpecs["apt"].Check, Sequential: true, RequiresOS: true, NeedsSudo: true, Commands: []string{"sudo apt update", "sudo apt full-upgrade -y", "sudo apt autoremove -y", "sudo apt clean"}, ErrorLines: 20},
		{Label: "SNAP", Description: "Snap packages", Check: commandSpecs["snap"].Check, RequiresOS: true, NeedsSudo: true, Commands: []string{"sudo snap refresh"}, ErrorLines: 15},
		{Label: "FLATPAK", Description: "Flatpak packages", Check: commandSpecs["flatpak"].Check, Commands: []string{"flatpak update -y"}, ErrorLines: 15},
		{Label: "MAS", Description: "Mac App Store", Check: commandSpecs["mas"].Check, Commands: []string{"mas upgrade"}, ErrorLines: 10},
		{Label: "NPM", Description: "npm global packages", Check: commandSpecs["npm"].Check, Commands: []string{shellPrefix() + "npm update -g"}, ErrorLines: 20},
		{Label: "PNPM", Description: "pnpm global packages", Check: commandSpecs["pnpm"].Check, Commands: []string{shellPrefix() + "pnpm update -g"}, ErrorLines: 10},
		{Label: "YARN", Description: "Yarn global packages", Check: yarnV1Present, Commands: []string{shellPrefix() + "yarn global upgrade"}, ErrorLines: 15},
		{Label: "PIPX", Description: "pipx packages", Check: commandSpecs["pipx"].Check, Commands: []string{"pipx upgrade-all --include-injected"}, ErrorLines: 25},
		{Label: "RUST", Description: "Rust toolchain (rustup)", Check: commandSpecs["rustup"].Check, Commands: []string{"rustup self update && rustup update"}, ErrorLines: 15},
		{Label: "CARGO", Description: "Cargo-installed binaries", Check: commandSpecs["cargo-install-update"].Check, Commands: []string{"cargo install-update -a"}, ErrorLines: 30},
		{Label: "ASDF", Description: "asdf plugins", Check: commandSpecs["asdf"].Check, Commands: []string{"asdf update && asdf plugin-update --all"}, ErrorLines: 15},
		{Label: "MISE", Description: "mise toolchain", Check: commandSpecs["mise"].Check, Commands: []string{"mise self-update -y && mise upgrade -y"}, ErrorLines: 10},
		{Label: "TAILSCALE", Description: "Tailscale", Check: commandSpecs["tailscale"].Check, NeedsSudo: true, Commands: []string{"sudo tailscale update"}, ErrorLines: 15},
		{Label: "HERMES", Description: "Hermes Agent CLI", Check: commandSpecs["hermes"].Check, Commands: []string{"hermes update"}, ErrorLines: 15},
		{Label: "CLAUDE", Description: "Claude CLI", Check: commandSpecs["claude"].Check, Commands: []string{"claude update"}, ErrorLines: 10},
		{Label: "OMZ", Description: "Oh My Zsh", Check: func(context.Context) error {
			home, _ := os.UserHomeDir()
			info, err := os.Stat(filepath.Join(home, ".oh-my-zsh"))
			if err != nil || !info.IsDir() {
				return ErrUnavailable
			}
			return nil
		}, Commands: []string{`RUNZSH=no CHSH=no KEEP_ZSHRC=yes env ZSH="$HOME/.oh-my-zsh" sh "$HOME/.oh-my-zsh/tools/upgrade.sh" || git -C "$HOME/.oh-my-zsh" pull --rebase --autostash`}, ErrorLines: 15},
	}
}

// VersionSpecs returns the tools whose versions are printed after a run.
func VersionSpecs() []Spec {
	return []Spec{commandSpecs["brew"], {Executable: "node", VersionArgs: []string{"-v"}}, commandSpecs["npm"], commandSpecs["pnpm"], commandSpecs["yarn"], {Executable: "rustc", VersionArgs: []string{"-V"}}, {Executable: "go", VersionArgs: []string{"version"}}, {Executable: "python3", VersionArgs: []string{"--version"}}, commandSpecs["code"], commandSpecs["claude"]}
}

// VersionCommandContext builds a cancellable version command.
func (s Spec) VersionCommandContext(ctx context.Context) *exec.Cmd {
	args := append([]string{s.Executable}, s.VersionArgs...)
	if s.LoginShell {
		return shellCommand(ctx, "-lc", shellPrefix()+strings.Join(args, " "))
	}
	return exec.CommandContext(ctx, args[0], args[1:]...)
}

// VersionCommand builds the command that prints the spec's version.
func (s Spec) VersionCommand() *exec.Cmd {
	return s.VersionCommandContext(context.Background())
}

// String formats the updater as its label and description.
func (u Updater) String() string { return fmt.Sprintf("%s: %s", u.Label, u.Description) }
