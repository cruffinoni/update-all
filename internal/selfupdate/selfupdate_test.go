package selfupdate

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cruffinoni/goreleasekit/release"
	"github.com/cruffinoni/goreleasekit/semver"
	"github.com/cruffinoni/goreleasekit/updater"
)

func mustVersion(t *testing.T, value string) semver.Version {
	t.Helper()
	version, err := semver.Parse(value)
	if err != nil {
		t.Fatal(err)
	}
	return version
}

func testArchive(t *testing.T, platform release.Platform, content string) ([]byte, string) {
	t.Helper()
	var archive bytes.Buffer
	gzipWriter := gzip.NewWriter(&archive)
	tarWriter := tar.NewWriter(gzipWriter)
	data := []byte(content)
	if err := tarWriter.WriteHeader(&tar.Header{
		Name:     platform.Executable(Binary),
		Mode:     0o755,
		Size:     int64(len(data)),
		Typeflag: tar.TypeReg,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := tarWriter.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := tarWriter.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gzipWriter.Close(); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(archive.Bytes())
	return archive.Bytes(), hex.EncodeToString(sum[:])
}

func releaseServer(t *testing.T, tag, archiveName string, archive []byte, checksum string) *httptest.Server {
	t.Helper()
	prefix := "/" + Repo
	mux := http.NewServeMux()
	mux.HandleFunc(prefix+"/releases/latest", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", prefix+"/releases/tag/"+tag)
		w.WriteHeader(http.StatusFound)
	})
	mux.HandleFunc(prefix+"/releases/download/"+tag+"/checksums.txt", func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprintf(w, "%s  %s\n", checksum, archiveName)
	})
	mux.HandleFunc(prefix+"/releases/download/"+tag+"/"+archiveName, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(archive)
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return server
}

func newTestUpdater(t *testing.T, server *httptest.Server, executable string, platform release.Platform, opts ...updater.Option) *updater.Updater {
	t.Helper()
	repo, err := release.ParseRepository(Repo)
	if err != nil {
		t.Fatal(err)
	}
	options := []updater.Option{
		updater.WithBaseURL(server.URL),
		updater.WithHTTPClient(server.Client()),
		updater.WithExecutable(executable),
		updater.WithPlatform(platform),
	}
	options = append(options, opts...)
	u, err := updater.New(repo, Binary, options...)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func useUpdaterFactory(t *testing.T, factory func(...updater.Option) (*updater.Updater, error)) {
	t.Helper()
	previous := newUpdater
	newUpdater = factory
	t.Cleanup(func() { newUpdater = previous })
}

func useUpdater(t *testing.T, u *updater.Updater) {
	t.Helper()
	useUpdaterFactory(t, func(...updater.Option) (*updater.Updater, error) {
		return u, nil
	})
}

func interactiveForTest(t *testing.T) {
	t.Helper()
	previous := interactive
	interactive = func() bool { return true }
	t.Cleanup(func() { interactive = previous })
}

func usePrompt(t *testing.T, fn func(context.Context, string, string) (bool, error)) {
	t.Helper()
	previous := prompt
	prompt = fn
	t.Cleanup(func() { prompt = previous })
}

func writeExecutable(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), Binary)
	if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestUpdateReplacesExecutable(t *testing.T) {
	platform := release.CurrentPlatform()
	executable := writeExecutable(t, "old")
	version := mustVersion(t, "3.0.1")
	archiveName, err := release.ArchiveName(Binary, version, platform)
	if err != nil {
		t.Fatal(err)
	}
	archive, sum := testArchive(t, platform, "new")
	server := releaseServer(t, "v3.0.1", archiveName, archive, sum)
	useUpdater(t, newTestUpdater(t, server, executable, platform))

	updated, err := Update(t.Context(), "3.0.0", false)
	if err != nil {
		t.Fatal(err)
	}
	if !updated {
		t.Fatal("Update() reported no update for 3.0.0")
	}
	content, err := os.ReadFile(executable)
	if err != nil {
		t.Fatal(err)
	}
	if string(content) != "new" {
		t.Fatalf("executable content = %q, want new", content)
	}

	updated, err = Update(t.Context(), "3.0.1", false)
	if err != nil {
		t.Fatal(err)
	}
	if updated {
		t.Fatal("Update() replaced an already-current executable")
	}
}

func TestUpdateReportsProgress(t *testing.T) {
	platform := release.CurrentPlatform()
	executable := writeExecutable(t, "old")
	version := mustVersion(t, "3.0.1")
	archiveName, err := release.ArchiveName(Binary, version, platform)
	if err != nil {
		t.Fatal(err)
	}
	archive, sum := testArchive(t, platform, "new")
	server := releaseServer(t, "v3.0.1", archiveName, archive, sum)
	useUpdaterFactory(t, func(opts ...updater.Option) (*updater.Updater, error) {
		return newTestUpdater(t, server, executable, platform, opts...), nil
	})

	var out bytes.Buffer
	updated, err := update(t.Context(), "3.0.0", &out, false)
	if err != nil {
		t.Fatal(err)
	}
	if !updated {
		t.Fatal("update() reported no update for 3.0.0")
	}
	text := out.String()
	if strings.Contains(text, "\r") || strings.Contains(text, "\x1b") {
		t.Fatalf("plain progress contains terminal controls: %q", text)
	}
	for _, want := range []string{
		"Resolving latest release…",
		"Fetching checksums for v3.0.1…",
		"Downloading update-all v3.0.1… 100%",
		"Verifying archive for v3.0.1…",
		"Extracting binary for v3.0.1…",
		"Replacing executable with v3.0.1…",
		"Done",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("plain progress missing %q:\n%s", want, text)
		}
	}
}

