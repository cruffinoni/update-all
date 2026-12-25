// Package runner executes updater commands, brokers sudo credentials, and
// renders run results.
package runner

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/creack/pty"
	"github.com/cruffinoni/update-all/internal/askpass"
	"github.com/cruffinoni/update-all/internal/terminal"
	"github.com/cruffinoni/update-all/internal/ui"
	"github.com/cruffinoni/update-all/internal/updater"
	"golang.org/x/sync/errgroup"
	"golang.org/x/term"
)

// Result records the outcome and captured output of one updater run.
type Result struct {
	Label       string
	Name        string
	ExitCode    int
	Output      string
	Duration    time.Duration
	Succeeded   bool
	Description string
	ErrorLines  int
	Cancelled   bool
	// Failure records the first command that exited non-zero, so reports can
	// show its output instead of the tail of the whole updater run.
	Failure *CommandFailure
}

// CommandFailure records the first failing command of an updater run.
type CommandFailure struct {
	Command  string
	ExitCode int
	Output   string
}

var (
	brewUpgradeRE = regexp.MustCompile(`Upgrading (\d+) (?:outdated )?(formulae?|casks?|packages?)`)
	brewSuccessRE = regexp.MustCompile(`([\w.+-]+) was successfully upgraded!`)
)

// brewNote summarizes Homebrew output. Homebrew 7 prints cask upgrades as
// "<cask> was successfully upgraded!" without the legacy count line.
func brewNote(output string) string {
	matches := brewUpgradeRE.FindAllStringSubmatch(output, -1)
	seen := make(map[string]bool, len(matches))
	parts := make([]string, 0, len(matches))
	for _, match := range matches {
		part := match[1] + " " + match[2]
		if seen[part] {
			continue
		}
		seen[part] = true
		parts = append(parts, part)
	}
	if len(parts) > 0 {
		return strings.Join(parts, ", ")
	}
	names := make(map[string]bool)
	for _, match := range brewSuccessRE.FindAllStringSubmatch(output, -1) {
		names[match[1]] = true
	}
	switch len(names) {
	case 0:
		return "no upgrades"
	case 1:
		return "1 cask upgraded"
	default:
		return fmt.Sprintf("%d casks upgraded", len(names))
	}
}

// noteOutput returns the output the note should summarize: the failing
// command's own output when there is one, else the whole run.
func (r Result) noteOutput() string {
	if r.Failure != nil && r.Failure.Output != "" {
		return r.Failure.Output
	}
	return r.Output
}

// Note summarizes a result in one line for reports.
func (r Result) Note() string {
	output := r.noteOutput()
	if strings.TrimSpace(output) == "" {
		return "—"
	}
	if r.Label == "BREW" || r.Label == "brew" {
		return brewNote(output)
	}
	patterns := map[string]*regexp.Regexp{"apt": regexp.MustCompile(`(\d+) upgraded`), "npm": regexp.MustCompile(`changed (\d+) packages?`), "pnpm": regexp.MustCompile(`(\d+) packages? updated`)}
	slug := strings.ToLower(r.Label)
	if re := patterns[slug]; re != nil {
		if matches := re.FindAllStringSubmatch(output, -1); len(matches) > 0 {
			if slug == "npm" {
				return matches[0][1] + " packages changed"
			}
			return matches[0][1] + " upgraded"
		}
		if slug == "apt" {
			return "no upgrades"
		}
		return "no changes"
	}
	if !r.Succeeded {
		for _, line := range strings.Split(output, "\n") {
			if strings.Contains(strings.ToLower(line), "error:") {
				return strings.TrimSpace(line)
			}
		}
	}
	lines := 0
	for _, line := range strings.Split(output, "\n") {
		if strings.TrimSpace(line) != "" {
			lines++
		}
	}
	if lines == 0 {
		return "—"
	}
	return fmt.Sprintf("%d lines", lines)
}

// EventKind identifies a runner event consumed by a Sink.
type EventKind uint8

const (
	// EventStart marks the beginning of an updater run.
	EventStart EventKind = iota
	// EventCommand announces the shell command that is about to run.
	EventCommand
	// EventLine carries one line of updater output.
	EventLine
	// EventProcess carries the PID of the running command.
	EventProcess
	// EventDone marks the end of an updater run.
	EventDone
)

// Event is one progress event emitted by the runner.
type Event struct {
	Kind   EventKind
	Label  string
	Name   string
	Text   string
	PID    int
	Result *Result
}

