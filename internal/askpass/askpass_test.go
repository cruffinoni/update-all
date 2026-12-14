package askpass

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sync/errgroup"
)

// acceptAll authenticates every caller; it stands in for VerifyPeer so the
// protocol can be exercised without a setuid-root sudo.
func acceptAll(Peer, int) error { return nil }

func newTestSession(t *testing.T) *Session {
	t.Helper()
	session, err := NewSession("/bin/true")
	if err != nil {
		t.Fatalf("NewSession() = %v", err)
	}
	t.Cleanup(session.Close)
	return session
}

// socketPath returns the request socket next to the helper link.
func (s *Session) socketPath() string {
	return filepath.Join(filepath.Dir(s.AskpassPath()), SocketName)
}

// serve starts the session's accept loop and stops it before the test ends.
func serve(t *testing.T, session *Session, prompt PromptFunc, verify func(Peer, int) error) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	var group errgroup.Group
	group.Go(func() error {
		session.Serve(ctx, os.Getpid(), "", prompt, verify)
		return nil
	})
	t.Cleanup(func() {
		cancel()
		_ = group.Wait()
	})
}

func request(t *testing.T, session *Session) string {
	t.Helper()
	conn, err := net.Dial("unix", session.socketPath())
	if err != nil {
		t.Fatalf("dial helper socket: %v", err)
	}
	defer conn.Close()
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	line, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		t.Fatalf("read password: %v", err)
	}
	return strings.TrimRight(line, "\r\n")
}

func TestSessionAnswersVerifiedRequest(t *testing.T) {
	session := newTestSession(t)
	var calls atomic.Int32
	serve(t, session, func(context.Context, string) (string, error) {
		calls.Add(1)
		return "s3cret", nil
	}, acceptAll)

	if got := request(t, session); got != "s3cret" {
		t.Fatalf("password = %q, want s3cret", got)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("prompt called %d times, want 1", got)
	}
}

func TestSessionPromptsForEveryRequest(t *testing.T) {
	session := newTestSession(t)
	passwords := []string{"first", "second"}
	var calls atomic.Int32
	serve(t, session, func(context.Context, string) (string, error) {
		index := int(calls.Add(1)) - 1
		return passwords[index], nil
	}, acceptAll)

	for _, want := range passwords {
		if got := request(t, session); got != want {
			t.Fatalf("password = %q, want %q", got, want)
		}
	}
	if got := calls.Load(); got != int32(len(passwords)) {
		t.Fatalf("prompt called %d times, want %d", got, len(passwords))
	}
}

func TestSessionRejectsUnverifiedCaller(t *testing.T) {
	session := newTestSession(t)
	var calls atomic.Int32
	serve(t, session, func(context.Context, string) (string, error) {
		calls.Add(1)
		return "s3cret", nil
	}, func(Peer, int) error { return ErrUnverified })

	if got := request(t, session); got != "" {
		t.Fatalf("rejected caller received %q", got)
	}
	if got := calls.Load(); got != 0 {
		t.Fatalf("prompt called %d times for a rejected caller", got)
	}
	if failure := session.Failure(); !errors.Is(failure, ErrUnverified) {
		t.Fatalf("failure = %v, want ErrUnverified so the report can explain it", failure)
	}
}

func TestSessionRecordsPromptFailure(t *testing.T) {
	session := newTestSession(t)
	serve(t, session, func(context.Context, string) (string, error) {
		return "", errors.New("no terminal")
	}, acceptAll)

	if got := request(t, session); got != "" {
		t.Fatalf("failed prompt returned %q", got)
	}
	if failure := session.Failure(); failure == nil || !strings.Contains(failure.Error(), "no terminal") {
		t.Fatalf("failure = %v", failure)
	}
}

func TestSessionStopsAfterTooManyRequests(t *testing.T) {
	session := newTestSession(t)
	var calls atomic.Int32
	serve(t, session, func(context.Context, string) (string, error) {
		calls.Add(1)
		return "pw", nil
	}, acceptAll)

	for range maxRequests {
		if got := request(t, session); got != "pw" {
			t.Fatalf("password = %q, want pw", got)
		}
	}
	if got := request(t, session); got != "" {
		t.Fatalf("request beyond the cap returned %q", got)
	}
	if got := calls.Load(); got != maxRequests {
		t.Fatalf("prompt called %d times, want %d", got, maxRequests)
	}
	if failure := session.Failure(); failure == nil || !strings.Contains(failure.Error(), "too many") {
		t.Fatalf("failure = %v", failure)
	}
}

func TestSessionCloseRemovesPrivateDirectory(t *testing.T) {
	session := newTestSession(t)
	dir := filepath.Dir(session.AskpassPath())
	info, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o700 {
		t.Fatalf("helper directory mode = %o, want 700", perm)
	}
	session.Close()
	session.Close()
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("helper directory still present: %v", err)
	}
}

func TestHelperMainReadsPassword(t *testing.T) {
	session := newTestSession(t)
	serve(t, session, func(context.Context, string) (string, error) { return "s3cret", nil }, acceptAll)

	var stdout, stderr strings.Builder
	if code := HelperMain(session.AskpassPath(), &stdout, &stderr); code != 0 {
		t.Fatalf("HelperMain() = %d, stderr %q", code, stderr.String())
	}
	if got := strings.TrimSpace(stdout.String()); got != "s3cret" {
		t.Fatalf("helper printed %q, want s3cret", got)
	}
	if stderr.Len() != 0 {
		t.Fatalf("helper wrote to stderr: %q", stderr.String())
	}
}

