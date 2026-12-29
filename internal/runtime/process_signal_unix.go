//go:build !windows

// This file implements Unix process-signal extraction for process subagent
// outcomes.
package runtime

import (
	"os"
	"syscall"
)

func processSignalName(ps *os.ProcessState) string {
	if ps == nil {
		return ""
	}
	if ws, ok := ps.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		return ws.Signal().String()
	}
	return ""
}
