//go:build linux

package askpass

import (
	"fmt"
	"os"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// peerCredentials reads the connecting process identity from the socket.
func peerCredentials(fd int) (Peer, error) {
	credentials, err := unix.GetsockoptUcred(fd, unix.SOL_SOCKET, unix.SO_PEERCRED)
	if err != nil {
		return Peer{}, err
	}
	return Peer{PID: int(credentials.Pid), UID: credentials.Uid}, nil
}

// lookupProcess reads the process name, parent, and saved set-user-ID from
// procfs.
func lookupProcess(pid int) (processInfo, error) {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	if err != nil {
		return processInfo{}, err
	}
	info := processInfo{PID: pid}
	for _, line := range strings.Split(string(data), "\n") {
		key, value, found := strings.Cut(line, ":")
		if !found {
			continue
		}
		value = strings.TrimSpace(value)
		switch key {
		case "Name":
			info.Comm = value
		case "PPid":
			info.PPID, _ = strconv.Atoi(value)
		case "Uid":
			// Real, effective, saved, filesystem.
			fields := strings.Fields(value)
			if len(fields) >= 3 {
				saved, parseErr := strconv.ParseUint(fields[2], 10, 32)
				if parseErr == nil {
					info.SavedUID = uint32(saved)
				}
			}
		}
	}
	if info.PPID == 0 && pid != 1 {
		return processInfo{}, fmt.Errorf("read parent of process %d", pid)
	}
	return info, nil
}

// processExecutable returns the executable path behind pid.
func processExecutable(pid int) (string, error) {
	return os.Readlink(fmt.Sprintf("/proc/%d/exe", pid))
}

// processArgs returns the argument vector behind pid.
func processArgs(pid int) ([]string, error) {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
	if err != nil {
		return nil, err
	}
	trimmed := strings.TrimRight(string(data), "\x00")
	if trimmed == "" {
		return nil, nil
	}
	return strings.Split(trimmed, "\x00"), nil
}
