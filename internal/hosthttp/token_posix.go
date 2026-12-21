//go:build !windows

// This file implements the POSIX half of the token-file permission check
// (spec-host-standard-interface §5.2, §5.4, TC-SEC-006/TC-SEC-018): the file
// must be a regular file, owned by the current effective user, with no group or
// other access at all.
package hosthttp

import (
	"fmt"
	"os"
	"syscall"
)

// validateTokenFile reports whether path is a safe token file. The error names
// only the path — never the content.
func validateTokenFile(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("hosthttp: token file %s: %w", path, err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("hosthttp: token file %s is not a regular file", path)
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("hosthttp: token file %s: cannot determine its owner", path)
	}
	if int(st.Uid) != os.Geteuid() {
		return fmt.Errorf("hosthttp: token file %s is not owned by the current user", path)
	}
	if perm := info.Mode().Perm(); perm&0o077 != 0 {
		return fmt.Errorf("hosthttp: token file %s must not be accessible by group or others (mode %04o, want 0600)", path, perm)
	}
	return nil
}
