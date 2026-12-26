//go:build !windows

package runtime

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

// lockSpoolFile takes the exclusive, non-blocking lock belonging to the open
// file description. The kernel releases it on process death.
func lockSpoolFile(f *os.File) error {
	err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
	if errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EAGAIN) {
		return errSpoolLocked
	}
	return err
}

func unlockSpoolFile(f *os.File) error {
	return unix.Flock(int(f.Fd()), unix.LOCK_UN)
}
