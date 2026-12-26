// Package dashboard renders an inline, read-only progress view for update
// runs. It redraws a bounded block of terminal lines and never takes over the
// alternate screen or terminal input.
package dashboard

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/charmbracelet/x/ansi"
	"github.com/cruffinoni/update-all/internal/runner"
	"github.com/cruffinoni/update-all/internal/ui"
	"golang.org/x/sync/errgroup"
	"golang.org/x/term"
)

const (
	maxTail      = 5
	refresh      = 100 * time.Millisecond
	minCommand   = 16
	silenceAfter = 10 * time.Second
	dimCode      = ui.Dim
	redCode      = ui.Red
	greenCode    = ui.Green
	yellowCode   = ui.Yellow
	cyanCode     = ui.Cyan
)

var spinnerFrames = []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}

// JobSpec identifies one job shown in the dashboard. Label is the internal
// slug used by runner events; Name is displayed.
type JobSpec struct {
	Label       string
	Name        string
	Description string
}

// Options configures dashboard rendering and terminal access.
type Options struct {
	Out     io.Writer
	Color   bool
	Workers int
	OS      bool
	Sudo    bool
	Now     func() time.Time
	Size    func() (int, int)
}

type jobState uint8

const (
	stateQueued jobState = iota
	stateRunning
	stateDone
	stateFailed
	stateCancelled
)

type job struct {
	label       string
	description string
	state       jobState
	start       time.Time
	duration    time.Duration
	command     string
	pid         int
	lastOutput  time.Time
	tail        []string
	note        string
	exitCode    int
}

type row struct {
	job  *job
	tail int
}

// lines reports how many terminal lines the row needs.
func (r row) lines() int {
	count := 1
	if r.job.state == stateRunning {
		tail := len(r.job.tail)
		if tail > r.tail {
			tail = r.tail
		}
		count += tail
	}
	return count
}

// Dashboard renders job progress inline while updaters run.
type Dashboard struct {
	mu           sync.Mutex
	out          io.Writer
	color        bool
	workers      int
	os           bool
	sudoNeeded   bool
	sudoVerified bool
	now          func() time.Time
	size         func() (int, int)
	jobs         []*job
	index        map[string]*job
	startedAt    time.Time
	lastLines    int
	started      bool
	paused       bool
	stopped      bool
	done         <-chan struct{}
	cancel       context.CancelFunc
	group        errgroup.Group
}

// terminalSize returns the current stdout size, or a conventional fallback.
func terminalSize() (int, int) {
	width, height, err := term.GetSize(int(os.Stdout.Fd()))
	if err != nil || width <= 0 || height <= 0 {
		return 80, 24
	}
	return width, height
}

// formatClock renders a duration as mm:ss or h:mm:ss.
func formatClock(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	total := int(d.Seconds())
	hours := total / 3600
	minutes := (total % 3600) / 60
	seconds := total % 60
	if hours > 0 {
		return fmt.Sprintf("%d:%02d:%02d", hours, minutes, seconds)
	}
	return fmt.Sprintf("%02d:%02d", minutes, seconds)
}

// formatShort renders a duration for silence notices.
func formatShort(d time.Duration) string {
	if d < time.Minute {
		return fmt.Sprintf("%ds", int(d.Seconds()))
	}
	return fmt.Sprintf("%dm %ds", int(d.Minutes()), int(d.Seconds())%60)
}

// truncate cuts s to width display cells.
func truncate(s string, width int) string {
	if width <= 0 {
		return ""
	}
	return ansi.Truncate(s, width, "…")
}

// pad places right at the end of a width-wide line after left.
func pad(left, right string, width int) string {
	leftWidth := ansi.StringWidth(left)
	rightWidth := ansi.StringWidth(right)
	if leftWidth+rightWidth+1 > width {
		return truncate(left, width)
	}
	return left + strings.Repeat(" ", width-leftWidth-rightWidth) + right
}

// paint wraps s in code when color is enabled.
func paint(enabled bool, code, s string) string {
	return ui.Paint(enabled, code, s)
}

