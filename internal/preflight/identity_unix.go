//go:build !windows

package preflight

import (
	"fmt"
	"os"
)

// identity describes the current process user for error messages.
func identity() string {
	uid, gid := os.Getuid(), os.Getgid()
	if uid < 0 {
		return ""
	}
	return fmt.Sprintf("uid %d, gid %d", uid, gid)
}

// numericIdentity returns the uid/gid a remediation command should target.
func numericIdentity() (uid, gid int, ok bool) {
	uid, gid = os.Getuid(), os.Getgid()
	if uid <= 0 {
		// uid 0 does not have a permission problem to solve, so the hint would be noise.
		return 0, 0, false
	}
	return uid, gid, true
}
