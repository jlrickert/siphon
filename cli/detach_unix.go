//go:build !windows

package cli

import (
	"os/exec"
	"syscall"
)

// detach makes cmd a session of its own, so it outlives the terminal that
// started it.
func detach(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
}