// spinner returns the current spinner frame.
func spinner(now time.Time) string {
	return spinnerFrames[int(now.UnixMilli()/100)%len(spinnerFrames)]
}

// sanitizeLine removes terminal control sequences and control characters.
func sanitizeLine(s string) string {
	s = ansi.Strip(s)
	s = strings.ReplaceAll(s, "\t", "    ")
	s = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, s)
	return strings.TrimRight(s, " ")
}

// sanitizeCommand collapses multiline Bash scripts into one display line and
// removes terminal control sequences so commands cannot break frame layout.
func sanitizeCommand(s string) string {
	s = ansi.Strip(s)
	s = strings.Map(func(r rune) rune {
		switch {
		case r == '\n' || r == '\r' || r == '\t':
			return ' '
		case r < 0x20 || r == 0x7f:
			return -1
		default:
			return r
		}
	}, s)
	return strings.Join(strings.Fields(s), " ")
}

// appendTail adds a sanitized line to a bounded rolling buffer.
func appendTail(tail []string, line string) []string {
	line = sanitizeLine(line)
	if line == "" {
		return tail
	}
	tail = append(tail, line)
	if len(tail) > maxTail {
		tail = tail[len(tail)-maxTail:]
	}
	return tail
}

// New builds a dashboard for specs with the given rendering options.
func New(specs []JobSpec, options Options) *Dashboard {
	if options.Out == nil {
		options.Out = os.Stdout
	}
	if options.Now == nil {
		options.Now = time.Now
	}
	if options.Size == nil {
		options.Size = terminalSize
	}
	d := &Dashboard{
		out:        options.Out,
		color:      options.Color,
		workers:    options.Workers,
		os:         options.OS,
		sudoNeeded: options.Sudo,
		now:        options.Now,
		size:       options.Size,
		index:      map[string]*job{},
		startedAt:  options.Now(),
	}
	for _, spec := range specs {
		name := spec.Name
		if name == "" {
			name = spec.Label
		}
		j := &job{label: name, description: spec.Description, state: stateQueued}
		d.jobs = append(d.jobs, j)
		d.index[spec.Label] = j
	}
	return d
}

// Supported reports whether the current terminal can host the inline
// dashboard.
func Supported() bool {
	if os.Getenv("CI") != "" || os.Getenv("TERM") == "dumb" {
		return false
	}
	if !term.IsTerminal(int(os.Stdin.Fd())) || !term.IsTerminal(int(os.Stdout.Fd())) {
		return false
	}
	width, height, err := term.GetSize(int(os.Stdout.Fd()))
	return err == nil && width > 0 && height > 0
}

// jobIcon returns the state glyph for j.
func (d *Dashboard) jobIcon(j *job, now time.Time) string {
	switch j.state {
	case stateRunning:
		return paint(d.color, cyanCode, spinner(now))
	case stateDone:
		return paint(d.color, greenCode, "✓")
	case stateFailed:
		return paint(d.color, redCode, "✗")
	case stateCancelled:
		return paint(d.color, yellowCode, "⊘")
	default:
		return paint(d.color, dimCode, "○")
	}
}

// jobClock returns the elapsed or final duration for j.
func (d *Dashboard) jobClock(j *job, now time.Time) string {
	switch j.state {
	case stateRunning:
		return formatClock(now.Sub(j.start))
	case stateDone, stateFailed, stateCancelled:
		return formatClock(j.duration)
	default:
		return "--:--"
	}
}

// statusText returns the command or result column for j.
func (d *Dashboard) statusText(j *job) string {
	switch j.state {
	case stateRunning:
		if j.command == "" {
			return "starting"
		}
		return j.command
	case stateDone:
		if j.note != "" {
			return j.note
		}
		return "done"
	case stateFailed:
		text := fmt.Sprintf("exit %d", j.exitCode)
		if j.note != "" {
			text += " · " + j.note
		}
		return text
	case stateCancelled:
		return "cancelled"
	default:
		return "queued"
	}
}

// quiet reports whether j has gone without output for the silence threshold.
func (j *job) quiet(now time.Time) bool {
	return !j.lastOutput.IsZero() && now.Sub(j.lastOutput) >= silenceAfter
}