// Sink consumes runner events. Implementations must be safe for concurrent
// use because parallel updaters emit events from multiple workers.
type Sink interface {
	Observe(Event)
}

// SinkFunc adapts a function to the Sink interface.
type SinkFunc func(Event)

// Observe calls f with event.
func (f SinkFunc) Observe(event Event) { f(event) }

// Broker caches a sudo password and requests a fresh one when sudo rejects the
// credential. Tests can supply prompt to replace the terminal reader.
type Broker struct {
	mu        sync.Mutex
	password  string
	secrets   []string
	askReused bool
	prompt    func(context.Context, string) (string, error)
}

// NewBroker builds a broker that uses prompt to obtain sudo passwords. The
// prompt context is cancelled when the command that needs the password stops.
func NewBroker(prompt func(context.Context, string) (string, error)) *Broker {
	return &Broker{prompt: prompt}
}

// remember records a captured password for redaction. The caller holds b.mu.
func (b *Broker) remember(password string) {
	if password != "" {
		b.secrets = append(b.secrets, password)
	}
}

// get returns the cached password, prompting when none is cached or when
// reprompt asks for a credential after a rejection.
func (b *Broker) get(ctx context.Context, reason string, reprompt bool) (string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if reprompt {
		b.password = ""
	}
	if b.password != "" {
		return b.password, nil
	}
	if b.prompt != nil {
		password, err := b.prompt(ctx, reason)
		if err != nil {
			return "", err
		}
		b.remember(password)
		b.password = password
		return password, nil
	}
	fmt.Fprintln(os.Stderr, "sudo password required")
	if reason != "" {
		fmt.Fprintln(os.Stderr, reason)
	}
	password, err := terminal.ReadLine(ctx, "  sudo password: ", true)
	if err != nil {
		return "", err
	}
	b.remember(password)
	b.password = password
	return b.password, nil
}

// ask obtains a password for an on-demand sudo prompt. Unlike get it never
// reuses a cached credential, because sudo owns retries and may be asking
// after its own cached timestamp expired.
func (b *Broker) ask(ctx context.Context, reason string) (string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	// Reuse the credential verified earlier in this run once, so --os does not
	// prompt twice. If sudo rejects it, the next request prompts fresh.
	if b.password != "" && !b.askReused {
		b.askReused = true
		b.remember(b.password)
		return b.password, nil
	}
	// Only the first ask of a run may reuse the verified credential; a password
	// obtained from an askpass prompt is not reused for a second request.
	b.askReused = true
	if b.prompt == nil {
		return "", errors.New("no sudo password prompt available")
	}
	password, err := b.prompt(ctx, reason)
	if err != nil {
		return "", err
	}
	if password == "" {
		return "", errors.New("empty sudo password")
	}
	b.password = password
	b.remember(password)
	return password, nil
}

// cached returns the password already captured by get.
func (b *Broker) cached() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.password
}

// sensitive returns every captured password, longest first, so a password that
// contains another one is always redacted as a whole.
func (b *Broker) sensitive() []string {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	secrets := make([]string, 0, len(b.secrets)+1)
	if b.password != "" {
		secrets = append(secrets, b.password)
	}
	secrets = append(secrets, b.secrets...)
	sort.SliceStable(secrets, func(i, j int) bool { return len(secrets[i]) > len(secrets[j]) })
	return secrets
}

// ReadPassword reads a password from the controlling terminal, returning
// ctx.Err() when ctx is cancelled before the user finishes typing.
func ReadPassword(ctx context.Context, prompt string) (string, error) {
	return terminal.ReadLine(ctx, prompt, true)
}

const sudoPromptEnv = "SUDO_PROMPT=Password: "

var (
	ansiRE       = regexp.MustCompile(`\x1b\[[0-9;]*[A-Za-z]`)
	sudoPromptRE = regexp.MustCompile(`(?i)(?:\[sudo[^\]]*\][^:\r\n]*|password(?:\s+(?:for|of)\s+[^:\r\n]+)?)\s*[:：]\s*$`)
	rejectedRE   = regexp.MustCompile(`(?i)sorry, try again\.|authentication fail(?:ure|ed)`)
	askTokenRE   = regexp.MustCompile(`(?i)(\[y/n\]|\[yes/no\]|\(y/n\)|\(yes/no\))`)
	questionRE   = regexp.MustCompile(`\?[\s:>]*$`)

	// sudoFailureRE matches English sudo diagnostics from a sudo that never
	// received a password. Homebrew's own wrapper below is not localized.
	sudoFailureRE = regexp.MustCompile(`(?im)^sudo: (?:a terminal is required to read the password|a password is required|no askpass program specified|no password was provided|3 incorrect password attempts)`)
	// brewSudoFailureRE matches Homebrew's wrapper for a failed sudo command
	// regardless of the user's locale.
	brewSudoFailureRE = regexp.MustCompile("(?m)Failure while executing; `?/usr/bin/sudo")
)

