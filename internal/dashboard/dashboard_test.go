package dashboard

import (
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/x/ansi"
	"github.com/cruffinoni/update-all/internal/runner"
)

func testDashboard(specs []JobSpec, options Options, now time.Time) *Dashboard {
	if options.Out == nil {
		options.Out = io.Discard
	}
	if options.Now == nil {
		options.Now = func() time.Time { return now }
	}
	if options.Size == nil {
		options.Size = func() (int, int) { return 80, 24 }
	}
	d := New(specs, options)
	d.startedAt = now
	return d
}

func TestFrameShowsQueuedAndRunning(t *testing.T) {
	now := time.Unix(1000, 0)
	d := testDashboard([]JobSpec{{Label: "BREW"}, {Label: "NPM"}}, Options{Workers: 4}, now)
	d.Observe(runner.Event{Kind: runner.EventStart, Label: "BREW"})
	d.Observe(runner.Event{Kind: runner.EventCommand, Label: "BREW", Text: "brew upgrade"})
	d.Observe(runner.Event{Kind: runner.EventLine, Label: "BREW", Text: "Upgrading 8 formulae"})
	d.Observe(runner.Event{Kind: runner.EventProcess, Label: "BREW", PID: 4521})
	lines := d.frame(80, 24, now.Add(12*time.Second))
	joined := strings.Join(lines, "\n")
	for _, want := range []string{"update-all · 4 workers", "00:12", "brew upgrade", "pid 4521", "Upgrading 8 formulae", "queued"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("frame missing %q:\n%s", want, joined)
		}
	}
}

func TestFrameCapsTailAtFive(t *testing.T) {
	now := time.Unix(1000, 0)
	d := testDashboard([]JobSpec{{Label: "BREW"}}, Options{Workers: 1}, now)
	d.Observe(runner.Event{Kind: runner.EventStart, Label: "BREW"})
	for i := 0; i < 7; i++ {
		d.Observe(runner.Event{Kind: runner.EventLine, Label: "BREW", Text: fmt.Sprintf("line %d", i)})
	}
	joined := strings.Join(d.frame(80, 24, now), "\n")
	if count := strings.Count(joined, "└"); count != 5 {
		t.Fatalf("tail lines = %d, want 5:\n%s", count, joined)
	}
	if strings.Contains(joined, "line 0") || strings.Contains(joined, "line 1") {
		t.Fatalf("old tail lines were retained:\n%s", joined)
	}
	for i := 3; i < 7; i++ {
		if !strings.Contains(joined, fmt.Sprintf("line %d", i)) {
			t.Fatalf("missing line %d:\n%s", i, joined)
		}
	}
}

func TestFrameSanitizesControlSequences(t *testing.T) {
	now := time.Unix(1000, 0)
	d := testDashboard([]JobSpec{{Label: "BREW"}}, Options{}, now)
	d.Observe(runner.Event{Kind: runner.EventStart, Label: "BREW"})
	d.Observe(runner.Event{Kind: runner.EventLine, Label: "BREW", Text: "\x1b[31mred\x1b[0m\x07"})
	joined := strings.Join(d.frame(80, 24, now), "\n")
	if !strings.Contains(joined, "red") {
		t.Fatalf("sanitized text missing:\n%s", joined)
	}
	if strings.Contains(joined, "\x1b") || strings.Contains(joined, "\x07") {
		t.Fatalf("control sequence leaked into frame:\n%q", joined)
	}
}

func TestFrameSanitizesMultilineCommands(t *testing.T) {
	now := time.Unix(1000, 0)
	d := testDashboard([]JobSpec{{Label: "NPM"}}, Options{Workers: 6}, now)
	d.Observe(runner.Event{Kind: runner.EventStart, Label: "NPM"})
	d.Observe(runner.Event{Kind: runner.EventCommand, Label: "NPM", Text: "export NVM_DIR=\"$HOME/.nvm\"\n\t[ -s \"$NVM_DIR/nvm.sh\" ] && . \"$NVM_DIR/nvm.sh\" >/dev/null 2>&1\nnpm update -g\n"})
	d.Observe(runner.Event{Kind: runner.EventLine, Label: "NPM", Text: "changed 2 packages"})
	frame := d.frame(80, 24, now)
	if len(frame) != 4 {
		t.Fatalf("frame line count = %d, want 4:\n%q", len(frame), frame)
	}
	joined := strings.Join(frame, "\n")
	if strings.Contains(joined, "\x1b") || strings.Contains(joined, "\x07") {
		t.Fatalf("control sequence leaked into frame: %q", joined)
	}
	for _, line := range frame {
		if strings.ContainsAny(line, "\r\n\t") {
			t.Fatalf("frame line contains layout control characters: %q", line)
		}
	}
	if !strings.Contains(joined, "export NVM_DIR") || !strings.Contains(joined, "npm update -g") {
		t.Fatalf("multiline command was not preserved on one line:\n%s", joined)
	}
}