// fits reports whether meta leaves at least minCommand cells for the command,
// including the two-cell gap that separates them.
func fits(avail int, meta string) bool {
	return avail-ansi.StringWidth(meta)-2 >= minCommand
}

// metaText returns the right-aligned metadata for j while it is silent. The
// pid is dropped before the quiet marker when the row is too narrow to keep
// both and still leave room for the command.
func (d *Dashboard) metaText(j *job, now time.Time, avail int) string {
	if j.state != stateRunning || !j.quiet(now) {
		return ""
	}
	marker := "⏸ " + formatShort(now.Sub(j.lastOutput))
	if j.pid > 0 && fits(avail, fmt.Sprintf("pid %d · %s", j.pid, marker)) {
		return fmt.Sprintf("pid %d · %s", j.pid, marker)
	}
	if fits(avail, marker) {
		return marker
	}
	return ""
}

// cutHead trims r to limit runes, preferring a word or path boundary.
func cutHead(r []rune, limit int) []rune {
	if limit >= len(r) {
		return r
	}
	for i := limit - 1; i >= limit/2; i-- {
		switch r[i] {
		case ' ':
			return r[:i]
		case '/', '@', '=':
			return r[:i+1]
		}
	}
	return r[:limit]
}

// cutTail trims r to limit runes from its end, preferring a word or path
// boundary so the visible suffix starts on a token.
func cutTail(r []rune, limit int) []rune {
	if limit >= len(r) {
		return r
	}
	start := len(r) - limit
	for i := start; i < start+limit/2; i++ {
		switch r[i] {
		case ' ':
			return r[i+1:]
		case '/', '@', '=':
			return r[i:]
		}
	}
	return r[start:]
}

// elideCommand shortens a command to width cells, keeping its head and tail so
// the binary and the trailing flags stay visible.
func elideCommand(s string, width int) string {
	if width <= 0 {
		return ""
	}
	runes := []rune(s)
	if len(runes) <= width {
		return s
	}
	if width < 24 {
		return ansi.Truncate(s, width, "…")
	}
	keep := width - 1
	head := strings.TrimRight(string(cutHead(runes, keep*3/5)), " ")
	tail := string(cutTail(runes, keep-len([]rune(head))))
	text := head + "…" + tail
	if ansi.StringWidth(text) > width {
		return ansi.Truncate(text, width, "…")
	}
	return text
}

// jobLineLocked renders the single-line header for j: fixed columns, command,
// then right-aligned metadata.
func (d *Dashboard) jobLineLocked(j *job, width int, now time.Time) string {
	left := fmt.Sprintf("%s %-10s %7s  ", d.jobIcon(j, now), j.label, d.jobClock(j, now))
	avail := width - ansi.StringWidth(left)
	meta := d.metaText(j, now, avail)
	commandWidth := avail
	if meta != "" {
		commandWidth = avail - ansi.StringWidth(meta) - 2
	}
	line := left + elideCommand(sanitizeCommand(d.statusText(j)), commandWidth)
	if meta == "" {
		return truncate(line, width)
	}
	return pad(line, paint(d.color, dimCode, meta), width)
}

// renderJobLocked renders j and up to tailLimit recent output lines.
func (d *Dashboard) renderJobLocked(j *job, tailLimit, width int, now time.Time) []string {
	lines := []string{d.jobLineLocked(j, width, now)}
	if j.state != stateRunning || tailLimit <= 0 {
		return lines
	}
	start := len(j.tail) - tailLimit
	if start < 0 {
		start = 0
	}
	for _, entry := range j.tail[start:] {
		tail := truncate("  └ "+entry, width)
		lines = append(lines, paint(d.color, dimCode, tail))
	}
	return lines
}

// countsLocked returns the number of jobs in each visible state.
func (d *Dashboard) countsLocked() (running, done, failed, queued, cancelled int) {
	for _, j := range d.jobs {
		switch j.state {
		case stateRunning:
			running++
		case stateDone:
			done++
		case stateFailed:
			failed++
		case stateCancelled:
			cancelled++
		default:
			queued++
		}
	}
	return
}

