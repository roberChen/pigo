//go:build !windows

// This file implements the POSIX no-follow open used for log part files: the
// file is opened with O_NOFOLLOW so a symbolic link planted in the process
// directory cannot redirect writes outside it, and the opened descriptor is
// verified to be a regular file.
package logging

import (
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

// openFileNoFollow opens path without following a symbolic link in the final
// component. Linux reports a symlink as ELOOP, the BSDs as EMLINK.
func openFileNoFollow(path string, flag int, perm os.FileMode) (*os.File, error) {
	f, err := os.OpenFile(path, flag|unix.O_NOFOLLOW, perm)
	if err != nil {
		if errors.Is(err, unix.ELOOP) || errors.Is(err, unix.EMLINK) {
			return nil, fmt.Errorf("%s: %w", path, errSymlink)
		}
		return nil, err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	if !info.Mode().IsRegular() {
		_ = f.Close()
		return nil, fmt.Errorf("%s: %w", path, errNotRegular)
	}
	return f, nil
}
