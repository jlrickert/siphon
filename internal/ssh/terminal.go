package ssh

import (
	"os"
	"os/exec"
	"os/signal"
	"sync"
	"syscall"

	"golang.org/x/sys/unix"
)

// terminal is held while an ssh program has the terminal: only one process
// group can.
var terminal sync.Mutex

// lendTerminal prepares cmd, which is in a process group of its own, to ask
// a person at the terminal. It returns what starts it and what takes the
// terminal back, to be called whether it started or not.
//
// Only the terminal's foreground group may read it, and that same group is
// what a Ctrl-C interrupts. So cmd's group is the foreground one while it
// logs in, and siphon's again afterwards: a Ctrl-C at the prompt ends ssh,
// and a later one leaves it up for siphon to clean up through.
func lendTerminal(cmd *exec.Cmd) (start func() error, takeBack func()) {
	terminal.Lock()
	tty, err := os.OpenFile("/dev/tty", os.O_RDWR, 0)
	if err != nil {
		// No terminal, so ssh has none to ask on either.
		return cmd.Start, terminal.Unlock
	}
	release := func() {
		_ = tty.Close()
		terminal.Unlock()
	}
	fd, own := int(tty.Fd()), unix.Getpgrp()
	if group, err := unix.IoctlGetInt(fd, unix.TIOCGPGRP); err != nil || group != own {
		// In the background, siphon has no terminal to lend.
		return cmd.Start, release
	}
	cmd.SysProcAttr.Foreground, cmd.SysProcAttr.Ctty = true, fd
	start = func() error {
		// A Ctrl-Z would stop ssh alone, with siphon waiting for it out of
		// the shell's sight. A program starts ignoring what its parent does.
		signal.Ignore(syscall.SIGTSTP)
		defer signal.Reset(syscall.SIGTSTP)
		return cmd.Start()
	}
	return start, func() {
		// Taking it from the background stops a process that does not ignore
		// this signal.
		signal.Ignore(syscall.SIGTTOU)
		_ = unix.IoctlSetPointerInt(fd, unix.TIOCSPGRP, own)
		signal.Reset(syscall.SIGTTOU)
		release()
	}
}
