//go:build askpassstub

package askpass

import (
	"fmt"
	"os"

	"github.com/cruffinoni/goreleasekit/buildinfo"
	"golang.org/x/sys/unix"
)

// VerifyPeer is the askpassstub build's relaxed check. The smoke suite cannot
// run a setuid-root sudo, so it only requires the caller to run as the
// invoking user inside the command's session, and only when the process opts
// in through UPDATE_ALL_ASKPASS_STUB. Never use this tag for release builds.
func VerifyPeer(peer Peer, commandPID int) error {
	if buildinfo.IsRelease() {
		return fmt.Errorf("%w: relaxed askpass verification is disabled in release builds", ErrUnverified)
	}
	if os.Getenv("UPDATE_ALL_ASKPASS_STUB") != "1" {
		return fmt.Errorf("%w: askpassstub build is not enabled for this process", ErrUnverified)
	}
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
	callerSession, err := unix.Getsid(helper.PPID)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrUnverified, err)
	}
	if callerSession != commandSession {
		return fmt.Errorf("%w: caller is outside the command session", ErrUnverified)
	}
	return nil
}
