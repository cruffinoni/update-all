package selfupdate

import (
	"bytes"
	"strings"
	"testing"

	"github.com/cruffinoni/goreleasekit/release"
	"github.com/cruffinoni/goreleasekit/updater"
)

func progressRelease() release.Release {
	return release.Release{Tag: "v3.0.1"}
}

func TestProgressRendererPlainStages(t *testing.T) {
	var out bytes.Buffer
	renderer := newProgressRenderer(&out, false)
	rel := progressRelease()
	stages := []updater.Progress{
		{Stage: updater.StageResolve},
		{Stage: updater.StageChecksums, Release: rel},
		{Stage: updater.StageVerify, Release: rel},
		{Stage: updater.StageExtract, Release: rel},
		{Stage: updater.StageReplace, Release: rel},
		{Stage: updater.StageDone, Release: rel},
	}
	for _, progress := range stages {
		renderer.Update(progress)
	}
	renderer.Close()

	want := strings.Join([]string{
		"Resolving latest release…",
		"Fetching checksums for v3.0.1…",
		"Verifying archive for v3.0.1…",
		"Extracting binary for v3.0.1…",
		"Replacing executable with v3.0.1…",
		"Done",
		"",
	}, "\n")
	if out.String() != want {
		t.Fatalf("plain stage output = %q, want %q", out.String(), want)
	}
}

func TestProgressRendererPlainDownloadPercent(t *testing.T) {
	var out bytes.Buffer
	renderer := newProgressRenderer(&out, false)
	rel := progressRelease()
	events := []int64{50, 150, 180, 500, 1500}
	for _, done := range events {
		renderer.Update(updater.Progress{Stage: updater.StageDownload, Release: rel, Done: done, Total: 1000})
	}
	renderer.Close()

	want := strings.Join([]string{
		"Downloading update-all v3.0.1… 5%",
		"Downloading update-all v3.0.1… 15%",
		"Downloading update-all v3.0.1… 50%",
		"Downloading update-all v3.0.1… 100%",
		"",
	}, "\n")
	if out.String() != want {
		t.Fatalf("plain download output = %q, want %q", out.String(), want)
	}
}

func TestProgressRendererPlainDownloadUnknownSize(t *testing.T) {
	var out bytes.Buffer
	renderer := newProgressRenderer(&out, false)
	rel := progressRelease()
	for _, done := range []int64{512, 4096, 1 << 20} {
		renderer.Update(updater.Progress{Stage: updater.StageDownload, Release: rel, Done: done, Total: -1})
	}
	renderer.Close()

	got := out.String()
	if got != "Downloading update-all v3.0.1…\n" {
		t.Fatalf("unknown-size output = %q, want indeterminate download line", got)
	}
}

func TestProgressRendererInteractiveClearsLine(t *testing.T) {
	var out bytes.Buffer
	renderer := newProgressRenderer(&out, true)
	rel := progressRelease()
	renderer.Update(updater.Progress{Stage: updater.StageResolve})
	renderer.Update(updater.Progress{Stage: updater.StageDownload, Release: rel, Done: 42, Total: 100})
	renderer.Close()

	got := out.String()
	if !strings.Contains(got, "\rResolving latest release…") {
		t.Fatalf("interactive output missing resolve stage: %q", got)
	}
	if !strings.Contains(got, "\rDownloading update-all v3.0.1… 42%") {
		t.Fatalf("interactive output missing download percentage: %q", got)
	}
	if !strings.HasSuffix(got, "\r\x1b[2K") {
		t.Fatalf("interactive output does not clear the line: %q", got)
	}
	if strings.Contains(got, "\n") {
		t.Fatalf("interactive output contains a newline: %q", got)
	}
}

func TestProgressRendererInteractiveUnknownSizeThrottles(t *testing.T) {
	var out bytes.Buffer
	renderer := newProgressRenderer(&out, true)
	rel := progressRelease()
	renderer.Update(updater.Progress{Stage: updater.StageDownload, Release: rel, Done: 10, Total: -1})
	renderer.Update(updater.Progress{Stage: updater.StageDownload, Release: rel, Done: 20, Total: -1})
	renderer.Update(updater.Progress{Stage: updater.StageDownload, Release: rel, Done: 1 << 20, Total: -1})
	renderer.Close()

	got := out.String()
	if strings.Contains(got, "%") {
		t.Fatalf("unknown-size output contains a percentage: %q", got)
	}
	if strings.Count(got, "Downloading update-all v3.0.1…") != 2 {
		t.Fatalf("interactive unknown-size redraw count = %d, want 2: %q", strings.Count(got, "Downloading update-all v3.0.1…"), got)
	}
}

func TestDownloadLineAndPercentEdges(t *testing.T) {
	rel := progressRelease()
	tests := []struct {
		name    string
		done    int64
		total   int64
		percent int
		line    string
	}{
		{"zero total", 10, 0, 0, "Downloading update-all v3.0.1… 10 B"},
		{"negative total", 1536, -1, 0, "Downloading update-all v3.0.1… 1.5 KiB"},
		{"negative done unknown", -5, -1, 0, "Downloading update-all v3.0.1… 0 B"},
		{"zero done known", 0, 100, 0, "Downloading update-all v3.0.1… 0%"},
		{"half", 50, 100, 50, "Downloading update-all v3.0.1… 50%"},
		{"over total", 150, 100, 100, "Downloading update-all v3.0.1… 100%"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := downloadPercent(tt.done, tt.total); got != tt.percent {
				t.Fatalf("downloadPercent(%d, %d) = %d, want %d", tt.done, tt.total, got, tt.percent)
			}
			progress := updater.Progress{Stage: updater.StageDownload, Release: rel, Done: tt.done, Total: tt.total}
			if got := downloadLine(progress); got != tt.line {
				t.Fatalf("downloadLine() = %q, want %q", got, tt.line)
			}
		})
	}
}
