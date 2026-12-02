package service

import (
	"bytes"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/NodeStoneDev/magneticflux/internal/config"
	"github.com/NodeStoneDev/magneticflux/internal/norm"
	"github.com/NodeStoneDev/magneticflux/internal/protocol/v011"
	"github.com/NodeStoneDev/magneticflux/internal/signer"
)

// TestEndToEnd_MultiBucket_IncrementalPack verifies:
//  1. Polling a mock Mojang source with version whitelist control
//  2. Downloading version JSON, asset_index JSON, client.jar, libraries, and assets/objects
//  3. Keeping local files in `<cache_dir>/files/<host>/<unescaped_path>` and reusing them
//  4. Packing into a BitTorrent v2 `.torrent` with configurable `piece_length`
//  5. Generating `/v011` modular protocol output with an externalised, content-addressed `nsci` document
//  6. Publishing to multiple buckets (Local HTTP output folder + S3-compatible bucket + secondary Local CDN bucket)
//  7. Verifying that each bucket receives a DIFFERENT `latest.json` (with its own `delivery.url`) and a valid Minisign signature
//  8. Adding a new point version (`1.21.4`) to the whitelist and verifying incremental re-packing reuses existing cached files
//     and replaces the old major torrent hash in `latest.json`.
func TestEndToEnd_MultiBucket_IncrementalPack(t *testing.T) {
	tmpDir := t.TempDir()

	// Create mock Mojang files
	clientJar1213 := bytes.Repeat([]byte("Minecraft-1.21.3-Client-Jar-Payload-"), 1200) // ~43.2 KB (> 16 KiB piece length)
	clientJar1214 := bytes.Repeat([]byte("Minecraft-1.21.4-Client-Jar-Payload-"), 1200)
	sharedLibBytes := bytes.Repeat([]byte("Shared-Mojang-Logging-Library-1.1.1-"), 600) // ~21.6 KB
	sharedAssetBytes := []byte("Shared-Minecraft-Sound-Asset-Object-Content")

	sha1Hex := func(b []byte) string {
		h := sha1.Sum(b)
		return hex.EncodeToString(h[:])
	}

	assetHash := sha1Hex(sharedAssetBytes)
	assetIdxJSON := fmt.Sprintf(`{
  "objects": {
    "minecraft/sounds/ambient/cave1.ogg": {
      "hash": "%s",
      "size": %d
    }
  }
}`, assetHash, len(sharedAssetBytes))
	assetIdxBytes := []byte(assetIdxJSON)
	assetIdxSHA1 := sha1Hex(assetIdxBytes)

	var upstreamSrv *httptest.Server
	var mu sync.Mutex
	downloadHits := make(map[string]int)
	include1214 := false

	upstreamSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		downloadHits[r.URL.Path]++
		is1214 := include1214
		mu.Unlock()

		base := upstreamSrv.URL
		ver1213JSON := fmt.Sprintf(`{
  "id": "1.21.3",
  "assetIndex": {
    "id": "19",
    "sha1": "%s",
    "size": %d,
    "url": "%s/v1/packages/%s/19.json"
  },
  "downloads": {
    "client": {
      "sha1": "%s",
      "size": %d,
      "url": "%s/v1/objects/%s/client.jar"
    }
  },
  "libraries": [
    {
      "name": "com.mojang:logging:1.1.1",
      "downloads": {
        "artifact": {
          "path": "com/mojang/logging/1.1.1/logging-1.1.1.jar",
          "sha1": "%s",
          "size": %d,
          "url": "%s/maven/com/mojang/logging/1.1.1/logging-1.1.1.jar"
        }
      }
    }
  ]
}`, assetIdxSHA1, len(assetIdxBytes), base, assetIdxSHA1,
			sha1Hex(clientJar1213), len(clientJar1213), base, sha1Hex(clientJar1213),
			sha1Hex(sharedLibBytes), len(sharedLibBytes), base)

		ver1214JSON := fmt.Sprintf(`{
  "id": "1.21.4",
  "assetIndex": {
    "id": "19",
    "sha1": "%s",
    "size": %d,
    "url": "%s/v1/packages/%s/19.json"
  },
  "downloads": {
    "client": {
      "sha1": "%s",
      "size": %d,
      "url": "%s/v1/objects/%s/client.jar"
    }
  },
  "libraries": [
    {
      "name": "com.mojang:logging:1.1.1",
      "downloads": {
        "artifact": {
          "path": "com/mojang/logging/1.1.1/logging-1.1.1.jar",
          "sha1": "%s",
          "size": %d,
          "url": "%s/maven/com/mojang/logging/1.1.1/logging-1.1.1.jar"
        }
      }
    }
  ]
}`, assetIdxSHA1, len(assetIdxBytes), base, assetIdxSHA1,
			sha1Hex(clientJar1214), len(clientJar1214), base, sha1Hex(clientJar1214),
			sha1Hex(sharedLibBytes), len(sharedLibBytes), base)

		switch r.URL.Path {
		case "/mc/game/version_manifest_v2.json":
			var versionsList string
			if is1214 {
				versionsList = fmt.Sprintf(`
    {"id": "1.21.4", "type": "release", "url": "%s/v1/packages/%s/1.21.4.json", "sha1": "%s"},
    {"id": "1.21.3", "type": "release", "url": "%s/v1/packages/%s/1.21.3.json", "sha1": "%s"},
    {"id": "24w45a", "type": "snapshot", "url": "%s/v1/packages/0000/24w45a.json", "sha1": "0000"}`,
					base, sha1Hex([]byte(ver1214JSON)), sha1Hex([]byte(ver1214JSON)),
					base, sha1Hex([]byte(ver1213JSON)), sha1Hex([]byte(ver1213JSON)),
					base)
			} else {
				versionsList = fmt.Sprintf(`
    {"id": "1.21.3", "type": "release", "url": "%s/v1/packages/%s/1.21.3.json", "sha1": "%s"},
    {"id": "24w45a", "type": "snapshot", "url": "%s/v1/packages/0000/24w45a.json", "sha1": "0000"}`,
					base, sha1Hex([]byte(ver1213JSON)), sha1Hex([]byte(ver1213JSON)),
					base)
			}
			manifest := fmt.Sprintf(`{"latest":{"release":"1.21.3","snapshot":"24w45a"},"versions":[%s]}`, versionsList)
			_, _ = w.Write([]byte(manifest))

		case fmt.Sprintf("/v1/packages/%s/1.21.3.json", sha1Hex([]byte(ver1213JSON))):
			_, _ = w.Write([]byte(ver1213JSON))
		case fmt.Sprintf("/v1/packages/%s/1.21.4.json", sha1Hex([]byte(ver1214JSON))):
			_, _ = w.Write([]byte(ver1214JSON))
		case fmt.Sprintf("/v1/packages/%s/19.json", assetIdxSHA1):
			_, _ = w.Write(assetIdxBytes)
		case fmt.Sprintf("/v1/objects/%s/client.jar", sha1Hex(clientJar1213)):
			_, _ = w.Write(clientJar1213)
		case fmt.Sprintf("/v1/objects/%s/client.jar", sha1Hex(clientJar1214)):
			_, _ = w.Write(clientJar1214)
		case "/maven/com/mojang/logging/1.1.1/logging-1.1.1.jar":
			_, _ = w.Write(sharedLibBytes)
		case fmt.Sprintf("/assets/%s/%s", assetHash[:2], assetHash):
			_, _ = w.Write(sharedAssetBytes)
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstreamSrv.Close()

	// Create a mock S3 server to verify S3 V4 signature and multi-bucket upload
	var s3Mu sync.Mutex
	s3Objects := make(map[string][]byte)
	s3Srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		// Assert the shape a real S3 would check: credential scope, the signed-header list and a
		// full 64 hex signature. Asserting only the prefix let a signature truncated to 32 hex
		// characters pass, which is exactly what the mutation audit flagged.
		if !awsV4AuthorizationPattern.MatchString(auth) {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte("missing or invalid AWS4 signature: " + auth))
			return
		}
		s3Mu.Lock()
		defer s3Mu.Unlock()
		switch r.Method {
		case http.MethodHead:
			if _, ok := s3Objects[r.URL.Path]; ok {
				w.WriteHeader(http.StatusOK)
			} else {
				w.WriteHeader(http.StatusNotFound)
			}
		case http.MethodPut:
			body, _ := io.ReadAll(r.Body)
			// The signature must cover the payload it is sent with; a client that hashed an empty
			// body (or a stale body) would sail through a weaker mock.
			sum := sha256.Sum256(body)
			if got, want := r.Header.Get("X-Amz-Content-Sha256"), hex.EncodeToString(sum[:]); got != want {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = fmt.Fprintf(w, "payload hash mismatch: header=%q body=%q", got, want)
				return
			}
			s3Objects[r.URL.Path] = body
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	defer s3Srv.Close()

	localBucket1Dir := filepath.Join(tmpDir, "output", "bucket-hk")
	localBucket2Dir := filepath.Join(tmpDir, "output", "bucket-us")
	cacheDir := filepath.Join(tmpDir, "cache")
	stateFile := filepath.Join(tmpDir, "state.json")
	keyFile := filepath.Join(tmpDir, "keys", "minisign.key")

	cfg := config.DefaultConfig()
	cfg.Server.WorkerID = "magneticflux-test-worker"
	cfg.Server.Namespace = "minecraft"
	// The service never starts the built-in HTTP server; leaving http_listen set would make
	// Validate demand that http_serve_dir be one of the (temporary) bucket directories.
	cfg.Server.HTTPListen = ""
	cfg.Server.HTTPServeDir = ""
	cfg.Storage.CacheDir = cacheDir
	cfg.Storage.StateFile = stateFile
	cfg.Protocols.Enabled = []string{"v011"}
	cfg.Mojang.ManifestURL = upstreamSrv.URL + "/mc/game/version_manifest_v2.json"
	cfg.Mojang.AssetsBaseURL = upstreamSrv.URL + "/assets"
	cfg.Mojang.Whitelist = config.WhitelistConfig{
		AllowTypes:    []string{"release"}, // Excludes snapshot 24w45a
		MajorVersions: []string{"1.21"},
	}
	cfg.Packer.PieceLength = 16384 // Configurable piece_length
	cfg.Minisign = config.MinisignConfig{
		PrivateKeyPath: keyFile,
		AutoGenerate:   true,
	}
	cfg.Buckets = []config.BucketConfig{
		{
			Name:          "local-hk",
			Type:          "local",
			Enabled:       true,
			LocalDir:      localBucket1Dir,
			PublicBaseURL: "https://hk-mirror.nodestone.io",
		},
		{
			Name:          "local-us",
			Type:          "local",
			Enabled:       true,
			LocalDir:      localBucket2Dir,
			PublicBaseURL: "https://us-mirror.nodestone.io",
		},
		{
			Name:           "s3-r2",
			Type:           "s3",
			Enabled:        true,
			Endpoint:       s3Srv.URL,
			Region:         "auto",
			Bucket:         "magneticflux-r2",
			AccessKey:      "test-ak",
			SecretKey:      "test-sk",
			ForcePathStyle: true,
			PublicBaseURL:  "https://r2-cdn.nodestone.io",
		},
	}

	svc, err := NewProviderService(cfg)
	if err != nil {
		t.Fatalf("NewProviderService failed: %v", err)
	}
	// The end-to-end test talks to loopback httptest servers; production keeps the egress guard on.
	svc.SetAllowPrivateEgress(true)

	// Cycle 1: Initial poll, download, pack, sign, publish
	updated, rev, err := svc.SyncOnce(context.Background(), false)
	if err != nil {
		t.Fatalf("SyncOnce cycle 1 failed: %v", err)
	}
	if !updated || rev != 1 {
		t.Fatalf("expected updated=true, rev=1; got updated=%v, rev=%d", updated, rev)
	}

	// Cycle 1b: Re-run immediately with no upstream change -> should be no-op (updated=false, rev=1)
	updated2, rev2, err := svc.SyncOnce(context.Background(), false)
	if err != nil {
		t.Fatalf("SyncOnce cycle 1b failed: %v", err)
	}
	if updated2 || rev2 != 1 {
		t.Fatalf("expected no-op on unchanged upstream; got updated=%v, rev=%d", updated2, rev2)
	}

	// Verify local bucket-hk and bucket-us have DIFFERENT latest.json files and valid Minisign signatures
	hkNSCLBytes, err := os.ReadFile(filepath.Join(localBucket1Dir, "v011", "minecraft", "latest.json"))
	if err != nil {
		t.Fatalf("read hk v011 latest.json: %v", err)
	}
	hkSigBytes, err := os.ReadFile(filepath.Join(localBucket1Dir, "v011", "minecraft", "latest.json.minisig"))
	if err != nil {
		t.Fatalf("read hk v011 latest.json.minisig: %v", err)
	}
	usNSCLBytes, err := os.ReadFile(filepath.Join(localBucket2Dir, "v011", "minecraft", "latest.json"))
	if err != nil {
		t.Fatalf("read us v011 latest.json: %v", err)
	}
	usSigBytes, err := os.ReadFile(filepath.Join(localBucket2Dir, "v011", "minecraft", "latest.json.minisig"))
	if err != nil {
		t.Fatalf("read us v011 latest.json.minisig: %v", err)
	}

	if bytes.Equal(hkNSCLBytes, usNSCLBytes) {
		t.Fatalf("expected different latest.json contents across different buckets!")
	}

	// Verify Minisign signatures for both buckets
	hkTrusted, err := signer.Verify(svc.PublicKeyString(), hkNSCLBytes, hkSigBytes)
	if err != nil {
		t.Fatalf("Verify hk signature failed: %v", err)
	}
	if !strings.Contains(hkTrusted, "bucket:local-hk") {
		t.Errorf("hk trusted comment = %q, expected bucket:local-hk", hkTrusted)
	}

	usTrusted, err := signer.Verify(svc.PublicKeyString(), usNSCLBytes, usSigBytes)
	if err != nil {
		t.Fatalf("Verify us signature failed: %v", err)
	}
	if !strings.Contains(usTrusted, "bucket:local-us") {
		t.Errorf("us trusted comment = %q, expected bucket:local-us", usTrusted)
	}

	// Parse hk v011 latest.json and verify torrent exists in the output directory
	var hkDoc v011.NSCLDocument
	if err := json.Unmarshal(hkNSCLBytes, &hkDoc); err != nil {
		t.Fatalf("unmarshal hk latest.json: %v", err)
	}
	if hkDoc.FileType != "nscl/v0.11" || hkDoc.Revision != 1 {
		t.Errorf("unexpected hkDoc header: filetype=%s, rev=%d", hkDoc.FileType, hkDoc.Revision)
	}

	var hashCycle1 string
	for h, rec := range hkDoc.Assets.Torrents {
		if len(rec.Delivery.URL) > 0 {
			hashCycle1 = h
			wantURL := fmt.Sprintf("https://hk-mirror.nodestone.io/assets/torrents/%s.torrent", h)
			if rec.Delivery.URL[0] != wantURL {
				t.Errorf("hk delivery.url[0] = %q, want %q", rec.Delivery.URL[0], wantURL)
			}
			// Check the torrent file exists in the output folder
			torrentPath := filepath.Join(localBucket1Dir, "assets", "torrents", h+".torrent")
			if st, err := os.Stat(torrentPath); err != nil || st.Size() == 0 {
				t.Errorf("expected torrent file at %s", torrentPath)
			}
		}
	}
	if hashCycle1 == "" {
		t.Fatalf("no major torrent found in hk latest.json")
	}

	// Verify S3 bucket received v011 objects with its own public_base_url ("https://r2-cdn.nodestone.io")
	s3Mu.Lock()
	s3NSCLBytes, ok := s3Objects["/magneticflux-r2/v011/minecraft/latest.json"]
	s3SigBytes, okSig := s3Objects["/magneticflux-r2/v011/minecraft/latest.json.minisig"]
	_, okTorrent := s3Objects[fmt.Sprintf("/magneticflux-r2/assets/torrents/%s.torrent", hashCycle1)]
	nsciHashCycle1 := strings.TrimPrefix(hkDoc.NSCI, "sha256:")
	var okNsci bool
	if nsciHashCycle1 != "" {
		_, okNsci = s3Objects["/magneticflux-r2/assets/nsci/"+nsciHashCycle1+".json"]
	}
	s3Mu.Unlock()
	if !ok || !okSig || !okTorrent || !okNsci {
		t.Fatalf("S3 bucket missing expected objects (nscl=%v, sig=%v, torrent=%v, nsci=%v)", ok, okSig, okTorrent, okNsci)
	}
	if !strings.Contains(string(s3NSCLBytes), "https://r2-cdn.nodestone.io/assets/torrents/") {
		t.Errorf("S3 latest.json did not contain S3 bucket's public_base_url")
	}
	if _, err := signer.Verify(svc.PublicKeyString(), s3NSCLBytes, s3SigBytes); err != nil {
		t.Fatalf("Verify S3 signature failed: %v", err)
	}

	// Cycle 2: Mojang releases 1.21.4!
	// Verify that shared library & asset files are NOT re-downloaded (reused from local cache),
	// and that `minecraft-1.21-full` is re-packed with a new InfoHash v2 and revision increments to 2.
	mu.Lock()
	libHitsBefore := downloadHits["/maven/com/mojang/logging/1.1.1/logging-1.1.1.jar"]
	assetHitsBefore := downloadHits[fmt.Sprintf("/assets/%s/%s", assetHash[:2], assetHash)]
	include1214 = true
	mu.Unlock()

	updated3, rev3, err := svc.SyncOnce(context.Background(), false)
	if err != nil {
		t.Fatalf("SyncOnce cycle 2 (1.21.4 release) failed: %v", err)
	}
	if !updated3 || rev3 != 2 {
		t.Fatalf("expected updated=true, rev=2 after 1.21.4 release; got updated=%v, rev=%d", updated3, rev3)
	}

	mu.Lock()
	libHitsAfter := downloadHits["/maven/com/mojang/logging/1.1.1/logging-1.1.1.jar"]
	assetHitsAfter := downloadHits[fmt.Sprintf("/assets/%s/%s", assetHash[:2], assetHash)]
	mu.Unlock()

	if libHitsAfter != libHitsBefore {
		t.Errorf("expected shared library to be reused from local cache without re-downloading (before=%d, after=%d)", libHitsBefore, libHitsAfter)
	}
	if assetHitsAfter != assetHitsBefore {
		t.Errorf("expected shared asset to be reused from local cache without re-downloading (before=%d, after=%d)", assetHitsBefore, assetHitsAfter)
	}

	// Verify old major torrent hash was replaced in latest.json by the new 1.21-full hash
	hkNSCLBytes2, err := os.ReadFile(filepath.Join(localBucket1Dir, "v011", "minecraft", "latest.json"))
	if err != nil {
		t.Fatalf("read hk v011 latest.json rev 2: %v", err)
	}
	var hkDoc2 v011.NSCLDocument
	if err := json.Unmarshal(hkNSCLBytes2, &hkDoc2); err != nil {
		t.Fatalf("unmarshal hk latest.json rev 2: %v", err)
	}
	if _, stillHasOld := hkDoc2.Assets.Torrents[hashCycle1]; stillHasOld {
		t.Errorf("expected old major torrent hash %s to be replaced in assets.torrents", hashCycle1)
	}

	// v0.11 keeps the entry index in a separate, content-addressed object: `nsci` is a pointer,
	// and the document it names must exist in the bucket under its own hash. Re-read it and make
	// sure the pointer, the object name and the direct_file entry all agree.
	manifestNSFID, _ := norm.URLToNSFID(cfg.Mojang.ManifestURL)
	nsciHash := strings.TrimPrefix(hkDoc2.NSCI, "sha256:")
	if len(nsciHash) != 64 {
		t.Fatalf("hk nsci pointer %q is not a sha256 digest", hkDoc2.NSCI)
	}
	nsciPath := filepath.Join(localBucket1Dir, "assets", "nsci", nsciHash+".json")
	nsciBytes, err := os.ReadFile(nsciPath)
	if err != nil {
		t.Fatalf("read externalised nsci document %s: %v", nsciPath, err)
	}
	sum := sha256.Sum256(nsciBytes)
	if got := hex.EncodeToString(sum[:]); got != nsciHash {
		t.Errorf("nsci object %s hashes to %s, but the pointer says %s", nsciPath, got, nsciHash)
	}
	rec, ok := hkDoc2.Assets.DirectFile[nsciHash]
	if !ok {
		t.Fatalf("nsci document %s is not announced in assets.direct_file", nsciHash)
	}
	wantNsciURL := fmt.Sprintf("https://hk-mirror.nodestone.io/assets/nsci/%s.json", nsciHash)
	if len(rec.Delivery.URL) == 0 || rec.Delivery.URL[0] != wantNsciURL {
		t.Errorf("nsci delivery.url = %v, want %q", rec.Delivery.URL, wantNsciURL)
	}
	var rawKV struct {
		RawKV map[string]string `json:"raw_kv"`
	}
	if err := json.Unmarshal(nsciBytes, &rawKV); err != nil {
		t.Fatalf("unmarshal nsci document: %v", err)
	}
	if _, ok := rawKV.RawKV[manifestNSFID]; !ok {
		t.Errorf("expected version_manifest_v2.json NSFID %s in the externalised nsci document", manifestNSFID)
	}
	// The manifest itself is externalised too: the entry resolves to its whole-file SHA-256, that
	// hash is an assets.direct_file key, and the body lives in the bucket under the same name.
	manifestHash := rawKV.RawKV[manifestNSFID]
	manifestRec, ok := hkDoc2.Assets.DirectFile[manifestHash]
	if !ok {
		t.Fatalf("version_manifest_v2.json hash %s is not announced in assets.direct_file", manifestHash)
	}
	if manifestRec.Delivery.Integrated != nil {
		t.Errorf("version_manifest_v2.json is still inlined in latest.json")
	}
	wantManifestURL := fmt.Sprintf("https://hk-mirror.nodestone.io/assets/files/%s", manifestHash)
	if len(manifestRec.Delivery.URL) == 0 || manifestRec.Delivery.URL[0] != wantManifestURL {
		t.Errorf("manifest delivery.url = %v, want %q", manifestRec.Delivery.URL, wantManifestURL)
	}
	manifestBytes, err := os.ReadFile(filepath.Join(localBucket1Dir, "assets", "files", manifestHash))
	if err != nil {
		t.Fatalf("read externalised manifest object: %v", err)
	}
	if got := sha256.Sum256(manifestBytes); hex.EncodeToString(got[:]) != manifestHash {
		t.Errorf("externalised manifest object is not named after its own hash")
	}
	// The manifest body must not carry the whole index inline any more: that is the point of the
	// externalisation, and a regression here would silently restore a multi-hundred-KB manifest.
	if bytes.Contains(hkNSCLBytes2, []byte(`"raw_kv"`)) {
		t.Errorf("latest.json still inlines the nsci raw_kv map")
	}
	if len(hkNSCLBytes2) > 8<<10 {
		t.Errorf("latest.json is %d bytes; with nsci and standalone files externalised it should stay small", len(hkNSCLBytes2))
	}
}

// awsV4AuthorizationPattern is the shape a real S3 endpoint accepts: a credential scope, a
// SignedHeaders list, and a 64 hex (32 byte) signature.
var awsV4AuthorizationPattern = regexp.MustCompile(
	`^AWS4-HMAC-SHA256 Credential=test-ak/\d{8}/[^/]+/s3/aws4_request, SignedHeaders=[a-z0-9;-]+, Signature=[0-9a-f]{64}$`)
