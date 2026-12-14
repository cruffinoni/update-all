//go:build !askpassstub

package askpass

import (
	"fmt"

	"golang.org/x/sys/unix"
)

// VerifyPeer accepts a helper only when its parent is a setuid-root sudo
// running inside the session of the command that may ask for a password. This
// keeps installer scripts, which also run inside that session as the user,
// from reading the password through the helper.
func VerifyPeer(peer Peer, commandPID int) error {
	if peer.PID <= 0 || commandPID <= 0 {
		return fmt.Errorf("%w: missing process identity", ErrUnverified)
	}
	commandSession, err := unix.Getsid(commandPID)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrUnverified, err)
	}
	if commandSession != commandPID {
		return fmt.Errorf("%w: command is not a session leader", ErrUnverified)
	}
	helper, err := lookupProcess(peer.PID)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrUnverified, err)
	}
	sudo, err := lookupProcess(helper.PPID)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrUnverified, err)
	}
	if sudo.Comm != "sudo" || sudo.SavedUID != 0 {
		return fmt.Errorf("%w: caller parent %q (saved uid %d) is not setuid-root sudo", ErrUnverified, sudo.Comm, sudo.SavedUID)
	}
	sudoSession, err := unix.Getsid(sudo.PID)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrUnverified, err)
	}
	if sudoSession != commandSession {
		return fmt.Errorf("%w: sudo session %d, command session %d", ErrUnverified, sudoSession, commandSession)
	}
	return nil
}