func TestUpdateWritesProgressToStderr(t *testing.T) {
	platform := release.CurrentPlatform()
	executable := writeExecutable(t, "old")
	version := mustVersion(t, "3.0.1")
	archiveName, err := release.ArchiveName(Binary, version, platform)
	if err != nil {
		t.Fatal(err)
	}
	archive, sum := testArchive(t, platform, "new")
	server := releaseServer(t, "v3.0.1", archiveName, archive, sum)
	useUpdaterFactory(t, func(opts ...updater.Option) (*updater.Updater, error) {
		return newTestUpdater(t, server, executable, platform, opts...), nil
	})

	stderrReader, stderrWriter, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	stdoutReader, stdoutWriter, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	previousStderr, previousStdout := os.Stderr, os.Stdout
	os.Stderr, os.Stdout = stderrWriter, stdoutWriter
	t.Cleanup(func() {
		os.Stderr, os.Stdout = previousStderr, previousStdout
		_ = stderrReader.Close()
		_ = stderrWriter.Close()
		_ = stdoutReader.Close()
		_ = stdoutWriter.Close()
	})
	updated, updateErr := Update(t.Context(), "3.0.0", true)
	os.Stderr, os.Stdout = previousStderr, previousStdout
	if closeErr := stderrWriter.Close(); closeErr != nil {
		t.Fatal(closeErr)
	}
	if closeErr := stdoutWriter.Close(); closeErr != nil {
		t.Fatal(closeErr)
	}
	if updateErr != nil {
		t.Fatal(updateErr)
	}
	if !updated {
		t.Fatal("Update() reported no update for 3.0.0")
	}
	stderrOutput, readErr := io.ReadAll(stderrReader)
	if readErr != nil {
		t.Fatal(readErr)
	}
	stdoutOutput, readErr := io.ReadAll(stdoutReader)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if len(stdoutOutput) != 0 {
		t.Fatalf("Update() wrote to stdout: %q", stdoutOutput)
	}
	text := string(stderrOutput)
	if strings.Contains(text, "\r") || strings.Contains(text, "\x1b") {
		t.Fatalf("plain progress contains terminal controls: %q", text)
	}
	if !strings.Contains(text, "Downloading update-all v3.0.1… 100%") {
		t.Fatalf("stderr progress missing download percentage: %q", text)
	}
}

