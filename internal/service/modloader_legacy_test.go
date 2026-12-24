package service

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/NodeStoneDev/magneticflux/internal/config"
	"github.com/NodeStoneDev/magneticflux/internal/modloader"
	"github.com/NodeStoneDev/magneticflux/internal/protocol/v012"
	"github.com/NodeStoneDev/magneticflux/internal/signer"
)

type legacyForgeUpstream struct {
	t    *testing.T
	srv  *httptest.Server
	mu   sync.Mutex
	hits map[string]int

	installer []byte
	bodies    map[string][]byte
}

func newLegacyForgeUpstream(t *testing.T) *legacyForgeUpstream {
	t.Helper()
	u := &legacyForgeUpstream{t: t, hits: make(map[string]int)}
	u.srv = httptest.NewServer(http.HandlerFunc(u.serveHTTP))
	t.Cleanup(u.srv.Close)
	u.init()
	return u
}

func (u *legacyForgeUpstream) init() {
	u.t.Helper()
	const embedName = "minecraftforge-universal-1.5.2-7.8.1.738.jar"
	const forgeBase = "/forge/"
	u.bodies = map[string][]byte{
		"/forge/org/scala-lang/scala-library/2.10.0-custom/scala-library-2.10.0-custom.jar":     []byte("legacy-scala"),
		"/libs/net/sourceforge/argo/argo/3.2-small/argo-3.2-small.jar":                          []byte("legacy-argo"),
		"/libs/net/minecraft/launchwrapper/1.5/launchwrapper-1.5.jar":                           []byte("legacy-launchwrapper"),
		"/libs/org/lwjgl/lwjgl/lwjgl-platform/2.9.0/lwjgl-platform-2.9.0-natives-osx.jar":       []byte("legacy-lwjgl-osx"),
		"/libs/net/java/jinput/jinput-platform/2.0.5/jinput-platform-2.0.5-natives-linux.jar":   []byte("legacy-jinput-linux"),
		"/libs/net/java/jinput/jinput-platform/2.0.5/jinput-platform-2.0.5-natives-windows.jar": []byte("legacy-jinput-windows"),
		"/libs/net/java/jinput/jinput-platform/2.0.5/jinput-platform-2.0.5-natives-osx.jar":     []byte("legacy-jinput-osx"),
	}
	scalaPath := "/forge/org/scala-lang/scala-library/2.10.0-custom/scala-library-2.10.0-custom.jar"
	scalaSHA1 := modloaderSHA1Hex(u.bodies[scalaPath])
	natives := map[string]any{
		"linux":   "natives-linux",
		"windows": "natives-windows",
		"osx":     "natives-osx",
	}
	libraries := []any{
		map[string]any{
			"name": "net.minecraftforge:minecraftforge:7.8.1.738",
			"url":  u.srv.URL + forgeBase,
		},
		map[string]any{
			"name":      "org.scala-lang:scala-library:2.10.0-custom",
			"url":       u.srv.URL + forgeBase,
			"checksums": []string{scalaSHA1, strings.Repeat("0", 40)},
		},
		map[string]any{"name": "net.sourceforge.argo:argo:3.2-small"},
		map[string]any{"name": "net.minecraft:launchwrapper:1.5"},
		map[string]any{
			"name":    "org.lwjgl.lwjgl:lwjgl-platform:2.9.0",
			"natives": natives,
			"rules":   []any{map[string]any{"action": "allow", "os": map[string]any{"name": "osx"}}},
		},
		map[string]any{"name": "net.java.jinput:jinput-platform:2.0.5", "natives": natives},
		map[string]any{"name": "net.java.jinput:jinput-platform:2.0.5", "natives": natives},
	}
	profile := map[string]any{
		"install": map[string]any{
			"path":      "net.minecraftforge:minecraftforge:7.8.1.738",
			"filePath":  embedName,
			"minecraft": "1.5.2",
			"version":   "1.5.2-Forge7.8.1.738",
		},
		"versionInfo": map[string]any{
			"id":        "1.5.2-Forge7.8.1.738",
			"libraries": libraries,
		},
	}
	u.installer = legacyZip(u.t, map[string][]byte{
		"install_profile.json": mustJSON(u.t, profile),
		embedName:              []byte("embedded-universal"),
	})
}

