//go:build !windows

// This file implements Unix process-group isolation for programs a command
// runs. A program starts in its own group so a cancel kills it and anything it
// forked, instead of orphaning grandchildren.
package sessionshell

import (
	"os/exec"
	"syscall"
)

// isolate puts cmd in a new process group.
func isolate(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = true
}

// killTree SIGKILLs cmd's process group, falling back to the process itself.
func killTree(cmd *exec.Cmd) error {
	if cmd == nil || cmd.Process == nil {
		return nil
	}
	if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); err != nil {
		return cmd.Process.Kill()
	}
	return nil
}
