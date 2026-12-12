// Package preflight selects the updaters whose tools are installed before a
// run, reporting progress for checks that take longer than a short threshold.
package preflight

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/cruffinoni/update-all/internal/ui"
	"github.com/cruffinoni/update-all/internal/updater"
	"golang.org/x/sync/errgroup"
)

const (
	// defaultThreshold is how long checks run before a status line appears.
	defaultThreshold = 250 * time.Millisecond
	// tickInterval is how often a visible status line refreshes its elapsed time.
	tickInterval = 100 * time.Millisecond
)

// Reporter renders a transient status line for slow availability checks and
// keeps warnings above it. Warnings are always printed; the status line and the
// summary are only rendered for interactive output.
type Reporter struct {
	out         io.Writer
	interactive bool
	color       bool
	threshold   time.Duration
	now         func() time.Time

	mu      sync.Mutex
	start   time.Time
	total   int
	done    int
	label   string
	shown   bool
	ever    bool
	last    string
	stopped bool
	stop    chan struct{}
	group   *errgroup.Group
}

// NewReporter returns a reporter writing to out. interactive enables the
// transient line and the final summary; color styles the icons.
func NewReporter(out io.Writer, interactive, color bool) *Reporter {
	return &Reporter{out: out, interactive: interactive, color: color, threshold: defaultThreshold, now: time.Now}
}

// lineLocked formats the current status line.
func (r *Reporter) lineLocked() string {
	current := r.done + 1
	if current > r.total {
		current = r.total
	}
	elapsed := r.now().Sub(r.start).Truncate(time.Second)
	return fmt.Sprintf("update-all · checking %s (%d/%d) · %s", strings.ToLower(r.label), current, r.total, elapsed)
}

// renderLocked redraws the transient line if the phase is slow enough.
func (r *Reporter) renderLocked() {
	if !r.interactive || r.stopped || r.label == "" {
		return
	}
	if r.now().Sub(r.start) < r.threshold {
		return
	}
	line := r.lineLocked()
	if line == r.last {
		return
	}
	if r.shown {
		fmt.Fprint(r.out, "\r\x1b[2K")
	}
	fmt.Fprint(r.out, "\r", line)
	r.shown, r.ever, r.last = true, true, line
}

// clearLocked erases the transient line, if one is visible.
func (r *Reporter) clearLocked() {
	if !r.shown {
		return
	}
	fmt.Fprint(r.out, "\r\x1b[2K")
	r.shown = false
	r.last = ""
}

// render redraws the transient line while the phase is running.
func (r *Reporter) render() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.renderLocked()
}

// Begin starts a reporting phase covering total checks.
func (r *Reporter) Begin(total int) {
	r.mu.Lock()
	r.start = r.now()
	r.total = total
	r.done = 0
	r.label = ""
	r.shown, r.ever, r.last = false, false, ""
	r.stopped = false
	r.stop = make(chan struct{})
	r.group = &errgroup.Group{}
	stop, group := r.stop, r.group
	r.mu.Unlock()

	group.Go(func() error {
		ticker := time.NewTicker(tickInterval)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return nil
			case <-ticker.C:
				r.render()
			}
		}
	})
}

// Checking records the updater currently being probed.
func (r *Reporter) Checking(label string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.label = label
	r.renderLocked()
}

// Done records that the current check finished.
func (r *Reporter) Done() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.done < r.total {
		r.done++
	}
}

// Warn prints a persistent warning line above the status line.
func (r *Reporter) Warn(format string, args ...any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.clearLocked()
	icon := "⚠"
	if r.color {
		icon = ui.Paint(true, ui.Yellow, icon)
	}
	fmt.Fprintf(r.out, "%s %s\n", icon, fmt.Sprintf(format, args...))
}

// End stops the reporting phase and removes the transient line.
func (r *Reporter) End() {
	r.mu.Lock()
	if r.stopped {
		r.mu.Unlock()
		return
	}
	r.stopped = true
	stop, group := r.stop, r.group
	r.mu.Unlock()

	if stop != nil {
		close(stop)
	}
	if group != nil {
		_ = group.Wait()
	}

	r.mu.Lock()
	r.clearLocked()
	r.mu.Unlock()
}

// Summary reports how many tools were available. It only renders when the
// status line was shown during this phase.
func (r *Reporter) Summary(available int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.ever {
		return
	}
	r.clearLocked()
	skipped := r.total - available
	icon := "✓"
	if r.color {
		icon = ui.Paint(true, ui.Green, icon)
	}
	fmt.Fprintf(r.out, "%s %d available · %d skipped\n", icon, available, skipped)
}

// Select returns the updaters whose availability check succeeds. Warnings for
// timeouts and failed probes are reported through reporter.
func Select(ctx context.Context, candidates []updater.Updater, reporter *Reporter) []updater.Updater {
	available := make([]updater.Updater, 0, len(candidates))
	reporter.Begin(len(candidates))
	for _, u := range candidates {
		if ctx.Err() != nil {
			break
		}
		if u.Check == nil {
			available = append(available, u)
			continue
		}
		reporter.Checking(u.Label)
		err := u.Check(ctx)
		reporter.Done()
		if ctx.Err() != nil {
			break
		}
		switch {
		case err == nil:
			available = append(available, u)
		case errors.Is(err, updater.ErrUnavailable):
			// Not installed; the dashboard simply omits it.
		case errors.Is(err, context.DeadlineExceeded):
			reporter.Warn("%s availability check timed out — skipping", strings.ToLower(u.Label))
		case errors.Is(err, context.Canceled):
			// Cancellation is reported by the caller.
		default:
			reporter.Warn("%s availability check failed: %v — skipping", strings.ToLower(u.Label), err)
		}
	}
	complete := ctx.Err() == nil
	reporter.End()
	if complete {
		reporter.Summary(len(available))
	}
	return available
}