func TestFrameRespectsNarrowWidth(t *testing.T) {
	now := time.Unix(1000, 0)
	d := testDashboard([]JobSpec{{Label: "BREW"}}, Options{Workers: 1}, now)
	d.Observe(runner.Event{Kind: runner.EventStart, Label: "BREW"})
	d.Observe(runner.Event{Kind: runner.EventCommand, Label: "BREW", Text: "a very long command that should not wrap"})
	d.Observe(runner.Event{Kind: runner.EventLine, Label: "BREW", Text: strings.Repeat("x", 200)})
	for _, line := range d.frame(40, 24, now) {
		if width := ansi.StringWidth(line); width > 40 {
			t.Fatalf("line width = %d, want <= 40: %q", width, line)
		}
	}
}

func TestFrameShortHeightReducesDetail(t *testing.T) {
	now := time.Unix(1000, 0)
	d := testDashboard([]JobSpec{{Label: "BREW"}, {Label: "NPM"}, {Label: "PIPX"}, {Label: "CARGO"}}, Options{Workers: 4}, now)
	d.Observe(runner.Event{Kind: runner.EventStart, Label: "BREW"})
	d.Observe(runner.Event{Kind: runner.EventStart, Label: "NPM"})
	for i := 0; i < 5; i++ {
		d.Observe(runner.Event{Kind: runner.EventLine, Label: "BREW", Text: fmt.Sprintf("brew %d", i)})
		d.Observe(runner.Event{Kind: runner.EventLine, Label: "NPM", Text: fmt.Sprintf("npm %d", i)})
	}
	lines := d.frame(80, 5, now)
	if len(lines) > 5 {
		t.Fatalf("frame has %d lines, want <= 5", len(lines))
	}
	if strings.Contains(strings.Join(lines, "\n"), "PIPX") {
		t.Fatalf("queued row should be hidden at this height:\n%s", strings.Join(lines, "\n"))
	}
}

func TestFrameColor(t *testing.T) {
	now := time.Unix(1000, 0)
	d := testDashboard([]JobSpec{{Label: "BREW"}}, Options{Color: true}, now)
	d.Observe(runner.Event{Kind: runner.EventStart, Label: "BREW"})
	joined := strings.Join(d.frame(80, 24, now), "\n")
	if !strings.Contains(joined, "\x1b[") {
		t.Fatalf("color frame has no ANSI styling:\n%q", joined)
	}
}

func TestFinishMarksQueuedCancelled(t *testing.T) {
	now := time.Unix(1000, 0)
	d := testDashboard([]JobSpec{{Label: "BREW"}}, Options{}, now)
	d.Finish(true)
	if !strings.Contains(strings.Join(d.frame(80, 24, now), "\n"), "cancelled") {
		t.Fatal("queued job was not marked cancelled")
	}
}

func TestSetSudoHeader(t *testing.T) {
	now := time.Unix(1000, 0)
	d := testDashboard([]JobSpec{{Label: "APT"}}, Options{Sudo: true}, now)
	if !strings.Contains(strings.Join(d.frame(80, 24, now), "\n"), "sudo pending") {
		t.Fatal("header does not show pending sudo")
	}
	d.SetSudo(true)
	if !strings.Contains(strings.Join(d.frame(80, 24, now), "\n"), "sudo verified") {
		t.Fatal("header does not show verified sudo")
	}
}

func TestFrameShowsFailure(t *testing.T) {
	now := time.Unix(1000, 0)
	d := testDashboard([]JobSpec{{Label: "CARGO"}}, Options{}, now)
	d.Observe(runner.Event{Kind: runner.EventStart, Label: "CARGO"})
	d.Observe(runner.Event{Kind: runner.EventDone, Label: "CARGO", Result: &runner.Result{
		Label: "CARGO", ExitCode: 1, Succeeded: false, Duration: 32 * time.Second, Output: "error: boom",
	}})
	joined := strings.Join(d.frame(80, 24, now), "\n")
	if !strings.Contains(joined, "exit 1") || !strings.Contains(joined, "error: boom") {
		t.Fatalf("failure row missing:\n%s", joined)
	}
}

func TestFrameShowsSilenceNotice(t *testing.T) {
	now := time.Unix(1000, 0)
	d := testDashboard([]JobSpec{{Label: "RUST"}}, Options{}, now)
	d.Observe(runner.Event{Kind: runner.EventStart, Label: "RUST"})
	joined := strings.Join(d.frame(80, 24, now.Add(12*time.Second)), "\n")
	if !strings.Contains(joined, "⏸ 12s") {
		t.Fatalf("silence marker missing:\n%s", joined)
	}
}

func TestFrameCompactForTinyTerminal(t *testing.T) {
	now := time.Unix(1000, 0)
	d := testDashboard([]JobSpec{{Label: "BREW"}}, Options{}, now)
	lines := d.frame(80, 2, now)
	if len(lines) != 1 || !strings.Contains(lines[0], "update-all") {
		t.Fatalf("compact frame = %v", lines)
	}
}

