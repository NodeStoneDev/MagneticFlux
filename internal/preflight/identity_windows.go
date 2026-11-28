//go:build windows

package preflight

// identity is empty on Windows: the process runs with the token of whoever started it, and
// there is no uid/gid to print or to suggest in a chown command.
func identity() string { return "" }

// numericIdentity has no meaning on Windows, so the hint falls back to the generic wording.
func numericIdentity() (uid, gid int, ok bool) { return 0, 0, false }
