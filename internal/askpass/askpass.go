// Package askpass feeds sudo passwords to tools that invoke sudo themselves.
//
// Homebrew runs some cask removals through sudo. update-all starts those
// commands in their own session without a controlling terminal, exposes this
// binary as SUDO_ASKPASS, and prompts only when sudo's helper actually asks
// for a password. The password travels over a private Unix socket, never
// through the updated command's standard input, arguments, or environment.
package askpass

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	// HelperName is the executable name sudo invokes for a password. Session
	// links the running binary under this name inside its private directory.
	HelperName = "update-all-askpass"
	// SocketName is the secret-free filename of the request socket next to the
	// helper link, so the helper can find it from its own argv[0].
	SocketName = "askpass.sock"

	// maxRequests caps how many passwords one command may request, so a broken
	// command cannot keep prompting forever.
	maxRequests = 32
	// maxPromptFailures caps consecutive prompts that produced no password.
	maxPromptFailures = 8
	// requestTimeout bounds connecting and reading a password in the helper. It
	// matches sudo's own password timeout.
	requestTimeout = 5 * time.Minute
	// writeTimeout bounds delivering a password to the waiting sudo helper.
	writeTimeout = 10 * time.Second
	// maxSocketPath keeps the Unix socket inside sun_path limits on macOS (104)
	// and Linux (108) with a small margin.
	maxSocketPath = 100
	// sessionPrefix names the private per-command session directories.
	sessionPrefix = "update-all-sudo-"
)

// ErrNoPassword reports that the helper received no password.
var ErrNoPassword = errors.New("no password received")

// ErrUnverified reports that a caller failed the askpass safety checks.
var ErrUnverified = errors.New("askpass caller failed verification")

// processInfo is the subset of process credentials verification needs.
type processInfo struct {
	PID      int
	PPID     int
	Comm     string
	SavedUID uint32
}

// Peer identifies the local process behind a socket connection.
type Peer struct {
	PID int
	UID uint32
}

// Prompt obtains a password for one verified request. The detail argument is
// the command sudo is about to run, when it can be read, so the prompt can show
// exactly what is being authorized. It runs one request at a time.
type PromptFunc func(ctx context.Context, detail string) (string, error)

// Session owns the private directory, helper link, and request socket used to
// answer sudo prompts for one command.
type Session struct {
	dir      string
	helper   string
	listener *net.UnixListener

	closeOnce sync.Once
	mu        sync.Mutex
	requests  int
	failures  int
	served    int
	failure   error
}

// newSessionIn creates the private directory under base.
func newSessionIn(base, exe string) (*Session, error) {
	dir, err := os.MkdirTemp(base, sessionPrefix)
	if err != nil {
		return nil, err
	}
	session := &Session{dir: dir, helper: filepath.Join(dir, HelperName)}
	cleanup := func(err error) (*Session, error) {
		_ = os.RemoveAll(dir)
		return nil, err
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return cleanup(err)
	}
	socket := filepath.Join(dir, SocketName)
	if len(socket) >= maxSocketPath {
		return cleanup(fmt.Errorf("askpass socket path is too long: %s", socket))
	}
	if err := os.Symlink(exe, session.helper); err != nil {
		return cleanup(fmt.Errorf("link askpass helper: %w", err))
	}
	address, err := net.ResolveUnixAddr("unix", socket)
	if err != nil {
		return cleanup(err)
	}
	listener, err := net.ListenUnix("unix", address)
	if err != nil {
		return cleanup(fmt.Errorf("listen for askpass requests: %w", err))
	}
	session.listener = listener
	return session, nil
}

// tempDirs returns the temporary directories used for askpass sessions, with a
// short fallback so a long or unwritable TMPDIR cannot break the socket path.
func tempDirs() []string {
	dirs := []string{os.TempDir()}
	if filepath.Clean(dirs[0]) != "/tmp" {
		dirs = append(dirs, "/tmp")
	}
	return dirs
}

// NewSession creates a private directory and binds the request socket under
// it. exe is the update-all binary that sudo will execute as the helper.
func NewSession(exe string) (*Session, error) {
	var firstErr error
	for _, base := range tempDirs() {
		session, err := newSessionIn(base, exe)
		if err == nil {
			return session, nil
		}
		if firstErr == nil {
			firstErr = err
		}
	}
	if firstErr == nil {
		firstErr = errors.New("no writable temporary directory")
	}
	return nil, firstErr
}

// ownedByCurrentUser reports whether info belongs to the running user.
func ownedByCurrentUser(info os.FileInfo) bool {
	if stat, ok := info.Sys().(*syscall.Stat_t); ok {
		return int(stat.Uid) == os.Getuid()
	}
	return true
}

