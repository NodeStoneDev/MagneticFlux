package mojang

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestBuildDownloadItem_EscapesPortInLocalPath asserts that a normalized host carrying an
// explicit non-default port ("host:port") never leaks the ':' into the on-disk cache path,
// which is illegal in a Windows path component. The BT v2 file tree key (Segments/RelKey)
// must keep the original, unescaped form so that infohashes stay stable across platforms.
func TestBuildDownloadItem_EscapesPortInLocalPath(t *testing.T) {
	cacheDir := t.TempDir()
	eng := NewEngine(cacheDir, 1, 5*time.Second, 0)

	item, err := eng.BuildDownloadItem("http://127.0.0.1:59138/mc/game/version_manifest_v2.json", "", 0, true)
	if err != nil {
		t.Fatalf("BuildDownloadItem: %v", err)
	}

	// File tree identity must remain untouched.
	if got, want := item.Segments[0], "127.0.0.1:59138"; got != want {
		t.Errorf("Segments[0] = %q, want %q (BT v2 file tree key must keep the port)", got, want)
	}
	if got, want := item.RelKey, "127.0.0.1:59138/mc/game/version_manifest_v2.json"; got != want {
		t.Errorf("RelKey = %q, want %q", got, want)
	}

	// Local cache path must be filesystem-safe and still mirror the tree layout.
	fileSeg := localSegment(item.Segments[0])
	wantPath := filepath.Join(cacheDir, "files", fileSeg, "mc", "game", "version_manifest_v2.json")
	if item.LocalPath != wantPath {
		t.Errorf("LocalPath = %q, want %q", item.LocalPath, wantPath)
	}
	if strings.Contains(filepath.Base(filepath.Dir(filepath.Dir(item.LocalPath))), ":") {
		t.Errorf("LocalPath still contains ':' in a path component: %q", item.LocalPath)
	}
	if rel, err := filepath.Rel(cacheDir, item.LocalPath); err == nil && strings.Contains(rel, ":") {
		t.Errorf("LocalPath must not contain ':' below cacheDir: %q", rel)
	}

	// The directory must actually be creatable on the host filesystem.
	if err := os.MkdirAll(filepath.Dir(item.LocalPath), 0o755); err != nil {
		t.Fatalf("mkdir for escaped local path failed: %v", err)
	}
}

// TestBuildDownloadItem_DefaultPortStripped mirrors production Mojang URLs, whose implicit
// 443 port is removed during normalization and therefore needs no escaping.
func TestBuildDownloadItem_DefaultPortStripped(t *testing.T) {
	cacheDir := t.TempDir()
	eng := NewEngine(cacheDir, 1, 5*time.Second, 0)

	item, err := eng.BuildDownloadItem("https://piston-meta.mojang.com/v1/packages/ab/1.21.4.json", "", 0, true)
	if err != nil {
		t.Fatalf("BuildDownloadItem: %v", err)
	}
	if got, want := item.Segments[0], "piston-meta.mojang.com"; got != want {
		t.Errorf("Segments[0] = %q, want %q", got, want)
	}
	wantPath := filepath.Join(cacheDir, "files", "piston-meta.mojang.com", "v1", "packages", "ab", "1.21.4.json")
	if item.LocalPath != wantPath {
		t.Errorf("LocalPath = %q, want %q", item.LocalPath, wantPath)
	}
	if rel, err := filepath.Rel(cacheDir, item.LocalPath); err == nil && strings.Contains(rel, ":") {
		t.Errorf("LocalPath must not contain ':' below cacheDir: %q", rel)
	}
}
