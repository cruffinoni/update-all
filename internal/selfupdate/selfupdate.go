// Package selfupdate checks GitHub Releases and replaces the running binary
// with a verified update.
package selfupdate

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/cruffinoni/goreleasekit/release"
	"github.com/cruffinoni/goreleasekit/semver"
	"github.com/cruffinoni/goreleasekit/updater"
	"github.com/cruffinoni/update-all/internal/terminal"
	"github.com/cruffinoni/update-all/internal/ui"
	"golang.org/x/term"
)

// Repo is the GitHub repository that publishes update-all releases.
const Repo = "cruffinoni/update-all"

// Binary is the released executable name.
const Binary = "update-all"

// DeclinedPath is the home-relative file that stores the last declined version.
const DeclinedPath = ".cache/update-all/declined-version"

// SkipEnv disables the interactive self-update prompt when set.
const SkipEnv = "UPDATE_ALL_NO_SELF_UPDATE"

// newUpdater is replaced by tests to point at a local release server and a
// temporary executable.
var newUpdater = func(opts ...updater.Option) (*updater.Updater, error) {
	repo, err := release.ParseRepository(Repo)
	if err != nil {
		return nil, err
	}
	base := []updater.Option{
		updater.WithHTTPClient(&http.Client{Timeout: 30 * time.Second}),
		updater.WithTimeout(2 * time.Minute),
	}
	return updater.New(repo, Binary, append(base, opts...)...)
}

var (
	interactive = IsInteractive
	prompt      = askTTY
)

// Version strips the leading v from a release tag.
func Version(tag string) string { return strings.TrimPrefix(tag, "v") }

// declinedPath returns the absolute path of the declined-version file.
func declinedPath() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, DeclinedPath)
}

// declinedVersion returns the stored declined version, or an empty string.
func declinedVersion() string {
	data, err := os.ReadFile(declinedPath())
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

// markDeclined atomically records version as declined.
func markDeclined(version string) error {
	path := declinedPath()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(version), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// MarkDeclined records a version the user declined to install.
func MarkDeclined(version string) error { return markDeclined(version) }

// IsInteractive reports whether stdin and stdout are both terminals.
func IsInteractive() bool {
	return term.IsTerminal(int(os.Stdin.Fd())) && term.IsTerminal(int(os.Stdout.Fd()))
}

// askTTY asks the user on the controlling terminal. It returns true for an
// empty answer, "y", or "yes".
func askTTY(ctx context.Context, latest, current string) (bool, error) {
	answer, err := terminal.ReadLine(ctx, fmt.Sprintf("[update-all] Version %s is available (current %s). Update now? [Y/n] ", latest, current), false)
	if err != nil {
		return false, err
	}
	answer = strings.TrimSpace(answer)
	return answer == "" || strings.EqualFold(answer, "y") || strings.EqualFold(answer, "yes"), nil
}

// AskUpdate checks GitHub for a newer release and prompts once per declined
// version. It reports whether the user accepted and which version they
// declined, if any.
func AskUpdate(ctx context.Context, current string) (bool, string) {
	if os.Getenv(SkipEnv) != "" || !interactive() {
		return false, ""
	}
	u, err := newUpdater()
	if err != nil {
		return false, ""
	}
	checkCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	result, err := u.Check(checkCtx, current)
	if err != nil || !result.UpdateAvailable {
		return false, ""
	}
	latest := Version(result.Latest.Tag)
	if declined := declinedVersion(); declined != "" {
		if parsed, err := semver.Parse(declined); err == nil && result.Latest.Version.Compare(parsed) <= 0 {
			return false, ""
		}
	}
	accepted, err := prompt(ctx, latest, current)
	if err != nil {
		return false, ""
	}
	if accepted {
		return true, ""
	}
	return false, latest
}

func update(ctx context.Context, current string, out io.Writer, interactive bool) (bool, error) {
	progress := newProgressRenderer(out, interactive)
	defer progress.Close()
	u, err := newUpdater(updater.WithProgress(progress.Update))
	if err != nil {
		return false, err
	}
	result, err := u.Update(ctx, updater.Request{Current: current})
	if err != nil {
		if errors.Is(err, updater.ErrInvalidCurrentVersion) {
			return false, fmt.Errorf("cannot self-update development build %q: install a released version from https://github.com/cruffinoni/update-all/releases/latest", current)
		}
		return false, err
	}
	return result.Updated, nil
}

// Update downloads, verifies, and installs the latest release over the running
// executable. It reports whether the executable was replaced and renders
// line-oriented progress when plain is set.
func Update(ctx context.Context, current string, plain bool) (bool, error) {
	return update(ctx, current, os.Stderr, !plain && ui.Interactive(os.Stderr))
}
