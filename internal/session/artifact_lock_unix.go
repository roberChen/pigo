//go:build !windows

// This file implements the cross-process artifact-store lock on Unix.
package session

import (
	"fmt"
	"os"
	"syscall"
)

func lockArtifactRoot(rf *os.Root) (func(), error) {
	info, err := rf.Lstat(".lock")
	if err == nil && (!info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0) {
		return nil, fmt.Errorf("artifact: lock path is not a regular file")
	}
	f, err := rf.OpenFile(".lock", os.O_CREATE|os.O_RDWR, artifactFilePerm)
	if err != nil {
		return nil, fmt.Errorf("artifact: open lock: %w", err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("artifact: lock: %w", err)
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
	}, nil
}

func rejectSymlinkDir(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("artifact: stat %s: %w", path, err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return fmt.Errorf("artifact: %s is not a real directory", path)
	}
	return nil
}
