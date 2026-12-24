package modloader

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// TestFetchForgeSeedLegacyResolvesMissingFacts exercises a 1.5.2-style
// install_profile: legacy Maven coordinates without downloads/size/checksum,
// a two-entry checksum list, OS-restricted natives and duplicate native
// entries. FetchForgeSeed must download every incomplete artifact once, merge
// the computed facts and leave a fully described file complete without
// fetching it.
func TestFetchForgeSeedLegacyResolvesMissingFacts(t *testing.T) {
	const (
		scalaPath      = "/maven/org/scala-lang/scala-library/2.10.0-custom/scala-library-2.10.0-custom.jar"
		argoPath       = "/libs/net/sourceforge/argo/argo/3.2-small/argo-3.2-small.jar"
		lwjglOSXPath   = "/libs/org/lwjgl/lwjgl/lwjgl-platform/2.9.0/lwjgl-platform-2.9.0-natives-osx.jar"
		jinputLinux    = "/libs/net/java/jinput/jinput-platform/2.0.5/jinput-platform-2.0.5-natives-linux.jar"
		jinputWindows  = "/libs/net/java/jinput/jinput-platform/2.0.5/jinput-platform-2.0.5-natives-windows.jar"
		jinputOSX      = "/libs/net/java/jinput/jinput-platform/2.0.5/jinput-platform-2.0.5-natives-osx.jar"
		embedName      = "minecraftforge-universal-1.5.2-7.8.1.738.jar"
		embeddedPath   = "/maven/net/minecraftforge/minecraftforge/7.8.1.738/minecraftforge-7.8.1.738.jar"
		installerPath  = "/maven/net/minecraftforge/forge/1.5.2-7.8.1.738/forge-1.5.2-7.8.1.738-installer.jar"
		completePath   = "/complete.jar"
		legacyVersion  = "7.8.1.738"
		legacyMC       = "1.5.2"
		legacyFullName = "1.5.2-Forge7.8.1.738"
	)

	var (
		installerBytes []byte
		bodies         map[string][]byte
		failPath       string
		corruptPath    string
		mu             sync.Mutex
		hits           = map[string]int{}
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits[r.URL.Path]++
		fail := r.URL.Path == failPath
		corrupt := r.URL.Path == corruptPath
		body, served := bodies[r.URL.Path]
		mu.Unlock()
		if fail {
			http.NotFound(w, r)
			return
		}
		if r.URL.Path == installerPath {
			_, _ = w.Write(installerBytes)
			return
		}
		if !served {
			http.NotFound(w, r)
			return
		}
		if corrupt {
			_, _ = w.Write([]byte("corrupted-" + r.URL.Path))
			return
		}
		_, _ = w.Write(body)
	}))
	defer srv.Close()

	mavenBase := srv.URL + "/maven/"
	bodies = map[string][]byte{
		scalaPath:     []byte("scala-library-legacy"),
		argoPath:      []byte("argo-legacy"),
		lwjglOSXPath:  []byte("lwjgl-platform-osx"),
		jinputLinux:   []byte("jinput-platform-linux"),
		jinputWindows: []byte("jinput-platform-windows"),
		jinputOSX:     []byte("jinput-platform-osx"),
	}
	scalaFacts := factsFromBytes(bodies[scalaPath])
	libraries := []any{
		map[string]any{
			"name": "net.minecraftforge:minecraftforge:" + legacyVersion,
			"url":  mavenBase,
		},
		map[string]any{
			"name":      "org.scala-lang:scala-library:2.10.0-custom",
			"url":       mavenBase,
			"checksums": []string{scalaFacts.SHA1, strings.Repeat("0", 40)},
		},
		map[string]any{
			"name": "net.sourceforge.argo:argo:3.2-small",
		},
		map[string]any{
			"name": "org.lwjgl.lwjgl:lwjgl-platform:2.9.0",
			"natives": map[string]any{
				"linux":   "natives-linux",
				"windows": "natives-windows",
				"osx":     "natives-osx",
			},
			"rules": []any{
				map[string]any{"action": "allow", "os": map[string]any{"name": "osx"}},
			},
		},
		map[string]any{
			"name": "net.java.jinput:jinput-platform:2.0.5",
			"natives": map[string]any{
				"linux":   "natives-linux",
				"windows": "natives-windows",
				"osx":     "natives-osx",
			},
		},
		map[string]any{
			"name": "net.java.jinput:jinput-platform:2.0.5",
			"natives": map[string]any{
				"linux":   "natives-linux",
				"windows": "natives-windows",
				"osx":     "natives-osx",
			},
		},
		map[string]any{
			"name": "example:complete:1",
			"downloads": map[string]any{
				"artifact": map[string]any{
					"path":   "complete.jar",
					"url":    srv.URL + completePath,
					"sha1":   sha1Value('1'),
					"sha256": sha256Value('2'),
					"size":   5,
				},
			},
		},
	}
	profile := map[string]any{
		"install": map[string]any{
			"path":      "net.minecraftforge:minecraftforge:" + legacyVersion,
			"filePath":  embedName,
			"minecraft": legacyMC,
			"version":   legacyFullName,
		},
		"versionInfo": map[string]any{
			"id":        legacyFullName,
			"libraries": libraries,
		},
	}
	profileData, err := json.Marshal(profile)
	if err != nil {
		t.Fatal(err)
	}
	installerBytes = makeZipBytes(t, map[string][]byte{
		"install_profile.json": profileData,
		embedName:              []byte("embedded-universal"),
	})

	c := NewClient(srv.Client(), Options{MinecraftLibrariesBase: srv.URL + "/libs/"})
	hot := ForgeHot{
		Minecraft:     legacyMC,
		Version:       legacyVersion,
		VersionKind:   VersionKindRecommended,
		InstallerURL:  srv.URL + installerPath,
		PromotionsURL: srv.URL + "/unused-promos.json",
	}
	ctx := context.Background()
	d, err := c.FetchForgeSeed(ctx, hot)
	if err != nil {
		t.Fatalf("FetchForgeSeed legacy: %v", err)
	}
	if len(d.Files) != 8 {
		t.Fatalf("legacy files = %d, want 8: %+v", len(d.Files), fileURLs(d.Files))
	}
	assertSortedUnique(t, d)
	for _, f := range d.Files {
		if !f.SizeKnown || f.SHA1 == "" || f.SHA256 == "" {
			t.Errorf("legacy file %s has incomplete facts: %+v", f.URL, f)
		}
	}
	for path, want := range bodies {
		f, ok := findDescriptorURL(d, srv.URL+path)
		if !ok {
			t.Errorf("missing legacy artifact %s", path)
			continue
		}
		facts := factsFromBytes(want)
		if f.SHA1 != facts.SHA1 || f.SHA256 != facts.SHA256 || f.Size != facts.Size || !f.SizeKnown {
			t.Errorf("facts for %s = %+v, want %+v", path, f, facts)
		}
	}
	// The embedded universal jar is skipped by the legacy install path, and
	// OS-restricted natives only keep the osx classifier.
	for _, absent := range []string{
		srv.URL + embeddedPath,
		"/libs/org/lwjgl/lwjgl/lwjgl-platform/2.9.0/lwjgl-platform-2.9.0-natives-linux.jar",
		"/libs/org/lwjgl/lwjgl/lwjgl-platform/2.9.0/lwjgl-platform-2.9.0-natives-windows.jar",
	} {
		if strings.HasPrefix(absent, "http://") || strings.HasPrefix(absent, "https://") {
			if _, ok := findDescriptorURL(d, absent); ok {
				t.Errorf("unexpected file %s", absent)
			}
			continue
		}
		if _, ok := findDescriptorURL(d, srv.URL+absent); ok {
			t.Errorf("unexpected file %s", srv.URL+absent)
		}
	}
	complete, ok := findDescriptorURL(d, srv.URL+completePath)
	if !ok {
		t.Fatalf("complete artifact missing")
	}
	if complete.SHA1 != sha1Value('1') || complete.SHA256 != sha256Value('2') || complete.Size != 5 || !complete.SizeKnown {
		t.Fatalf("complete artifact facts changed: %+v", complete)
	}
	// Every incomplete artifact is fetched exactly once (duplicate jinput
	// entries are canonicalized first), and a file with complete facts is not
	// fetched at all.
	mu.Lock()
	gotHits := make(map[string]int, len(hits))
	for path, count := range hits {
		gotHits[path] = count
	}
	mu.Unlock()
	for path := range bodies {
		if got := gotHits[path]; got != 1 {
			t.Errorf("fetch count for %s = %d, want 1", path, got)
		}
	}
	if got := gotHits[completePath]; got != 0 {
		t.Errorf("complete artifact fetched %d times, want 0", got)
	}
	if got := gotHits[embeddedPath]; got != 0 {
		t.Errorf("embedded artifact fetched %d times, want 0", got)
	}

	// A failed download aborts the seed with a clear loader-specific error.
	mu.Lock()
	failPath = argoPath
	mu.Unlock()
	if _, err := c.FetchForgeSeed(ctx, hot); err == nil || !strings.Contains(err.Error(), "fetch Forge artifact") {
		t.Fatalf("failed artifact error = %v", err)
	}
	// A downloaded digest that conflicts with install_profile metadata is an error.
	mu.Lock()
	failPath = ""
	corruptPath = scalaPath
	mu.Unlock()
	if _, err := c.FetchForgeSeed(ctx, hot); err == nil || !strings.Contains(err.Error(), "verify Forge artifact") {
		t.Fatalf("conflicting checksum error = %v", err)
	}
}

func fileURLs(files []File) []string {
	out := make([]string, 0, len(files))
	for _, f := range files {
		out = append(out, f.URL)
	}
	return out
}

func findDescriptorURL(d SeedDescriptor, rawURL string) (File, bool) {
	for _, f := range d.Files {
		if f.URL == rawURL {
			return f, true
		}
	}
	return File{}, false
}
