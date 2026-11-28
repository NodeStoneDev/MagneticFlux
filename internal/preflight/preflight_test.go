package preflight

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestVerifyCreatesMissingDirectories(t *testing.T) {
	root := t.TempDir()
	nested := filepath.Join(root, "a", "b", "c")

	if err := Verify([]Check{{Purpose: "cache", Path: nested}}); err != nil {
		t.Fatalf("Verify: %v", err)
	}
	info, err := os.Stat(nested)
	if err != nil {
		t.Fatalf("directory was not created: %v", err)
	}
	if !info.IsDir() {
		t.Fatalf("%s is not a directory", nested)
	}
}

func TestVerifyLeavesNoProbeFilesBehind(t *testing.T) {
	dir := t.TempDir()
	if err := Verify([]Check{{Purpose: "cache", Path: dir}}); err != nil {
		t.Fatalf("Verify: %v", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("write probe was left behind: %v", entries)
	}
}

func TestVerifySkipsEmptyPaths(t *testing.T) {
	// An empty path means "this feature is disabled"; failing on it would reject valid configs
	// that leave http_serve_dir unset.
	if err := Verify([]Check{{Purpose: "unused", Path: ""}, {Purpose: "blank", Path: "   "}}); err != nil {
		t.Fatalf("Verify: %v", err)
	}
}

func TestVerifyReportsEveryFailureAtOnce(t *testing.T) {
	root := t.TempDir()
	blocker := filepath.Join(root, "blocker")
	if err := os.WriteFile(blocker, []byte("not a directory"), 0o644); err != nil {
		t.Fatalf("write blocker: %v", err)
	}

	// Two paths under a regular file: MkdirAll fails for both, and the operator must learn about
	// both in a single run instead of one restart per broken mount.
	first := filepath.Join(blocker, "cache")
	second := filepath.Join(blocker, "state")

	err := Verify([]Check{
		{Purpose: "asset cache", Path: first},
		{Purpose: "state file directory", Path: second},
	})
	if err == nil {
		t.Fatal("expected an error for unwritable paths")
	}

	var preflightErr *Error
	if !errors.As(err, &preflightErr) {
		t.Fatalf("error is not *preflight.Error: %T", err)
	}
	if len(preflightErr.Failures) != 2 {
		t.Fatalf("got %d failures, want 2: %v", len(preflightErr.Failures), preflightErr.Failures)
	}

	msg := err.Error()
	for _, want := range []string{"asset cache", "state file directory", first, second, "hint:"} {
		if !strings.Contains(msg, want) {
			t.Errorf("message is missing %q:\n%s", want, msg)
		}
	}
	// The underlying path error must stay reachable so callers can still ask "is this EACCES?".
	underlying := preflightErr.Unwrap()
	if underlying == nil {
		t.Fatal("Unwrap returned nil, hiding the underlying filesystem error")
	}
	var pathErr *fs.PathError
	if !errors.As(underlying, &pathErr) {
		t.Fatalf("unwrapped error is %T, want *fs.PathError", underlying)
	}
}

func TestErrorMessageNamesTheMountCase(t *testing.T) {
	root := t.TempDir()
	blocker := filepath.Join(root, "blocker")
	if err := os.WriteFile(blocker, []byte("x"), 0o644); err != nil {
		t.Fatalf("write blocker: %v", err)
	}

	err := Verify([]Check{{Purpose: "asset cache", Path: filepath.Join(blocker, "cache")}})
	if err == nil {
		t.Fatal("expected an error")
	}
	msg := err.Error()
	for _, want := range []string{"cannot write to 1 required directory", "volume", "named volume"} {
		if !strings.Contains(msg, want) {
			t.Errorf("message is missing %q:\n%s", want, msg)
		}
	}
}
