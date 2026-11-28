// Package preflight verifies that every directory the provider has to write to is actually
// writable, and turns the most common container failure into one actionable message.
//
// The motivating case is a bind mount: `./data:/app/data` shadows the directories the image
// created for its own user, so the container inherits whatever uid owns the host directory.
// The provider then dies on `mkdir data/output: permission denied` from somewhere deep in
// startup, which says nothing about mounts, uids, or how to fix it.
package preflight

import (
	"fmt"
	"os"
	"strings"
)

// Check is one directory the provider must be able to write into.
type Check struct {
	Purpose string // human-readable role, e.g. "asset cache"
	Path    string // directory path; created if missing
}

// Failure records one directory that could not be prepared.
type Failure struct {
	Purpose string
	Path    string
	Err     error
}

// Error is returned by Verify when at least one directory is unusable. It renders every
// failure plus a remediation hint, because stopping at the first one sends operators through
// one restart per broken mount.
type Error struct {
	Failures []Failure
}

func (e *Error) Error() string {
	var b strings.Builder
	if len(e.Failures) == 1 {
		b.WriteString("the provider cannot write to 1 required directory")
	} else {
		fmt.Fprintf(&b, "the provider cannot write to %d required directories", len(e.Failures))
	}
	if who := identity(); who != "" {
		fmt.Fprintf(&b, " (running as %s)", who)
	}
	b.WriteString(":\n")
	for _, f := range e.Failures {
		fmt.Fprintf(&b, "  - %s %s: %v\n", f.Purpose, f.Path, f.Err)
	}
	b.WriteString(remediation())
	return b.String()
}

// Unwrap exposes the first underlying error so errors.Is/As keep working.
func (e *Error) Unwrap() error {
	if len(e.Failures) == 0 {
		return nil
	}
	return e.Failures[0].Err
}

// Verify creates each directory (if missing) and proves it is writable by actually creating
// and removing a probe file. Checking permission bits is not enough: the bits can say
// "writable" while an overlay or a read-only bind mount refuses the write anyway.
func Verify(checks []Check) error {
	var failures []Failure
	for _, c := range checks {
		if strings.TrimSpace(c.Path) == "" {
			continue
		}
		if err := ensureWritable(c.Path); err != nil {
			failures = append(failures, Failure{Purpose: c.Purpose, Path: c.Path, Err: err})
		}
	}
	if len(failures) == 0 {
		return nil
	}
	return &Error{Failures: failures}
}

func ensureWritable(dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".write-probe-*")
	if err != nil {
		return err
	}
	name := f.Name()
	// The probe must not be left behind even when the close or the removal fails.
	defer func() { _ = os.Remove(name) }()
	return f.Close()
}

// remediation explains the usual cause. It names the concrete commands instead of describing
// the concept: "make sure the volume is writable" has never helped anyone.
func remediation() string {
	var b strings.Builder
	b.WriteString("hint: these paths usually live on a volume whose owner is not the process user.\n")
	if uid, gid, ok := numericIdentity(); ok {
		b.WriteString("      Either give the host directory to this user:\n")
		fmt.Fprintf(&b, "        sudo chown -R %d:%d <host path>\n", uid, gid)
		b.WriteString("      ... or let the entrypoint do it at startup (the default in docker-compose.yml):\n")
		fmt.Fprintf(&b, "        MF_UID=%d MF_GID=%d docker compose up -d\n", uid, gid)
	} else {
		b.WriteString("      On Linux with a bind mount:\n")
		b.WriteString("        sudo chown -R <container uid>:<container gid> <host path>\n")
	}
	b.WriteString("      A named volume avoids the question entirely: Docker seeds it with the image's ownership.\n")
	return b.String()
}