// SweepStale removes askpass session directories older than age that belong to
// the current user. Active sessions are newer and are left alone.
func SweepStale(age time.Duration) {
	if age <= 0 {
		return
	}
	cutoff := time.Now().Add(-age)
	for _, base := range tempDirs() {
		entries, err := os.ReadDir(base)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			if !entry.IsDir() || !strings.HasPrefix(entry.Name(), sessionPrefix) {
				continue
			}
			info, err := entry.Info()
			if err != nil || !info.ModTime().Before(cutoff) || !ownedByCurrentUser(info) {
				continue
			}
			_ = os.RemoveAll(filepath.Join(base, entry.Name()))
		}
	}
}

// Served returns how many passwords were delivered to verified callers.
func (s *Session) Served() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.served
}

// AskpassPath returns the executable path to hand sudo as SUDO_ASKPASS.
func (s *Session) AskpassPath() string {
	return s.helper
}

// Failure returns the last prompt error, if prompting the user failed.
func (s *Session) Failure() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.failure
}

// reserveRequest reports whether another prompt is allowed.
func (s *Session) reserveRequest() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.requests >= maxRequests {
		s.failure = errors.New("too many sudo password requests")
		return false
	}
	if s.failures >= maxPromptFailures {
		s.failure = errors.New("too many failed sudo password prompts")
		return false
	}
	s.requests++
	return true
}

// recordFailure keeps the last refusal error for the command's report.
func (s *Session) recordFailure(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failure = err
}

// recordPromptFailure keeps the last prompt error and counts the failure
// streak, so a broken prompt cannot ask forever.
func (s *Session) recordPromptFailure(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failure = err
	s.failures++
}

// clearFailure forgets an earlier prompt error after a request succeeded.
func (s *Session) clearFailure() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failure = nil
	s.failures = 0
}

// peerFromConn reads the operating system's peer credentials for conn.
func peerFromConn(conn *net.UnixConn) (Peer, error) {
	raw, err := conn.SyscallConn()
	if err != nil {
		return Peer{}, err
	}
	var (
		peer    Peer
		credErr error
	)
	if err := raw.Control(func(fd uintptr) { peer, credErr = peerCredentials(int(fd)) }); err != nil {
		return Peer{}, err
	}
	return peer, credErr
}

// debugEnabled reports whether refused askpass requests should be explained on
// stderr.
func debugEnabled() bool {
	return os.Getenv("UPDATE_ALL_ASKPASS_DEBUG") == "1"
}

// debugf explains a refused request when debugging is enabled.
func debugf(format string, args ...any) {
	if debugEnabled() {
		fmt.Fprintf(os.Stderr, "askpass: "+format+"\n", args...)
	}
}

// procName returns the NUL-terminated name from a fixed-size kernel buffer.
// Darwin does not zero-pad p_comm after the terminator, so the tail can hold
// unrelated bytes; everything after the first NUL is not part of the name.
func procName(raw []byte) string {
	if end := bytes.IndexByte(raw, 0); end >= 0 {
		raw = raw[:end]
	}
	return string(raw)
}

// privilegedSudo reports whether path is a setuid-root sudo executable.
func privilegedSudo(path string) bool {
	if filepath.Base(path) != "sudo" {
		return false
	}
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode()&os.ModeSetuid == 0 {
		return false
	}
	if stat, ok := info.Sys().(*syscall.Stat_t); ok && stat.Uid != 0 {
		return false
	}
	return true
}

// sameExecutable reports whether pid runs this update-all binary, so a
// replaced or forged askpass helper cannot receive the password.
func sameExecutable(pid int) bool {
	path, err := processExecutable(pid)
	if err != nil || path == "" {
		return false
	}
	peer, err := os.Stat(path)
	if err != nil {
		return false
	}
	self, err := os.Executable()
	if err != nil {
		return false
	}
	selfInfo, err := os.Stat(self)
	if err != nil {
		return false
	}
	return os.SameFile(peer, selfInfo)
}

// maxDetail bounds the command echoed by the prompt.
const maxDetail = 320

// sanitizeDetail removes terminal control characters and bounds length so a
// crafted command line cannot rewrite the prompt.
func sanitizeDetail(detail string) string {
	cleaned := strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return ' '
		}
		return r
	}, detail)
	cleaned = strings.TrimSpace(cleaned)
	if runes := []rune(cleaned); len(runes) > maxDetail {
		cleaned = string(runes[:maxDetail]) + "…"
	}
	return cleaned
}

// sudoRequestDetail renders the command a sudo process is about to run, so the
// prompt shows exactly what the password authorizes.
func sudoRequestDetail(pid int) string {
	args, err := processArgs(pid)
	if err != nil || len(args) == 0 {
		return ""
	}
	start := -1
	for index, arg := range args {
		if arg == "--" {
			start = index + 1
			break
		}
	}
	if start < 0 {
		start = 1
		for start < len(args) && strings.HasPrefix(args[start], "-") {
			start++
		}
	}
	if start >= len(args) {
		return ""
	}
	return sanitizeDetail(strings.Join(args[start:], " "))
}

