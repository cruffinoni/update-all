//go:build darwin

package askpass

import (
	"bytes"
	"encoding/binary"
	"errors"

	"golang.org/x/sys/unix"
)

// peerCredentials reads the connecting process identity from the socket.
func peerCredentials(fd int) (Peer, error) {
	pid, err := unix.GetsockoptInt(fd, unix.SOL_LOCAL, unix.LOCAL_PEERPID)
	if err != nil {
		return Peer{}, err
	}
	credentials, err := unix.GetsockoptXucred(fd, unix.SOL_LOCAL, unix.LOCAL_PEERCRED)
	if err != nil {
		return Peer{}, err
	}
	return Peer{PID: pid, UID: credentials.Uid}, nil
}

// lookupProcess reads the process name, parent, and saved set-user-ID through
// the kernel process table.
func lookupProcess(pid int) (processInfo, error) {
	info, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil {
		return processInfo{}, err
	}
	return processInfo{
		PID:      int(info.Proc.P_pid),
		PPID:     int(info.Eproc.Ppid),
		Comm:     string(bytes.TrimRight(info.Proc.P_comm[:], "\x00")),
		SavedUID: info.Eproc.Pcred.P_svuid,
	}, nil
}

// processExecutable returns the executable path behind pid.
func processExecutable(pid int) (string, error) {
	path, _, err := procArgs(pid)
	return path, err
}

// processArgs returns the argument vector behind pid.
func processArgs(pid int) ([]string, error) {
	_, args, err := procArgs(pid)
	return args, err
}

// procArgs parses KERN_PROCARGS2, whose buffer starts with argc, the executable
// path, NUL padding, then the argument vector.
func procArgs(pid int) (string, []string, error) {
	raw, err := unix.SysctlRaw("kern.procargs2", pid)
	if err != nil {
		return "", nil, err
	}
	if len(raw) < 4 {
		return "", nil, errors.New("short procargs buffer")
	}
	argc := int(binary.LittleEndian.Uint32(raw[:4]))
	rest := raw[4:]
	end := bytes.IndexByte(rest, 0)
	if end < 0 {
		return "", nil, errors.New("procargs buffer has no executable path")
	}
	path := string(rest[:end])
	rest = rest[end+1:]
	for len(rest) > 0 && rest[0] == 0 {
		rest = rest[1:]
	}
	args := make([]string, 0, min(argc, len(rest)))
	for len(args) < argc && len(rest) > 0 {
		next := bytes.IndexByte(rest, 0)
		if next < 0 {
			next = len(rest)
		}
		args = append(args, string(rest[:next]))
		if next == len(rest) {
			break
		}
		rest = rest[next+1:]
	}
	return path, args, nil
}