// headerLocked renders the title and elapsed line.
func (d *Dashboard) headerLocked(width int, now time.Time) string {
	left := fmt.Sprintf("update-all · %d workers", d.workers)
	if d.os {
		left += " · OS updates on"
	}
	if d.sudoNeeded {
		if d.sudoVerified {
			left += " · sudo verified"
		} else {
			left += " · sudo pending"
		}
	}
	return pad(left, formatClock(now.Sub(d.startedAt)), width)
}

// footerLocked renders the state counters and key hint.
func (d *Dashboard) footerLocked(width int) string {
	running, done, failed, queued, cancelled := d.countsLocked()
	counts := fmt.Sprintf("%d running · %d succeeded · %d failed", running, done, failed)
	if queued > 0 {
		counts += fmt.Sprintf(" · %d queued", queued)
	}
	if cancelled > 0 {
		counts += fmt.Sprintf(" · %d cancelled", cancelled)
	}
	if width < 60 {
		return truncate(counts, width)
	}
	return pad(counts, "Ctrl+C cancel", width)
}

// compactLocked renders the fallback line for very short terminals.
func (d *Dashboard) compactLocked(width int) string {
	running, done, failed, queued, cancelled := d.countsLocked()
	line := fmt.Sprintf("update-all · %d running · %d done · %d failed · %d queued · %d cancelled", running, done, failed, queued, cancelled)
	return truncate(line, width)
}

// filterRows keeps the rows accepted by keep.
func filterRows(rows []row, keep func(row) bool) []row {
	var out []row
	for _, r := range rows {
		if keep(r) {
			out = append(out, r)
		}
	}
	return out
}

// countRows reports the terminal lines required by rows.
func countRows(rows []row) int {
	total := 0
	for _, r := range rows {
		total += r.lines()
	}
	return total
}

// frameLocked builds the dashboard frame for the given dimensions and time.
func (d *Dashboard) frameLocked(width, height int, now time.Time) []string {
	if width < 1 {
		width = 1
	}
	if height < 1 {
		height = 1
	}
	if height <= 2 {
		return []string{d.compactLocked(width)}
	}
	header := d.headerLocked(width, now)
	footer := d.footerLocked(width)
	bodyHeight := height - 2
	rows := make([]row, 0, len(d.jobs))
	for _, j := range d.jobs {
		rows = append(rows, row{job: j, tail: maxTail})
	}
	total := countRows(rows)
	for total > bodyHeight {
		reduced := false
		for i := range rows {
			if rows[i].job.state == stateRunning && rows[i].tail > 0 {
				rows[i].tail--
				total--
				reduced = true
				if total <= bodyHeight {
					break
				}
			}
		}
		if !reduced {
			break
		}
	}
	if total > bodyHeight {
		rows = filterRows(rows, func(r row) bool { return r.job.state != stateQueued })
		total = countRows(rows)
	}
	if total > bodyHeight {
		rows = filterRows(rows, func(r row) bool { return r.job.state != stateDone })
		total = countRows(rows)
	}
	hidden := 0
	if total > bodyHeight {
		visible := make([]row, 0, bodyHeight)
		for _, r := range rows {
			if len(visible) < bodyHeight-1 {
				visible = append(visible, r)
			}
		}
		hidden = len(rows) - len(visible)
		rows = visible
	}
	lines := make([]string, 0, height)
	lines = append(lines, header)
	for _, r := range rows {
		lines = append(lines, d.renderJobLocked(r.job, r.tail, width, now)...)
	}
	if hidden > 0 {
		lines = append(lines, truncate(fmt.Sprintf("… +%d more jobs", hidden), width))
	}
	if len(lines) > height-1 {
		lines = lines[:height-1]
	}
	lines = append(lines, footer)
	if len(lines) > height {
		lines = lines[:height]
	}
	return lines
}

// frame returns a deterministic frame for tests and rendering.
func (d *Dashboard) frame(width, height int, now time.Time) []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.frameLocked(width, height, now)
}

