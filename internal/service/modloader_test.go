package service

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/NodeStoneDev/magneticflux/internal/config"
	"github.com/NodeStoneDev/magneticflux/internal/modloader"
	"github.com/NodeStoneDev/magneticflux/internal/norm"
	"github.com/NodeStoneDev/magneticflux/internal/protocol"
	"github.com/NodeStoneDev/magneticflux/internal/protocol/v012"
	"github.com/NodeStoneDev/magneticflux/internal/signer"
)

type fakeModloaderUpstream struct {
	t      *testing.T
	loader modloader.Loader
	srv    *httptest.Server

	mu                   sync.Mutex
	fabricGames          []string
	fabricLoaders        map[string][]string
	fabricProfileFetches map[string]int
	mojangHits           int
	failArtifacts        bool
	failAll              bool
	// contentBaseURL is the origin embedded in generated documents. It is the
	// upstream's own URL normally; a mirror clone sets it to the official
	// origin so the mirrored bytes are identical to the official bytes.
	contentBaseURL string

	forgeMinecraft string
	forgeVersion   string
	forgeInstaller []byte
	neoMinecraft   string
	neoVersion     string
	neoInstaller   []byte
}

func newFakeModloaderUpstream(t *testing.T, loader modloader.Loader) *fakeModloaderUpstream {
	t.Helper()
	u := &fakeModloaderUpstream{
		t:                    t,
		loader:               loader,
		fabricLoaders:        make(map[string][]string),
		fabricProfileFetches: make(map[string]int),
	}
	u.srv = httptest.NewServer(http.HandlerFunc(u.serveHTTP))
	t.Cleanup(u.srv.Close)
	u.contentBaseURL = u.srv.URL
	u.init()
	return u
}

func (u *fakeModloaderUpstream) init() {
	u.t.Helper()
	switch u.loader {
	case modloader.LoaderFabric:
		u.fabricGames = []string{"1.21.4"}
		u.fabricLoaders["1.21.4"] = []string{"0.16.14"}
	case modloader.LoaderForge:
		u.forgeMinecraft = "1.21.4"
		u.forgeVersion = "54.1.22"
		u.forgeInstaller = u.buildInstaller("1.21.4", "54.1.22", "example/forgelib/1.0/forgelib-1.0.jar", u.contentBaseURL+"/libs/forgelib.jar", []byte("forge-lib"))
	case modloader.LoaderNeoForge:
		u.neoMinecraft = "1.21.4"
		u.neoVersion = "21.4.161"
		u.neoInstaller = u.buildInstaller("1.21.4", "21.4.161", "example/neolib/1.0/neolib-1.0.jar", u.contentBaseURL+"/libs/neolib.jar", []byte("neo-lib"))
	default:
		u.t.Fatalf("unsupported loader %q", u.loader)
	}
}

func (u *fakeModloaderUpstream) namespace() string {
	return "modloader_" + string(u.loader)
}

func (u *fakeModloaderUpstream) modloaderConfig() config.ModloaderConfig {
	switch u.loader {
	case modloader.LoaderFabric:
		return config.ModloaderConfig{
			FabricMetaBase:  u.srv.URL + "/fabric",
			FabricMavenBase: u.srv.URL + "/fabric/",
		}
	case modloader.LoaderForge:
		return config.ModloaderConfig{
			ForgePromotionsBase: u.srv.URL + "/forge/promotions_slim.json",
			ForgeMavenBase:      u.srv.URL + "/forge/",
		}
	case modloader.LoaderNeoForge:
		return config.ModloaderConfig{NeoForgeMavenBase: u.srv.URL + "/neoforge/releases/"}
	}
	return config.ModloaderConfig{}
}

func (u *fakeModloaderUpstream) mirrors() (string, map[string][]config.MirrorConfig) {
	host := strings.TrimPrefix(u.srv.URL, "http://")
	return host, map[string][]config.MirrorConfig{
		host: {
			{From: "", To: []string{"https://mirror1.example/bmclapi"}, Note: "base"},
			{From: "com/mojang/", To: []string{}, Note: "blocked"},
		},
	}
}

