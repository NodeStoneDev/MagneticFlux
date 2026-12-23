package mojang

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

func closureSHA1(content []byte) string {
	sum := sha1.Sum(content)
	return hex.EncodeToString(sum[:])
}

type closureTestServer struct {
	mu       sync.Mutex
	files    map[string][]byte
	requests map[string]int
}

func newClosureTestServer(t *testing.T) (*closureTestServer, *httptest.Server) {
	t.Helper()
	files := &closureTestServer{
		files:    make(map[string][]byte),
		requests: make(map[string]int),
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		files.mu.Lock()
		files.requests[r.URL.Path]++
		content, ok := files.files[r.URL.Path]
		files.mu.Unlock()
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(content)
	}))
	t.Cleanup(srv.Close)
	return files, srv
}

func (s *closureTestServer) put(path string, content []byte) {
	s.files[path] = content
}

func newClosureTestEngine(t *testing.T, srv *httptest.Server, deterministic bool) *Engine {
	t.Helper()
	eng := NewEngine(t.TempDir(), 4, 10*time.Second, 0)
	eng.SetAllowPrivateEgress(true)
	eng.SetAssetsBaseURL(srv.URL + "/assets")
	eng.SetRetryPolicy(1, time.Second)
	eng.SetDeterministicClosure(deterministic)
	return eng
}

func closurePaths(items []*DownloadItem) map[string]*DownloadItem {
	out := make(map[string]*DownloadItem, len(items))
	for _, item := range items {
		out[strings.Join(item.Segments[1:], "/")] = item
	}
	return out
}

func marshalClosureJSON(t *testing.T, value any) []byte {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("marshal fixture: %v", err)
	}
	return raw
}

