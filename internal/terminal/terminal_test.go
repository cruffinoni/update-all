package terminal

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/creack/pty"
	"golang.org/x/sys/unix"
)

// openTTY returns a pty master and slave pair for readLine tests.
func openTTY(t *testing.T) (*os.File, *os.File, int) {
	t.Helper()
	master, slave, err := pty.Open()
	if err != nil {
		t.Fatalf("open pty: %v", err)
	}
	t.Cleanup(func() {
		_ = master.Close()
		_ = slave.Close()
	})
	return master, slave, int(slave.Fd())
}

func TestReadLineReturnsSecretInput(t *testing.T) {
	master, slave, fd := openTTY(t)
	if _, err := master.Write([]byte("hunter2\n")); err != nil {
		t.Fatalf("write input: %v", err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	got, err := readLine(ctx, fd, slave, "", true)
	if err != nil {
		t.Fatalf("readLine() error = %v", err)
	}
	if got != "hunter2" {
		t.Fatalf("readLine() = %q, want hunter2", got)
	}
}

func TestReadLineCancellationRestoresEcho(t *testing.T) {
	_, _, fd := openTTY(t)
	before, err := unix.IoctlGetTermios(fd, ioctlReadTermios)
	if err != nil {
		t.Fatalf("read termios: %v", err)
	}
	if before.Lflag&unix.ECHO == 0 {
		t.Fatal("pty does not echo by default")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if _, err := readLine(ctx, fd, os.Stderr, "", true); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("readLine() error = %v, want context.DeadlineExceeded", err)
	}

	after, err := unix.IoctlGetTermios(fd, ioctlReadTermios)
	if err != nil {
		t.Fatalf("read termios: %v", err)
	}
	if after.Lflag&unix.ECHO == 0 {
		t.Fatal("echo was not restored after cancellation")
	}
}

func TestRestoreRunsInReverseOrder(t *testing.T) {
	Restore()
	defer Restore()

	var order []string
	RegisterRestore(func() { order = append(order, "first") })
	RegisterRestore(func() { order = append(order, "second") })
	Restore()
	if len(order) != 2 || order[0] != "second" || order[1] != "first" {
		t.Fatalf("restore order = %v, want [second first]", order)
	}
	if len(restorers) != 0 {
		t.Fatalf("restorers not cleared: %d", len(restorers))
	}

	called := false
	unregister := RegisterRestore(func() { called = true })
	unregister()
	Restore()
	if called {
		t.Fatal("unregistered restore function was called")
	}
}
