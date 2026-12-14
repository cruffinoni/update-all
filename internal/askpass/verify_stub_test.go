//go:build askpassstub

package askpass

import (
	"errors"
	"os"
	"testing"
)

func TestStubRefusesWithoutOptIn(t *testing.T) {
	t.Setenv("UPDATE_ALL_ASKPASS_STUB", "")
	err := VerifyPeer(Peer{PID: os.Getpid(), UID: uint32(os.Getuid())}, os.Getpid())
	if !errors.Is(err, ErrUnverified) {
		t.Fatalf("VerifyPeer() = %v, want ErrUnverified", err)
	}
}
