//go:build windows

// This file implements the Windows counterpart of process isolation: there is no
// POSIX process group to signal, so a program is stopped by killing it directly.
package sessionshell

import "os/exec"

// isolate is a no-op on Windows.
func isolate(cmd *exec.Cmd) {}

// killTree kills the program's process on Windows.
func killTree(cmd *exec.Cmd) error {
	if cmd == nil || cmd.Process == nil {
		return nil
	}
	return cmd.Process.Kill()
}