// sudoAskpassReason explains the Homebrew-specific password prompt. detail is
// the command sudo is about to run when it could be read, so the user sees what
// the password authorizes.
func sudoAskpassReason(detail string) string {
	if detail == "" {
		return "Homebrew is requesting administrator access (sudo)."
	}
	return "Homebrew needs administrator access: " + detail
}

// hasControllingTerminal reports whether the password prompt can open /dev/tty.
func hasControllingTerminal() bool {
	tty, err := os.OpenFile("/dev/tty", os.O_RDWR, 0)
	if err != nil {
		return false
	}
	_ = tty.Close()
	return true
}

// keepUserAskpass reports whether the user asked to keep their SUDO_ASKPASS
// program instead of update-all's built-in prompt.
func keepUserAskpass() bool {
	value := os.Getenv("UPDATE_ALL_KEEP_ASKPASS")
	return value == "1" || strings.EqualFold(value, "true")
}

// askpassHooks carries the askpass dependencies that tests replace.
type askpassHooks struct {
	verify      func(askpass.Peer, int) error
	promptTTY   func() bool
	keepAskpass func() bool
}

// resolved fills unset hooks with their production values.
func (h askpassHooks) resolved() askpassHooks {
	if h.verify == nil {
		h.verify = askpass.VerifyPeer
	}
	if h.promptTTY == nil {
		h.promptTTY = hasControllingTerminal
	}
	if h.keepAskpass == nil {
		h.keepAskpass = keepUserAskpass
	}
	return h
}

// SweepAskpass removes askpass session directories left by crashed runs.
func SweepAskpass(age time.Duration) {
	askpass.SweepStale(age)
}

// defaultAskpassHooks wires the production askpass dependencies.
var defaultAskpassHooks = askpassHooks{
	verify:      askpass.VerifyPeer,
	promptTTY:   hasControllingTerminal,
	keepAskpass: keepUserAskpass,
}

// looksLikePrompt reports whether text asks a yes/no question, whether or not
// the tool terminated the line before reading the answer.
func looksLikePrompt(text string) bool {
	return askTokenRE.MatchString(text) || questionRE.MatchString(text)
}

// fmtDuration renders d as a compact human-readable duration.
func fmtDuration(d time.Duration) string {
	s := int(d.Seconds())
	h, rem := s/3600, s%3600
	m, sec := rem/60, rem%60
	if h > 0 {
		if m == 0 {
			return fmt.Sprintf("%d h", h)
		}
		return fmt.Sprintf("%d h %d min", h, m)
	}
	if m > 0 {
		if sec == 0 {
			return fmt.Sprintf("%d min", m)
		}
		return fmt.Sprintf("%d min %d s", m, sec)
	}
	return fmt.Sprintf("%d s", sec)
}

// redact replaces every captured sudo password in s so it never reaches logs.
func redact(s string, broker *Broker) string {
	for _, secret := range broker.sensitive() {
		s = strings.ReplaceAll(s, secret, "********")
	}
	return s
}

// lastLines returns at most the final n lines of s.
func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

// emitLine forwards one sanitized output line to sink.
func emitLine(sink Sink, label, name, text string) {
	if sink == nil {
		return
	}
	sink.Observe(Event{Kind: EventLine, Label: label, Name: name, Text: text})
}

// displayName returns name when set, otherwise label.
func displayName(name, label string) string {
	if name != "" {
		return name
	}
	return label
}

// shellArgs returns the Bash invocation for a manifest step. Interactive
// commands disable echo before running the script.
func shellArgs(mode updater.ShellMode, script string, interactive bool) []string {
	flag := "-c"
	if mode == updater.ShellLogin {
		flag = "-lc"
	}
	if interactive {
		script = "stty -echo 2>/dev/null; " + script
	}
	return []string{flag, script}
}

// stepPrompt resolves the prompt mode for a step, honoring the updater-wide
// sudo requirement for callers that do not set a per-step prompt.
func stepPrompt(u updater.Updater, step updater.Step) updater.PromptMode {
	if step.Prompt != updater.PromptDefault {
		return step.Prompt
	}
	if u.NeedsSudo {
		return updater.PromptSudo
	}
	return updater.PromptDefault
}

