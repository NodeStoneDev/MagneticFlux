package modloader

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestClientDefaults(t *testing.T) {
	c := NewClient(nil, Options{})
	if c.UserAgent != DefaultUserAgent {
		t.Errorf("UserAgent = %q", c.UserAgent)
	}
	if c.MaxDocumentBytes != DefaultMaxDocumentBytes || c.MaxInstallerBytes != DefaultMaxInstallerBytes ||
		c.MaxFileBytes != DefaultMaxFileBytes || c.MaxAttempts != 3 || c.RetryBaseDelay != 250*time.Millisecond {
		t.Errorf("unexpected defaults: %+v", c)
	}
	if c.Options.FabricMetaBase != "https://meta.fabricmc.net" || c.Options.FabricMavenBase != "https://maven.fabricmc.net/" ||
		c.Options.ForgePromotionsURL != "https://files.minecraftforge.net/net/minecraftforge/forge/promotions_slim.json" ||
		c.Options.ForgeMavenBase != "https://maven.minecraftforge.net/" ||
		c.Options.NeoForgeMavenBase != "https://maven.neoforged.net/releases/" ||
		c.Options.MinecraftLibrariesBase != "https://libraries.minecraft.net/" {
		t.Errorf("unexpected default options: %+v", c.Options)
	}
}

