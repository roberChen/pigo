//go:build !windows

// This file implements the POSIX half of internal/processlock: a non-blocking
// flock(2) plus the O_NOFOLLOW-guarded open that keeps owner files from being
// redirected through a symbolic link.
//
// The lock belongs to the open file description, so the kernel drops it when
// the owning process exits — even on a crash or SIGKILL. That property is what
// makes the probe trustworthy: a successful TryLock is proof the previous owner
// is gone, not a guess based on a timestamp.
package processlock

import (
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

// openNoFollow opens path without following a symbolic link in the final
// component. Linux reports a symlink as ELOOP, the BSDs as EMLINK.
func openNoFollow(path string, flag int) (*os.File, error) {
	f, err := os.OpenFile(path, flag|unix.O_NOFOLLOW, lockFilePerm)
	if err != nil {
		if errors.Is(err, unix.ELOOP) || errors.Is(err, unix.EMLINK) {
			return nil, fmt.Errorf("processlock: %s: %w", path, ErrSymlink)
		}
		return nil, err
	}
	return f, nil
}

// lockFile takes an exclusive, non-blocking flock on f. It reports (false, nil)
// on contention and a real error for anything else.
func lockFile(f *os.File) (bool, error) {
	err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EAGAIN) {
		return false, nil
	}
	return false, err
}

// unlockFile releases the flock on f.
func unlockFile(f *os.File) error {
	return unix.Flock(int(f.Fd()), unix.LOCK_UN)
}