// cancelProcessGroup asks the command group to stop, escalating to SIGKILL
// after two seconds unless done closes first.
func cancelProcessGroup(pid int, done <-chan struct{}) {
	if pid <= 0 {
		return
	}
	_ = syscall.Kill(-pid, syscall.SIGINT)
	timer := time.NewTimer(2 * time.Second)
	defer timer.Stop()
	select {
	case <-timer.C:
		_ = syscall.Kill(-pid, syscall.SIGKILL)
	case <-done:
	}
}

// sudoAskpassHint explains how to finish a Homebrew command whose sudo prompt
// could not be answered. It returns nil when no credential was needed.
func sudoAskpassHint(out string, session *askpass.Session) []string {
	var (
		failure error
		served  int
	)
	if session != nil {
		failure = session.Failure()
		served = session.Served()
	}
	if failure == nil && !sudoFailureRE.MatchString(out) && !brewSudoFailureRE.MatchString(out) {
		return nil
	}
	message := "hint: Homebrew needed sudo for a cask change and could not read a password."
	if failure == nil && served > 0 {
		message = "hint: Homebrew's sudo request failed after a password was supplied."
	}
	hint := []string{"", message}
	if failure != nil {
		hint = append(hint, "reason: "+failure.Error())
	}
	return append(hint, "Run the failing brew command directly in your terminal; do not run `brew` itself with sudo.")
}

// commandRun groups the dependencies of one command run.
type commandRun struct {
	broker *Broker
	sink   Sink
	hooks  askpassHooks
}

// stepApplies reports whether step matches the current operating system.
func stepApplies(step updater.Step) bool {
	if len(step.Platforms) == 0 {
		return true
	}
	for _, platform := range step.Platforms {
		if platform == runtime.GOOS {
			return true
		}
	}
	return false
}