func TestFetchFabricHotAndSeedAgainstServer(t *testing.T) {
	shared := []byte("shared-library-content")
	intermediary := []byte("intermediary-jar")
	loader := []byte("fabric-loader-jar")
	sharedFacts := factsFromBytes(shared)

	var (
		srv       *httptest.Server
		mu        sync.Mutex
		counts    = map[string]int{}
		profiles  = map[string][]byte{}
		userAgent string
	)
	record := func(path string) {
		mu.Lock()
		counts[path]++
		mu.Unlock()
	}
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		record(path)
		if path == "/v2/versions/game" {
			mu.Lock()
			userAgent = r.Header.Get("User-Agent")
			mu.Unlock()
			io.WriteString(w, `[{"version":"1.21.4","stable":true},{"version":"1.20.1","stable":true},{"version":"1.21.5-snapshot","stable":false}]`)
			return
		}
		if strings.HasSuffix(path, "/profile/json") {
			mc := strings.TrimSuffix(strings.TrimPrefix(path, "/v2/versions/loader/"), "/0.20.1/profile/json")
			if mc != "1.21.4" && mc != "1.20.1" {
				http.NotFound(w, r)
				return
			}
			profile := map[string]any{
				"id":           "fabric-loader-0.20.1-" + mc,
				"inheritsFrom": mc,
				"libraries": []map[string]any{
					{
						"name":   "org.ow2.asm:asm:9.10.1",
						"url":    srv.URL + "/maven/",
						"sha1":   sharedFacts.SHA1,
						"sha256": sharedFacts.SHA256,
						"size":   len(shared),
					},
					{
						"name": "net.fabricmc:intermediary:" + mc,
						"url":  srv.URL + "/maven/",
					},
					{
						"name": "net.fabricmc:fabric-loader:0.20.1",
						"url":  srv.URL + "/maven/",
					},
				},
			}
			data, _ := json.Marshal(profile)
			mu.Lock()
			profiles[mc] = data
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			w.Write(data)
			return
		}
		if strings.HasPrefix(path, "/v2/versions/loader/") {
			mc := strings.TrimPrefix(path, "/v2/versions/loader/")
			if mc != "1.21.4" && mc != "1.20.1" {
				http.NotFound(w, r)
				return
			}
			io.WriteString(w, `[{"loader":{"version":"0.21.0-beta.1","stable":false}},{"loader":{"version":"0.20.1","stable":true}}]`)
			return
		}
		switch path {
		case "/maven/org/ow2/asm/asm/9.10.1/asm-9.10.1.jar":
			w.Write(shared)
		case "/maven/net/fabricmc/intermediary/1.21.4/intermediary-1.21.4.jar",
			"/maven/net/fabricmc/intermediary/1.20.1/intermediary-1.20.1.jar":
			w.Write(intermediary)
		case "/maven/net/fabricmc/fabric-loader/0.20.1/fabric-loader-0.20.1.jar":
			w.Write(loader)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	opts := Options{FabricMetaBase: srv.URL, FabricMavenBase: srv.URL + "/maven/"}
	c := NewClient(srv.Client(), opts)
	ctx := context.Background()

	hots, err := c.FetchFabricHot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(hots) != 2 || hots[0].Minecraft != "1.20.1" || hots[1].Minecraft != "1.21.4" {
		t.Fatalf("hots = %+v", hots)
	}
	if hots[1].Version != "0.20.1" || hots[1].VersionKind != VersionKindStable {
		t.Fatalf("1.21.4 hot = %+v", hots[1])
	}
	if hots[1].ProfileURL != srv.URL+"/v2/versions/loader/1.21.4/0.20.1/profile/json" {
		t.Fatalf("profile URL = %q", hots[1].ProfileURL)
	}
	if userAgent != DefaultUserAgent {
		t.Errorf("User-Agent = %q, want %q", userAgent, DefaultUserAgent)
	}

	d, err := c.FetchFabricSeed(ctx, hots[1])
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Files) != 4 {
		t.Fatalf("got %d files, want 4", len(d.Files))
	}
	profileData := profiles["1.21.4"]
	var total int64
	for _, f := range d.Files {
		if !f.SizeKnown || f.SHA1 == "" || f.SHA256 == "" {
			t.Fatalf("facts missing for %s: %+v", f.URL, f)
		}
		total += f.Size
	}
	if want := int64(len(shared) + len(intermediary) + len(loader) + len(profileData)); total != want {
		t.Fatalf("total = %d, want %d", total, want)
	}
	profileFile := descriptorFile(t, d, hots[1].ProfileURL)
	if profileFile.Size != int64(len(profileData)) || profileFile.SHA1 != factsFromBytes(profileData).SHA1 {
		t.Fatalf("profile file = %+v", profileFile)
	}
	intermediaryFile := descriptorFile(t, d, srv.URL+"/maven/net/fabricmc/intermediary/1.21.4/intermediary-1.21.4.jar")
	if intermediaryFile.Size != int64(len(intermediary)) || intermediaryFile.SHA1 != factsFromBytes(intermediary).SHA1 {
		t.Fatalf("intermediary file = %+v", intermediaryFile)
	}
	loaderFile := descriptorFile(t, d, srv.URL+"/maven/net/fabricmc/fabric-loader/0.20.1/fabric-loader-0.20.1.jar")
	if loaderFile.Size != int64(len(loader)) || loaderFile.SHA1 != factsFromBytes(loader).SHA1 {
		t.Fatalf("loader file = %+v", loaderFile)
	}
	mu.Lock()
	sharedFetches := counts["/maven/org/ow2/asm/asm/9.10.1/asm-9.10.1.jar"]
	intermediaryFetches := counts["/maven/net/fabricmc/intermediary/1.21.4/intermediary-1.21.4.jar"]
	loaderFetches := counts["/maven/net/fabricmc/fabric-loader/0.20.1/fabric-loader-0.20.1.jar"]
	profileFetches := counts["/v2/versions/loader/1.21.4/0.20.1/profile/json"]
	mu.Unlock()
	if sharedFetches != 0 {
		t.Errorf("shared library with complete facts was downloaded %d times", sharedFetches)
	}
	if intermediaryFetches != 1 || loaderFetches != 1 || profileFetches != 1 {
		t.Errorf("fetch counts: intermediary=%d loader=%d profile=%d", intermediaryFetches, loaderFetches, profileFetches)
	}

	// Oversize metadata documents are rejected.
	small := NewClient(srv.Client(), opts)
	small.MaxDocumentBytes = 8
	small.MaxAttempts = 1
	if _, err := small.FetchFabricHot(ctx); err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("oversize document error = %v", err)
	}
	// Missing profile surfaces the HTTP status.
	if _, err := small.FetchFabricSeed(ctx, FabricHot{Minecraft: "1.21.4", Version: "0.20.1", ProfileURL: srv.URL + "/missing"}); err == nil || !strings.Contains(err.Error(), "404") {
		t.Fatalf("missing profile error = %v", err)
	}
}

func rewriteTestDoer(t *testing.T, srv *httptest.Server, fromRaw string) Doer {
	t.Helper()
	from, err := url.Parse(fromRaw)
	if err != nil {
		t.Fatalf("parse rewrite source %q: %v", fromRaw, err)
	}
	to, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("parse rewrite target %q: %v", srv.URL, err)
	}
	return rewriteDoer{base: srv.Client(), from: from, to: to}
}