func TestResolveAndDownloadMajorGroup_DeterministicClosure(t *testing.T) {
	files, srv := newClosureTestServer(t)
	assetContent := []byte("closure-asset-object")
	assetHash := closureSHA1(assetContent)
	assetPath := "assets/" + assetHash[:2] + "/" + assetHash
	files.put("/"+assetPath, assetContent)

	clientContent := []byte("closure-client-jar")
	loggingContent := []byte("closure-logging-config")
	libContent := []byte("closure-library")
	nativesContent := []byte("closure-natives")
	serverContent := []byte("closure-server-jar")

	files.put("/v1/objects/client.jar", clientContent)
	files.put("/v1/objects/logging.xml", loggingContent)
	files.put("/v1/objects/server.jar", serverContent)
	files.put("/libraries/lib-a.jar", libContent)
	files.put("/libraries/lib-a-natives.jar", nativesContent)

	assetIndexBytes := marshalClosureJSON(t, map[string]any{
		"objects": map[string]any{
			"minecraft/sounds/example.ogg": map[string]any{
				"hash": assetHash,
				"size": len(assetContent),
			},
		},
	})
	files.put("/v1/packages/asset-index.json", assetIndexBytes)

	versionBytes := marshalClosureJSON(t, map[string]any{
		"id": "1.21.4",
		"assetIndex": map[string]any{
			"id":   "17",
			"sha1": closureSHA1(assetIndexBytes),
			"size": len(assetIndexBytes),
			"url":  srv.URL + "/v1/packages/asset-index.json",
		},
		"downloads": map[string]any{
			"client": map[string]any{
				"sha1": closureSHA1(clientContent),
				"size": len(clientContent),
				"url":  srv.URL + "/v1/objects/client.jar",
			},
			"server": map[string]any{
				"sha1": closureSHA1(serverContent),
				"size": len(serverContent),
				"url":  srv.URL + "/v1/objects/server.jar",
			},
		},
		"logging": map[string]any{
			"client": map[string]any{
				"file": map[string]any{
					"id":   "client-1.12.xml",
					"sha1": closureSHA1(loggingContent),
					"size": len(loggingContent),
					"url":  srv.URL + "/v1/objects/logging.xml",
				},
			},
		},
		"libraries": []any{
			map[string]any{
				"name": "example:lib-a:1.0",
				"downloads": map[string]any{
					"artifact": map[string]any{
						"path": "libraries/lib-a.jar",
						"sha1": closureSHA1(libContent),
						"size": len(libContent),
						"url":  srv.URL + "/libraries/lib-a.jar",
					},
					"classifiers": map[string]any{
						"natives": map[string]any{
							"path": "libraries/lib-a-natives.jar",
							"sha1": closureSHA1(nativesContent),
							"size": len(nativesContent),
							"url":  srv.URL + "/libraries/lib-a-natives.jar",
						},
					},
				},
			},
		},
	})
	files.put("/v1/packages/1.21.4.json", versionBytes)

	group := MajorVersionGroup{
		Major:       "1.21",
		TorrentName: "minecraft-1.21-full",
		Versions: []ManifestVersionEntry{{
			ID:   "1.21.4",
			URL:  srv.URL + "/v1/packages/1.21.4.json",
			SHA1: closureSHA1(versionBytes),
		}},
	}
	items, err := newClosureTestEngine(t, srv, true).ResolveAndDownloadMajorGroup(context.Background(), group)
	if err != nil {
		t.Fatalf("ResolveAndDownloadMajorGroup: %v", err)
	}

	byPath := closurePaths(items)
	wantPaths := []string{
		"v1/packages/1.21.4.json",
		"v1/packages/asset-index.json",
		"v1/objects/client.jar",
		"v1/objects/logging.xml",
		"libraries/lib-a.jar",
		"libraries/lib-a-natives.jar",
		assetPath,
	}
	if len(items) != len(wantPaths) {
		t.Fatalf("got %d items, want %d: %v", len(items), len(wantPaths), byPath)
	}
	for _, path := range wantPaths {
		if _, ok := byPath[path]; !ok {
			t.Errorf("missing closure item %q", path)
		}
	}
	if _, ok := byPath["v1/objects/server.jar"]; ok {
		t.Fatal("downloads.server must stay outside the deterministic closure")
	}
	versionItem := byPath["v1/packages/1.21.4.json"]
	if !versionItem.IsEntryFile || len(versionItem.EntryURLs) != 1 ||
		versionItem.EntryURLs[0] != srv.URL+"/v1/packages/1.21.4.json" {
		t.Fatalf("version entry URLs = %v, entry=%v", versionItem.EntryURLs, versionItem.IsEntryFile)
	}
	assetIndexItem := byPath["v1/packages/asset-index.json"]
	if !assetIndexItem.IsEntryFile || len(assetIndexItem.EntryURLs) != 1 ||
		assetIndexItem.EntryURLs[0] != srv.URL+"/v1/packages/asset-index.json" {
		t.Fatalf("asset index entry URLs = %v, entry=%v", assetIndexItem.EntryURLs, assetIndexItem.IsEntryFile)
	}
	loggingItem := byPath["v1/objects/logging.xml"]
	if loggingItem.IsEntryFile || len(loggingItem.EntryURLs) != 0 {
		t.Fatalf("logging file must not be an entry file: %+v", loggingItem)
	}
	files.mu.Lock()
	serverRequests := files.requests["/v1/objects/server.jar"]
	files.mu.Unlock()
	if serverRequests != 0 {
		t.Fatalf("server jar was requested %d times, want 0", serverRequests)
	}
}

