//go:build windows

// This file implements the Windows half of internal/processlock: a
// fail-immediately LockFileEx byte-range lock plus a reparse-point guard around
// the open.
//
// Windows releases the lock when the last handle closes, including when the
// process dies, so the same "TryLock succeeded == previous owner is dead"
// protocol holds. A symlink or another reparse point in the path is refused
// before and after the open: Windows has no O_NOFOLLOW, so the pre-open Lstat
// is best effort and the handle attributes close most of the race.
package processlock

import (
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/windows"
)

// openNoFollow opens path, refusing a symbolic link or reparse point.
func openNoFollow(path string, flag int) (*os.File, error) {
	if info, err := os.Lstat(path); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("processlock: %s: %w", path, ErrSymlink)
		}
		if !info.Mode().IsRegular() {
			return nil, fmt.Errorf("processlock: %s: %w", path, ErrNotRegular)
		}
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	f, err := os.OpenFile(path, flag, lockFilePerm)
	if err != nil {
		return nil, err
	}
	var fi windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(windows.Handle(f.Fd()), &fi); err != nil {
		_ = f.Close()
		return nil, err
	}
	if fi.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		_ = f.Close()
		return nil, fmt.Errorf("processlock: %s: %w", path, ErrSymlink)
	}
	return f, nil
}

// lockFile takes an exclusive, fail-immediately byte-range lock on f. It
// reports (false, nil) on contention and a real error for anything else.
func lockFile(f *os.File) (bool, error) {
	var overlapped windows.Overlapped
	err := windows.LockFileEx(windows.Handle(f.Fd()),
		windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY,
		0, 1, 0, &overlapped)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, windows.ERROR_LOCK_VIOLATION) || errors.Is(err, windows.ERROR_IO_PENDING) {
		return false, nil
	}
	return false, err
}

// unlockFile releases the byte-range lock on f.
func unlockFile(f *os.File) error {
	var overlapped windows.Overlapped
	return windows.UnlockFileEx(windows.Handle(f.Fd()), 0, 1, 0, &overlapped)
}