func (u *legacyForgeUpstream) serveHTTP(w http.ResponseWriter, r *http.Request) {
	u.mu.Lock()
	u.hits[r.URL.Path]++
	u.mu.Unlock()
	if r.URL.Path == "/mc/game/version_manifest_v2.json" {
		http.Error(w, "modloader namespaces must not read the Mojang manifest", http.StatusInternalServerError)
		return
	}
	switch r.URL.Path {
	case "/forge/promotions_slim.json":
		writeModloaderJSON(w, map[string]any{
			"promos": map[string]string{"1.5.2-recommended": "7.8.1.738"},
		})
	case "/forge/net/minecraftforge/forge/maven-metadata.xml":
		w.Header().Set("Content-Type", "application/xml")
		fmt.Fprint(w, `<?xml version="1.0" encoding="UTF-8"?><metadata><groupId>net.minecraftforge</groupId><artifactId>forge</artifactId><versioning><versions><version>1.5.2-7.8.1.738</version></versions></versioning></metadata>`)
	case "/forge/net/minecraftforge/forge/1.5.2-7.8.1.738/forge-1.5.2-7.8.1.738-installer.jar":
		w.Header().Set("Content-Type", "application/java-archive")
		w.Header().Set("Content-Length", fmt.Sprint(len(u.installer)))
		_, _ = w.Write(u.installer)
	default:
		if body, ok := u.bodies[r.URL.Path]; ok {
			_, _ = w.Write(body)
			return
		}
		http.NotFound(w, r)
	}
}

func (u *legacyForgeUpstream) modloaderConfig() config.ModloaderConfig {
	return config.ModloaderConfig{
		ForgePromotionsBase:    u.srv.URL + "/forge/promotions_slim.json",
		ForgeMavenBase:         u.srv.URL + "/forge/",
		MinecraftLibrariesBase: u.srv.URL + "/libs/",
	}
}

