//go:build !windows

// This file implements the POSIX single-instance lock with flock(2): the lock
// belongs to the open file description and the kernel drops it when the process
// exits, so a crashed host never leaves a lock behind.
package hostpath

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

// lockFile takes an exclusive non-blocking flock on f. Contention is ErrLocked;
// any other failure is a real error.
func lockFile(f *os.File) error {
	err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
	if err == nil {
		return nil
	}
	if errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EAGAIN) {
		return ErrLocked
	}
	return err
}

// unlockFile releases the flock on f.
func unlockFile(f *os.File) error {
	if err := unix.Flock(int(f.Fd()), unix.LOCK_UN); err != nil {
		return err
	}
	return nil
}
