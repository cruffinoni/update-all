// Package runner executes updater commands, brokers sudo credentials, and
// renders run results.
package runner

import (
	"bufio"
	"bytes"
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
	"time"

	"github.com/creack/pty"
	"github.com/cruffinoni/update-all/internal/updater"
	"golang.org/x/sync/errgroup"
	"golang.org/x/term"
)

// Result records the outcome and captured output of one updater run.
type Result struct {
	Label       string
	ExitCode    int
	Output      string
	Duration    time.Duration
	Succeeded   bool
	Description string
	ErrorLines  int
}

// Broker caches a sudo password and requests a fresh one when sudo rejects the
// credential. Tests can supply prompt to replace the terminal reader.
type Broker struct {
	mu       sync.Mutex
	password string
	prompt   func(reason string) (string, error)
}

// get returns the cached password, prompting when none is cached or when
// reprompt asks for a credential after a rejection.
func (b *Broker) get(reason string, reprompt bool) (string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if reprompt {
		b.password = ""
	}
	if b.password != "" {
		return b.password, nil
	}
	if b.prompt != nil {
		password, err := b.prompt(reason)
		if err != nil {
			return "", err
		}
		b.password = password
		return password, nil
	}
	fmt.Fprintln(os.Stderr, "sudo password required")
	if reason != "" {
		fmt.Fprintln(os.Stderr, reason)
	}
	tty, err := os.OpenFile("/dev/tty", os.O_RDWR, 0)
	if err != nil {
		return "", fmt.Errorf("open controlling terminal: %w", err)
	}
	defer tty.Close()
	fmt.Fprint(tty, "  sudo password: ")
	password, err := term.ReadPassword(int(tty.Fd()))
	fmt.Fprintln(tty)
	if err != nil {
		return "", err
	}
	b.password = string(password)
	return b.password, nil
}

// cached returns the password already captured by get.
func (b *Broker) cached() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.password
}

var (
	ansiRE       = regexp.MustCompile(`\x1b\[[0-9;]*[A-Za-z]`)
	sudoPromptRE = regexp.MustCompile(`(?i)(password:|\[sudo: authenticate\] password:)\s*$`)
	rejectedRE   = regexp.MustCompile(`(?i)sorry, try again\.|authentication fail(?:ure|ed)`)
	askTokenRE   = regexp.MustCompile(`(?i)(\[y/n\]|\[yes/no\]|\(y/n\)|\(yes/no\))`)
	questionRE   = regexp.MustCompile(`\?[\s:>]*$`)
)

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

