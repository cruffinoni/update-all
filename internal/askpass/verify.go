//go:build !askpassstub

package askpass

import (
	"fmt"

	"golang.org/x/sys/unix"
)

// verifier performs the privileged-sudo checks with injectable dependencies so
// the accept and reject paths can be unit tested without a setuid-root sudo.
type verifier struct {
	lookup     func(int) (processInfo, error)
	session    func(int) (int, error)
	executable func(int) (string, error)
	privileged func(string) bool
}

// defaultVerifier checks real processes.
var defaultVerifier = verifier{
	lookup:     lookupProcess,
	session:    unix.Getsid,
	executable: processExecutable,
	privileged: privilegedSudo,
}

// verify accepts a helper only when its parent is a setuid-root sudo running
// inside the session of the command that may ask for a password. This keeps
// installer scripts, which also run inside that session as the user, from
// reading the password through the helper.
func (v verifier) verify(peer Peer, commandPID int) error {
	if peer.PID <= 0 || commandPID <= 0 {
		return fmt.Errorf("%w: missing process identity", ErrUnverified)
	}
	commandSession, err := v.session(commandPID)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrUnverified, err)
	}
	if commandSession != commandPID {
		return fmt.Errorf("%w: command is not a session leader", ErrUnverified)
	}
	helper, err := v.lookup(peer.PID)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrUnverified, err)
	}
	sudo, err := v.lookup(helper.PPID)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrUnverified, err)
	}
	if sudo.Comm != "sudo" || sudo.SavedUID != 0 {
		return fmt.Errorf("%w: caller parent %q (saved uid %d) is not setuid-root sudo", ErrUnverified, sudo.Comm, sudo.SavedUID)
	}
	// The executable check is best-effort: reading a root process's path can be
	// refused on macOS, where the comm and saved-uid checks above still apply.
	if path, pathErr := v.executable(sudo.PID); pathErr == nil && path != "" && !v.privileged(path) {
		return fmt.Errorf("%w: caller parent %q is not a setuid-root system sudo (%s)", ErrUnverified, sudo.Comm, path)
	}
	sudoSession, err := v.session(sudo.PID)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrUnverified, err)
	}
	if sudoSession != commandSession {
		return fmt.Errorf("%w: sudo session %d, command session %d", ErrUnverified, sudoSession, commandSession)
	}
	return nil
}

// VerifyPeer accepts a caller that passes the production checks.
func VerifyPeer(peer Peer, commandPID int) error {
	return defaultVerifier.verify(peer, commandPID)
}
