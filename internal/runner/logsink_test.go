package runner

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLogSinkWritesAndForwards(t *testing.T) {
	var forwarded []Event
	inner := SinkFunc(func(event Event) { forwarded = append(forwarded, event) })
	path := filepath.Join(t.TempDir(), "run.log")

	sink, err := NewLogSink(path, inner)
	if err != nil {
		t.Fatalf("NewLogSink() = %v", err)
	}
	sink.Observe(Event{Kind: EventStart, Label: "BREW"})
	sink.Observe(Event{Kind: EventCommand, Label: "BREW", Text: "brew update"})
	sink.Observe(Event{Kind: EventLine, Label: "BREW", Text: "already up-to-date"})
	sink.Observe(Event{Kind: EventDone, Label: "BREW", Result: &Result{ExitCode: 0}})
	if err := sink.Close(); err != nil {
		t.Fatalf("Close() = %v", err)
	}
	if err := sink.Close(); err != nil {
		t.Fatalf("second Close() = %v", err)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"[BREW] === start",
		"[BREW] $ brew update",
		"[BREW] already up-to-date",
		"[BREW] === done exit=0",
	} {
		if !strings.Contains(string(data), want) {
			t.Fatalf("log missing %q:\n%s", want, data)
		}
	}
	if len(forwarded) != 4 {
		t.Fatalf("forwarded %d events, want 4", len(forwarded))
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("log mode = %o, want 600", perm)
	}
}

func TestNewLogSinkFailsOnUnwritablePath(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing", "run.log")
	if _, err := NewLogSink(path, nil); err == nil {
		t.Fatal("NewLogSink() succeeded on an unwritable path")
	}
}