func TestUpdateInteractiveProgressClearsLineOnError(t *testing.T) {
	platform := release.CurrentPlatform()
	executable := writeExecutable(t, "old")
	version := mustVersion(t, "3.0.1")
	archiveName, err := release.ArchiveName(Binary, version, platform)
	if err != nil {
		t.Fatal(err)
	}
	archive, _ := testArchive(t, platform, "new")
	server := releaseServer(t, "v3.0.1", archiveName, archive, strings.Repeat("0", 64))
	useUpdaterFactory(t, func(opts ...updater.Option) (*updater.Updater, error) {
		return newTestUpdater(t, server, executable, platform, opts...), nil
	})

	var out bytes.Buffer
	_, err = update(t.Context(), "3.0.0", &out, true)
	if err == nil {
		t.Fatal("update() succeeded despite checksum mismatch")
	}
	text := out.String()
	if !strings.Contains(text, "\rDownloading update-all v3.0.1… 100%") {
		t.Fatalf("interactive progress missing download line: %q", text)
	}
	if strings.Contains(text, "\n") {
		t.Fatalf("interactive progress contains a newline: %q", text)
	}
	if !strings.HasSuffix(text, "\r\x1b[2K") {
		t.Fatalf("interactive progress was not cleared on error: %q", text)
	}
}

func TestUpdateRejectsChecksumMismatch(t *testing.T) {
	platform := release.CurrentPlatform()
	executable := writeExecutable(t, "old")
	version := mustVersion(t, "3.0.1")
	archiveName, err := release.ArchiveName(Binary, version, platform)
	if err != nil {
		t.Fatal(err)
	}
	archive, _ := testArchive(t, platform, "new")
	server := releaseServer(t, "v3.0.1", archiveName, archive, strings.Repeat("0", 64))
	useUpdater(t, newTestUpdater(t, server, executable, platform))

	_, err = Update(t.Context(), "3.0.0", false)
	if err == nil || !strings.Contains(err.Error(), "checksum") {
		t.Fatalf("Update() error = %v, want checksum failure", err)
	}
	content, readErr := os.ReadFile(executable)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if string(content) != "old" {
		t.Fatalf("executable content = %q, want old", content)
	}
}

func TestUpdateNoRelease(t *testing.T) {
	platform := release.CurrentPlatform()
	executable := writeExecutable(t, "old")
	server := httptest.NewServer(http.HandlerFunc(http.NotFound))
	t.Cleanup(server.Close)
	useUpdater(t, newTestUpdater(t, server, executable, platform))

	_, err := Update(t.Context(), "3.0.0", false)
	if !errors.Is(err, release.ErrNoRelease) {
		t.Fatalf("Update() error = %v, want release.ErrNoRelease", err)
	}
}

func TestUpdateRejectsArchiveDownloadFailure(t *testing.T) {
	platform := release.CurrentPlatform()
	executable := writeExecutable(t, "old")
	version := mustVersion(t, "3.0.1")
	archiveName, err := release.ArchiveName(Binary, version, platform)
	if err != nil {
		t.Fatal(err)
	}
	_, sum := testArchive(t, platform, "new")
	prefix := "/" + Repo
	mux := http.NewServeMux()
	mux.HandleFunc(prefix+"/releases/latest", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", prefix+"/releases/tag/v3.0.1")
		w.WriteHeader(http.StatusFound)
	})
	mux.HandleFunc(prefix+"/releases/download/v3.0.1/checksums.txt", func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprintf(w, "%s  %s\n", sum, archiveName)
	})
	mux.HandleFunc(prefix+"/releases/download/v3.0.1/"+archiveName, func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	useUpdater(t, newTestUpdater(t, server, executable, platform))

	_, err = Update(t.Context(), "3.0.0", false)
	if err == nil || !strings.Contains(err.Error(), "500") {
		t.Fatalf("Update() error = %v, want a download failure", err)
	}
	content, readErr := os.ReadFile(executable)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if string(content) != "old" {
		t.Fatalf("executable content = %q, want old", content)
	}
}

