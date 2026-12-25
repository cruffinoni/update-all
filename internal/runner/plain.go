package runner

import (
	"fmt"
	"io"
	"sync"
)

// PlainSink prints runner events as line-oriented output. Parallel jobs are
// prefixed with their label so concurrent output stays attributable.
type PlainSink struct {
	mu       sync.Mutex
	out      io.Writer
	parallel map[string]bool
}

// NewPlainSink builds a line-oriented sink writing to out.
func NewPlainSink(out io.Writer) *PlainSink {
	return &PlainSink{out: out, parallel: map[string]bool{}}
}

// SetParallel marks the labels whose output should carry a label prefix.
func (p *PlainSink) SetParallel(labels []string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, label := range labels {
		p.parallel[label] = true
	}
}

// Observe prints command and output events, ignoring lifecycle events.
func (p *PlainSink) Observe(event Event) {
	var line string
	switch event.Kind {
	case EventCommand:
		line = "$ " + event.Text
	case EventLine:
		line = event.Text
	default:
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.parallel[event.Label] {
		line = fmt.Sprintf("[%s] %s", displayName(event.Name, event.Label), line)
	}
	fmt.Fprintln(p.out, line)
}