// runCommand executes one manifest step, streaming output through run.sink and
// answering sudo or confirmation prompts according to the step's prompt mode.
func runCommand(ctx context.Context, step updater.Step, u updater.Updater, run commandRun) (string, int, bool) {
	if err := ctx.Err(); err != nil {
		return "", 130, true
	}
	var output strings.Builder
	code := 0
	cmdline := step.Run
	// Homebrew asks sudo for cask removals on its own. Those commands run in a
	// session without a controlling terminal, so a password can only arrive
	// through the askpass helper and a hidden prompt can never stall the run.
	prompt := stepPrompt(u, step)
	askpassMode := prompt == updater.PromptAskpass
	autoAnswer := prompt == updater.PromptAuto
	needsSudo := prompt == updater.PromptSudo
	interactive := (needsSudo || autoAnswer) && !askpassMode
	command := exec.Command("bash", shellArgs(u.Shell, cmdline, interactive)...)
	if u.Dir != "" {
		command.Dir = u.Dir
	}
	switch {
	case askpassMode:
		command.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	case !interactive:
		command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	}
	overrides := append([]string(nil), u.Env...)
	if interactive {
		overrides = append(overrides, sudoPromptEnv)
	}
	var session *askpass.Session
	// Route sudo through this binary whenever update-all can prompt. Only fall
	// back to a user-configured askpass program in a headless run, where that
	// program may be the only way to obtain the password.
	if askpassMode && (os.Getenv("SUDO_ASKPASS") == "" || (run.hooks.promptTTY() && !run.hooks.keepAskpass())) {
		exe, exeErr := os.Executable()
		if exeErr != nil {
			return fmt.Sprintf("prepare sudo askpass helper: %v", exeErr), 1, false
		}
		session, exeErr = askpass.NewSession(exe)
		if exeErr != nil {
			return fmt.Sprintf("prepare sudo askpass helper: %v", exeErr), 1, false
		}
		defer session.Close()
		// A forced exit skips deferred calls, so also clean up the helper
		// directory through the terminal-restoration registry.
		unregister := terminal.RegisterRestore(session.Close)
		defer unregister()
		overrides = append(overrides, "SUDO_ASKPASS="+session.AskpassPath())
	}
	if len(overrides) > 0 {
		command.Env = updater.WithEnv(overrides)
	}
	var (
		master *os.File
		stdout io.ReadCloser
		err    error
	)
	if interactive {
		master, err = pty.Start(command)
		if err != nil {
			return err.Error(), 1, false
		}
		defer master.Close()
	} else {
		stdout, err = command.StdoutPipe()
		if err != nil {
			return err.Error(), 1, false
		}
		command.Stderr = command.Stdout
		if err := command.Start(); err != nil {
			return err.Error(), 1, false
		}
	}
	name := u.DisplayName()
	if run.sink != nil {
		run.sink.Observe(Event{Kind: EventProcess, Label: u.Label, Name: name, PID: command.Process.Pid})
	}
	// The askpass server must stop before runCommand returns, so an in-flight
	// prompt is cancelled with the command instead of outliving it.
	askpassCtx, stopAskpass := context.WithCancel(ctx)
	defer stopAskpass()
	var askpassGroup errgroup.Group
	if session != nil {
		askpassGroup.Go(func() error {
			session.Serve(askpassCtx, command.Process.Pid, cmdline, func(promptCtx context.Context, detail string) (string, error) {
				if run.broker == nil {
					return "", errors.New("no sudo password prompt available")
				}
				return run.broker.ask(promptCtx, sudoAskpassReason(detail))
			}, run.hooks.verify)
			return nil
		})
	}
	doneCtx, doneCancel := context.WithCancel(context.Background())
	stopCancel := context.AfterFunc(ctx, func() { cancelProcessGroup(command.Process.Pid, doneCtx.Done()) })
	defer doneCancel()
	defer stopCancel()

	if interactive {
		pending := ""
		var all strings.Builder
		answered := false
		buf := make([]byte, 4096)
		for {
			n, readErr := master.Read(buf)
			if n > 0 {
				text := strings.ReplaceAll(string(buf[:n]), "\x00", "")
				all.WriteString(text)
				pending += text
				answered = false
				for {
					i := strings.IndexAny(pending, "\r\n")
					if i < 0 {
						break
					}
					line := strings.TrimRight(pending[:i], "\r")
					delim := pending[i]
					pending = pending[i+1:]
					if delim == '\r' && strings.HasPrefix(pending, "\n") {
						pending = pending[1:]
					}
					clean := strings.TrimSpace(ansiRE.ReplaceAllString(line, ""))
					// Some tools print the prompt with a trailing newline and
					// then wait on a single keystroke (Homebrew 6 does), so a
					// completed line can be the point where input is awaited.
					if autoAnswer && !answered && looksLikePrompt(clean) {
						emitLine(run.sink, u.Label, name, redact(clean+" [auto-answered: y]", run.broker))
						_, _ = io.WriteString(master, "y\n")
						answered = true
						continue
					}
					emitLine(run.sink, u.Label, name, redact(line, run.broker))
				}
				tail := ansiRE.ReplaceAllString(pending, "")
				if needsSudo && sudoPromptRE.MatchString(tail) && !answered {
					reprompt := rejectedRE.MatchString(all.String())
					context := lastLines(all.String(), 2)
					password, pwErr := run.broker.get(ctx, context, reprompt)
					if pwErr != nil {
						_ = syscall.Kill(-command.Process.Pid, syscall.SIGKILL)
						_ = command.Wait()
						return redact(all.String()+pwErr.Error(), run.broker), 1, false
					}
					_, _ = io.WriteString(master, password+"\n")
					answered = true
				} else if autoAnswer && looksLikePrompt(tail) && !answered {
					emitLine(run.sink, u.Label, name, redact(strings.TrimSpace(tail)+" [auto-answered: y]", run.broker))
					_, _ = io.WriteString(master, "y\n")
					answered = true
				}
			}
			if readErr != nil {
				break
			}
		}
		waitErr := command.Wait()
		if waitErr != nil {
			if exit, ok := errors.AsType[*exec.ExitError](waitErr); ok {
				code = exit.ExitCode()
			} else {
				code = 1
			}
		}
		output.WriteString(redact(all.String(), run.broker))
		if pending != "" && strings.TrimSpace(pending) != "" {
			emitLine(run.sink, u.Label, name, redact(strings.TrimRight(pending, "\r"), run.broker))
		}
	} else {
		var all strings.Builder
		scanner := bufio.NewScanner(stdout)
		scanner.Buffer(make([]byte, 4096), 2*1024*1024)
		for scanner.Scan() {
			line := scanner.Text()
			all.WriteString(line + "\n")
			emitLine(run.sink, u.Label, name, redact(line, run.broker))
		}
		waitErr := command.Wait()
		if waitErr != nil {
			if exit, ok := errors.AsType[*exec.ExitError](waitErr); ok {
				code = exit.ExitCode()
			} else {
				code = 1
			}
		}
		output.WriteString(redact(all.String(), run.broker))
	}
	stopAskpass()
	_ = askpassGroup.Wait()
	if askpassMode && code != 0 && ctx.Err() == nil {
		for _, line := range sudoAskpassHint(output.String(), session) {
			output.WriteString(line + "\n")
			emitLine(run.sink, u.Label, name, line)
		}
	}
	if ctx.Err() != nil {
		return output.String(), 130, true
	}
	return output.String(), code, false
}

