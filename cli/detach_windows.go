//go:build windows

package cli

import (
	"os/exec"
	"syscall"
)

// detachedProcess is DETACHED_PROCESS: no console of its own, and none
// shared with the one that started it.
const detachedProcess = 0x00000008

// detach makes cmd outlive the console that started it.
func detach(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: syscall.CREATE_NEW_PROCESS_GROUP | detachedProcess}
}