func TestResolveAndDownloadMajorGroup_DeterministicSHA1Dedupe(t *testing.T) {
	files, srv := newClosureTestServer(t)
	shared := []byte("same-content-at-two-paths")
	sharedSHA1 := closureSHA1(shared)
	files.put("/libraries/a.jar", shared)
	files.put("/libraries/z.jar", shared)

	versionBytes := marshalClosureJSON(t, map[string]any{
		"id": "1.21.4",
		"libraries": []any{
			map[string]any{
				"name": "example:z:1.0",
				"downloads": map[string]any{"artifact": map[string]any{
					"path": "libraries/z.jar",
					"sha1": sharedSHA1,
					"size": len(shared),
					"url":  srv.URL + "/libraries/z.jar",
				}},
			},
			map[string]any{
				"name": "example:a:1.0",
				"downloads": map[string]any{"artifact": map[string]any{
					"path": "libraries/a.jar",
					"sha1": sharedSHA1,
					"size": len(shared),
					"url":  srv.URL + "/libraries/a.jar",
				}},
			},
		},
	})
	files.put("/v1/1.21.4.json", versionBytes)
	group := MajorVersionGroup{
		Major:       "1.21",
		TorrentName: "minecraft-1.21-full",
		Versions: []ManifestVersionEntry{{
			ID:   "1.21.4",
			URL:  srv.URL + "/v1/1.21.4.json",
			SHA1: closureSHA1(versionBytes),
		}},
	}
	items, err := newClosureTestEngine(t, srv, true).ResolveAndDownloadMajorGroup(context.Background(), group)
	if err != nil {
		t.Fatalf("ResolveAndDownloadMajorGroup: %v", err)
	}
	byPath := closurePaths(items)
	if len(items) != 2 {
		t.Fatalf("got %d items, want version JSON plus one library leaf: %v", len(items), byPath)
	}
	if _, ok := byPath["libraries/a.jar"]; !ok {
		t.Fatalf("expected lexicographically smallest RelKey libraries/a.jar to survive: %v", byPath)
	}
	if _, ok := byPath["libraries/z.jar"]; ok {
		t.Fatalf("duplicate-content leaf libraries/z.jar must be folded: %v", byPath)
	}
	got, err := os.ReadFile(byPath["libraries/a.jar"].LocalPath)
	if err != nil {
		t.Fatalf("read surviving leaf: %v", err)
	}
	if string(got) != string(shared) {
		t.Fatalf("surviving leaf content = %q, want %q", got, shared)
	}
}

func TestResolveAndDownloadMajorGroup_DeterministicSamePathMinSHA1(t *testing.T) {
	files, srv := newClosureTestServer(t)
	contentA := []byte("conflict-content-a")
	contentB := []byte("conflict-content-b")
	hashA, hashB := closureSHA1(contentA), closureSHA1(contentB)
	smallHash, smallContent, largeHash, largeContent := hashA, contentA, hashB, contentB
	if hashB < hashA {
		smallHash, smallContent, largeHash, largeContent = hashB, contentB, hashA, contentA
	}
	files.put("/libraries/conflict.jar", smallContent)

	makeVersion := func(id string, expectedHash string, expectedSize int) []byte {
		raw := marshalClosureJSON(t, map[string]any{
			"id": id,
			"libraries": []any{
				map[string]any{
					"name": "example:conflict:1.0",
					"downloads": map[string]any{"artifact": map[string]any{
						"path": "libraries/conflict.jar",
						"sha1": expectedHash,
						"size": expectedSize,
						"url":  srv.URL + "/libraries/conflict.jar",
					}},
				},
			},
		})
		files.put("/v1/"+id+".json", raw)
		return raw
	}
	largeVersion := makeVersion("2", largeHash, len(largeContent))
	smallVersion := makeVersion("1", smallHash, len(smallContent))

	// The larger SHA-1 appears first in manifest order. The deterministic resolver must still
	// select the smaller SHA-1, which is the content the upstream URL serves.
	group := MajorVersionGroup{
		Major:       "1.21",
		TorrentName: "minecraft-1.21-full",
		Versions: []ManifestVersionEntry{
			{ID: "2", URL: srv.URL + "/v1/2.json", SHA1: closureSHA1(largeVersion)},
			{ID: "1", URL: srv.URL + "/v1/1.json", SHA1: closureSHA1(smallVersion)},
		},
	}
	items, err := newClosureTestEngine(t, srv, true).ResolveAndDownloadMajorGroup(context.Background(), group)
	if err != nil {
		t.Fatalf("ResolveAndDownloadMajorGroup: %v", err)
	}
	conflict := closurePaths(items)["libraries/conflict.jar"]
	if conflict == nil {
		t.Fatalf("missing conflict library in %v", closurePaths(items))
	}
	if conflict.ExpectedSHA1 != smallHash {
		t.Fatalf("conflict survivor SHA-1 = %s, want lexicographically smallest %s", conflict.ExpectedSHA1, smallHash)
	}
	got, err := os.ReadFile(conflict.LocalPath)
	if err != nil {
		t.Fatalf("read conflict library: %v", err)
	}
	if string(got) != string(smallContent) {
		t.Fatalf("conflict survivor content = %q, want smaller-SHA-1 content %q", got, smallContent)
	}
}