// executeContext is ExecuteContext with injectable askpass dependencies.
func executeContext(ctx context.Context, u updater.Updater, broker *Broker, sink Sink, hooks askpassHooks) Result {
	start := time.Now()
	code := 0
	cancelled := false
	var failure *CommandFailure
	var full strings.Builder
	name := u.DisplayName()
	if sink != nil {
		sink.Observe(Event{Kind: EventStart, Label: u.Label, Name: name})
	}
	for _, step := range u.Steps {
		if !stepApplies(step) {
			continue
		}
		if ctx.Err() != nil {
			cancelled = true
			code = 130
			break
		}
		if sink != nil {
			sink.Observe(Event{Kind: EventCommand, Label: u.Label, Name: name, Text: step.Run})
		}
		out, result, wasCancelled := runCommand(ctx, step, u, commandRun{broker: broker, sink: sink, hooks: hooks.resolved()})
		full.WriteString(out)
		if code == 0 && result != 0 {
			code = result
			failure = &CommandFailure{Command: step.Run, ExitCode: result, Output: out}
		}
		if wasCancelled {
			cancelled = true
			code = 130
			break
		}
		if code != 0 && u.StopOnError {
			break
		}
	}
	res := Result{Label: u.Label, Name: name, ExitCode: code, Output: full.String(), Duration: time.Since(start), Succeeded: code == 0 && !cancelled, Description: u.Description, ErrorLines: u.ErrorLines, Cancelled: cancelled, Failure: failure}
	if sink != nil {
		sink.Observe(Event{Kind: EventDone, Label: u.Label, Name: name, Result: &res})
	}
	return res
}

// ExecuteContext runs every command in u and returns the combined result.
func ExecuteContext(ctx context.Context, u updater.Updater, broker *Broker, sink Sink) Result {
	return executeContext(ctx, u, broker, sink, defaultAskpassHooks)
}

// Execute runs every command in u and forwards lines to emit.
func Execute(u updater.Updater, broker *Broker, emit func(string)) Result {
	return ExecuteContext(context.Background(), u, broker, SinkFunc(func(event Event) {
		switch event.Kind {
		case EventCommand:
			emit("$ " + event.Text)
		case EventLine:
			emit(event.Text)
		}
	}))
}

// ActiveContext returns the updaters whose availability check passes before
// ctx is cancelled.
func ActiveContext(ctx context.Context, updaters []updater.Updater) []updater.Updater {
	var active []updater.Updater
	for _, u := range updaters {
		if ctx.Err() != nil {
			break
		}
		if u.Check(ctx) == nil {
			active = append(active, u)
		}
	}
	return active
}

// Active returns the updaters whose availability check passes.
func Active(updaters []updater.Updater) []updater.Updater {
	return ActiveContext(context.Background(), updaters)
}

// RunSequentialContext executes active sequential updaters in order.
func RunSequentialContext(ctx context.Context, updaters []updater.Updater, broker *Broker, sink Sink) []Result {
	var results []Result
	for _, u := range updaters {
		if ctx.Err() != nil {
			break
		}
		result := ExecuteContext(ctx, u, broker, sink)
		results = append(results, result)
		if result.Cancelled {
			break
		}
	}
	return results
}

// RunSequential executes available sequential updaters and forwards lines.
func RunSequential(updaters []updater.Updater, broker *Broker, emit func(string)) []Result {
	return RunSequentialContext(context.Background(), Active(updaters), broker, SinkFunc(func(event Event) {
		switch event.Kind {
		case EventCommand:
			emit("$ " + event.Text)
		case EventLine:
			emit(event.Text)
		}
	}))
}

