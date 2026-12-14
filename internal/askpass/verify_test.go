//go:build !askpassstub

package askpass

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// writeExecutable creates an ordinary non-setuid executable.
func writeExecutable(path string) error {
	return os.WriteFile(path, []byte("#!/bin/sh\n"), 0o755)
}

// testVerifier builds a verifier backed by in-memory process tables.
func testVerifier(table map[int]processInfo, sessions map[int]int, exe string, privileged bool) verifier {
	return verifier{
		lookup: func(pid int) (processInfo, error) {
			info, ok := table[pid]
			if !ok {
				return processInfo{}, errors.New("missing process")
			}
			return info, nil
		},
		session: func(pid int) (int, error) {
			sid, ok := sessions[pid]
			if !ok {
				return 0, errors.New("missing session")
			}
			return sid, nil
		},
		executable: func(int) (string, error) {
			if exe == "" {
				return "", errors.New("permission denied")
			}
			return exe, nil
		},
		privileged: func(string) bool { return privileged },
	}
}

func TestVerifierAcceptsSudoParent(t *testing.T) {
	table := map[int]processInfo{
		200: {PID: 200, PPID: 300},
		300: {PID: 300, Comm: "sudo", SavedUID: 0},
	}
	sessions := map[int]int{100: 100, 300: 100}
	// Root sudo argv is often unreadable on macOS; comm and saved uid suffice.
	if err := testVerifier(table, sessions, "", false).verify(Peer{PID: 200, UID: 1}, 100); err != nil {
		t.Fatalf("verify() = %v, want nil", err)
	}
	if err := testVerifier(table, sessions, "/usr/bin/sudo", true).verify(Peer{PID: 200, UID: 1}, 100); err != nil {
		t.Fatalf("verify() with a readable setuid sudo = %v, want nil", err)
	}
}

func TestVerifierRejectsBadCallers(t *testing.T) {
	baseTable := func() map[int]processInfo {
		return map[int]processInfo{
			200: {PID: 200, PPID: 300},
			300: {PID: 300, Comm: "sudo", SavedUID: 0},
		}
	}
	baseSessions := func() map[int]int { return map[int]int{100: 100, 300: 100} }

	for _, tc := range []struct {
		name       string
		table      map[int]processInfo
		sessions   map[int]int
		exe        string
		privileged bool
		peer       Peer
		commandPID int
	}{
		{
			name:       "unreadable executable falls back to comm",
			table:      baseTable(),
			sessions:   baseSessions(),
			peer:       Peer{PID: 200, UID: 1},
			commandPID: 100,
		},
		{
			name:  "readable non-sudo executable",
			table: baseTable(), sessions: baseSessions(),
			exe: "/usr/bin/xargs", privileged: false,
			peer: Peer{PID: 200, UID: 1}, commandPID: 100,
		},
		{
			name:  "readable not setuid",
			table: baseTable(), sessions: baseSessions(),
			exe: "/tmp/sudo", privileged: false,
			peer: Peer{PID: 200, UID: 1}, commandPID: 100,
		},
		{
			name: "wrong comm",
			table: func() map[int]processInfo {
				table := baseTable()
				table[300] = processInfo{PID: 300, Comm: "bash", SavedUID: 0}
				return table
			}(),
			sessions: baseSessions(),
			peer:     Peer{PID: 200, UID: 1}, commandPID: 100,
			// expected error only
		},
		{
			name: "wrong saved uid",
			table: func() map[int]processInfo {
				table := baseTable()
				table[300] = processInfo{PID: 300, Comm: "sudo", SavedUID: 501}
				return table
			}(),
			sessions: baseSessions(),
			peer:     Peer{PID: 200, UID: 1}, commandPID: 100,
		},
		{
			name:  "different session",
			table: baseTable(), sessions: map[int]int{100: 100, 300: 999},
			peer: Peer{PID: 200, UID: 1}, commandPID: 100,
		},
		{
			name:  "command not a session leader",
			table: baseTable(), sessions: map[int]int{100: 50, 300: 50},
			peer: Peer{PID: 200, UID: 1}, commandPID: 100,
		},
		{
			name: "helper lookup fails",
			table: func() map[int]processInfo {
				table := baseTable()
				delete(table, 200)
				return table
			}(),
			sessions: baseSessions(),
			peer:     Peer{PID: 200, UID: 1}, commandPID: 100,
		},
		{
			name: "sudo lookup fails",
			table: func() map[int]processInfo {
				table := baseTable()
				delete(table, 300)
				return table
			}(),
			sessions: baseSessions(),
			peer:     Peer{PID: 200, UID: 1}, commandPID: 100,
		},
		{
			name:  "invalid peer",
			table: baseTable(), sessions: baseSessions(),
			peer: Peer{PID: 0, UID: 1}, commandPID: 100,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := testVerifier(tc.table, tc.sessions, tc.exe, tc.privileged).verify(tc.peer, tc.commandPID)
			wantAccept := tc.name == "unreadable executable falls back to comm"
			if wantAccept {
				if err != nil {
					t.Fatalf("verify() = %v, want nil", err)
				}
				return
			}
			if !errors.Is(err, ErrUnverified) {
				t.Fatalf("verify() = %v, want ErrUnverified", err)
			}
		})
	}
}

func TestPrivilegedSudoRejectsOrdinaryExecutables(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sudo")
	if err := writeExecutable(path); err != nil {
		t.Fatal(err)
	}
	if privilegedSudo(path) {
		t.Fatal("a non-setuid file named sudo was accepted")
	}
	if privilegedSudo("/bin/sh") {
		t.Fatal("an executable that is not named sudo was accepted")
	}
}
