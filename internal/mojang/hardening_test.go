package mojang

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestLocalSegmentSanitizesWindowsHostileNames covers the Windows traps that silently corrupt or
// lose cached files: reserved device names, trailing dots/spaces and the host:port separator.
func TestLocalSegmentSanitizesWindowsHostileNames(t *testing.T) {
	cases := map[string]string{
		"127.0.0.1:59138": "127.0.0.1_59138",
		"CON":             "CON_",
		"con":             "con_",
		"aux.txt":         "aux.txt_",
		"NUL.json":        "NUL.json_",
		"com1":            "com1_",
		"lpt9":            "lpt9_",
		"name.":           "name_",
		"name ":           "name_",
		"name. .":         "name_",
		"":                "_",
		"normal.json":     "normal.json",
	}
	for in, want := range cases {
		if got := localSegment(in); got != want {
			t.Errorf("localSegment(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestBuildDownloadItem_KeepsPathsInsideCacheDir is the regression guard for the traversal class:
// whatever the upstream URL looks like, the resulting cache path must stay under cacheDir and the
// BT v2 segments must never contain a separator or a dot-segment.
func TestBuildDownloadItem_KeepsPathsInsideCacheDir(t *testing.T) {
	hostile := []string{
		"https://h.example.com/a/%2e%2e/%2e%2e/%2e%2e/evil.txt",
		"https://h.example.com/a%2F..%2F..%2F..%2Fescape/x.txt",
		"https://h.example.com/a%5C..%5C..%5C..%5Cevil/x.txt",
		"https://h.example.com/..%2f..%2f..%2f..%2fWindows%2fSystem32%2fx.dll",
		"https://../x",
		"https://h.example.com/a/./b/../c.txt",
		"https://h.example.com/%00/x",
		"https://h.example.com/" + strings.Repeat("deep/", 200) + "x",
	}

	for _, raw := range hostile {
		cacheDir := t.TempDir()
		eng := NewEngine(cacheDir, 1, 5*time.Second, 0)
		item, err := eng.BuildDownloadItem(raw, "", 0, false)
		if err != nil {
			continue // rejecting the URL outright is the preferred outcome
		}
		for _, seg := range item.Segments {
			if seg == ".." || seg == "." {
				t.Errorf("%s: segment %q survived normalization", raw, seg)
			}
			if strings.ContainsAny(seg, "/\\") {
				t.Errorf("%s: segment %q still contains a path separator", raw, seg)
			}
			if strings.ContainsRune(seg, 0) {
				t.Errorf("%s: segment %q contains NUL", raw, seg)
			}
		}
		rel, relErr := filepath.Rel(cacheDir, item.LocalPath)
		if relErr != nil || rel == ".." || filepath.IsAbs(rel) ||
			strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			t.Errorf("%s: LocalPath %q escapes cacheDir", raw, item.LocalPath)
		}
	}
}

// TestIsLocalFileValidRefusesUnverifiableFile locks in the fix for the "any non-empty file in the
// cache is good enough" behaviour, which let an unrelated file (including a private key placed in
// the cache tree) be packed and published as the requested artifact.
func TestIsLocalFileValidRefusesUnverifiableFile(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "artifact.bin")
	if err := os.WriteFile(p, []byte("not what was asked for"), 0o644); err != nil {
		t.Fatal(err)
	}

	if isLocalFileValid(p, "", 0) {
		t.Error("a file with no expected digest must not be treated as valid")
	}
	if isLocalFileValid(p, "", int64(len("not what was asked for"))) {
		t.Error("a matching size alone must not make an unverifiable file valid")
	}
	// A real digest still validates normally.
	sum := sha1.Sum([]byte("not what was asked for"))
	if !isLocalFileValid(p, hex.EncodeToString(sum[:]), 0) {
		t.Error("a file matching its expected SHA-1 must be accepted")
	}
}

// TestEnsureDownloadedRejectsOversizeBody proves the transfer is bounded by the declared size,
// so a hostile or broken upstream cannot fill the cache disk.
func TestEnsureDownloadedRejectsOversizeBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(strings.Repeat("x", 4096)))
	}))
	defer srv.Close()

	cacheDir := t.TempDir()
	eng := NewEngine(cacheDir, 1, 5*time.Second, 0)
	eng.SetAllowPrivateEgress(true)

	item, err := eng.BuildDownloadItem(srv.URL+"/big.bin", "", 16, false)
	if err != nil {
		t.Fatalf("BuildDownloadItem: %v", err)
	}
	if err := eng.EnsureDownloaded(context.Background(), item); err == nil {
		t.Fatal("expected an oversize-body error, got nil")
	} else if !strings.Contains(err.Error(), "exceeded") {
		t.Fatalf("error %q does not mention the size limit", err)
	}
	if _, statErr := os.Stat(item.LocalPath); !os.IsNotExist(statErr) {
		t.Errorf("partial file %q was left behind", item.LocalPath)
	}
}

// TestFetchRawRejectsDeclaredOversizeBody checks the cheap pre-check: a document that announces an
// excessive Content-Length is refused before anything is buffered.
func TestFetchRawRejectsDeclaredOversizeBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(MaxRawResponseBytes+1))
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	eng := NewEngine(t.TempDir(), 1, 5*time.Second, 0)
	eng.SetAllowPrivateEgress(true)

	if _, err := eng.FetchRaw(context.Background(), srv.URL+"/manifest.json"); err == nil {
		t.Fatal("expected an oversize rejection, got nil")
	} else if !strings.Contains(err.Error(), strconv.Itoa(MaxRawResponseBytes)) {
		t.Fatalf("error %q does not mention the byte limit", err)
	}
}

// TestDownloadBatchPropagatesCancellation is the regression guard for a batch that returned a nil
// error while only part of the files had been fetched, letting the caller pack an incomplete set.
func TestDownloadBatchPropagatesCancellation(t *testing.T) {
	cacheDir := t.TempDir()
	eng := NewEngine(cacheDir, 2, 5*time.Second, 0)
	eng.SetAllowPrivateEgress(true)

	items := make([]*DownloadItem, 0, 4)
	for i := 0; i < 4; i++ {
		p := filepath.Join(cacheDir, "files", fmt.Sprintf("f%d.bin", i))
		items = append(items, &DownloadItem{
			NormalizedURL: fmt.Sprintf("https://example.invalid/f%d.bin", i),
			Segments:      []string{"example.invalid", fmt.Sprintf("f%d.bin", i)},
			RelKey:        fmt.Sprintf("example.invalid/f%d.bin", i),
			LocalPath:     p,
		})
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if err := eng.downloadBatch(ctx, items); err == nil {
		t.Fatal("cancelled batch reported success; callers would pack an incomplete file set")
	}
}