// RunParallelContext executes active parallel updaters with at most jobs
// workers, stopping when ctx is cancelled.
func RunParallelContext(ctx context.Context, updaters []updater.Updater, jobs int, broker *Broker, sink Sink) []Result {
	if len(updaters) == 0 {
		return nil
	}
	if jobs < 1 {
		jobs = 1
	}
	if jobs > len(updaters) {
		jobs = len(updaters)
	}
	results := make([]Result, len(updaters))
	started := make([]bool, len(updaters))
	var (
		next  atomic.Int64
		group errgroup.Group
	)
	for range jobs {
		group.Go(func() error {
			for {
				if ctx.Err() != nil {
					return nil
				}
				index := int(next.Add(1)) - 1
				if index >= len(updaters) {
					return nil
				}
				started[index] = true
				results[index] = ExecuteContext(ctx, updaters[index], broker, sink)
			}
		})
	}
	_ = group.Wait()
	var completed []Result
	for index, result := range results {
		if started[index] {
			completed = append(completed, result)
		}
	}
	return completed
}

// RunParallel executes available parallel updaters and prints prefixed lines.
func RunParallel(updaters []updater.Updater, jobs int, broker *Broker) []Result {
	active := Active(updaters)
	sink := NewPlainSink(os.Stdout)
	labels := make([]string, 0, len(active))
	for _, u := range active {
		labels = append(labels, u.Label)
	}
	sink.SetParallel(labels)
	return RunParallelContext(context.Background(), active, jobs, broker, sink)
}

// VerifySudoContext confirms that the broker can authenticate sudo before any
// updater starts.
func VerifySudoContext(ctx context.Context, broker *Broker, sink Sink) error {
	u := updater.Updater{
		Label:     "SUDO",
		Name:      "SUDO",
		NeedsSudo: true,
		Steps:     []updater.Step{{Run: "sudo -k -v", Prompt: updater.PromptSudo}},
		Shell:     updater.ShellLogin,
	}
	for attempt := 0; attempt < 3; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		result := ExecuteContext(ctx, u, broker, sink)
		if result.Succeeded {
			return nil
		}
		if result.Cancelled {
			if err := ctx.Err(); err != nil {
				return err
			}
			return context.Canceled
		}
		if rejectedRE.MatchString(result.Output) {
			return fmt.Errorf("sudo rejected the password (exit %d)", result.ExitCode)
		}
		if attempt < 2 {
			timer := time.NewTimer(500 * time.Millisecond)
			select {
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			case <-timer.C:
			}
		}
	}
	return errors.New("sudo credential verification failed")
}

// VerifySudo confirms sudo credentials and forwards output to emit.
func VerifySudo(broker *Broker, emit func(string)) error {
	return VerifySudoContext(context.Background(), broker, SinkFunc(func(event Event) {
		switch event.Kind {
		case EventCommand:
			emit("$ " + event.Text)
		case EventLine:
			emit(event.Text)
		}
	}))
}

// ResultsSummary counts successful and failed results.
func ResultsSummary(results []Result) (int, int) {
	ok, fail := 0, 0
	for _, result := range results {
		if result.Succeeded {
			ok++
		} else {
			fail++
		}
	}
	return ok, fail
}

// tally splits results into succeeded, failed, and cancelled counts.
func tally(results []Result) (ok, failed, cancelled int) {
	for _, result := range results {
		switch {
		case result.Cancelled:
			cancelled++
		case result.Succeeded:
			ok++
		default:
			failed++
		}
	}
	return ok, failed, cancelled
}

// failColor colors a failure count red unless there is nothing to report.
func failColor(failed int) string {
	if failed > 0 {
		return ui.Red
	}
	return ui.Green
}

// maxCommandDetail bounds the command echoed in a failure header.
const maxCommandDetail = 80

// clipCommand collapses whitespace and bounds a command line for a report.
func clipCommand(command string) string {
	command = strings.Join(strings.Fields(command), " ")
	if len([]rune(command)) <= maxCommandDetail {
		return command
	}
	return string([]rune(command)[:maxCommandDetail-1]) + "…"
}

// PrintFailures writes the trailing error output of failed results.
func PrintFailures(w io.Writer, results []Result, color bool) {
	for _, result := range results {
		if result.Succeeded {
			continue
		}
		icon, code, detail := "✗", ui.Red, fmt.Sprintf("exit %d", result.ExitCode)
		if result.Cancelled {
			icon, code, detail = "⊘", ui.Yellow, "cancelled"
		}
		if result.Failure != nil && !result.Cancelled {
			detail += " · " + clipCommand(result.Failure.Command)
		}
		header := fmt.Sprintf("%s %s — %s", icon, displayName(result.Name, result.Label), detail)
		fmt.Fprintf(w, "\n%s\n", ui.Paint(color, code, header))
		output := result.Output
		if result.Failure != nil && result.Failure.Output != "" {
			output = result.Failure.Output
		}
		lines := strings.Split(strings.TrimRight(output, "\n"), "\n")
		n := result.ErrorLines
		if n > len(lines) {
			n = len(lines)
		}
		for _, line := range lines[len(lines)-n:] {
			fmt.Fprintf(w, "  %s\n", line)
		}
	}
}