func TestUpdateDevelopmentBuild(t *testing.T) {
	platform := release.CurrentPlatform()
	executable := writeExecutable(t, "old")
	server := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(server.Close)
	useUpdater(t, newTestUpdater(t, server, executable, platform))

	_, err := Update(t.Context(), "dev", false)
	if err == nil || !strings.Contains(err.Error(), "development build") {
		t.Fatalf("Update() error = %v, want development-build guidance", err)
	}
}

func TestAskUpdateAccepts(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	interactiveForTest(t)
	usePrompt(t, func(_ context.Context, latest, current string) (bool, error) {
		if latest != "3.0.1" || current != "3.0.0" {
			t.Fatalf("prompt(%q, %q)", latest, current)
		}
		return true, nil
	})
	platform := release.CurrentPlatform()
	executable := writeExecutable(t, "old")
	server := releaseServer(t, "v3.0.1", "update-all_3.0.1_"+platform.OS+"_"+platform.Arch+".tar.gz", nil, "")
	useUpdater(t, newTestUpdater(t, server, executable, platform))

	accepted, declined := AskUpdate(t.Context(), "3.0.0")
	if !accepted || declined != "" {
		t.Fatalf("AskUpdate() = (%v, %q), want (true, \"\")", accepted, declined)
	}
}

func TestAskUpdateDeclines(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	interactiveForTest(t)
	usePrompt(t, func(context.Context, string, string) (bool, error) { return false, nil })
	platform := release.CurrentPlatform()
	executable := writeExecutable(t, "old")
	server := releaseServer(t, "v3.0.1", "update-all_3.0.1_"+platform.OS+"_"+platform.Arch+".tar.gz", nil, "")
	useUpdater(t, newTestUpdater(t, server, executable, platform))

	accepted, declined := AskUpdate(t.Context(), "3.0.0")
	if accepted || declined != "3.0.1" {
		t.Fatalf("AskUpdate() = (%v, %q), want (false, \"3.0.1\")", accepted, declined)
	}
}

func TestAskUpdateSuppressesDeclinedVersion(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	interactiveForTest(t)
	usePrompt(t, func(context.Context, string, string) (bool, error) {
		t.Fatal("prompt called for a declined version")
		return false, nil
	})
	if err := MarkDeclined("3.0.1"); err != nil {
		t.Fatal(err)
	}
	platform := release.CurrentPlatform()
	executable := writeExecutable(t, "old")
	server := releaseServer(t, "v3.0.1", "update-all_3.0.1_"+platform.OS+"_"+platform.Arch+".tar.gz", nil, "")
	useUpdater(t, newTestUpdater(t, server, executable, platform))

	accepted, declined := AskUpdate(t.Context(), "3.0.0")
	if accepted || declined != "" {
		t.Fatalf("AskUpdate() = (%v, %q), want (false, \"\")", accepted, declined)
	}
}

func TestAskUpdateSuppressedByEnvironment(t *testing.T) {
	t.Setenv(SkipEnv, "1")
	usePrompt(t, func(context.Context, string, string) (bool, error) {
		t.Fatal("prompt called with SkipEnv set")
		return false, nil
	})

	accepted, declined := AskUpdate(t.Context(), "3.0.0")
	if accepted || declined != "" {
		t.Fatalf("AskUpdate() = (%v, %q), want (false, \"\")", accepted, declined)
	}
}

func TestMarkDeclinedRoundTrip(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	if got := declinedVersion(); got != "" {
		t.Fatalf("declinedVersion() before write = %q", got)
	}
	if err := MarkDeclined("3.1.0"); err != nil {
		t.Fatal(err)
	}
	if got := declinedVersion(); got != "3.1.0" {
		t.Fatalf("declinedVersion() = %q, want 3.1.0", got)
	}
}
