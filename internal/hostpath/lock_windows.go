//go:build windows

// This file implements the Windows single-instance lock with LockFileEx: an
// exclusive, fail-immediately byte-range lock on the state directory's lock
// file. Windows releases the lock when the process exits (even on a crash), and
// a leftover lock file does not carry a lock, so it never blocks a new start.
package hostpath

import (
	"errors"
	"os"

	"golang.org/x/sys/windows"
)

// lockFile takes an exclusive non-blocking lock on one byte of f. Contention is
// ErrLocked; any other failure is a real error.
func lockFile(f *os.File) error {
	var ol windows.Overlapped
	err := windows.LockFileEx(windows.Handle(f.Fd()),
		windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY,
		0, 1, 0, &ol)
	if err == nil {
		return nil
	}
	if errors.Is(err, windows.ERROR_LOCK_VIOLATION) || errors.Is(err, windows.ERROR_IO_PENDING) {
		return ErrLocked
	}
	return err
}

// unlockFile releases the lock on f.
func unlockFile(f *os.File) error {
	var ol windows.Overlapped
	return windows.UnlockFileEx(windows.Handle(f.Fd()), 0, 1, 0, &ol)
}
