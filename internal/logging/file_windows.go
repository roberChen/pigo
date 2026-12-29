//go:build windows

// This file implements the Windows no-reparse open used for log part files.
// Windows has no O_NOFOLLOW, so the path is checked with Lstat before the open
// and the opened handle's attributes are checked for a reparse point after it:
// a symlink or junction planted in the process directory cannot redirect writes
// outside it.
package logging

import (
	"fmt"
	"os"

	"golang.org/x/sys/windows"
)

// openFileNoFollow opens path, refusing symbolic links and reparse points.
func openFileNoFollow(path string, flag int, perm os.FileMode) (*os.File, error) {
	if info, err := os.Lstat(path); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("%s: %w", path, errSymlink)
		}
		if !info.Mode().IsRegular() {
			return nil, fmt.Errorf("%s: %w", path, errNotRegular)
		}
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	f, err := os.OpenFile(path, flag, perm)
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
		return nil, fmt.Errorf("%s: %w", path, errSymlink)
	}
	return f, nil
}
