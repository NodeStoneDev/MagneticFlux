package mojang

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// newIntegrityEngine builds an engine pointed at a test server. The caller owns the handler.
func newIntegrityEngine(t *testing.T, handler http.HandlerFunc) (*Engine, *httptest.Server) {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	e := NewEngine(t.TempDir(), 2, 0, 0)
	e.allowPrivateEgress.Store(true)
	return e, srv
}

// TestDownloadRejectsSHA1Mismatch pins the one integrity check that stands between a compromised or
// broken mirror and the cache: the payload must hash to the digest the Mojang manifest promised.
//
// Without this test the check can be deleted outright and every other test still passes — the
// mutation audit found exactly that ("download does not verify SHA-1" survived the whole suite).
func TestDownloadRejectsSHA1Mismatch(t *testing.T) {
	body := []byte("this is not the artifact the manifest promised")
	e, srv := newIntegrityEngine(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(body)
	})

	wrong := sha1.Sum([]byte("something else entirely"))
	item, err := e.BuildDownloadItem(srv.URL+"/v1/packages/artifact.jar", hex.EncodeToString(wrong[:]), int64(len(body)), false)
	if err != nil {
		t.Fatalf("BuildDownloadItem: %v", err)
	}

	err = e.EnsureDownloaded(context.Background(), item)
	if err == nil {
		t.Fatal("EnsureDownloaded accepted a payload whose SHA-1 did not match the manifest")
	}
	if !strings.Contains(err.Error(), "sha1 mismatch") {
		t.Errorf("error should name the mismatch, got: %v", err)
	}
	if _, statErr := os.Stat(item.LocalPath); statErr == nil {
		t.Errorf("a rejected payload must not be left in the cache at %s", item.LocalPath)
	}
}

// TestDownloadAcceptsCorrectSHA1 is the other half: if the digest matches, the file must land, or
// the test above could be satisfied by a downloader that rejects everything.
func TestDownloadAcceptsCorrectSHA1(t *testing.T) {
	body := []byte("the real artifact")
	want := sha1.Sum(body)
	e, srv := newIntegrityEngine(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(body)
	})

	item, err := e.BuildDownloadItem(srv.URL+"/v1/packages/artifact.jar", hex.EncodeToString(want[:]), int64(len(body)), false)
	if err != nil {
		t.Fatalf("BuildDownloadItem: %v", err)
	}
	if err := e.EnsureDownloaded(context.Background(), item); err != nil {
		t.Fatalf("EnsureDownloaded rejected a correct payload: %v", err)
	}
	got, err := os.ReadFile(item.LocalPath)
	if err != nil {
		t.Fatalf("payload was not written: %v", err)
	}
	if string(got) != string(body) {
		t.Errorf("cached bytes = %q, want %q", got, body)
	}
}

// TestDownloadRejectsTruncatedBody checks the declared size is enforced, so a connection dropped
// mid-transfer cannot leave a short file that later looks valid by size.
func TestDownloadRejectsTruncatedBody(t *testing.T) {
	full := []byte(strings.Repeat("y", 2048))
	want := sha1.Sum(full)
	e, srv := newIntegrityEngine(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(full[:100]) // short response
	})

	item, err := e.BuildDownloadItem(srv.URL+"/v1/packages/short.jar", hex.EncodeToString(want[:]), int64(len(full)), false)
	if err != nil {
		t.Fatalf("BuildDownloadItem: %v", err)
	}
	if err := e.EnsureDownloaded(context.Background(), item); err == nil {
		t.Fatal("EnsureDownloaded accepted a truncated payload")
	}
	if _, statErr := os.Stat(item.LocalPath); statErr == nil {
		t.Errorf("a truncated payload must not be left in the cache at %s", item.LocalPath)
	}
}

// TestCachedFileWithChangedContentIsRedownloaded guards the "reuse what is on disk" shortcut: a file
// whose size still matches but whose bytes changed must be refetched, not trusted.
func TestCachedFileWithChangedContentIsRedownloaded(t *testing.T) {
	body := []byte("fresh content")
	want := sha1.Sum(body)
	e, srv := newIntegrityEngine(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(body)
	})

	item, err := e.BuildDownloadItem(srv.URL+"/v1/packages/artifact.jar", hex.EncodeToString(want[:]), int64(len(body)), false)
	if err != nil {
		t.Fatalf("BuildDownloadItem: %v", err)
	}
	if err := os.MkdirAll(filepath.Dir(item.LocalPath), 0o755); err != nil {
		t.Fatal(err)
	}
	// Same length, different bytes: a size-only check would accept this.
	if err := os.WriteFile(item.LocalPath, []byte(strings.Repeat("z", len(body))), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := e.EnsureDownloaded(context.Background(), item); err != nil {
		t.Fatalf("EnsureDownloaded: %v", err)
	}
	got, err := os.ReadFile(item.LocalPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(body) {
		t.Errorf("stale cache was reused: %q", got)
	}
}
