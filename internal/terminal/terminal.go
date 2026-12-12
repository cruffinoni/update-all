//go:build linux || darwin

// Package terminal reads lines from the controlling terminal and restores
// terminal state when the process is forced to exit.
package terminal

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

// pollInterval bounds how long a read waits before checking the context.
const pollInterval = 25 * time.Millisecond

type restorer struct {
	id int
	fn func()
}

var (
	restoreMu     sync.Mutex
	restorers     []restorer
	nextRestoreID int
)

// RegisterRestore records fn to run if the process is forced to exit. The
// returned function unregisters fn.
func RegisterRestore(fn func()) (unregister func()) {
	if fn == nil {
		return func() {}
	}
	restoreMu.Lock()
	id := nextRestoreID
	nextRestoreID++
	restorers = append(restorers, restorer{id: id, fn: fn})
	restoreMu.Unlock()
	return func() {
		restoreMu.Lock()
		defer restoreMu.Unlock()
		for i := range restorers {
			if restorers[i].id == id {
				restorers[i].fn = nil
				return
			}
		}
	}
}

// Restore runs registered restorations in reverse registration order and
// clears them.
func Restore() {
	restoreMu.Lock()
	entries := restorers
	restorers = nil
	restoreMu.Unlock()
	for i := len(entries) - 1; i >= 0; i-- {
		if entries[i].fn != nil {
			entries[i].fn()
		}
	}
}

// readLine is the testable core of ReadLine. fd must reference a terminal and
// out receives the prompt and, after secret input, the terminating newline.
func readLine(ctx context.Context, fd int, out io.Writer, prompt string, secret bool) (string, error) {
	previous, err := unix.IoctlGetTermios(fd, ioctlReadTermios)
	if err != nil {
		return "", fmt.Errorf("read terminal state: %w", err)
	}
	if secret {
		hidden := *previous
		hidden.Lflag &^= unix.ECHO
		if err := unix.IoctlSetTermios(fd, ioctlWriteTermios, &hidden); err != nil {
			return "", fmt.Errorf("disable terminal echo: %w", err)
		}
		restore := func() { _ = unix.IoctlSetTermios(fd, ioctlWriteTermios, previous) }
		unregister := RegisterRestore(restore)
		defer unregister()
		defer restore()
	}
	fmt.Fprint(out, prompt)
	if err := unix.SetNonblock(fd, true); err != nil {
		return "", fmt.Errorf("set terminal nonblocking: %w", err)
	}
	defer func() { _ = unix.SetNonblock(fd, false) }()

	var line []byte
	buf := make([]byte, 256)
	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		n, readErr := unix.Read(fd, buf)
		if n > 0 {
			line = append(line, buf[:n]...)
			if i := bytes.IndexByte(line, '\n'); i >= 0 {
				line = line[:i]
				if secret {
					fmt.Fprintln(out)
				}
				return strings.TrimSuffix(string(line), "\r"), nil
			}
		}
		if readErr != nil {
			if errors.Is(readErr, unix.EINTR) {
				continue
			}
			if !errors.Is(readErr, unix.EAGAIN) && !errors.Is(readErr, unix.EWOULDBLOCK) {
				return "", readErr
			}
		}
		timer := time.NewTimer(pollInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return "", ctx.Err()
		case <-timer.C:
		}
	}
}

// ReadLine writes prompt to the controlling terminal and reads one line. When
// secret is true, input is not echoed. It returns ctx.Err() when the context is
// cancelled or its deadline expires before a full line arrives.
func ReadLine(ctx context.Context, prompt string, secret bool) (string, error) {
	tty, err := os.OpenFile("/dev/tty", os.O_RDWR, 0)
	if err != nil {
		return "", fmt.Errorf("open controlling terminal: %w", err)
	}
	defer tty.Close()

	return readLine(ctx, int(tty.Fd()), tty, prompt, secret)
}
