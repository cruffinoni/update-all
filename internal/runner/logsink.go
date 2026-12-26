package runner

import (
	"fmt"
	"os"
	"sync"
)

// LogSink writes every command and output line to a plain-text log and
// forwards the same events to the next sink. Passwords are already redacted
// before events reach a sink, so the log never contains one.
type LogSink struct {
	mu    sync.Mutex
	file  *os.File
	inner Sink
}

// NewLogSink creates path, truncating any previous log, with owner-only
// permissions, and wraps inner.
func NewLogSink(path string, inner Sink) (*LogSink, error) {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open log file %q: %w", path, err)
	}
	return &LogSink{file: file, inner: inner}, nil
}

// Observe appends the event to the log, then forwards it to the next sink.
func (l *LogSink) Observe(event Event) {
	l.mu.Lock()
	if l.file != nil {
		label := displayName(event.Name, event.Label)
		switch event.Kind {
		case EventStart:
			fmt.Fprintf(l.file, "[%s] === start\n", label)
		case EventCommand:
			fmt.Fprintf(l.file, "[%s] $ %s\n", label, event.Text)
		case EventLine:
			fmt.Fprintf(l.file, "[%s] %s\n", label, event.Text)
		case EventDone:
			if event.Result != nil {
				state := "done"
				if event.Result.Cancelled {
					state = "cancelled"
				}
				fmt.Fprintf(l.file, "[%s] === %s exit=%d\n", label, state, event.Result.ExitCode)
			}
		}
	}
	l.mu.Unlock()
	if l.inner != nil {
		l.inner.Observe(event)
	}
}

// Close flushes and closes the log file. It is safe to call more than once.
func (l *LogSink) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.file == nil {
		return nil
	}
	err := l.file.Close()
	l.file = nil
	return err
}
