package service

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/NodeStoneDev/magneticflux/internal/config"
	"github.com/NodeStoneDev/magneticflux/internal/modloader"
	"github.com/NodeStoneDev/magneticflux/internal/protocol"
	"github.com/NodeStoneDev/magneticflux/internal/protocol/v012"
)

// TestModloaderFallbackPreservesInfoHashAndManifest runs the same provider
// configuration once with a healthy official upstream and then with failures
// that force the mod-loader client and the download engine onto the mirror.
// Published URLs, seed bytes/InfoHash and the NSCL mirror table must be
// identical to the official-only result.
func TestModloaderFallbackPreservesInfoHashAndManifest(t *testing.T) {
	ctx := context.Background()
	official := newFakeModloaderUpstream(t, modloader.LoaderFabric)
	mirror := newFakeModloaderUpstream(t, modloader.LoaderFabric)
	// The mirror serves byte-identical documents: generated profile URLs must
	// point at the official origin, just like a real mirror's bytes would.
	mirror.contentBaseURL = official.srv.URL

	var mirrorHits atomic.Int32
	mirrorSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mirrorHits.Add(1)
		mirror.serveHTTP(w, r)
	}))
	t.Cleanup(mirrorSrv.Close)

	officialHost := strings.TrimPrefix(official.srv.URL, "http://")
	mounts := map[string][]config.MirrorConfig{
		officialHost: {{From: "", To: []string{mirrorSrv.URL}, Note: "local mirror"}},
	}
	type result struct {
		hash    string
		torrent []byte
		doc     v012.NSCLDocument
	}
	run := func(t *testing.T, failArtifacts, failAll bool) result {
		t.Helper()
		tmpDir := t.TempDir()
		bucketDir := filepath.Join(tmpDir, "output")
		cfg := newModloaderServiceConfig(t, official, tmpDir, []config.BucketConfig{localBucket("local", bucketDir)})
		cfg.Packer.WebSeedMirrors = mounts
		official.mu.Lock()
		official.failArtifacts = failArtifacts
		official.failAll = failAll
		official.mu.Unlock()

		svc, err := NewProviderService(cfg)
		if err != nil {
			t.Fatalf("NewProviderService: %v", err)
		}
		svc.SetAllowPrivateEgress(true)
		if updated, _, err := svc.SyncOnce(ctx, false); err != nil || !updated {
			t.Fatalf("SyncOnce = (updated=%v, err=%v), want success", updated, err)
		}
		rec, ok := svc.store.ModloaderSeed("fabric-1.21.4-0.16.14")
		if !ok {
			t.Fatal("seed not recorded")
		}
		torrent, err := os.ReadFile(filepath.Join(bucketDir, filepath.FromSlash(protocol.TorrentObjectPath(rec.InfoHashV2))))
		if err != nil {
			t.Fatalf("read torrent: %v", err)
		}
		return result{
			hash:    rec.InfoHashV2,
			torrent: torrent,
			doc:     readModloaderDocument(t, bucketDir, "modloader_fabric"),
		}
	}

	healthy := run(t, false, false)
	if got := mirrorHits.Load(); got != 0 {
		t.Fatalf("healthy official run made %d mirror requests", got)
	}
	if got := healthy.doc.WebSeedMirrors[officialHost]; len(got) != 1 || got[0].From != "" ||
		len(got[0].To) != 1 || got[0].To[0] != mirrorSrv.URL {
		t.Fatalf("published mirror table = %+v, want mount to %s", healthy.doc.WebSeedMirrors, mirrorSrv.URL)
	}

	for _, tc := range []struct {
		name          string
		failArtifacts bool
		failAll       bool
	}{
		{"artifacts only", true, false},
		{"all official requests", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := mirrorHits.Load()
			got := run(t, tc.failArtifacts, tc.failAll)
			if mirrorHits.Load() == before {
				t.Fatal("fallback run never contacted the mirror")
			}
			if got.hash != healthy.hash {
				t.Fatalf("InfoHash changed: fallback=%s official=%s", got.hash, healthy.hash)
			}
			if !bytes.Equal(got.torrent, healthy.torrent) {
				t.Fatal("torrent bytes changed when artifacts came from the mirror")
			}
			if got.doc.Revision != healthy.doc.Revision ||
				got.doc.NSCI != healthy.doc.NSCI ||
				!reflect.DeepEqual(got.doc.Assets, healthy.doc.Assets) ||
				!reflect.DeepEqual(got.doc.WebSeedMirrors, healthy.doc.WebSeedMirrors) {
				t.Fatalf("published manifest differs:\nhealthy=%+v\nfallback=%+v", healthy.doc, got.doc)
			}
		})
	}
}
