//go:build darwin

package agent

import (
	"bytes"
	"encoding/binary"

	"golang.org/x/sys/unix"
)

// peerOf asks the kernel who is on the other end of the socket fd.
func peerOf(fd int) Caller {
	c := unknownCaller
	if pid, err := unix.GetsockoptInt(fd, unix.SOL_LOCAL, unix.LOCAL_PEERPID); err == nil {
		c.PID = pid
	}
	if cred, err := unix.GetsockoptXucred(fd, unix.SOL_LOCAL, unix.LOCAL_PEERCRED); err == nil {
		c.UID = int(cred.Uid)
	}
	return c
}

// commandLine is pid's command line, from kern.procargs2: the argument
// count, the executable's path, padding, then the arguments, each ending in
// a NUL.
func commandLine(pid int) string {
	data, err := unix.SysctlRaw("kern.procargs2", pid)
	if err != nil || len(data) < 4 {
		return ""
	}
	argc := int(binary.LittleEndian.Uint32(data))
	rest := data[4:]
	end := bytes.IndexByte(rest, 0)
	if end < 0 {
		return ""
	}
	rest = bytes.TrimLeft(rest[end:], "\x00")
	args := make([]string, 0, argc)
	for len(args) < argc && len(rest) > 0 {
		end := bytes.IndexByte(rest, 0)
		if end < 0 {
			end = len(rest)
		}
		args = append(args, string(rest[:end]))
		rest = rest[min(end+1, len(rest)):]
	}
	return joinArgs(args)
}

// parentOf is pid's parent; zero when unknown.
func parentOf(pid int) int {
	info, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil {
		return 0
	}
	return int(info.Eproc.Ppid)
}