func (u *fakeModloaderUpstream) buildInstaller(mc, version, libPath, libURL string, libData []byte) []byte {
	u.t.Helper()
	artifact := map[string]any{
		"path": libPath,
		"url":  libURL,
		"sha1": modloaderSHA1Hex(libData),
		"size": len(libData),
	}
	versionDoc := map[string]any{
		"id":           mc + "-" + string(u.loader) + "-" + version,
		"inheritsFrom": mc,
		"libraries": []any{map[string]any{
			"name":      "example:" + filepath.Base(libPath),
			"downloads": map[string]any{"artifact": artifact},
		}},
	}
	if u.loader == modloader.LoaderNeoForge {
		versionDoc["id"] = version
	}
	profileDoc := map[string]any{
		"minecraft": mc,
		"version":   version,
		"json":      "version.json",
	}
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, body := range map[string][]byte{
		"install_profile.json": mustJSON(u.t, profileDoc),
		"version.json":         mustJSON(u.t, versionDoc),
	} {
		w, err := zw.Create(name)
		if err != nil {
			u.t.Fatalf("create zip entry: %v", err)
		}
		if _, err := w.Write(body); err != nil {
			u.t.Fatalf("write zip entry: %v", err)
		}
	}
	if err := zw.Close(); err != nil {
		u.t.Fatal(err)
	}
	return buf.Bytes()
}

func (u *fakeModloaderUpstream) serveHTTP(w http.ResponseWriter, r *http.Request) {
	u.mu.Lock()
	failAll := u.failAll
	u.mu.Unlock()
	if failAll {
		http.Error(w, "upstream unavailable", http.StatusServiceUnavailable)
		return
	}
	if r.URL.Path == "/mc/game/version_manifest_v2.json" {
		u.mu.Lock()
		u.mojangHits++
		u.mu.Unlock()
		http.Error(w, "modloader namespaces must not read the Mojang manifest", http.StatusInternalServerError)
		return
	}
	switch u.loader {
	case modloader.LoaderFabric:
		u.serveFabric(w, r)
	case modloader.LoaderForge:
		u.serveForge(w, r)
	case modloader.LoaderNeoForge:
		u.serveNeoForge(w, r)
	default:
		http.NotFound(w, r)
	}
}

func (u *fakeModloaderUpstream) serveFabric(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	if path == "/fabric/v2/versions/game" {
		u.mu.Lock()
		games := append([]string(nil), u.fabricGames...)
		u.mu.Unlock()
		type game struct {
			Version string `json:"version"`
			Stable  bool   `json:"stable"`
		}
		out := make([]game, 0, len(games))
		for _, g := range games {
			out = append(out, game{Version: g, Stable: true})
		}
		writeModloaderJSON(w, out)
		return
	}
	const loaderPrefix = "/fabric/v2/versions/loader/"
	if strings.HasPrefix(path, loaderPrefix) {
		parts := strings.Split(strings.TrimPrefix(path, loaderPrefix), "/")
		if len(parts) == 1 {
			mc := parts[0]
			u.mu.Lock()
			versions := append([]string(nil), u.fabricLoaders[mc]...)
			u.mu.Unlock()
			type loaderEntry struct {
				Loader struct {
					Version string `json:"version"`
					Stable  bool   `json:"stable"`
				} `json:"loader"`
			}
			out := make([]loaderEntry, 0, len(versions))
			for _, v := range versions {
				var e loaderEntry
				e.Loader.Version = v
				e.Loader.Stable = true
				out = append(out, e)
			}
			writeModloaderJSON(w, out)
			return
		}
		if len(parts) == 4 && parts[2] == "profile" && parts[3] == "json" {
			mc, ver := parts[0], parts[1]
			u.mu.Lock()
			u.fabricProfileFetches[mc+"/"+ver]++
			u.mu.Unlock()
			intermediary := []byte("intermediary-" + mc)
			loaderJar := []byte("fabric-loader-" + ver)
			libs := []any{
				map[string]any{
					"name":   "net.fabricmc:intermediary:" + mc,
					"url":    u.contentBaseURL + "/fabric/",
					"sha1":   modloaderSHA1Hex(intermediary),
					"sha256": modloaderSHA256Hex(intermediary),
					"size":   len(intermediary),
				},
				map[string]any{
					"name":   "net.fabricmc:fabric-loader:" + ver,
					"url":    u.contentBaseURL + "/fabric/",
					"sha1":   modloaderSHA1Hex(loaderJar),
					"sha256": modloaderSHA256Hex(loaderJar),
					"size":   len(loaderJar),
				},
			}
			writeModloaderJSON(w, map[string]any{
				"id":           "fabric-loader-" + ver + "-" + mc,
				"inheritsFrom": mc,
				"libraries":    libs,
			})
			return
		}
	}
	const intermediaryPrefix = "/fabric/net/fabricmc/intermediary/"
	if strings.HasPrefix(path, intermediaryPrefix) {
		u.mu.Lock()
		fail := u.failArtifacts
		u.mu.Unlock()
		if fail {
			http.Error(w, "artifact unavailable", http.StatusServiceUnavailable)
			return
		}
		parts := strings.Split(strings.TrimPrefix(path, intermediaryPrefix), "/")
		if len(parts) == 2 && parts[1] == "intermediary-"+parts[0]+".jar" {
			_, _ = w.Write([]byte("intermediary-" + parts[0]))
			return
		}
	}
	const loaderJarPrefix = "/fabric/net/fabricmc/fabric-loader/"
	if strings.HasPrefix(path, loaderJarPrefix) {
		u.mu.Lock()
		fail := u.failArtifacts
		u.mu.Unlock()
		if fail {
			http.Error(w, "artifact unavailable", http.StatusServiceUnavailable)
			return
		}
		parts := strings.Split(strings.TrimPrefix(path, loaderJarPrefix), "/")
		if len(parts) == 2 && parts[1] == "fabric-loader-"+parts[0]+".jar" {
			_, _ = w.Write([]byte("fabric-loader-" + parts[0]))
			return
		}
	}
	http.NotFound(w, r)
}