func TestHelperMainFailsWithoutSocket(t *testing.T) {
	dir := t.TempDir()
	var stdout, stderr strings.Builder
	if code := HelperMain(filepath.Join(dir, HelperName), &stdout, &stderr); code == 0 {
		t.Fatal("HelperMain() succeeded without a socket")
	}
	if stdout.Len() != 0 {
		t.Fatalf("helper printed a password without a socket: %q", stdout.String())
	}
	if stderr.Len() == 0 {
		t.Fatal("helper did not explain the failure")
	}
}

func TestIsHelper(t *testing.T) {
	for _, tc := range []struct {
		argv0 string
		want  bool
	}{
		{"/usr/local/bin/update-all", false},
		{"/private/tmp/update-all-sudo-1/" + HelperName, true},
		{HelperName, true},
	} {
		if got := IsHelper(tc.argv0); got != tc.want {
			t.Errorf("IsHelper(%q) = %v, want %v", tc.argv0, got, tc.want)
		}
	}
}

func TestProcNameStopsAtFirstNUL(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want string
	}{
		{"sudo", "sudo"},
		{"sudo\x00", "sudo"},
		{"sudo\x00session\x00rap", "sudo"},
		{"\x00junk", ""},
	} {
		if got := procName([]byte(tc.raw)); got != tc.want {
			t.Errorf("procName(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}
}

func TestLookupProcessReadsOwnIdentity(t *testing.T) {
	info, err := lookupProcess(os.Getpid())
	if err != nil {
		t.Fatalf("lookupProcess() = %v", err)
	}
	if info.PID != os.Getpid() {
		t.Fatalf("PID = %d, want %d", info.PID, os.Getpid())
	}
	if info.PPID != os.Getppid() {
		t.Fatalf("PPID = %d, want %d", info.PPID, os.Getppid())
	}
	if info.Comm == "" {
		t.Fatal("process name is empty")
	}
}

func TestPickDetailFallsBackToCommand(t *testing.T) {
	if got := pickDetail(-1, "brew upgrade --cask --greedy"); got != "brew upgrade --cask --greedy" {
		t.Fatalf("pickDetail() = %q, want the fallback command", got)
	}
	if got := pickDetail(-1, ""); got != "" {
		t.Fatalf("pickDetail() = %q, want empty", got)
	}
}

func TestSessionServedCounter(t *testing.T) {
	session := newTestSession(t)
	serve(t, session, func(context.Context, string) (string, error) { return "s3cret", nil }, acceptAll)

	if got := session.Served(); got != 0 {
		t.Fatalf("Served() = %d before a request, want 0", got)
	}
	if got := request(t, session); got != "s3cret" {
		t.Fatalf("password = %q, want s3cret", got)
	}
	if got := session.Served(); got != 1 {
		t.Fatalf("Served() = %d after a request, want 1", got)
	}
}

func TestSessionStopsAfterPromptFailureLimit(t *testing.T) {
	session := newTestSession(t)
	var calls atomic.Int32
	serve(t, session, func(context.Context, string) (string, error) {
		calls.Add(1)
		return "", errors.New("no terminal")
	}, acceptAll)

	for range maxPromptFailures + 2 {
		if got := request(t, session); got != "" {
			t.Fatalf("failed prompt returned %q", got)
		}
	}
	if got := calls.Load(); got != maxPromptFailures {
		t.Fatalf("prompt called %d times, want %d", got, maxPromptFailures)
	}
	if failure := session.Failure(); failure == nil || !strings.Contains(failure.Error(), "too many") {
		t.Fatalf("failure = %v", failure)
	}
}

func TestSweepStaleRemovesOldSessions(t *testing.T) {
	base := t.TempDir()
	t.Setenv("TMPDIR", base)
	old := filepath.Join(base, sessionPrefix+"old")
	fresh := filepath.Join(base, sessionPrefix+"fresh")
	other := filepath.Join(base, "unrelated")
	for _, dir := range []string{old, fresh, other} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	past := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(old, past, past); err != nil {
		t.Fatal(err)
	}
	SweepStale(time.Hour)
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Fatalf("stale session still present: %v", err)
	}
	for _, dir := range []string{fresh, other} {
		if _, err := os.Stat(dir); err != nil {
			t.Fatalf("SweepStale removed %s: %v", dir, err)
		}
	}
}

func TestNewSessionFallsBackFromLongTempPath(t *testing.T) {
	deep := filepath.Join(t.TempDir(), strings.Repeat("d", 80))
	if err := os.MkdirAll(deep, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", deep)
	session, err := NewSession("/bin/true")
	if err != nil {
		t.Fatalf("NewSession() with a long TMPDIR = %v", err)
	}
	defer session.Close()
	if path := session.socketPath(); len(path) >= maxSocketPath {
		t.Fatalf("socket path is still too long (%d): %s", len(path), path)
	}
}

func TestSameExecutable(t *testing.T) {
	if !sameExecutable(os.Getpid()) {
		t.Fatal("this process was not recognised as the update-all binary")
	}
	cmd := exec.Command("sleep", "5")
	if err := cmd.Start(); err != nil {
		t.Fatalf("start sleep: %v", err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
	})
	if sameExecutable(cmd.Process.Pid) {
		t.Fatal("an unrelated binary was accepted as the askpass helper")
	}
}

func TestVerifyPeerRejectsTestProcess(t *testing.T) {
	err := VerifyPeer(Peer{PID: os.Getpid(), UID: uint32(os.Getuid())}, os.Getpid())
	if !errors.Is(err, ErrUnverified) {
		t.Fatalf("VerifyPeer() = %v, want ErrUnverified", err)
	}
}