// clearLocked erases the previously rendered block.
func (d *Dashboard) clearLocked() {
	if d.lastLines > 0 {
		fmt.Fprintf(d.out, "\x1b[%dA\r\x1b[J", d.lastLines)
		d.lastLines = 0
	}
}

// renderLocked draws a fresh frame.
func (d *Dashboard) renderLocked() {
	width, height := d.size()
	lines := d.frameLocked(width, height, d.now())
	d.clearLocked()
	for _, line := range lines {
		fmt.Fprintln(d.out, line)
	}
	d.lastLines = len(lines)
}

// render redraws when the dashboard is active.
func (d *Dashboard) render() {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.started || d.stopped || d.paused {
		return
	}
	d.renderLocked()
}

// loop redraws on a fixed tick until the dashboard stops.
func (d *Dashboard) loop() {
	ticker := time.NewTicker(refresh)
	defer ticker.Stop()
	for {
		select {
		case <-d.done:
			return
		case <-ticker.C:
			d.render()
		}
	}
}

// Start begins the inline render loop and hides the cursor.
func (d *Dashboard) Start() {
	d.mu.Lock()
	if d.started {
		d.mu.Unlock()
		return
	}
	d.started = true
	d.startedAt = d.now()
	stopCtx, cancel := context.WithCancel(context.Background())
	d.done = stopCtx.Done()
	d.cancel = cancel
	d.mu.Unlock()
	fmt.Fprint(d.out, "\x1b[?25l")
	d.group.Go(func() error {
		d.loop()
		return nil
	})
	d.render()
}

// Stop ends the render loop, clears the block, and restores the cursor.
func (d *Dashboard) Stop() {
	d.mu.Lock()
	if !d.started || d.stopped {
		d.mu.Unlock()
		return
	}
	d.stopped = true
	d.cancel()
	d.mu.Unlock()
	_ = d.group.Wait()
	d.mu.Lock()
	d.clearLocked()
	d.mu.Unlock()
	fmt.Fprint(d.out, "\x1b[?25h")
}

// Pause clears the block and releases the cursor for an external prompt.
func (d *Dashboard) Pause() {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.started || d.stopped || d.paused {
		return
	}
	d.paused = true
	d.clearLocked()
	fmt.Fprint(d.out, "\x1b[?25h")
}

// Resume redraws the block and hides the cursor again.
func (d *Dashboard) Resume() {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.started || d.stopped || !d.paused {
		return
	}
	d.paused = false
	fmt.Fprint(d.out, "\x1b[?25l")
	d.renderLocked()
}

// SetSudo records whether sudo authentication succeeded.
func (d *Dashboard) SetSudo(verified bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.sudoVerified = verified
}

// Finish marks queued jobs as cancelled when the run was interrupted.
func (d *Dashboard) Finish(cancelled bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !cancelled {
		return
	}
	for _, j := range d.jobs {
		if j.state == stateQueued {
			j.state = stateCancelled
		}
	}
}

// Observe applies a runner event to the matching job.
func (d *Dashboard) Observe(event runner.Event) {
	d.mu.Lock()
	defer d.mu.Unlock()
	j := d.index[event.Label]
	if j == nil {
		return
	}
	now := d.now()
	switch event.Kind {
	case runner.EventStart:
		j.state = stateRunning
		j.start = now
		j.lastOutput = now
		j.command = ""
		j.tail = nil
	case runner.EventCommand:
		j.command = event.Text
		j.lastOutput = now
	case runner.EventLine:
		j.tail = appendTail(j.tail, event.Text)
		j.lastOutput = now
	case runner.EventProcess:
		j.pid = event.PID
	case runner.EventDone:
		if event.Result == nil {
			return
		}
		j.duration = event.Result.Duration
		j.exitCode = event.Result.ExitCode
		j.note = event.Result.Note()
		switch {
		case event.Result.Cancelled:
			j.state = stateCancelled
		case event.Result.Succeeded:
			j.state = stateDone
		default:
			j.state = stateFailed
		}
	}
}
