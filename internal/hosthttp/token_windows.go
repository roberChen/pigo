//go:build windows

// This file implements the Windows half of the token-file permission check
// (spec-host-standard-interface §5.2, §5.4, TC-SEC-006/TC-SEC-018): the file
// must be a regular file whose owner is the current user and whose DACL grants
// access to nobody else. os.Chmod cannot express 0600 on Windows, so — like
// hostpath's file primitives — the check reads the security descriptor.
package hosthttp

import (
	"errors"
	"fmt"
	"os"
	"unsafe"

	"golang.org/x/sys/windows"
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
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT,
		windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil || sd == nil {
		return fmt.Errorf("hosthttp: token file %s: cannot read its security descriptor", path)
	}
	owner, _, err := sd.Owner()
	if err != nil || owner == nil {
		return fmt.Errorf("hosthttp: token file %s: cannot determine its owner", path)
	}
	user, err := currentUserSID()
	if err != nil {
		return fmt.Errorf("hosthttp: token file %s: cannot determine the current user", path)
	}
	if !owner.Equals(user) {
		return fmt.Errorf("hosthttp: token file %s is not owned by the current user", path)
	}
	dacl, _, err := sd.DACL()
	if err != nil || dacl == nil {
		return fmt.Errorf("hosthttp: token file %s has no access control list", path)
	}
	for i := uint32(0); i < uint32(dacl.AceCount); i++ {
		var ace *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(dacl, i, &ace); err != nil || ace == nil {
			return fmt.Errorf("hosthttp: token file %s: cannot inspect its access control list", path)
		}
		// An access-allowed ACE that names anyone but the current user is a
		// widening of the token file's permissions.
		if ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE {
			continue
		}
		sid := (*windows.SID)(unsafe.Pointer(&ace.SidStart))
		if !sid.Equals(user) {
			return fmt.Errorf("hosthttp: token file %s grants access to another user", path)
		}
	}
	return nil
}

// currentUserSID returns the SID of the process's user, the identity a token
// file must be owned by and restricted to.
func currentUserSID() (*windows.SID, error) {
	tok, err := windows.OpenCurrentProcessToken()
	if err != nil {
		return nil, fmt.Errorf("open process token: %w", err)
	}
	defer tok.Close()
	user, err := tok.GetTokenUser()
	if err != nil {
		return nil, fmt.Errorf("get token user: %w", err)
	}
	if user.User.Sid == nil {
		return nil, errors.New("token has no user SID")
	}
	return user.User.Sid, nil
}