// pickDetail returns the sudo command when it can be read, else the command
// that triggered the request.
func pickDetail(sudoPID int, fallback string) string {
	if detail := sudoRequestDetail(sudoPID); detail != "" {
		return detail
	}
	return sanitizeDetail(fallback)
}

// handler carries the dependencies for one command's verified requests.
type handler struct {
	commandPID int
	fallback   string
	prompt     PromptFunc
	verify     func(Peer, int) error
}

// handle answers one helper connection or drops it without disclosing whether
// the password was requested.
func (s *Session) handle(ctx context.Context, conn *net.UnixConn, h handler) {
	defer conn.Close()
	peer, err := peerFromConn(conn)
	if err != nil {
		s.recordFailure(fmt.Errorf("read askpass caller credentials: %w", err))
		debugf("peer credentials: %v", err)
		return
	}
	if peer.UID != uint32(os.Getuid()) {
		s.recordFailure(errors.New("askpass caller runs as another user"))
		debugf("peer %d uid %d does not match %d", peer.PID, peer.UID, os.Getuid())
		return
	}
	// Only the helper binary itself may collect the password. A cask script
	// can rewrite SUDO_ASKPASS inside the session directory, so a caller that
	// merely descends from sudo is not enough.
	if !sameExecutable(peer.PID) {
		if debugEnabled() {
			peerPath, peerErr := processExecutable(peer.PID)
			self, selfErr := os.Executable()
			debugf("peer %d executable %q (err %v), want %q (err %v)", peer.PID, peerPath, peerErr, self, selfErr)
		}
		s.recordFailure(errors.New("askpass helper executable does not match update-all"))
		return
	}
	if err := h.verify(peer, h.commandPID); err != nil {
		s.recordFailure(err)
		debugf("peer %d: %v", peer.PID, err)
		return
	}
	if !s.reserveRequest() {
		return
	}
	sudoPID := -1
	if helper, lookupErr := lookupProcess(peer.PID); lookupErr == nil {
		sudoPID = helper.PPID
	}
	password, err := h.prompt(ctx, pickDetail(sudoPID, h.fallback))
	if err != nil {
		s.recordPromptFailure(err)
		return
	}
	if password == "" {
		s.recordPromptFailure(ErrNoPassword)
		return
	}
	s.mu.Lock()
	s.served++
	s.mu.Unlock()
	_ = conn.SetWriteDeadline(time.Now().Add(writeTimeout))
	_, _ = io.WriteString(conn, password+"\n")
	s.clearFailure()
}

// Serve answers verified password requests until ctx is cancelled or the
// session is closed. verify authenticates a caller against the command's
// session; nil means VerifyPeer.
func (s *Session) Serve(ctx context.Context, commandPID int, fallback string, prompt PromptFunc, verify func(Peer, int) error) {
	if verify == nil {
		verify = VerifyPeer
	}
	stop := context.AfterFunc(ctx, func() { _ = s.listener.Close() })
	defer stop()
	for {
		conn, err := s.listener.AcceptUnix()
		if err != nil {
			return
		}
		s.handle(ctx, conn, handler{commandPID: commandPID, fallback: fallback, prompt: prompt, verify: verify})
	}
}

// Close stops serving, removes the socket, and deletes the private directory.
// It is safe to call more than once.
func (s *Session) Close() {
	s.closeOnce.Do(func() {
		_ = s.listener.Close()
		_ = os.RemoveAll(s.dir)
	})
}

// IsHelper reports whether argv0 names the askpass helper. update-all checks
// this before parsing arguments so helper invocations never start a run.
func IsHelper(argv0 string) bool {
	return filepath.Base(argv0) == HelperName
}

// HelperMain runs the askpass side of the protocol: connect to the socket next
// to argv0, read one password, and print it for sudo. It returns the process
// exit code.
func HelperMain(argv0 string, stdout, stderr io.Writer) int {
	socket := filepath.Join(filepath.Dir(argv0), SocketName)
	ctx, cancel := context.WithTimeout(context.Background(), requestTimeout)
	defer cancel()

	var dialer net.Dialer
	conn, err := dialer.DialContext(ctx, "unix", socket)
	if err != nil {
		fmt.Fprintf(stderr, "%s: %v\n", HelperName, err)
		return 1
	}
	defer conn.Close()
	_ = conn.SetReadDeadline(time.Now().Add(requestTimeout))

	line, readErr := bufio.NewReader(io.LimitReader(conn, 4096)).ReadString('\n')
	password := strings.TrimRight(line, "\r\n")
	if password == "" {
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			fmt.Fprintf(stderr, "%s: %v\n", HelperName, readErr)
		}
		return 1
	}
	fmt.Fprintln(stdout, password)
	return 0
}