// PrintSummary writes the per-tool and overall result table. Successes are
// green, failures red, and cancelled jobs yellow; the glyphs stay the primary
// signal so the table still reads without color.
func PrintSummary(w io.Writer, results []Result, elapsed time.Duration, color bool) {
	fmt.Fprintln(w)
	fmt.Fprintf(w, "%-3s %-10s %9s  %s\n", "", "Tool", "Time", "Notes")
	for _, result := range results {
		icon, code := "✓", ui.Green
		switch {
		case result.Cancelled:
			icon, code = "⊘", ui.Yellow
		case !result.Succeeded:
			icon, code = "✗", ui.Red
		}
		fmt.Fprintf(w, "%s   %-10s %9s  %s\n", ui.Paint(color, code, icon), displayName(result.Name, result.Label), fmtDuration(result.Duration), result.Note())
	}
	ok, failed, cancelled := tally(results)
	icon, code := "✓", ui.Green
	switch {
	case failed > 0:
		icon, code = "✗", ui.Red
	case cancelled > 0:
		icon, code = "⊘", ui.Yellow
	}
	counts := []string{
		ui.Paint(color, ui.Green, fmt.Sprintf("%d succeeded", ok)),
		ui.Paint(color, failColor(failed), fmt.Sprintf("%d failed", failed)),
	}
	if cancelled > 0 {
		counts = append(counts, ui.Paint(color, ui.Yellow, fmt.Sprintf("%d cancelled", cancelled)))
	}
	counts = append(counts, fmtDuration(elapsed))
	fmt.Fprintf(w, "%s  %s\n", ui.Paint(color, code, icon), strings.Join(counts, "  ·  "))
}

// versionLine reads the first version line from spec, reporting whether the
// five-second probe timed out.
func versionLine(ctx context.Context, spec updater.Spec) (string, bool, error) {
	toolCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := spec.VersionCommandContext(toolCtx)
	cmd.Stderr = cmd.Stdout
	output, err := cmd.Output()
	if err != nil {
		if errors.Is(toolCtx.Err(), context.DeadlineExceeded) {
			return "", true, err
		}
		return "", false, err
	}
	lines := strings.Split(strings.TrimSpace(string(output)), "\n")
	if len(lines) == 0 || lines[0] == "" {
		return "", false, nil
	}
	return lines[0], false, nil
}

// PrintVersionsContext emits detected tool versions, skipping the report when
// ctx is cancelled.
func PrintVersionsContext(ctx context.Context, emit func(string)) {
	for _, spec := range updater.VersionSpecs() {
		if ctx.Err() != nil {
			return
		}
		if !spec.AvailableContext(ctx) {
			continue
		}
		line, timedOut, err := versionLine(ctx, spec)
		if timedOut {
			emit(fmt.Sprintf("⚠ %s --version timed out", spec.Executable))
			continue
		}
		if err != nil || line == "" {
			continue
		}
		emit(fmt.Sprintf("%-12s %s", spec.Executable, line))
	}
}

// PrintVersions emits the detected tool versions through emit.
func PrintVersions(emit func(string)) {
	PrintVersionsContext(context.Background(), emit)
}

// SortByUpdaterOrder orders results to match the updater catalog.
func SortByUpdaterOrder(results []Result, updaters []updater.Updater) {
	index := map[string]int{}
	for i, u := range updaters {
		index[u.Label] = i
	}
	sort.SliceStable(results, func(i, j int) bool { return index[results[i].Label] < index[results[j].Label] })
}

// OSCommands returns the system update commands for the current platform.
func OSCommands() ([]string, bool) {
	if runtime.GOOS == "darwin" {
		return []string{"sudo softwareupdate -l", "sudo softwareupdate -ia --verbose"}, true
	}
	if runtime.GOOS == "linux" {
		return []string{"sudo apt full-upgrade -y", "sudo apt autoremove -y"}, true
	}
	return nil, false
}

// IsTerminal reports whether stdin and stdout are both terminals.
func IsTerminal() bool {
	return term.IsTerminal(int(os.Stdin.Fd())) && term.IsTerminal(int(os.Stdout.Fd()))
}

// WriteOutput copies s to w and ignores write errors.
func WriteOutput(w io.Writer, s string) {
	_, _ = io.Copy(w, bytes.NewBufferString(s))
}
