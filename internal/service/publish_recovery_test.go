package service

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/NodeStoneDev/magneticflux/internal/config"
)

func sha1HexBytes(b []byte) string {
	sum := sha1.Sum(b)
	return hex.EncodeToString(sum[:])
}

func backdate(t *testing.T, path string, age time.Duration) {
	t.Helper()
	old := time.Now().Add(-age)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatalf("backdate %s: %v", path, err)
	}
}

// newTinyUpstream serves the smallest possible Mojang layout: one release, one client jar and one
// library. Keeping it this small makes the packer, the downloader and the publisher all execute
// for real without the test depending on the network.
func newTinyUpstream(t *testing.T) *httptest.Server {
	t.Helper()
	jar := []byte("client-jar-bytes")
	lib := []byte("library-bytes")

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		base := srv.URL
		verJSON := fmt.Sprintf(`{
  "id": "1.21.3",
  "downloads": {
    "client": {"sha1": "%s", "size": %d, "url": "%s/v1/objects/%s/client.jar"}
  },
  "libraries": [
    {"name": "com.mojang:logging:1.1.1", "downloads": {"artifact": {"path": "com/mojang/logging/1.1.1/logging-1.1.1.jar", "sha1": "%s", "size": %d, "url": "%s/maven/logging-1.1.1.jar"}}}
  ]
}`, sha1HexBytes(jar), len(jar), base, sha1HexBytes(jar), sha1HexBytes(lib), len(lib), base)

		switch {
		case r.URL.Path == "/mc/game/version_manifest_v2.json":
			manifest := fmt.Sprintf(
				`{"latest":{"release":"1.21.3","snapshot":"1.21.3"},"versions":[{"id":"1.21.3","type":"release","url":"%s/v1/packages/%s/1.21.3.json","sha1":"%s"}]}`,
				base, sha1HexBytes([]byte(verJSON)), sha1HexBytes([]byte(verJSON)))
			_, _ = w.Write([]byte(manifest))
		case strings.Contains(r.URL.Path, "/v1/packages/"):
			_, _ = w.Write([]byte(verJSON))
		case strings.HasSuffix(r.URL.Path, "client.jar"):
			_, _ = w.Write(jar)
		case strings.HasSuffix(r.URL.Path, "logging-1.1.1.jar"):
			_, _ = w.Write(lib)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func tinyConfig(t *testing.T, tmpDir, manifestURL string, buckets []config.BucketConfig) *config.Config {
	t.Helper()
	cfg := config.DefaultConfig()
	cfg.Server.WorkerID = "magneticflux-test-worker"
	cfg.Server.Namespace = "minecraft"
	cfg.Storage.CacheDir = filepath.Join(tmpDir, "cache")
	cfg.Storage.StateFile = filepath.Join(tmpDir, "state.json")
	cfg.Server.HTTPListen = ""
	cfg.Server.HTTPServeDir = ""
	cfg.Protocols.Enabled = []string{"v011"}
	cfg.Mojang.ManifestURL = manifestURL
	cfg.Mojang.Whitelist = config.WhitelistConfig{
		AllowTypes:    []string{"release"},
		MajorVersions: []string{"1.21"},
	}
	cfg.Packer.PieceLength = 16384
	cfg.Minisign = config.MinisignConfig{
		PrivateKeyPath: filepath.Join(tmpDir, "keys", "minisign.key"),
		AutoGenerate:   true,
	}
	cfg.Buckets = buckets
	return cfg
}

// TestPublishFailureIsRetriedAndRecovers is the regression test for the worst failure in the
// review: a publish that failed on one bucket advanced the revision but left no manifest, and
// every later cycle then took the "nothing to do" early exit, so the manifest never appeared.
func TestPublishFailureIsRetriedAndRecovers(t *testing.T) {
	srv := newTinyUpstream(t)
	tmpDir := t.TempDir()

	goodDir := filepath.Join(tmpDir, "output", "good")
	brokenDir := filepath.Join(tmpDir, "output", "broken")
	// A regular file where the bucket directory should be makes every write into it fail, which
	// is a deterministic stand-in for a bucket that is unreachable or read-only.
	if err := os.MkdirAll(filepath.Dir(brokenDir), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(brokenDir, []byte("not a directory"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := tinyConfig(t, tmpDir, srv.URL+"/mc/game/version_manifest_v2.json", []config.BucketConfig{
		{Name: "good", Type: "local", Enabled: true, LocalDir: goodDir, PublicBaseURL: "https://good.example.com"},
		{Name: "broken", Type: "local", Enabled: true, LocalDir: brokenDir, PublicBaseURL: "https://broken.example.com"},
	})
	svc, err := NewProviderService(cfg)
	if err != nil {
		t.Fatalf("new provider service: %v", err)
	}
	svc.SetAllowPrivateEgress(true)

	ctx := context.Background()

	// Cycle 1: the second bucket fails, so the cycle must report an error and stay pending.
	_, rev1, err := svc.SyncOnce(ctx, false)
	if err == nil {
		t.Fatalf("cycle 1 should have failed: the second bucket cannot be written")
	}
	if rev1 != 1 {
		t.Fatalf("cycle 1 revision = %d, want 1", rev1)
	}
	if !svc.store.PublishPending() {
		t.Fatalf("cycle 1 must leave the publish marked pending, otherwise it is never retried")
	}
	if _, statErr := os.Stat(filepath.Join(goodDir, "v011", "minecraft", "latest.json")); statErr != nil {
		t.Fatalf("the first bucket is published before the second one fails, expected its manifest: %v", statErr)
	}

	// Cycle 2 with the same broken bucket: previously this returned "Skipping publish" with a nil
	// error, which is exactly how the manifest was lost forever. It must keep failing loudly.
	_, rev2, err2 := svc.SyncOnce(ctx, false)
	if err2 == nil {
		t.Fatalf("cycle 2 must retry the failed publish and report the failure, not skip it")
	}
	if rev2 <= rev1 {
		t.Fatalf("cycle 2 revision = %d, want > %d: a retried publish gets a fresh revision", rev2, rev1)
	}

	// Repair the bucket: the next cycle must publish without needing a new Mojang version.
	if err := os.Remove(brokenDir); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(brokenDir, 0o755); err != nil {
		t.Fatal(err)
	}

	updated, rev3, err3 := svc.SyncOnce(ctx, false)
	if err3 != nil {
		t.Fatalf("cycle 3 must succeed after the bucket is repaired, got: %v", err3)
	}
	if !updated {
		t.Fatalf("cycle 3 reported no update even though it published a pending revision")
	}
	if rev3 <= rev2 {
		t.Fatalf("cycle 3 revision = %d, want > %d", rev3, rev2)
	}
	if svc.store.PublishPending() {
		t.Fatalf("cycle 3 succeeded, the pending flag must be cleared")
	}
	for _, dir := range []string{goodDir, brokenDir} {
		if _, statErr := os.Stat(filepath.Join(dir, "v011", "minecraft", "latest.json")); statErr != nil {
			t.Fatalf("bucket %s is missing its manifest after recovery: %v", dir, statErr)
		}
		if _, statErr := os.Stat(filepath.Join(dir, "v011", "minecraft", "latest.json.minisig")); statErr != nil {
			t.Fatalf("bucket %s is missing its signature after recovery: %v", dir, statErr)
		}
	}

	// A fourth cycle with nothing to do may finally skip.
	_, _, err4 := svc.SyncOnce(ctx, false)
	if err4 != nil {
		t.Fatalf("cycle 4 should be a no-op, got: %v", err4)
	}
}

// TestRevisionIsAdoptedFromPublishedManifest covers the other half of the same failure: state.json
// was lost, so the provider would have restarted at revision 1 while the buckets already served a
// much higher one, and every client would have rejected the manifest forever.
func TestRevisionIsAdoptedFromPublishedManifest(t *testing.T) {
	srv := newTinyUpstream(t)
	tmpDir := t.TempDir()
	bucketDir := filepath.Join(tmpDir, "output", "live")

	manifestPath := filepath.Join(bucketDir, "v011", "minecraft", "latest.json")
	if err := os.MkdirAll(filepath.Dir(manifestPath), 0o755); err != nil {
		t.Fatal(err)
	}
	live := `{"filetype":"nscl/v0.11","namespace":"minecraft","revision":1090}`
	if err := os.WriteFile(manifestPath, []byte(live), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := tinyConfig(t, tmpDir, srv.URL+"/mc/game/version_manifest_v2.json", []config.BucketConfig{
		{Name: "live", Type: "local", Enabled: true, LocalDir: bucketDir, PublicBaseURL: "https://live.example.com"},
	})
	svc, err := NewProviderService(cfg)
	if err != nil {
		t.Fatalf("new provider service: %v", err)
	}
	if got := svc.store.Revision(); got != 1090 {
		t.Fatalf("revision = %d, want 1090 adopted from the live manifest", got)
	}
	if !svc.store.PublishPending() {
		t.Fatalf("adopting a revision must leave a publish pending so the next manifest is 1091")
	}
}

// TestForeignNamespaceManifestIsRejected: publishing this provider's namespace over a manifest
// that belongs to another namespace would silently hijack it.
func TestForeignNamespaceManifestIsRejected(t *testing.T) {
	srv := newTinyUpstream(t)
	tmpDir := t.TempDir()
	bucketDir := filepath.Join(tmpDir, "output", "foreign")

	manifestPath := filepath.Join(bucketDir, "v011", "minecraft", "latest.json")
	if err := os.MkdirAll(filepath.Dir(manifestPath), 0o755); err != nil {
		t.Fatal(err)
	}
	foreign := `{"filetype":"nscl/v0.11","namespace":"someone-else","revision":7}`
	if err := os.WriteFile(manifestPath, []byte(foreign), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := tinyConfig(t, tmpDir, srv.URL+"/mc/game/version_manifest_v2.json", []config.BucketConfig{
		{Name: "foreign", Type: "local", Enabled: true, LocalDir: bucketDir, PublicBaseURL: "https://foreign.example.com"},
	})
	if _, err := NewProviderService(cfg); err == nil {
		t.Fatalf("a manifest with a foreign namespace must be refused")
	}
}

// TestZeroMatchedGroupsRefusesToPublish is the regression test for a fresh deployment whose
// whitelist matches nothing (a typo in a major version). It used to publish and sign an empty
// manifest, which every client treats as "drop all cached torrents".
func TestZeroMatchedGroupsRefusesToPublish(t *testing.T) {
	srv := newTinyUpstream(t)
	tmpDir := t.TempDir()
	outDir := filepath.Join(tmpDir, "output", "only")

	cfg := tinyConfig(t, tmpDir, srv.URL+"/mc/game/version_manifest_v2.json", []config.BucketConfig{{
		Name:          "only",
		Type:          "local",
		Enabled:       true,
		LocalDir:      outDir,
		PublicBaseURL: "https://only.example.com",
	}})
	cfg.Mojang.Whitelist.MajorVersions = []string{"1.99"}

	svc, err := NewProviderService(cfg)
	if err != nil {
		t.Fatalf("NewProviderService: %v", err)
	}
	svc.SetAllowPrivateEgress(true)
	updated, rev, err := svc.SyncOnce(context.Background(), false)
	if err == nil {
		t.Fatal("expected SyncOnce to refuse publishing an empty manifest")
	}
	if !strings.Contains(err.Error(), "matched no major version group") {
		t.Fatalf("unexpected error: %v", err)
	}
	if updated {
		t.Fatal("updated must be false when nothing was published")
	}
	if rev != 0 {
		t.Fatalf("revision = %d, want 0: a refused cycle must not advance it", rev)
	}
	manifestPath := filepath.Join(outDir, "v011", "minecraft", "latest.json")
	if _, statErr := os.Stat(manifestPath); statErr == nil {
		t.Fatalf("%s must not exist after a refused cycle", manifestPath)
	}

	// The same provider must still work once the whitelist matches something.
	cfg.Mojang.Whitelist.MajorVersions = []string{"1.21"}
	svc2, err := NewProviderService(cfg)
	if err != nil {
		t.Fatalf("NewProviderService (fixed whitelist): %v", err)
	}
	svc2.SetAllowPrivateEgress(true)
	updated, rev, err = svc2.SyncOnce(context.Background(), false)
	if err != nil {
		t.Fatalf("SyncOnce with a matching whitelist: %v", err)
	}
	if !updated || rev == 0 {
		t.Fatalf("expected a publish, got updated=%v rev=%d", updated, rev)
	}
	if _, statErr := os.Stat(manifestPath); statErr != nil {
		t.Fatalf("manifest should exist after a successful cycle: %v", statErr)
	}
}

// NCP asks the provider to retire torrents that the published manifest no longer references.
// Pruning must remove exactly those and leave the live one in place.
func TestStaleTorrentsArePruned(t *testing.T) {
	srv := newTinyUpstream(t)
	tmpDir := t.TempDir()
	outDir := filepath.Join(tmpDir, "output", "local")

	cfg := tinyConfig(t, tmpDir, srv.URL+"/mc/game/version_manifest_v2.json", []config.BucketConfig{
		{Name: "local", Type: "local", Enabled: true, LocalDir: outDir, PublicBaseURL: "https://cdn.example.com"},
	})
	svc, err := NewProviderService(cfg)
	if err != nil {
		t.Fatalf("new provider service: %v", err)
	}
	svc.SetAllowPrivateEgress(true)

	if _, _, err := svc.SyncOnce(context.Background(), false); err != nil {
		t.Fatalf("first cycle: %v", err)
	}

	torrentDir := filepath.Join(outDir, "assets", "torrents")
	live, err := filepath.Glob(filepath.Join(torrentDir, "*.torrent"))
	if err != nil || len(live) == 0 {
		t.Fatalf("expected at least one published torrent, got %v (err=%v)", live, err)
	}
	stale := filepath.Join(torrentDir, strings.Repeat("0", 64)+".torrent")
	if err := os.WriteFile(stale, []byte("d4:infoe"), 0o644); err != nil {
		t.Fatal(err)
	}
	backdate(t, stale, 2*time.Hour)

	if _, _, err := svc.SyncOnce(context.Background(), true); err != nil {
		t.Fatalf("forced cycle: %v", err)
	}

	if _, statErr := os.Stat(stale); !os.IsNotExist(statErr) {
		t.Fatalf("stale torrent %s should have been pruned (stat err = %v)", stale, statErr)
	}
	for _, keep := range live {
		if _, statErr := os.Stat(keep); statErr != nil {
			t.Fatalf("live torrent %s must survive pruning: %v", keep, statErr)
		}
	}
}

// With several namespaces sharing one bucket, pruning after publishing one namespace must keep
// the torrents another namespace's latest.json still announces.
func TestStaleTorrentsPrunePreservesOtherNamespaceManifests(t *testing.T) {
	srv := newTinyUpstream(t)
	tmpDir := t.TempDir()
	outDir := filepath.Join(tmpDir, "output", "local")

	cfg := tinyConfig(t, tmpDir, srv.URL+"/mc/game/version_manifest_v2.json", []config.BucketConfig{
		{Name: "local", Type: "local", Enabled: true, LocalDir: outDir, PublicBaseURL: "https://cdn.example.com"},
	})
	svc, err := NewProviderService(cfg)
	if err != nil {
		t.Fatalf("new provider service: %v", err)
	}
	svc.SetAllowPrivateEgress(true)
	if _, _, err := svc.SyncOnce(context.Background(), false); err != nil {
		t.Fatalf("first cycle: %v", err)
	}

	otherHash := strings.Repeat("a", 64)
	otherTorrent := filepath.Join(outDir, "assets", "torrents", otherHash+".torrent")
	if err := os.MkdirAll(filepath.Dir(otherTorrent), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(otherTorrent, []byte("d4:infoe"), 0o644); err != nil {
		t.Fatal(err)
	}
	otherManifest := filepath.Join(outDir, "v012", "modloader_fabric", "latest.json")
	if err := os.MkdirAll(filepath.Dir(otherManifest), 0o755); err != nil {
		t.Fatal(err)
	}
	manifest := fmt.Sprintf(`{"filetype":"nscl/v0.12","assets":{"torrents":{"%s":{"delivery":{"url":["https://cdn.example.com/assets/torrents/%s.torrent"]}}}}}`, otherHash, otherHash)
	if err := os.WriteFile(otherManifest, []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	stale := filepath.Join(outDir, "assets", "torrents", strings.Repeat("0", 64)+".torrent")
	if err := os.WriteFile(stale, []byte("d4:infoe"), 0o644); err != nil {
		t.Fatal(err)
	}
	backdate(t, stale, 2*time.Hour)
	freshOrphan := filepath.Join(outDir, "assets", "torrents", strings.Repeat("c", 64)+".torrent")
	if err := os.WriteFile(freshOrphan, []byte("d4:infoe"), 0o644); err != nil {
		t.Fatal(err)
	}

	if _, _, err := svc.SyncOnce(context.Background(), true); err != nil {
		t.Fatalf("forced cycle: %v", err)
	}

	if _, statErr := os.Stat(otherTorrent); statErr != nil {
		t.Fatalf("torrent referenced by another namespace slipped past prune: %v", statErr)
	}
	if _, statErr := os.Stat(stale); !os.IsNotExist(statErr) {
		t.Fatalf("stale torrent %s should have been pruned (stat err = %v)", stale, statErr)
	}
	if _, statErr := os.Stat(freshOrphan); statErr != nil {
		t.Fatalf("fresh torrent uploaded by a concurrent publisher must survive the prune grace period: %v", statErr)
	}
}

// An unreadable or malformed manifest must make pruning fail closed instead of deleting torrents
// that a namespace might still reference.
func TestStaleTorrentsPruneSkipsBucketOnManifestScanError(t *testing.T) {
	srv := newTinyUpstream(t)
	tmpDir := t.TempDir()
	outDir := filepath.Join(tmpDir, "output", "local")

	cfg := tinyConfig(t, tmpDir, srv.URL+"/mc/game/version_manifest_v2.json", []config.BucketConfig{
		{Name: "local", Type: "local", Enabled: true, LocalDir: outDir, PublicBaseURL: "https://cdn.example.com"},
	})
	svc, err := NewProviderService(cfg)
	if err != nil {
		t.Fatalf("new provider service: %v", err)
	}
	svc.SetAllowPrivateEgress(true)
	if _, _, err := svc.SyncOnce(context.Background(), false); err != nil {
		t.Fatalf("first cycle: %v", err)
	}
	brokenManifest := filepath.Join(outDir, "v012", "broken", "latest.json")
	if err := os.MkdirAll(filepath.Dir(brokenManifest), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(brokenManifest, []byte("{not-json"), 0o644); err != nil {
		t.Fatal(err)
	}
	stale := filepath.Join(outDir, "assets", "torrents", strings.Repeat("f", 64)+".torrent")
	if err := os.WriteFile(stale, []byte("d4:infoe"), 0o644); err != nil {
		t.Fatal(err)
	}
	backdate(t, stale, 2*time.Hour)
	if _, _, err := svc.SyncOnce(context.Background(), true); err != nil {
		t.Fatalf("forced cycle: %v", err)
	}
	if _, statErr := os.Stat(stale); statErr != nil {
		t.Fatalf("prune must be skipped when a manifest cannot be parsed: %v", statErr)
	}
}
