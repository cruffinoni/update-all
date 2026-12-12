package preflight

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/cruffinoni/update-all/internal/updater"
)

func updaterWith(label string, err error) updater.Updater {
	return updater.Updater{Label: label, Check: func(context.Context) error { return err }}
}

func TestSelectFastChecksStayQuiet(t *testing.T) {
	var out bytes.Buffer
	r := NewReporter(&out, true, false)
	r.threshold = time.Hour

	got := Select(t.Context(), []updater.Updater{
		updaterWith("NPM", nil),
		updaterWith("BREW", updater.ErrUnavailable),
	}, r)

	if len(got) != 1 || got[0].Label != "NPM" {
		t.Fatalf("available = %v, want [NPM]", got)
	}
	if out.Len() != 0 {
		t.Fatalf("fast checks produced output: %q", out.String())
	}
}

func TestSelectSlowChecksShowStatusAndSummary(t *testing.T) {
	var out bytes.Buffer
	r := NewReporter(&out, true, false)
	r.threshold = 0

	got := Select(t.Context(), []updater.Updater{
		updaterWith("NPM", nil),
		updaterWith("BREW", nil),
		updaterWith("PNPM", updater.ErrUnavailable),
	}, r)

	if len(got) != 2 {
		t.Fatalf("available = %v, want 2 entries", got)
	}
	text := out.String()
	if !strings.Contains(text, "checking npm") {
		t.Fatalf("status line missing: %q", text)
	}
	if !strings.Contains(text, "2 available · 1 skipped") {
		t.Fatalf("summary missing: %q", text)
	}
	if !strings.Contains(text, "\r\x1b[2K") {
		t.Fatalf("status line was not cleared: %q", text)
	}
}

func TestSelectWarnsAboutTimeout(t *testing.T) {
	var out bytes.Buffer
	r := NewReporter(&out, true, false)
	r.threshold = 0

	got := Select(t.Context(), []updater.Updater{
		updaterWith("NPM", context.DeadlineExceeded),
	}, r)

	if len(got) != 0 {
		t.Fatalf("available = %v, want none", got)
	}
	if text := out.String(); !strings.Contains(text, "npm availability check timed out — skipping") {
		t.Fatalf("timeout warning missing: %q", text)
	}
}

func TestSelectWarnsAboutProbeFailure(t *testing.T) {
	var out bytes.Buffer
	r := NewReporter(&out, true, false)
	r.threshold = 0

	Select(t.Context(), []updater.Updater{
		updaterWith("BREW", errors.New("bash exploded")),
	}, r)

	if text := out.String(); !strings.Contains(text, "brew availability check failed: bash exploded — skipping") {
		t.Fatalf("failure warning missing: %q", text)
	}
}

func TestSelectNonInteractiveOnlyWarns(t *testing.T) {
	var out bytes.Buffer
	r := NewReporter(&out, false, false)
	r.threshold = 0

	Select(t.Context(), []updater.Updater{
		updaterWith("NPM", context.DeadlineExceeded),
	}, r)

	text := out.String()
	if strings.Contains(text, "checking") || strings.Contains(text, "available ·") {
		t.Fatalf("non-interactive output rendered status: %q", text)
	}
	if !strings.Contains(text, "timed out") {
		t.Fatalf("non-interactive output lost warning: %q", text)
	}
}

func TestSelectStopsOnCancellation(t *testing.T) {
	var out bytes.Buffer
	r := NewReporter(&out, true, false)
	r.threshold = 0

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	got := Select(ctx, []updater.Updater{
		updaterWith("ONE", nil),
		{Label: "TWO", Check: func(context.Context) error {
			cancel()
			return context.Canceled
		}},
		{Label: "THREE", Check: func(context.Context) error {
			t.Error("checked an updater after cancellation")
			return nil
		}},
	}, r)

	if len(got) != 1 || got[0].Label != "ONE" {
		t.Fatalf("available = %v, want [ONE]", got)
	}
	if strings.Contains(out.String(), "available ·") {
		t.Fatalf("cancelled run printed a summary: %q", out.String())
	}
}