func forgeTestInstaller(t *testing.T, minecraft, version string) []byte {
	t.Helper()
	libFacts := factsFromBytes([]byte("forge-lib"))
	profile := map[string]any{
		"minecraft": minecraft,
		"version":   minecraft + "-forge-" + version,
		"json":      "/version.json",
		"libraries": []any{
			map[string]any{
				"name": "net.minecraftforge:forge:" + minecraft + "-" + version + ":client",
				"downloads": map[string]any{
					"artifact": map[string]any{"path": "forge-client.jar", "url": "", "sha1": sha1Value('b'), "size": 1},
				},
			},
			map[string]any{
				"name": "example:forge-lib:1",
				"downloads": map[string]any{
					"artifact": map[string]any{"path": "lib.jar", "url": "https://libs.example/lib.jar", "sha1": libFacts.SHA1, "size": libFacts.Size},
				},
			},
			map[string]any{
				"name": "example:forge-complete:1",
				"downloads": map[string]any{
					"artifact": map[string]any{
						"path":   "complete.jar",
						"url":    "https://libs.example/complete.jar",
						"sha1":   sha1Value('d'),
						"sha256": sha256Value('e'),
						"size":   7,
					},
				},
			},
		},
	}
	versionJSON := map[string]any{
		"id":           minecraft + "-forge-" + version,
		"inheritsFrom": minecraft,
		"libraries":    []any{},
	}
	pdata, _ := json.Marshal(profile)
	vdata, _ := json.Marshal(versionJSON)
	return makeZipBytes(t, map[string][]byte{"install_profile.json": pdata, "version.json": vdata})
}

func neoTestInstaller(t *testing.T, minecraft, version string) []byte {
	t.Helper()
	libFacts := factsFromBytes([]byte("neo-lib"))
	profile := map[string]any{
		"minecraft": minecraft,
		"version":   "neoforge-" + version,
		"json":      "/version.json",
		"libraries": []any{
			map[string]any{
				"name": "net.neoforged:neoforge:" + version + ":client",
				"downloads": map[string]any{
					"artifact": map[string]any{"path": "client.jar", "url": "", "sha1": sha1Value('b'), "size": 1},
				},
			},
			map[string]any{
				"name": "example:neo-lib:1",
				"downloads": map[string]any{
					"artifact": map[string]any{"path": "lib.jar", "url": "https://libs.example/neo.jar", "sha1": libFacts.SHA1, "size": libFacts.Size},
				},
			},
		},
	}
	versionJSON := map[string]any{
		"id":           "neoforge-" + version,
		"inheritsFrom": minecraft,
		"libraries":    []any{},
	}
	pdata, _ := json.Marshal(profile)
	vdata, _ := json.Marshal(versionJSON)
	return makeZipBytes(t, map[string][]byte{"install_profile.json": pdata, "version.json": vdata})
}