func TestFrameRightAlignsMetadata(t *testing.T) {
	now := time.Unix(1000, 0)
	d := testDashboard([]JobSpec{{Label: "BREW"}}, Options{Workers: 6}, now)
	d.Observe(runner.Event{Kind: runner.EventStart, Label: "BREW"})
	d.Observe(runner.Event{Kind: runner.EventCommand, Label: "BREW", Text: "brew upgrade"})
	d.Observe(runner.Event{Kind: runner.EventProcess, Label: "BREW", PID: 8812})
	row := d.frame(80, 24, now.Add(34*time.Second))[1]
	if !strings.HasSuffix(row, "pid 8812 · ⏸ 34s") {
		t.Fatalf("metadata is not right-aligned:\n%q", row)
	}
	at := strings.Index(row, "pid 8812")
	if at < 2 || row[at-1] != ' ' || row[at-2] != ' ' {
		t.Fatalf("command and metadata are not separated by a gap:\n%q", row)
	}
	if width := ansi.StringWidth(row); width > 80 {
		t.Fatalf("row width = %d, want <= 80", width)
	}
}

func TestFrameLongCommandKeepsMetadata(t *testing.T) {
	now := time.Unix(1000, 0)
	command := "npm install --global @scope/some-really-long-package-name --greedy --no-audit --fund=false"
	d := testDashboard([]JobSpec{{Label: "NPM"}}, Options{Workers: 6}, now)
	d.Observe(runner.Event{Kind: runner.EventStart, Label: "NPM"})
	d.Observe(runner.Event{Kind: runner.EventCommand, Label: "NPM", Text: command})
	d.Observe(runner.Event{Kind: runner.EventProcess, Label: "NPM", PID: 12033})
	row := d.frame(80, 24, now.Add(34*time.Second))[1]
	if !strings.HasSuffix(row, "pid 12033 · ⏸ 34s") {
		t.Fatalf("metadata missing or not right-aligned:\n%q", row)
	}
	if !strings.Contains(row, "…") || !strings.Contains(row, "npm install") {
		t.Fatalf("command was not elided in place:\n%q", row)
	}
	if width := ansi.StringWidth(row); width > 80 {
		t.Fatalf("row width = %d, want <= 80", width)
	}
}

func TestFrameLinesFitEveryWidth(t *testing.T) {
	now := time.Unix(1000, 0)
	command := "npm install --global @scope/some-really-long-package-name --greedy --no-audit --fund=false"
	for _, width := range []int{40, 60, 80, 120} {
		d := testDashboard([]JobSpec{{Label: "NPM"}}, Options{Workers: 6}, now)
		d.Observe(runner.Event{Kind: runner.EventStart, Label: "NPM"})
		d.Observe(runner.Event{Kind: runner.EventCommand, Label: "NPM", Text: command})
		d.Observe(runner.Event{Kind: runner.EventLine, Label: "NPM", Text: strings.Repeat("x", 300)})
		d.Observe(runner.Event{Kind: runner.EventProcess, Label: "NPM", PID: 12033})
		for _, line := range d.frame(width, 24, now.Add(46*time.Second)) {
			if got := ansi.StringWidth(line); got > width {
				t.Fatalf("width %d: line is %d cells: %q", width, got, line)
			}
		}
	}
}

func TestFrameDropsMetadataBeforeCommand(t *testing.T) {
	now := time.Unix(1000, 0)
	command := "npm install --global @scope/some-really-long-package-name --greedy --no-audit --fund=false"
	d := testDashboard([]JobSpec{{Label: "NPM"}}, Options{Workers: 6}, now)
	d.Observe(runner.Event{Kind: runner.EventStart, Label: "NPM"})
	d.Observe(runner.Event{Kind: runner.EventCommand, Label: "NPM", Text: command})
	d.Observe(runner.Event{Kind: runner.EventProcess, Label: "NPM", PID: 12033})
	row := d.frame(40, 24, now.Add(46*time.Second))[1]
	if strings.Contains(row, "⏸") || strings.Contains(row, "pid ") {
		t.Fatalf("metadata should yield to the command at 40 columns:\n%q", row)
	}
	if !strings.Contains(row, "npm") {
		t.Fatalf("command missing at 40 columns:\n%q", row)
	}
}

func TestElideCommandKeepsHeadAndTail(t *testing.T) {
	command := "npm install --global @scope/some-really-long-package-name --greedy --no-audit --fund=false"
	got := elideCommand(command, 47)
	if width := ansi.StringWidth(got); width > 47 {
		t.Fatalf("elided width = %d, want <= 47", width)
	}
	if !strings.HasPrefix(got, "npm install") || !strings.HasSuffix(got, "--fund=false") || !strings.Contains(got, "…") {
		t.Fatalf("elided command = %q", got)
	}
}
