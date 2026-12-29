//go:build windows

// This file implements the cross-process artifact-store lock on Windows.
package session

import (
	"fmt"
	"os"
	"syscall"
	"unsafe"
)

var (
	kernel32         = syscall.NewLazyDLL("kernel32.dll")
	procLockFileEx   = kernel32.NewProc("LockFileEx")
	procUnlockFileEx = kernel32.NewProc("UnlockFileEx")
)

const (
	lockfileExclusiveLock = 0x00000002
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
	var ov syscall.Overlapped
	r1, _, callErr := procLockFileEx.Call(f.Fd(), uintptr(lockfileExclusiveLock), 0, 1, 0, uintptr(unsafe.Pointer(&ov)))
	if r1 == 0 {
		_ = f.Close()
		return nil, fmt.Errorf("artifact: LockFileEx: %w", callErr)
	}
	return func() {
		var unlock syscall.Overlapped
		_, _, _ = procUnlockFileEx.Call(f.Fd(), 0, 1, 0, uintptr(unsafe.Pointer(&unlock)))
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
