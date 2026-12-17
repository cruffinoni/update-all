package selfupdate

import (
	"fmt"
	"io"

	"github.com/cruffinoni/goreleasekit/updater"
)

const (
	downloadPercentStep   = 10
	unknownSizeBucketSize = 1 << 20
	bytesPerKiB           = 1 << 10
	bytesPerMiB           = 1 << 20
	bytesPerGiB           = 1 << 30
	percentScale          = 100
)

type progressRenderer struct {
	out           io.Writer
	interactive   bool
	line          string
	shown         bool
	downloadSeen  bool
	downloadLevel int64
}

func newProgressRenderer(out io.Writer, interactive bool) *progressRenderer {
	return &progressRenderer{out: out, interactive: interactive, downloadLevel: -1}
}

func releaseTag(p updater.Progress) string {
	if p.Release.Tag == "" {
		return Binary
	}
	return p.Release.Tag
}

func downloadPercent(done, total int64) int {
	if total <= 0 || done <= 0 {
		return 0
	}
	if done >= total {
		return percentScale
	}
	return int(done * percentScale / total)
}

func formatBytes(count int64) string {
	if count < 0 {
		count = 0
	}
	switch {
	case count >= bytesPerGiB:
		return fmt.Sprintf("%.1f GiB", float64(count)/bytesPerGiB)
	case count >= bytesPerMiB:
		return fmt.Sprintf("%.1f MiB", float64(count)/bytesPerMiB)
	case count >= bytesPerKiB:
		return fmt.Sprintf("%.1f KiB", float64(count)/bytesPerKiB)
	default:
		return fmt.Sprintf("%d B", count)
	}
}

func downloadLine(p updater.Progress) string {
	detail := formatBytes(p.Done)
	if p.Total > 0 {
		detail = fmt.Sprintf("%d%%", downloadPercent(p.Done, p.Total))
	}
	return fmt.Sprintf("Downloading %s %s… %s", Binary, releaseTag(p), detail)
}

func plainDownloadLine(p updater.Progress) string {
	if p.Total > 0 {
		return downloadLine(p)
	}
	return fmt.Sprintf("Downloading %s %s…", Binary, releaseTag(p))
}

func stageLine(p updater.Progress) string {
	tag := releaseTag(p)
	switch p.Stage {
	case updater.StageResolve:
		return "Resolving latest release…"
	case updater.StageChecksums:
		return fmt.Sprintf("Fetching checksums for %s…", tag)
	case updater.StageVerify:
		return fmt.Sprintf("Verifying archive for %s…", tag)
	case updater.StageExtract:
		return fmt.Sprintf("Extracting binary for %s…", tag)
	case updater.StageReplace:
		return fmt.Sprintf("Replacing executable with %s…", tag)
	case updater.StageDone:
		return "Done"
	default:
		return ""
	}
}

func (r *progressRenderer) Close() {
	if !r.interactive || !r.shown {
		return
	}
	_, _ = fmt.Fprint(r.out, "\r\x1b[2K")
	r.shown = false
	r.line = ""
}

func (r *progressRenderer) resetDownload() {
	r.downloadSeen = false
	r.downloadLevel = -1
}

func (r *progressRenderer) draw(line string) {
	if line == r.line {
		return
	}
	if r.shown {
		_, _ = fmt.Fprint(r.out, "\r\x1b[2K")
	}
	_, _ = fmt.Fprint(r.out, "\r", line)
	r.line = line
	r.shown = true
}

func (r *progressRenderer) renderStage(line string) {
	if r.interactive {
		r.draw(line)
		return
	}
	_, _ = fmt.Fprintln(r.out, line)
}

func (r *progressRenderer) renderInteractiveDownload(p updater.Progress, line string) {
	if p.Total > 0 {
		r.draw(line)
		return
	}
	level := p.Done / unknownSizeBucketSize
	if r.downloadSeen && level == r.downloadLevel {
		return
	}
	r.downloadSeen = true
	r.downloadLevel = level
	r.draw(line)
}

func (r *progressRenderer) renderPlainDownload(p updater.Progress, line string) {
	if p.Total > 0 {
		level := int64(downloadPercent(p.Done, p.Total) / downloadPercentStep)
		if r.downloadSeen && level <= r.downloadLevel {
			return
		}
		r.downloadSeen = true
		r.downloadLevel = level
		_, _ = fmt.Fprintln(r.out, line)
		return
	}
	if r.downloadSeen {
		return
	}
	r.downloadSeen = true
	r.downloadLevel = 0
	_, _ = fmt.Fprintln(r.out, line)
}

func (r *progressRenderer) renderDownload(p updater.Progress) {
	if r.interactive {
		r.renderInteractiveDownload(p, downloadLine(p))
		return
	}
	r.renderPlainDownload(p, plainDownloadLine(p))
}

func (r *progressRenderer) Update(p updater.Progress) {
	if p.Stage == updater.StageDownload {
		r.renderDownload(p)
		return
	}
	line := stageLine(p)
	if line == "" {
		return
	}
	r.resetDownload()
	r.renderStage(line)
}