func (u *fakeModloaderUpstream) serveForge(w http.ResponseWriter, r *http.Request) {
	u.serveInstallerLike(w, r, "/forge/", "net/minecraftforge/forge", "forge", u.forgeMinecraft, u.forgeVersion, u.forgeInstaller, "/libs/forgelib.jar", []byte("forge-lib"))
}

func (u *fakeModloaderUpstream) serveNeoForge(w http.ResponseWriter, r *http.Request) {
	u.serveInstallerLike(w, r, "/neoforge/releases/", "net/neoforged/neoforge", "neoforge", u.neoMinecraft, u.neoVersion, u.neoInstaller, "/libs/neolib.jar", []byte("neo-lib"))
}

func (u *fakeModloaderUpstream) serveInstallerLike(w http.ResponseWriter, r *http.Request, mavenBase, coordinate, name, mc, version string, installer []byte, libPath string, libData []byte) {
	path := r.URL.Path
	switch {
	case u.loader == modloader.LoaderForge && path == "/forge/promotions_slim.json":
		writeModloaderJSON(w, map[string]any{
			"promos": map[string]string{
				mc + "-recommended": version,
			},
		})
	case path == mavenBase+coordinate+"/maven-metadata.xml":
		w.Header().Set("Content-Type", "application/xml")
		fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?><metadata><groupId>%s</groupId><artifactId>%s</artifactId><versioning><versions><version>%s</version></versions></versioning></metadata>`, strings.ReplaceAll(strings.TrimSuffix(coordinate, "/"+name), "/", "."), name, installerCoordinate(mc, version, name))
	case path == installerPath(mavenBase, coordinate, name, mc, version):
		switch r.Method {
		case http.MethodGet, http.MethodHead:
			w.Header().Set("Content-Type", "application/java-archive")
			w.Header().Set("Content-Length", fmt.Sprint(len(installer)))
			w.WriteHeader(http.StatusOK)
			if r.Method == http.MethodGet {
				_, _ = w.Write(installer)
			}
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	case path == libPath:
		_, _ = w.Write(libData)
	default:
		http.NotFound(w, r)
	}
}

func installerCoordinate(mc, version, name string) string {
	if name == "neoforge" {
		return version
	}
	return mc + "-" + version
}

func installerPath(mavenBase, coordinate, name, mc, version string) string {
	return mavenBase + coordinate + "/" + installerCoordinate(mc, version, name) + "/" + name + "-" + installerCoordinate(mc, version, name) + "-installer.jar"
}

func writeModloaderJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func modloaderSHA1Hex(b []byte) string {
	sum := sha1.Sum(b)
	return hex.EncodeToString(sum[:])
}

func modloaderSHA256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func newModloaderServiceConfig(t *testing.T, upstream *fakeModloaderUpstream, tmpDir string, buckets []config.BucketConfig) *config.Config {
	t.Helper()
	host, mirrors := upstream.mirrors()
	_ = host
	cfg := config.DefaultConfig()
	cfg.Server.WorkerID = "modloader-test-worker"
	cfg.Server.Namespace = upstream.namespace()
	cfg.Storage.CacheDir = filepath.Join(tmpDir, "cache")
	cfg.Storage.StateFile = filepath.Join(tmpDir, "state.json")
	cfg.Server.HTTPListen = ""
	cfg.Server.HTTPServeDir = ""
	cfg.Protocols.Enabled = []string{"v012"}
	cfg.Mojang.ManifestURL = upstream.srv.URL + "/mc/game/version_manifest_v2.json"
	cfg.Mojang.Whitelist = config.WhitelistConfig{}
	cfg.Packer.PieceLength = 65536
	cfg.Packer.NSMirrors = nil
	cfg.Packer.WebSeedMirrors = mirrors
	cfg.Minisign = config.MinisignConfig{
		PrivateKeyPath: filepath.Join(tmpDir, "keys", "minisign.key"),
		AutoGenerate:   true,
	}
	cfg.Modloader = upstream.modloaderConfig()
	cfg.Buckets = buckets
	return cfg
}

func localBucket(name, dir string) config.BucketConfig {
	return config.BucketConfig{
		Name:          name,
		Type:          "local",
		Enabled:       true,
		LocalDir:      dir,
		PublicBaseURL: "http://127.0.0.1:8080",
	}
}

func readModloaderDocument(t *testing.T, bucketDir, namespace string) v012.NSCLDocument {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(bucketDir, "v012", namespace, "latest.json"))
	if err != nil {
		t.Fatalf("read latest.json: %v", err)
	}
	var doc v012.NSCLDocument
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("decode latest.json: %v", err)
	}
	return doc
}

func readModloaderNsci(t *testing.T, bucketDir, hash string) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(bucketDir, filepath.FromSlash(protocol.NsciObjectPath(hash))))
	if err != nil {
		t.Fatalf("read object %s: %v", hash, err)
	}
	return raw
}

func TestModloaderLocalFabricHotSetLifecycle(t *testing.T) {
	upstream := newFakeModloaderUpstream(t, modloader.LoaderFabric)
	upstream.fabricGames = []string{"1.21.4", "1.21.3"}
	upstream.fabricLoaders["1.21.3"] = []string{"0.16.14"}

	tmpDir := t.TempDir()
	bucketDir := filepath.Join(tmpDir, "output")
	cfg := newModloaderServiceConfig(t, upstream, tmpDir, []config.BucketConfig{localBucket("local", bucketDir)})
	svc, err := NewProviderService(cfg)
	if err != nil {
		t.Fatalf("NewProviderService: %v", err)
	}
	svc.SetAllowPrivateEgress(true)

	ctx := context.Background()
	updated, rev, err := svc.SyncOnce(ctx, false)
	if err != nil {
		t.Fatalf("first SyncOnce: %v", err)
	}
	if !updated || rev != 1 {
		t.Fatalf("first SyncOnce = (updated=%v, rev=%d), want (true, 1)", updated, rev)
	}
	if hits := upstream.mojangHitsLocked(); hits != 0 {
		t.Fatalf("Mojang manifest fetched %d times, want 0", hits)
	}

	doc := readModloaderDocument(t, bucketDir, "modloader_fabric")
	if doc.FileType != "nscl/v0.12" || doc.Namespace != "modloader_fabric" || doc.Revision != 1 {
		t.Fatalf("manifest header = %+v", doc)
	}
	if len(doc.Assets.Torrents) != 2 {
		t.Fatalf("manifest has %d torrents, want 2", len(doc.Assets.Torrents))
	}
	if strings.HasPrefix(doc.NSCI, "sha256:") == false || len(doc.NSCI) != len("sha256:")+64 {
		t.Fatalf("NSCI pointer = %q", doc.NSCI)
	}

	_, mirrors := upstream.mirrors()
	for host, want := range mirrors {
		got := doc.WebSeedMirrors[host]
		if len(got) != len(want) {
			t.Fatalf("web_seed_mirrors[%s] = %+v, want %+v", host, got, want)
		}
		for i := range want {
			if got[i].From != want[i].From || got[i].Note != want[i].Note {
				t.Fatalf("web_seed_mirrors[%s][%d] = %+v, want %+v", host, i, got[i], want[i])
			}
			if len(got[i].To) != len(want[i].To) {
				t.Fatalf("web_seed_mirrors[%s][%d].To = %#v, want %#v", host, i, got[i].To, want[i].To)
			}
			for j := range want[i].To {
				if got[i].To[j] != want[i].To[j] {
					t.Fatalf("web_seed_mirrors[%s][%d].To[%d] = %q, want %q", host, i, j, got[i].To[j], want[i].To[j])
				}
			}
		}
	}

	seedA := "fabric-1.21.4-0.16.14"
	seedB := "fabric-1.21.3-0.16.14"
	recA, ok := svc.store.ModloaderSeed(seedA)
	if !ok {
		t.Fatalf("missing state for %s", seedA)
	}
	recB, ok := svc.store.ModloaderSeed(seedB)
	if !ok {
		t.Fatalf("missing state for %s", seedB)
	}
	if len(doc.Assets.Torrents) != 2 {
		t.Fatalf("torrent count = %d", len(doc.Assets.Torrents))
	}
	for _, hash := range []string{recA.InfoHashV2, recB.InfoHashV2} {
		if _, ok := doc.Assets.Torrents[hash]; !ok {
			t.Fatalf("manifest torrents missing %s: %+v", hash, doc.Assets.Torrents)
		}
		if _, err := os.Stat(filepath.Join(bucketDir, protocol.TorrentObjectPath(hash))); err != nil {
			t.Fatalf("torrent object for %s missing: %v", hash, err)
		}
	}
	if len(doc.Assets.Torrents) != 2 {
		t.Fatalf("unexpected torrents: %+v", doc.Assets.Torrents)
	}
	nsciHash := strings.TrimPrefix(doc.NSCI, "sha256:")
	if _, ok := doc.Assets.DirectFile[nsciHash]; !ok {
		t.Fatalf("direct_file missing nsci %s", nsciHash)
	}
	var index struct {
		RawKV map[string]string `json:"raw_kv"`
	}
	if err := json.Unmarshal(readModloaderNsci(t, bucketDir, nsciHash), &index); err != nil {
		t.Fatalf("decode nsci: %v", err)
	}
	profiles := map[string]string{
		seedA: upstream.srv.URL + "/fabric/v2/versions/loader/1.21.4/0.16.14/profile/json",
		seedB: upstream.srv.URL + "/fabric/v2/versions/loader/1.21.3/0.16.14/profile/json",
	}
	for seed, profileURL := range profiles {
		rec, _ := svc.store.ModloaderSeed(seed)
		key, err := norm.URLToNSFID(profileURL)
		if err != nil {
			t.Fatalf("URLToNSFID(%s): %v", profileURL, err)
		}
		if got := index.RawKV[key]; got != rec.InfoHashV2 {
			t.Fatalf("nsci[%s] = %q, want %q", key, got, rec.InfoHashV2)
		}
	}

	// A second instance over the same upstream must derive the same seed infohashes.
	tmpDir2 := t.TempDir()
	bucketDir2 := filepath.Join(tmpDir2, "output")
	cfg2 := newModloaderServiceConfig(t, upstream, tmpDir2, []config.BucketConfig{localBucket("local", bucketDir2)})
	svc2, err := NewProviderService(cfg2)
	if err != nil {
		t.Fatalf("NewProviderService second: %v", err)
	}
	svc2.SetAllowPrivateEgress(true)
	if updated, rev, err := svc2.SyncOnce(ctx, false); err != nil || !updated || rev != 1 {
		t.Fatalf("second instance SyncOnce = (%v,%d,%v), want (true,1,nil)", updated, rev, err)
	}
	for _, seed := range []string{seedA, seedB} {
		rec, _ := svc2.store.ModloaderSeed(seed)
		want := recA
		if seed == seedB {
			want = recB
		}
		if rec.InfoHashV2 != want.InfoHashV2 {
			t.Fatalf("second instance %s hash = %s, want %s", seed, rec.InfoHashV2, want.InfoHashV2)
		}
	}

	fetchesBeforeA := upstream.profileFetchesLocked("1.21.4/0.16.14")
	fetchesBeforeB := upstream.profileFetchesLocked("1.21.3/0.16.14")

	updated, rev, err = svc.SyncOnce(ctx, false)
	if err != nil {
		t.Fatalf("idempotent SyncOnce: %v", err)
	}
	if updated || rev != 1 {
		t.Fatalf("idempotent SyncOnce = (updated=%v, rev=%d), want (false, 1)", updated, rev)
	}
	if got := upstream.profileFetchesLocked("1.21.4/0.16.14"); got != fetchesBeforeA {
		t.Fatalf("idempotent sync fetched changed profile again: %d -> %d", fetchesBeforeA, got)
	}
	if got := upstream.profileFetchesLocked("1.21.3/0.16.14"); got != fetchesBeforeB {
		t.Fatalf("idempotent sync fetched unchanged profile again: %d -> %d", fetchesBeforeB, got)
	}

	// Only 1.21.4 gains a loader. The hot set for that Minecraft version moves; the
	// other version's seed must be kept untouched and not re-fetched.
	upstream.mu.Lock()
	upstream.fabricLoaders["1.21.4"] = []string{"0.16.14", "0.17.0"}
	upstream.mu.Unlock()
	fetchesBeforeUnchanged := upstream.profileFetchesLocked("1.21.3/0.16.14")
	fetchesBeforeChanged := upstream.profileFetchesLocked("1.21.4/0.17.0")

	updated, rev, err = svc.SyncOnce(ctx, false)
	if err != nil {
		t.Fatalf("hot update SyncOnce: %v", err)
	}
	if !updated || rev != 2 {
		t.Fatalf("hot update SyncOnce = (updated=%v, rev=%d), want (true, 2)", updated, rev)
	}
	if _, ok := svc.store.ModloaderSeed("fabric-1.21.4-0.16.14"); ok {
		t.Fatal("old 1.21.4 seed still present after hot-set move")
	}
	recNew, ok := svc.store.ModloaderSeed("fabric-1.21.4-0.17.0")
	if !ok {
		t.Fatal("new 1.21.4 seed missing")
	}
	if recNew.InfoHashV2 == recA.InfoHashV2 {
		t.Fatal("new seed hash equals old seed hash")
	}
	recB2, _ := svc.store.ModloaderSeed(seedB)
	if recB2.InfoHashV2 != recB.InfoHashV2 {
		t.Fatalf("unchanged seed hash changed: %s -> %s", recB.InfoHashV2, recB2.InfoHashV2)
	}
	if got := upstream.profileFetchesLocked("1.21.3/0.16.14"); got != fetchesBeforeUnchanged {
		t.Fatalf("unchanged seed profile refetched: %d -> %d", fetchesBeforeUnchanged, got)
	}
	if got := upstream.profileFetchesLocked("1.21.4/0.17.0"); got <= fetchesBeforeChanged {
		t.Fatalf("new loader profile not fetched: %d -> %d", fetchesBeforeChanged, got)
	}
	doc = readModloaderDocument(t, bucketDir, "modloader_fabric")
	if len(doc.Assets.Torrents) != 2 {
		t.Fatalf("after move manifest has %d torrents, want 2", len(doc.Assets.Torrents))
	}
	if _, ok := doc.Assets.Torrents[recB2.InfoHashV2]; !ok {
		t.Fatal("unchanged seed missing from manifest after move")
	}
	if _, ok := doc.Assets.Torrents[recNew.InfoHashV2]; !ok {
		t.Fatal("new seed missing from manifest after move")
	}
	if _, ok := doc.Assets.Torrents[recA.InfoHashV2]; ok {
		t.Fatal("old seed still present in manifest after move")
	}
	if _, err := os.Stat(filepath.Join(bucketDir, protocol.TorrentObjectPath(recA.InfoHashV2))); !os.IsNotExist(err) {
		t.Fatalf("old seed torrent object still exists: err=%v", err)
	}

	updated, rev, err = svc.SyncOnce(ctx, false)
	if err != nil {
		t.Fatalf("final SyncOnce: %v", err)
	}
	if updated || rev != 2 {
		t.Fatalf("final SyncOnce = (updated=%v, rev=%d), want (false, 2)", updated, rev)
	}
}

func (u *fakeModloaderUpstream) mojangHitsLocked() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.mojangHits
}

func TestModloaderSeedDownloadFailureIsRetried(t *testing.T) {
	upstream := newFakeModloaderUpstream(t, modloader.LoaderFabric)
	tmpDir := t.TempDir()
	bucketDir := filepath.Join(tmpDir, "output")
	cfg := newModloaderServiceConfig(t, upstream, tmpDir, []config.BucketConfig{localBucket("local", bucketDir)})
	cfg.Mojang.MaxAttempts = 1
	// This test is about retrying after an official 503. Keep it offline: no mirror
	// candidate may be tried here (the mirror-fallback path has its own tests).
	cfg.Packer.WebSeedMirrors = nil
	svc, err := NewProviderService(cfg)
	if err != nil {
		t.Fatalf("NewProviderService: %v", err)
	}
	svc.SetAllowPrivateEgress(true)
	ctx := context.Background()

	upstream.mu.Lock()
	upstream.failArtifacts = true
	upstream.mu.Unlock()
	if updated, _, err := svc.SyncOnce(ctx, false); err == nil || updated {
		t.Fatalf("first SyncOnce with failing artifacts = (updated=%v, err=%v), want error", updated, err)
	}
	if !svc.store.PublishPending() {
		t.Fatal("failed modloader build did not leave publish_pending set")
	}
	if _, ok := svc.store.ModloaderSeed("fabric-1.21.4-0.16.14"); ok {
		t.Fatal("failed seed was recorded in state")
	}
	if _, err := os.Stat(filepath.Join(bucketDir, "v012", "modloader_fabric", "latest.json")); !os.IsNotExist(err) {
		t.Fatalf("manifest exists after failed build: %v", err)
	}

	upstream.mu.Lock()
	upstream.failArtifacts = false
	upstream.mu.Unlock()
	updated, rev, err := svc.SyncOnce(ctx, false)
	if err != nil {
		t.Fatalf("retry SyncOnce: %v", err)
	}
	if !updated || rev != 2 {
		t.Fatalf("retry SyncOnce = (updated=%v, rev=%d), want (true, 2)", updated, rev)
	}
	if svc.store.PublishPending() {
		t.Fatal("publish_pending still set after successful retry")
	}
	doc := readModloaderDocument(t, bucketDir, "modloader_fabric")
	if doc.Revision != 2 || len(doc.Assets.Torrents) != 1 {
		t.Fatalf("retry manifest revision=%d torrents=%d", doc.Revision, len(doc.Assets.Torrents))
	}
	if _, ok := svc.store.ModloaderSeed("fabric-1.21.4-0.16.14"); !ok {
		t.Fatal("seed not recorded after retry")
	}
	updated, rev, err = svc.SyncOnce(ctx, false)
	if err != nil || updated || rev != 2 {
		t.Fatalf("final SyncOnce = (updated=%v, rev=%d, err=%v), want (false, 2, nil)", updated, rev, err)
	}
}

func (u *fakeModloaderUpstream) profileFetchesLocked(key string) int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.fabricProfileFetches[key]
}

func TestModloaderControlPlaneEndToEndAllLoaders(t *testing.T) {
	loaders := []struct {
		loader modloader.Loader
		seed   string
	}{
		{modloader.LoaderFabric, "fabric-1.21.4-0.16.14"},
		{modloader.LoaderForge, "forge-1.21.4-54.1.22"},
		{modloader.LoaderNeoForge, "neoforge-1.21.4-21.4.161"},
	}
	for _, tc := range loaders {
		tc := tc
		t.Run(string(tc.loader), func(t *testing.T) {
			kp, err := signer.GenerateKeyPair()
			if err != nil {
				t.Fatal(err)
			}
			upstream := newFakeModloaderUpstream(t, tc.loader)
			s3 := newFakeS3(t)
			worker := newFakeWorker(t, kp, "worker-"+string(tc.loader), []string{"asxz-r2"})
			ns := upstream.namespace()
			worker.mu.Lock()
			worker.namespace = ns
			worker.mu.Unlock()
			cfg := controlPlaneTestConfig(t, t.TempDir(), upstream.srv.URL+"/mc/game/version_manifest_v2.json", worker.srv.URL, kp, s3, worker.generatedBy)
			cfg.Server.Namespace = ns
			cfg.Protocols.Enabled = []string{"v012"}
			cfg.Packer.PieceLength = 65536
			cfg.Modloader = upstream.modloaderConfig()

			svc, err := NewProviderService(cfg)
			if err != nil {
				t.Fatalf("NewProviderService: %v", err)
			}
			svc.SetAllowPrivateEgress(true)
			ctx := context.Background()

			updated, rev, err := svc.SyncOnce(ctx, false)
			if err != nil {
				t.Fatalf("first SyncOnce: %v", err)
			}
			if !updated || rev != 1 {
				t.Fatalf("first SyncOnce = (updated=%v, rev=%d), want (true, 1)", updated, rev)
			}
			worker.mu.Lock()
			req := worker.completeRequest
			acquires := worker.acquireCalls
			worker.mu.Unlock()
			if len(req.Manifests) != 1 {
				t.Fatalf("worker complete got %d manifests, want 1", len(req.Manifests))
			}
			if req.Manifests[0].Protocol != "v012" {
				t.Fatalf("manifest protocol = %q, want v012", req.Manifests[0].Protocol)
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
			if doc.FileType != "nscl/v0.12" || doc.Namespace != ns || doc.Revision != 1 {
				t.Fatalf("manifest header = filetype %q namespace %q rev %d", doc.FileType, doc.Namespace, doc.Revision)
			}
			if len(doc.Assets.Torrents) != 1 {
				t.Fatalf("manifest has %d torrents, want 1", len(doc.Assets.Torrents))
			}
			rec, ok := svc.store.ModloaderSeed(tc.seed)
			if !ok {
				t.Fatalf("state missing seed %s", tc.seed)
			}
			if _, ok := doc.Assets.Torrents[rec.InfoHashV2]; !ok {
				t.Fatalf("manifest torrents = %+v, want %s", doc.Assets.Torrents, rec.InfoHashV2)
			}
			nsciHash := strings.TrimPrefix(doc.NSCI, "sha256:")
			if _, ok := doc.Assets.DirectFile[nsciHash]; !ok {
				t.Fatalf("manifest direct_file missing nsci %s", nsciHash)
			}
			keys := s3.keysContaining(rec.InfoHashV2)
			if len(keys) == 0 {
				t.Fatalf("S3 missing torrent object for %s", rec.InfoHashV2)
			}
			if hits := upstream.mojangHitsLocked(); hits != 0 {
				t.Fatalf("Mojang manifest fetched %d times, want 0", hits)
			}

			updated, rev, err = svc.SyncOnce(ctx, false)
			if err != nil {
				t.Fatalf("second SyncOnce: %v", err)
			}
			if updated || rev != 1 {
				t.Fatalf("second SyncOnce = (updated=%v, rev=%d), want (false, 1)", updated, rev)
			}
			worker.mu.Lock()
			acquiresAfter := worker.acquireCalls
			worker.mu.Unlock()
			if acquiresAfter != acquires {
				t.Fatalf("second sync acquired a new revision: %d -> %d", acquires, acquiresAfter)
			}
		})
	}
}