// redact replaces the cached sudo password in s so it never reaches logs.
func redact(s string, broker *Broker) string {
	if broker == nil {
		return s
	}
	pw := broker.cached()
	if pw != "" {
		return strings.ReplaceAll(s, pw, "********")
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

// runCommand executes one shell command, streaming output through emit and
// answering sudo or confirmation prompts when the updater requires it.
func runCommand(cmdline string, u updater.Updater, broker *Broker, emit func(string)) (string, int) {
	var output strings.Builder
	code := 0
	interactive := u.NeedsSudo || u.AutoAnswer
	command := exec.Command("bash", "-lc", cmdline)
	if interactive {
		command = exec.Command("bash", "-lc", "stty -echo 2>/dev/null; "+cmdline)
		master, err := pty.Start(command)
		if err != nil {
			return err.Error(), 1
		}
		defer master.Close()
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
					emit(redact(line, broker))
				}
				clean := ansiRE.ReplaceAllString(pending, "")
				if u.NeedsSudo && sudoPromptRE.MatchString(clean) && !answered {
					reprompt := rejectedRE.MatchString(all.String())
					context := lastLines(all.String(), 2)
					password, pwErr := broker.get(context, reprompt)
					if pwErr != nil {
						_ = command.Process.Kill()
						return all.String() + pwErr.Error(), 1
					}
					_, _ = io.WriteString(master, password+"\n")
					answered = true
				} else if u.AutoAnswer && (askTokenRE.MatchString(clean) || questionRE.MatchString(clean)) && !answered {
					emit(strings.TrimSpace(clean) + " [auto-answered: y]")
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
		output.WriteString(redact(all.String(), broker))
		if pending != "" && strings.TrimSpace(pending) != "" {
			emit(redact(strings.TrimRight(pending, "\r"), broker))
		}
	} else {
		stdout, err := command.StdoutPipe()
		if err != nil {
			return err.Error(), 1
		}
		command.Stderr = command.Stdout
		if err := command.Start(); err != nil {
			return err.Error(), 1
		}
		var all strings.Builder
		scanner := bufio.NewScanner(stdout)
		scanner.Buffer(make([]byte, 4096), 2*1024*1024)
		for scanner.Scan() {
			line := scanner.Text()
			all.WriteString(line + "\n")
			emit(line)
		}
		waitErr := command.Wait()
		if waitErr != nil {
			if exit, ok := errors.AsType[*exec.ExitError](waitErr); ok {
				code = exit.ExitCode()
			} else {
				code = 1
			}
		}
		output.WriteString(all.String())
	}
	return output.String(), code
}

// Execute runs every command in u and returns the combined result.
func Execute(u updater.Updater, broker *Broker, emit func(string)) Result {
	start := time.Now()
	code := 0
	var full strings.Builder
	for _, cmd := range u.Commands {
		emit("$ " + cmd)
		out, result := runCommand(cmd, u, broker, emit)
		full.WriteString(out)
		if code == 0 && result != 0 {
			code = result
		}
	}
	return Result{Label: u.Label, ExitCode: code, Output: full.String(), Duration: time.Since(start), Succeeded: code == 0, Description: u.Description, ErrorLines: u.ErrorLines}
}

// RunSequential executes available sequential updaters in catalog order.
func RunSequential(updaters []updater.Updater, broker *Broker, emit func(string)) []Result {
	var results []Result
	for _, u := range updaters {
		if !u.Check() {
			continue
		}
		results = append(results, Execute(u, broker, emit))
	}
	return results
}

// RunParallel executes available parallel updaters with at most jobs workers.
func RunParallel(updaters []updater.Updater, jobs int, broker *Broker) []Result {
	var active []updater.Updater
	for _, u := range updaters {
		if u.Check() {
			active = append(active, u)
		}
	}
	if len(active) == 0 {
		return nil
	}
	if jobs < 1 {
		jobs = 1
	}
	if jobs > len(active) {
		jobs = len(active)
	}
	results := make([]Result, len(active))
	var (
		next     atomic.Int64
		outputMu sync.Mutex
		group    errgroup.Group
	)
	for range jobs {
		group.Go(func() error {
			for {
				index := int(next.Add(1)) - 1
				if index >= len(active) {
					return nil
				}
				u := active[index]
				results[index] = Execute(u, broker, func(line string) {
					outputMu.Lock()
					fmt.Printf("[%s] %s\n", u.Label, line)
					outputMu.Unlock()
				})
			}
		})
	}
	_ = group.Wait()
	return results
}

// VerifySudo confirms that the broker can authenticate sudo before any
// updater starts.
func VerifySudo(broker *Broker, emit func(string)) error {
	u := updater.Updater{Label: "SUDO", NeedsSudo: true, Commands: []string{"sudo -k -v"}}
	for attempt := 0; attempt < 3; attempt++ {
		result := Execute(u, broker, emit)
		if result.Succeeded {
			return nil
		}
		if rejectedRE.MatchString(result.Output) {
			return fmt.Errorf("sudo rejected the password (exit %d)", result.ExitCode)
		}
		if attempt < 2 {
			time.Sleep(500 * time.Millisecond)
		}
	}
	return errors.New("sudo credential verification failed")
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

// PrintFailures prints the trailing error output of failed results.
func PrintFailures(results []Result) {
	for _, result := range results {
		if result.Succeeded {
			continue
		}
		fmt.Printf("\n✗ %s — exit %d\n", result.Label, result.ExitCode)
		lines := strings.Split(strings.TrimRight(result.Output, "\n"), "\n")
		n := result.ErrorLines
		if n > len(lines) {
			n = len(lines)
		}
		if n > 0 {
			for _, line := range lines[len(lines)-n:] {
				fmt.Printf("  %s\n", line)
			}
		}
	}
}

// note summarizes a result in one line for the final table.
func (r Result) note() string {
	if r.Output == "" {
		return "—"
	}
	patterns := map[string]*regexp.Regexp{"BREW": regexp.MustCompile(`Upgrading (\d+) (formulae?|casks?)`), "APT": regexp.MustCompile(`(\d+) upgraded`), "NPM": regexp.MustCompile(`changed (\d+) packages?`), "PNPM": regexp.MustCompile(`(\d+) packages? updated`)}
	if re := patterns[r.Label]; re != nil {
		matches := re.FindAllStringSubmatch(r.Output, -1)
		if len(matches) > 0 {
			if r.Label == "BREW" {
				parts := make([]string, 0, len(matches))
				for _, match := range matches {
					parts = append(parts, match[1]+" "+match[2])
				}
				return strings.Join(parts, ", ")
			}
			if r.Label == "NPM" {
				return matches[0][1] + " packages changed"
			}
			return matches[0][1] + " upgraded"
		}
		if r.Label == "BREW" {
			return "no upgrades"
		}
		if r.Label == "APT" {
			return "no upgrades"
		}
		return "no changes"
	}
	if !r.Succeeded {
		for _, line := range strings.Split(r.Output, "\n") {
			if strings.Contains(strings.ToLower(line), "error:") {
				return strings.TrimSpace(line)
			}
		}
	}
	lines := 0
	for _, line := range strings.Split(r.Output, "\n") {
		if strings.TrimSpace(line) != "" {
			lines++
		}
	}
	if lines == 0 {
		return "—"
	}
	return fmt.Sprintf("%d lines", lines)
}

// PrintSummary prints the per-tool and overall result table.
func PrintSummary(results []Result, elapsed time.Duration) {
	fmt.Println()
	fmt.Printf("%-3s %-10s %9s  %s\n", "", "Tool", "Time", "Notes")
	for _, result := range results {
		icon := "✓"
		if !result.Succeeded {
			icon = "✗"
		}
		fmt.Printf("%-3s %-10s %9s  %s\n", icon, result.Label, fmtDuration(result.Duration), result.note())
	}
	ok, fail := ResultsSummary(results)
	icon := "✓"
	if fail > 0 {
		icon = "✗"
	}
	fmt.Printf("%s  %d succeeded  ·  %d failed  ·  %s\n", icon, ok, fail, fmtDuration(elapsed))
}

// PrintVersions emits the detected tool versions through emit.
func PrintVersions(emit func(string)) {
	for _, spec := range updater.VersionSpecs() {
		if !spec.Available() {
			continue
		}
		cmd := spec.VersionCommand()
		cmd.Stderr = cmd.Stdout
		output, err := cmd.Output()
		if err == nil {
			lines := strings.Split(strings.TrimSpace(string(output)), "\n")
			if len(lines) > 0 && lines[0] != "" {
				emit(fmt.Sprintf("%-12s %s", spec.Executable, lines[0]))
			}
		}
	}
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