func TestResolveAndDownloadMajorGroup_MissingLoggingFailsBuild(t *testing.T) {
	files, srv := newClosureTestServer(t)
	loggingContent := []byte("required-logging-config")
	versionBytes := marshalClosureJSON(t, map[string]any{
		"id": "1.21.4",
		"logging": map[string]any{
			"client": map[string]any{
				"file": map[string]any{
					"id":   "client-1.12.xml",
					"sha1": closureSHA1(loggingContent),
					"size": len(loggingContent),
					"url":  srv.URL + "/v1/objects/missing-logging.xml",
				},
			},
		},
	})
	files.put("/v1/1.21.4.json", versionBytes)
	group := MajorVersionGroup{
		Major:       "1.21",
		TorrentName: "minecraft-1.21-full",
		Versions: []ManifestVersionEntry{{
			ID:   "1.21.4",
			URL:  srv.URL + "/v1/1.21.4.json",
			SHA1: closureSHA1(versionBytes),
		}},
	}
	_, err := newClosureTestEngine(t, srv, true).ResolveAndDownloadMajorGroup(context.Background(), group)
	if err == nil {
		t.Fatal("missing logging.client.file download must fail the deterministic build")
	}
	if !strings.Contains(err.Error(), "missing-logging.xml") {
		t.Fatalf("error = %v, want it to name the missing logging URL", err)
	}
}

func TestResolveAndDownloadMajorGroup_LegacyClosureUnchanged(t *testing.T) {
	files, srv := newClosureTestServer(t)
	shared := []byte("legacy-shared-content")
	sharedSHA1 := closureSHA1(shared)
	loggingContent := []byte("legacy-logging-config")
	files.put("/libraries/a.jar", shared)
	files.put("/libraries/z.jar", shared)
	files.put("/v1/objects/logging.xml", loggingContent)

	versionBytes := marshalClosureJSON(t, map[string]any{
		"id": "1.21.4",
		"logging": map[string]any{
			"client": map[string]any{
				"file": map[string]any{
					"id":   "client-1.12.xml",
					"sha1": closureSHA1(loggingContent),
					"size": len(loggingContent),
					"url":  srv.URL + "/v1/objects/logging.xml",
				},
			},
		},
		"libraries": []any{
			map[string]any{
				"name": "example:z:1.0",
				"downloads": map[string]any{"artifact": map[string]any{
					"path": "libraries/z.jar",
					"sha1": sharedSHA1,
					"size": len(shared),
					"url":  srv.URL + "/libraries/z.jar",
				}},
			},
			map[string]any{
				"name": "example:a:1.0",
				"downloads": map[string]any{"artifact": map[string]any{
					"path": "libraries/a.jar",
					"sha1": sharedSHA1,
					"size": len(shared),
					"url":  srv.URL + "/libraries/a.jar",
				}},
			},
		},
	})
	files.put("/v1/1.21.4.json", versionBytes)
	group := MajorVersionGroup{
		Major:       "1.21",
		TorrentName: "minecraft-1.21-full",
		Versions: []ManifestVersionEntry{{
			ID:   "1.21.4",
			URL:  srv.URL + "/v1/1.21.4.json",
			SHA1: closureSHA1(versionBytes),
		}},
	}
	items, err := newClosureTestEngine(t, srv, false).ResolveAndDownloadMajorGroup(context.Background(), group)
	if err != nil {
		t.Fatalf("ResolveAndDownloadMajorGroup: %v", err)
	}
	byPath := closurePaths(items)
	if len(items) != 3 {
		t.Fatalf("legacy closure got %d items, want version JSON and both same-content libraries: %v", len(items), byPath)
	}
	if _, ok := byPath["libraries/a.jar"]; !ok {
		t.Errorf("legacy closure must keep libraries/a.jar: %v", byPath)
	}
	if _, ok := byPath["libraries/z.jar"]; !ok {
		t.Errorf("legacy closure must keep libraries/z.jar: %v", byPath)
	}
	if _, ok := byPath["v1/objects/logging.xml"]; ok {
		t.Errorf("legacy closure must not add logging.client.file: %v", byPath)
	}
	versionItem := byPath["v1/1.21.4.json"]
	if len(versionItem.EntryURLs) != 0 {
		t.Fatalf("legacy entry URLs should remain empty: %v", versionItem.EntryURLs)
	}
}