func TestFetchForgeHotAndSeedAgainstServer(t *testing.T) {
	installer := forgeTestInstaller(t, "1.21.4", "54.1.22")
	var (
		mu              sync.Mutex
		ranges          = map[string][]string{}
		libFetches      int
		completeFetches int
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/promos.json":
			io.WriteString(w, `{"promos":{"1.21.4-recommended":"54.1.22","1.20.1-recommended":"47.4.0"}}`)
		case "/forge/net/minecraftforge/forge/maven-metadata.xml":
			io.WriteString(w, `<metadata><versioning><versions>
				<version>1.21.4-54.1.22</version><version>1.20.1-47.4.0</version>
			</versions></versioning></metadata>`)
		case "/forge/net/minecraftforge/forge/1.21.4-54.1.22/forge-1.21.4-54.1.22-installer.jar":
			mu.Lock()
			ranges[r.URL.Path] = append(ranges[r.URL.Path], r.Header.Get("Range"))
			mu.Unlock()
			w.Write(installer)
		case "/forge/net/minecraftforge/forge/1.20.1-47.4.0/forge-1.20.1-47.4.0-installer.jar":
			mu.Lock()
			ranges[r.URL.Path] = append(ranges[r.URL.Path], r.Header.Get("Range"))
			mu.Unlock()
			w.WriteHeader(http.StatusNotFound)
		case "/lib.jar":
			mu.Lock()
			libFetches++
			mu.Unlock()
			_, _ = w.Write([]byte("forge-lib"))
		case "/complete.jar":
			mu.Lock()
			completeFetches++
			mu.Unlock()
			_, _ = w.Write([]byte("should-not-be-fetched"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	opts := Options{
		ForgePromotionsURL: srv.URL + "/promos.json",
		ForgeMavenBase:     srv.URL + "/forge/",
	}
	c := NewClient(rewriteTestDoer(t, srv, "https://libs.example/"), opts)
	ctx := context.Background()

	hots, err := c.FetchForgeHot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(hots) != 1 || hots[0].Minecraft != "1.21.4" || hots[0].Version != "54.1.22" || hots[0].VersionKind != VersionKindRecommended {
		t.Fatalf("hots = %+v", hots)
	}
	wantURL := srv.URL + "/forge/net/minecraftforge/forge/1.21.4-54.1.22/forge-1.21.4-54.1.22-installer.jar"
	if hots[0].InstallerURL != wantURL || hots[0].MavenMetadataURL != srv.URL+"/forge/net/minecraftforge/forge/maven-metadata.xml" ||
		hots[0].PromotionsURL != srv.URL+"/promos.json" {
		t.Fatalf("hot URLs = %+v", hots[0])
	}

	d, err := c.FetchForgeSeed(ctx, hots[0])
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Files) != 3 {
		t.Fatalf("got %d files, want 3", len(d.Files))
	}
	installerFile := descriptorFile(t, d, wantURL)
	wantFacts := factsFromBytes(installer)
	if installerFile.SHA1 != wantFacts.SHA1 || installerFile.SHA256 != wantFacts.SHA256 || installerFile.Size != wantFacts.Size {
		t.Fatalf("installer file = %+v", installerFile)
	}
	libFile := descriptorFile(t, d, "https://libs.example/lib.jar")
	libFacts := factsFromBytes([]byte("forge-lib"))
	if libFile.SHA1 != libFacts.SHA1 || libFile.SHA256 != libFacts.SHA256 || libFile.Size != libFacts.Size || !libFile.SizeKnown {
		t.Fatalf("lib file = %+v", libFile)
	}
	completeFile := descriptorFile(t, d, "https://libs.example/complete.jar")
	if completeFile.SHA1 != sha1Value('d') || completeFile.SHA256 != sha256Value('e') || completeFile.Size != 7 || !completeFile.SizeKnown {
		t.Fatalf("complete file = %+v", completeFile)
	}
	if len(d.Sources) != 3 || d.Sources[0].Kind != SourceKindForgePromotions || d.Sources[1].Kind != SourceKindForgeMavenMetadata || d.Sources[2].Kind != SourceKindForgeInstaller {
		t.Fatalf("sources = %+v", d.Sources)
	}

	mu.Lock()
	seen := append([]string(nil), ranges["/forge/net/minecraftforge/forge/1.21.4-54.1.22/forge-1.21.4-54.1.22-installer.jar"]...)
	gotLibFetches, gotCompleteFetches := libFetches, completeFetches
	mu.Unlock()
	if len(seen) < 2 || seen[0] != "bytes=0-0" {
		t.Fatalf("installer probe ranges = %v, want first probe with bytes=0-0", seen)
	}
	if gotLibFetches != 1 || gotCompleteFetches != 0 {
		t.Fatalf("artifact fetches: lib=%d complete=%d, want 1/0", gotLibFetches, gotCompleteFetches)
	}
}

func TestFetchNeoForgeHotAndSeedAgainstServer(t *testing.T) {
	installer := neoTestInstaller(t, "1.21.4", "21.4.161")
	var (
		mu         sync.Mutex
		libFetches int
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/neoforge/net/neoforged/neoforge/maven-metadata.xml":
			io.WriteString(w, `<metadata><versioning><versions>
				<version>21.4.161</version>
				<version>21.4.120-beta</version>
				<version>21.5.1-beta</version>
				<version>0.25w14craftmine.3-beta</version>
			</versions></versioning></metadata>`)
		case "/neoforge/net/neoforged/neoforge/21.4.161/neoforge-21.4.161-installer.jar":
			w.Write(installer)
		case "/neoforge/net/neoforged/neoforge/21.5.1-beta/neoforge-21.5.1-beta-installer.jar":
			w.WriteHeader(http.StatusNotFound)
		case "/neo.jar":
			mu.Lock()
			libFetches++
			mu.Unlock()
			_, _ = w.Write([]byte("neo-lib"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	opts := Options{NeoForgeMavenBase: srv.URL + "/neoforge/"}
	c := NewClient(rewriteTestDoer(t, srv, "https://libs.example/"), opts)
	ctx := context.Background()
	hots, err := c.FetchNeoForgeHot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(hots) != 1 || hots[0].Minecraft != "1.21.4" || hots[0].Version != "21.4.161" || hots[0].VersionKind != VersionKindStable {
		t.Fatalf("hots = %+v", hots)
	}
	wantInstaller := srv.URL + "/neoforge/net/neoforged/neoforge/21.4.161/neoforge-21.4.161-installer.jar"
	if hots[0].InstallerURL != wantInstaller || hots[0].MavenMetadataURL != srv.URL+"/neoforge/net/neoforged/neoforge/maven-metadata.xml" {
		t.Fatalf("hot URLs = %+v", hots[0])
	}
	d, err := c.FetchNeoForgeSeed(ctx, hots[0])
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Files) != 2 {
		t.Fatalf("got %d files, want 2", len(d.Files))
	}
	installerFile := descriptorFile(t, d, wantInstaller)
	wantFacts := factsFromBytes(installer)
	if installerFile.SHA1 != wantFacts.SHA1 || installerFile.SHA256 != wantFacts.SHA256 || installerFile.Size != wantFacts.Size {
		t.Fatalf("installer file = %+v", installerFile)
	}
	libFile := descriptorFile(t, d, "https://libs.example/neo.jar")
	libFacts := factsFromBytes([]byte("neo-lib"))
	if libFile.SHA1 != libFacts.SHA1 || libFile.SHA256 != libFacts.SHA256 || libFile.Size != libFacts.Size || !libFile.SizeKnown {
		t.Fatalf("lib file = %+v", libFile)
	}
	if len(d.Sources) != 2 || d.Sources[0].Kind != SourceKindNeoForgeMavenMetadata || d.Sources[1].Kind != SourceKindNeoForgeInstaller {
		t.Fatalf("sources = %+v", d.Sources)
	}
	mu.Lock()
	gotLibFetches := libFetches
	mu.Unlock()
	if gotLibFetches != 1 {
		t.Fatalf("artifact fetches = %d, want 1", gotLibFetches)
	}
}

func TestClientRetriesAndInstallerExists(t *testing.T) {
	var (
		mu       sync.Mutex
		flaky    int
		ranges   []string
		uas      []string
		attempts int
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/flaky":
			mu.Lock()
			flaky++
			n := flaky
			mu.Unlock()
			if n < 2 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			io.WriteString(w, "ok")
		case "/ok":
			w.WriteHeader(http.StatusOK)
			io.WriteString(w, "x")
		case "/partial":
			w.WriteHeader(http.StatusPartialContent)
			io.WriteString(w, "x")
		case "/range":
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
		case "/gone":
			w.WriteHeader(http.StatusGone)
		case "/missing":
			w.WriteHeader(http.StatusNotFound)
		case "/error":
			mu.Lock()
			attempts++
			mu.Unlock()
			w.WriteHeader(http.StatusInternalServerError)
		case "/installer":
			mu.Lock()
			ranges = append(ranges, r.Header.Get("Range"))
			uas = append(uas, r.Header.Get("User-Agent"))
			mu.Unlock()
			io.WriteString(w, "jar")
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := NewClient(srv.Client(), Options{})
	c.RetryBaseDelay = time.Millisecond
	c.MaxAttempts = 2
	ctx := context.Background()
	data, err := c.fetchBytes(ctx, srv.URL+"/flaky", 100)
	if err != nil || string(data) != "ok" {
		t.Fatalf("retry fetch = %q, %v", data, err)
	}
	mu.Lock()
	if flaky != 2 {
		t.Errorf("flaky attempts = %d, want 2", flaky)
	}
	mu.Unlock()

	for _, tc := range []struct {
		path string
		want bool
	}{
		{"/ok", true}, {"/partial", true}, {"/range", true}, {"/gone", false}, {"/missing", false},
	} {
		ok, err := c.InstallerExists(ctx, srv.URL+tc.path)
		if err != nil || ok != tc.want {
			t.Errorf("InstallerExists(%s) = %v, %v; want %v", tc.path, ok, err, tc.want)
		}
	}
	if _, err := c.InstallerExists(ctx, srv.URL+"/error"); err == nil {
		t.Fatal("500 from probe should be an error")
	}
	mu.Lock()
	errorAttempts := attempts
	mu.Unlock()
	if errorAttempts != 2 {
		t.Errorf("error attempts = %d, want 2", errorAttempts)
	}
	ok, err := c.InstallerExists(ctx, srv.URL+"/installer")
	if err != nil || !ok {
		t.Fatalf("installer probe = %v, %v", ok, err)
	}
	mu.Lock()
	gotRange, gotUA := ranges[len(ranges)-1], uas[len(uas)-1]
	mu.Unlock()
	if gotRange != "bytes=0-0" || gotUA != DefaultUserAgent {
		t.Fatalf("probe headers: Range=%q UA=%q", gotRange, gotUA)
	}
}
