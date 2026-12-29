//go:build windows

// This file implements the Windows stub for process-signal extraction.
package runtime

import "os"

func processSignalName(*os.ProcessState) string { return "" }
