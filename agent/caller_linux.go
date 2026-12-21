//go:build linux

package agent

import (
	"bytes"
	"os"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// peerOf asks the kernel who is on the other end of the socket fd.
func peerOf(fd int) Caller {
	cred, err := unix.GetsockoptUcred(fd, unix.SOL_SOCKET, unix.SO_PEERCRED)
	if err != nil {
		return unknownCaller
	}
	return Caller{PID: int(cred.Pid), UID: int(cred.Uid)}
}

// commandLine is pid's command line from /proc. The process table is the
// system's, not a file of the user's, so it is read directly and not
// through the runtime.
func commandLine(pid int) string {
	data, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/cmdline")
	if err != nil || len(data) == 0 {
		return ""
	}
	return joinArgs(strings.Split(string(bytes.TrimRight(data, "\x00")), "\x00"))
}

// parentOf is pid's parent, from /proc; zero when unknown.
func parentOf(pid int) int {
	data, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return 0
	}
	// pid (comm) state ppid ...: comm may hold anything, so read after the
	// last parenthesis.
	at := bytes.LastIndexByte(data, ')')
	if at < 0 {
		return 0
	}
	fields := strings.Fields(string(data[at+1:]))
	if len(fields) < 2 {
		return 0
	}
	ppid, _ := strconv.Atoi(fields[1])
	return ppid
}
