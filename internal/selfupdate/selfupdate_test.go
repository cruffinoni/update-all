package selfupdate

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestNewer(t *testing.T) {
	for _, tc := range []struct {
		candidate, current string
		want               bool
	}{
		{"2.0.11", "2.0.10", true},
		{"2.1.0", "2.0.99", true},
		{"3.0.0", "2.99.99", true},
		{"2.0.10", "2.0.10", false},
		{"2.0.9", "2.0.10", false},
		{"bad", "2.0.0", false},
		{"2.0.0", "bad", false},
	} {
		if got := newer(tc.candidate, tc.current); got != tc.want {
			t.Errorf("newer(%q,%q)=%v want %v", tc.candidate, tc.current, got, tc.want)
		}
	}
}

func TestExtractReleaseBinary(t *testing.T) {
	var archive bytes.Buffer
	gz := gzip.NewWriter(&archive)
	tw := tar.NewWriter(gz)
	data := []byte("binary-data")
	if err := tw.WriteHeader(&tar.Header{Name: "update-all", Mode: 0o755, Size: int64(len(data)), Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(data); err != nil {
		t.Fatal(err)
	}
	_ = tw.Close()
	_ = gz.Close()
	got, err := extractBinary(archive.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, data) {
		t.Fatalf("binary = %q, want %q", got, data)
	}
}

func TestExtractReleaseBinaryMissing(t *testing.T) {
	var archive bytes.Buffer
	gz := gzip.NewWriter(&archive)
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{Name: "README.md", Mode: 0o644, Size: 2, Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write([]byte("ok")); err != nil {
		t.Fatal(err)
	}
	_ = tw.Close()
	_ = gz.Close()
	if _, err := extractBinary(archive.Bytes()); err == nil {
		t.Fatal("extractBinary() accepted an archive without the update-all binary")
	}
}

func TestSelectAssets(t *testing.T) {
	rel := &release{TagName: "v3.1.0", Assets: []asset{
		{Name: "update-all_3.1.0_linux_amd64.tar.gz", URL: "https://example.test/archive"},
		{Name: "update-all_3.1.0_checksums.txt", URL: "https://example.test/checksums"},
		{Name: "update-all_3.1.0_darwin_arm64.tar.gz", URL: "https://example.test/other"},
	}}
	archiveURL, checksumsURL, name, err := selectAssets(rel, "linux", "amd64")
	if err != nil {
		t.Fatal(err)
	}
	if archiveURL != "https://example.test/archive" || checksumsURL != "https://example.test/checksums" || name != "update-all_3.1.0_linux_amd64.tar.gz" {
		t.Fatalf("assets = %q, %q, %q", archiveURL, checksumsURL, name)
	}
	if _, _, _, err := selectAssets(rel, "linux", "arm64"); err == nil {
		t.Fatal("selectAssets() accepted a release without a matching archive")
	}
	if _, _, _, err := selectAssets(&release{TagName: "v3.1.0", Assets: rel.Assets[:1]}, "linux", "amd64"); err == nil {
		t.Fatal("selectAssets() accepted a release without checksums")
	}
}

func TestVerifyChecksum(t *testing.T) {
	archive := []byte("archive-bytes")
	sum := sha256.Sum256(archive)
	checksums := []byte(hex.EncodeToString(sum[:]) + "  update-all_3.0.0_linux_amd64.tar.gz\n")
	if err := verifyChecksum(archive, checksums, "update-all_3.0.0_linux_amd64.tar.gz"); err != nil {
		t.Fatalf("verifyChecksum() = %v", err)
	}
	if err := verifyChecksum([]byte("tampered"), checksums, "update-all_3.0.0_linux_amd64.tar.gz"); err == nil {
		t.Fatal("verifyChecksum() accepted a digest mismatch")
	}
	if err := verifyChecksum(archive, checksums, "update-all_3.0.0_darwin_arm64.tar.gz"); err == nil {
		t.Fatal("verifyChecksum() accepted an archive missing from the checksum file")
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

func TestReplaceFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "update-all")
	if err := os.WriteFile(path, []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := replaceFile(path, []byte("new"), 0o755); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "new" {
		t.Fatalf("content = %q, want new", data)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o755 {
		t.Fatalf("mode = %o, want 755", info.Mode().Perm())
	}
}

func TestLatest(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/repos/"+Repo+"/releases/latest" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"tag_name":"v3.1.0","assets":[{"name":"update-all_3.1.0_linux_amd64.tar.gz","browser_download_url":"https://example.test/archive"}]}`))
	}))
	t.Cleanup(server.Close)
	previous := apiBaseURL
	apiBaseURL = server.URL
	t.Cleanup(func() { apiBaseURL = previous })

	got, err := Latest(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if got.TagName != "v3.1.0" || len(got.Assets) != 1 || got.Assets[0].URL != "https://example.test/archive" {
		t.Fatalf("release = %+v", got)
	}
}

func TestDownload(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/missing" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte("payload"))
	}))
	t.Cleanup(server.Close)

	data, err := download(t.Context(), server.URL+"/file")
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "payload" {
		t.Fatalf("download() = %q", data)
	}
	if _, err := download(t.Context(), server.URL+"/missing"); err == nil || !strings.Contains(err.Error(), "download failed") {
		t.Fatalf("download() error = %v", err)
	}
}