func legacyZip(t *testing.T, entries map[string][]byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, body := range entries {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatalf("create zip entry %s: %v", name, err)
		}
		if _, err := w.Write(body); err != nil {
			t.Fatalf("write zip entry %s: %v", name, err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("close zip: %v", err)
	}
	return buf.Bytes()
}

func legacyForgeServiceConfig(t *testing.T, upstream *legacyForgeUpstream, tmpDir string, buckets []config.BucketConfig) *config.Config {
	t.Helper()
	cfg := config.DefaultConfig()
	cfg.Server.WorkerID = "modloader-legacy-forge-test"
	cfg.Server.Namespace = "modloader_forge"
	cfg.Server.HTTPListen = ""
	cfg.Server.HTTPServeDir = ""
	cfg.Storage.CacheDir = filepath.Join(tmpDir, "cache")
	cfg.Storage.StateFile = filepath.Join(tmpDir, "state.json")
	cfg.Protocols.Enabled = []string{"v012"}
	cfg.Mojang.ManifestURL = upstream.srv.URL + "/mc/game/version_manifest_v2.json"
	cfg.Mojang.Whitelist = config.WhitelistConfig{}
	cfg.Packer.PieceLength = modloader.DefaultPieceLength
	cfg.Packer.NSMirrors = nil
	cfg.Packer.WebSeedMirrors = nil
	cfg.Minisign = config.MinisignConfig{
		PrivateKeyPath: filepath.Join(tmpDir, "keys", "minisign.key"),
		AutoGenerate:   true,
	}
	cfg.Modloader = upstream.modloaderConfig()
	cfg.Buckets = buckets
	return cfg
}

func TestModloaderLegacyForgePublishLocalAndControlPlane(t *testing.T) {
	const seedName = "forge-1.5.2-7.8.1.738"
	ctx := context.Background()

	t.Run("local", func(t *testing.T) {
		upstream := newLegacyForgeUpstream(t)
		tmpDir := t.TempDir()
		bucketDir := filepath.Join(tmpDir, "output")
		cfg := legacyForgeServiceConfig(t, upstream, tmpDir, []config.BucketConfig{localBucket("local", bucketDir)})
		svc, err := NewProviderService(cfg)
		if err != nil {
			t.Fatalf("NewProviderService: %v", err)
		}
		svc.SetAllowPrivateEgress(true)
		updated, rev, err := svc.SyncOnce(ctx, false)
		if err != nil {
			t.Fatalf("SyncOnce: %v", err)
		}
		if !updated || rev != 1 {
			t.Fatalf("SyncOnce = (updated=%v, rev=%d), want (true, 1)", updated, rev)
		}
		rec, ok := svc.store.ModloaderSeed(seedName)
		if !ok {
			t.Fatalf("legacy seed %s was not recorded", seedName)
		}
		doc := readModloaderDocument(t, bucketDir, "modloader_forge")
		if doc.FileType != "nscl/v0.12" || doc.Namespace != "modloader_forge" || doc.Revision != 1 {
			t.Fatalf("manifest header = %+v", doc)
		}
		if len(doc.Assets.Torrents) != 1 {
			t.Fatalf("manifest has %d torrents, want 1", len(doc.Assets.Torrents))
		}
		if _, ok := doc.Assets.Torrents[rec.InfoHashV2]; !ok {
			t.Fatalf("manifest torrents = %+v, want %s", doc.Assets.Torrents, rec.InfoHashV2)
		}
		nsciHash := strings.TrimPrefix(doc.NSCI, "sha256:")
		if _, ok := doc.Assets.DirectFile[nsciHash]; !ok {
			t.Fatalf("manifest direct_file missing nsci %s", nsciHash)
		}
		upstream.mu.Lock()
		scalaFetches := upstream.hits["/forge/org/scala-lang/scala-library/2.10.0-custom/scala-library-2.10.0-custom.jar"]
		argoFetches := upstream.hits["/libs/net/sourceforge/argo/argo/3.2-small/argo-3.2-small.jar"]
		upstream.mu.Unlock()
		if scalaFetches < 2 || argoFetches < 2 {
			// Each legacy artifact is fetched once to fill facts and once by
			// the download engine when building the torrent.
			t.Fatalf("legacy artifact fetches = scala:%d argo:%d, want at least 2 each", scalaFetches, argoFetches)
		}
		if upstream.mojangHits() != 0 {
			t.Fatalf("Mojang manifest fetched %d times, want 0", upstream.mojangHits())
		}
	})

	t.Run("control-plane", func(t *testing.T) {
		kp, err := signer.GenerateKeyPair()
		if err != nil {
			t.Fatal(err)
		}
		upstream := newLegacyForgeUpstream(t)
		s3 := newFakeS3(t)
		worker := newFakeWorker(t, kp, "worker-modloader-legacy-forge", []string{"asxz-r2"})
		worker.mu.Lock()
		worker.namespace = "modloader_forge"
		worker.mu.Unlock()
		cfg := controlPlaneTestConfig(t, t.TempDir(), upstream.srv.URL+"/mc/game/version_manifest_v2.json", worker.srv.URL, kp, s3, worker.generatedBy)
		cfg.Server.Namespace = "modloader_forge"
		cfg.Protocols.Enabled = []string{"v012"}
		cfg.Packer.PieceLength = modloader.DefaultPieceLength
		cfg.Modloader = upstream.modloaderConfig()
		svc, err := NewProviderService(cfg)
		if err != nil {
			t.Fatalf("NewProviderService: %v", err)
		}
		svc.SetAllowPrivateEgress(true)
		updated, rev, err := svc.SyncOnce(ctx, false)
		if err != nil {
			t.Fatalf("SyncOnce: %v", err)
		}
		if !updated || rev != 1 {
			t.Fatalf("SyncOnce = (updated=%v, rev=%d), want (true, 1)", updated, rev)
		}
		worker.mu.Lock()
		req := worker.completeRequest
		worker.mu.Unlock()
		if len(req.Manifests) != 1 || req.Manifests[0].Protocol != "v012" {
			t.Fatalf("worker complete manifests = %+v, want one v012 manifest", req.Manifests)
		}
		nscl, err := base64.StdEncoding.DecodeString(req.Manifests[0].NSCL)
		if err != nil {
			t.Fatalf("decode nscl: %v", err)
		}
		sig, err := base64.StdEncoding.DecodeString(req.Manifests[0].Minisig)
		if err != nil {
			t.Fatalf("decode minisig: %v", err)
		}
		if _, err := signer.Verify(kp.PublicKeyString(), nscl, sig); err != nil {
			t.Fatalf("manifest signature: %v", err)
		}
		var doc v012.NSCLDocument
		if err := json.Unmarshal(nscl, &doc); err != nil {
			t.Fatalf("decode manifest: %v", err)
		}
		if doc.FileType != "nscl/v0.12" || doc.Namespace != "modloader_forge" || doc.Revision != 1 || len(doc.Assets.Torrents) != 1 {
			t.Fatalf("managed manifest = %+v", doc)
		}
		rec, ok := svc.store.ModloaderSeed(seedName)
		if !ok {
			t.Fatalf("legacy seed %s was not recorded", seedName)
		}
		if _, ok := doc.Assets.Torrents[rec.InfoHashV2]; !ok {
			t.Fatalf("manifest torrents = %+v, want %s", doc.Assets.Torrents, rec.InfoHashV2)
		}
		if keys := s3.keysContaining(rec.InfoHashV2); len(keys) == 0 {
			t.Fatalf("S3 missing torrent object for %s", rec.InfoHashV2)
		}
		if upstream.mojangHits() != 0 {
			t.Fatalf("Mojang manifest fetched %d times, want 0", upstream.mojangHits())
		}
	})
}

func (u *legacyForgeUpstream) mojangHits() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.hits["/mc/game/version_manifest_v2.json"]
}
