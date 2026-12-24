package modloader

import (
	"context"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"
)

func liveClient(t *testing.T) (*Client, Options) {
	t.Helper()
	if os.Getenv("MODLOADER_LIVE") == "" {
		t.Skip("set MODLOADER_LIVE=1 to run live upstream checks")
	}
	opts := DefaultOptions()
	if v := os.Getenv("MODLOADER_FABRIC_META_BASE"); v != "" {
		opts.FabricMetaBase = v
	}
	if v := os.Getenv("MODLOADER_FABRIC_MAVEN_BASE"); v != "" {
		opts.FabricMavenBase = v
	}
	if v := os.Getenv("MODLOADER_FORGE_PROMOTIONS_URL"); v != "" {
		opts.ForgePromotionsURL = v
	}
	if v := os.Getenv("MODLOADER_FORGE_MAVEN_BASE"); v != "" {
		opts.ForgeMavenBase = v
	}
	if v := os.Getenv("MODLOADER_NEOFORGE_MAVEN_BASE"); v != "" {
		opts.NeoForgeMavenBase = v
	}
	if v := os.Getenv("MODLOADER_MINECRAFT_LIBRARIES_BASE"); v != "" {
		opts.MinecraftLibrariesBase = v
	}
	var doer Doer = &http.Client{Timeout: 120 * time.Second}
	if rewrite := os.Getenv("MODLOADER_NEOFORGE_REWRITE_BASE"); rewrite != "" {
		parsed, err := url.Parse(rewrite)
		if err != nil || parsed.Scheme == "" || parsed.Host == "" {
			t.Fatalf("invalid MODLOADER_NEOFORGE_REWRITE_BASE %q", rewrite)
		}
		from, err := url.Parse("https://maven.neoforged.net/releases/")
		if err != nil {
			t.Fatal(err)
		}
		doer = rewriteDoer{base: doer, from: from, to: parsed}
		t.Logf("live tests rewrite https://maven.neoforged.net/releases/ to %s", rewrite)
	}
	c := NewClient(doer, opts)
	c.MaxAttempts = 4
	c.RetryBaseDelay = 500 * time.Millisecond
	return c, opts
}

// rewriteDoer redirects one upstream host prefix to a mirror for local live
// test runs where the canonical host is unreachable. Descriptor URLs remain
// the canonical upstream URLs; only the test HTTP transport is rewritten.
type rewriteDoer struct {
	base Doer
	from *url.URL
	to   *url.URL
}

func (d rewriteDoer) Do(req *http.Request) (*http.Response, error) {
	if req.URL.Host != d.from.Host || !strings.HasPrefix(req.URL.Path, d.from.Path) {
		return d.base.Do(req)
	}
	clone := req.Clone(req.Context())
	u := *req.URL
	rest := strings.TrimPrefix(u.Path, d.from.Path)
	u.Scheme = d.to.Scheme
	u.Host = d.to.Host
	u.Path = strings.TrimRight(d.to.Path, "/") + "/" + rest
	u.RawPath = ""
	clone.URL = &u
	clone.Host = ""
	return d.base.Do(clone)
}

func requireLiveDownloads(t *testing.T) {
	t.Helper()
	if os.Getenv("MODLOADER_LIVE_DOWNLOAD") != "1" {
		t.Skip("set MODLOADER_LIVE=1 MODLOADER_LIVE_DOWNLOAD=1 to download and verify all files")
	}
}

func TestLiveHotCounts(t *testing.T) {
	c, opts := liveClient(t)
	ctx := context.Background()

	fabric, err := c.FetchFabricHot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(fabric) != 50 {
		t.Errorf("Fabric hot count = %d, want 50", len(fabric))
	}
	fabric1214, ok := findFabric(fabric, "1.21.4")
	if !ok || fabric1214.Version != "0.20.1" || fabric1214.VersionKind != VersionKindStable {
		t.Errorf("Fabric 1.21.4 hot = %+v (found=%v)", fabric1214, ok)
	}
	t.Logf("Fabric hot count: %d", len(fabric))

	forge, err := c.FetchForgeHot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(forge) != 64 {
		t.Errorf("Forge hot count = %d, want 64", len(forge))
	}
	kinds := map[string]int{}
	for _, h := range forge {
		kinds[h.VersionKind]++
		if !hasPrefix(h.InstallerURL, opts.ForgeMavenBase) {
			t.Errorf("Forge installer URL outside ForgeMavenBase: %s", h.InstallerURL)
		}
	}
	if kinds[VersionKindRecommended] != 41 || kinds[VersionKindLatest] != 23 {
		t.Errorf("Forge reachable kinds = %v, want 41 recommended / 23 latest", kinds)
	}
	forge1214, ok := findForge(forge, "1.21.4")
	if !ok || forge1214.Version != "54.1.22" || forge1214.VersionKind != VersionKindRecommended {
		t.Errorf("Forge 1.21.4 hot = %+v (found=%v)", forge1214, ok)
	}
	t.Logf("Forge hot count: %d (kinds %v)", len(forge), kinds)

	neo, err := c.FetchNeoForgeHot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(neo) != 24 {
		t.Errorf("NeoForge hot count = %d, want 24", len(neo))
	}
	neoKinds := map[string]int{}
	for _, h := range neo {
		neoKinds[h.VersionKind]++
		if !hasPrefix(h.InstallerURL, opts.NeoForgeMavenBase) {
			t.Errorf("NeoForge installer URL outside NeoForgeMavenBase: %s", h.InstallerURL)
		}
	}
	if neoKinds[VersionKindStable] != 14 || neoKinds[VersionKindBeta] != 10 {
		t.Errorf("NeoForge kinds = %v, want 14 stable / 10 beta", neoKinds)
	}
	if h, ok := findNeo(neo, "21.4.161"); !ok || h.Minecraft != "1.21.4" || h.VersionKind != VersionKindStable {
		t.Errorf("NeoForge 21.4.161 hot = %+v (found=%v)", h, ok)
	}
	t.Logf("NeoForge hot count: %d (kinds %v)", len(neo), neoKinds)
}

func TestLiveSeedClosures(t *testing.T) {
	c, opts := liveClient(t)
	requireLiveDownloads(t)
	ctx := context.Background()

	// Fabric 1.21.4 / 0.20.1: 9 files. The live upstream profile is 2,922
	// bytes (the offline fixture profile is 3,252 bytes), so the live total
	// is 4,628,938 bytes.
	fabricHot := FabricHot{Minecraft: "1.21.4", Version: "0.20.1", VersionKind: VersionKindStable}
	fabric, err := c.FetchFabricSeed(ctx, fabricHot)
	if err != nil {
		t.Fatal(err)
	}
	if len(fabric.Files) != 9 {
		t.Errorf("Fabric files = %d, want 9", len(fabric.Files))
	}
	for _, f := range fabric.Files {
		if !f.SizeKnown || f.SHA1 == "" || f.SHA256 == "" {
			t.Errorf("Fabric file missing facts: %+v", f)
		}
	}
	if total := verifyLiveDownloads(t, c, fabric); total != 4628938 {
		t.Errorf("Fabric total bytes = %d, want 4628938", total)
	} else {
		t.Logf("Fabric 1.21.4/0.20.1 verified: %d files, %d bytes", len(fabric.Files), total)
	}

	// Forge 1.21.4 / 54.1.22: 59 files, 25,293,583 bytes.
	forgeURL, err := joinURL(opts.ForgeMavenBase, "net", "minecraftforge", "forge", "1.21.4-54.1.22", "forge-1.21.4-54.1.22-installer.jar")
	if err != nil {
		t.Fatal(err)
	}
	forge, err := c.FetchForgeSeed(ctx, ForgeHot{
		Minecraft:     "1.21.4",
		Version:       "54.1.22",
		VersionKind:   VersionKindRecommended,
		InstallerURL:  forgeURL,
		PromotionsURL: opts.ForgePromotionsURL,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(forge.Files) != 59 {
		t.Errorf("Forge files = %d, want 59", len(forge.Files))
	}
	for _, f := range forge.Files {
		if !f.SizeKnown || f.SHA1 == "" || f.SHA256 == "" {
			t.Errorf("Forge file missing sha1/sha256/size: %+v", f)
		}
	}
	if total := verifyLiveDownloads(t, c, forge); total != 25293583 {
		t.Errorf("Forge total bytes = %d, want 25293583", total)
	} else {
		t.Logf("Forge 1.21.4/54.1.22 verified: %d files, %d bytes", len(forge.Files), total)
	}

	// NeoForge 21.4.161: 71 files, 33,744,962 bytes; 26.3.0.119 and
	// 26.4.1.5-beta check counts and sizes from their manifests.
	for _, tc := range []struct {
		mc, version string
		files       int
		total       int64
		verifyAll   bool
	}{
		{"1.21.4", "21.4.161", 71, 33744962, true},
		{"26.3", "26.3.0.119", 31, 17101060, false},
		{"26.4.1", "26.4.1.5-beta", 30, 16286412, false},
	} {
		installerURL, err := joinURL(opts.NeoForgeMavenBase, "net", "neoforged", "neoforge", tc.version, "neoforge-"+tc.version+"-installer.jar")
		if err != nil {
			t.Fatal(err)
		}
		hot := NeoForgeHot{
			Minecraft:    tc.mc,
			Version:      tc.version,
			VersionKind:  VersionKindStable,
			InstallerURL: installerURL,
		}
		if tc.version != "21.4.161" && tc.version != "26.3.0.119" {
			hot.VersionKind = VersionKindBeta
		}
		d, err := c.FetchNeoForgeSeed(ctx, hot)
		if err != nil {
			t.Fatal(err)
		}
		if len(d.Files) != tc.files {
			t.Errorf("NeoForge %s files = %d, want %d", tc.version, len(d.Files), tc.files)
		}
		var sum int64
		for _, f := range d.Files {
			if !f.SizeKnown || f.SHA1 == "" || f.SHA256 == "" {
				t.Errorf("NeoForge %s file missing sha1/sha256/size: %+v", tc.version, f)
			}
			sum += f.Size
		}
		if sum != tc.total {
			t.Errorf("NeoForge %s total bytes = %d, want %d", tc.version, sum, tc.total)
		}
		if tc.verifyAll {
			if got := verifyLiveDownloads(t, c, d); got != tc.total {
				t.Errorf("NeoForge %s downloaded bytes = %d, want %d", tc.version, got, tc.total)
			}
		}
		t.Logf("NeoForge %s verified: %d files, %d bytes (all downloaded=%v)", tc.version, len(d.Files), sum, tc.verifyAll)
	}

	// Legacy Forge 1.5.2 / 7.8.1.738 (integrated-server era installer): all
	// missing facts must be filled by FetchForgeSeed and every file must be
	// downloadable and match the merged digest metadata.
	forge152URL, err := joinURL(opts.ForgeMavenBase, "net", "minecraftforge", "forge", "1.5.2-7.8.1.738", "forge-1.5.2-7.8.1.738-installer.jar")
	if err != nil {
		t.Fatal(err)
	}
	legacy, err := c.FetchForgeSeed(ctx, ForgeHot{
		Minecraft:     "1.5.2",
		Version:       "7.8.1.738",
		VersionKind:   VersionKindRecommended,
		InstallerURL:  forge152URL,
		PromotionsURL: opts.ForgePromotionsURL,
	})
	if err != nil {
		t.Fatal(err)
	}
	// The raw installer closure has 23 files, but asm-all-4.1 appears under
	// two URLs; once the Maven-Forge copy's SHA-1 is resolved it deduplicates
	// against the libraries.minecraft.net copy, leaving 22 canonical files.
	if len(legacy.Files) != 22 {
		t.Errorf("Forge 1.5.2 files = %d, want 22", len(legacy.Files))
	}
	for _, f := range legacy.Files {
		if !f.SizeKnown || f.SHA1 == "" || f.SHA256 == "" {
			t.Errorf("Forge 1.5.2 file missing sha1/sha256/size: %+v", f)
		}
	}
	total := verifyLiveDownloads(t, c, legacy)
	t.Logf("Forge 1.5.2/7.8.1.738 verified: %d files, %d bytes downloaded", len(legacy.Files), total)
}

func verifyLiveDownloads(t *testing.T, c *Client, d SeedDescriptor) int64 {
	t.Helper()
	ctx := context.Background()
	results := make([]ContentFacts, len(d.Files))
	indexes := make([]int, len(d.Files))
	for i := range indexes {
		indexes[i] = i
	}
	err := runBounded(ctx, 8, indexes, func(ctx context.Context, i int) error {
		data, err := c.fetchBytes(ctx, d.Files[i].URL, c.fileLimit())
		if err != nil {
			return err
		}
		results[i] = factsFromBytes(data)
		return nil
	})
	if err != nil {
		t.Fatalf("download files for %s: %v", d.Name, err)
	}
	var total int64
	for i, f := range d.Files {
		got := results[i]
		total += got.Size
		if f.SizeKnown && f.Size != got.Size {
			t.Errorf("%s: size %d, upstream metadata says %d", f.URL, got.Size, f.Size)
		}
		if f.SHA1 != "" && f.SHA1 != got.SHA1 {
			t.Errorf("%s: sha1 %s, upstream metadata says %s", f.URL, got.SHA1, f.SHA1)
		}
		if f.SHA256 != "" && f.SHA256 != got.SHA256 {
			t.Errorf("%s: sha256 %s, upstream metadata says %s", f.URL, got.SHA256, f.SHA256)
		}
	}
	return total
}

func findFabric(hots []FabricHot, mc string) (FabricHot, bool) {
	for _, h := range hots {
		if h.Minecraft == mc {
			return h, true
		}
	}
	return FabricHot{}, false
}

func findForge(hots []ForgeHot, mc string) (ForgeHot, bool) {
	for _, h := range hots {
		if h.Minecraft == mc {
			return h, true
		}
	}
	return ForgeHot{}, false
}

func findNeo(hots []NeoForgeHot, version string) (NeoForgeHot, bool) {
	for _, h := range hots {
		if h.Version == version {
			return h, true
		}
	}
	return NeoForgeHot{}, false
}

func hasPrefix(s, prefix string) bool {
	prefix = trimTrailingSlash(prefix)
	return len(s) >= len(prefix) && s[:len(prefix)] == prefix
}

func trimTrailingSlash(s string) string {
	for len(s) > 0 && s[len(s)-1] == '/' {
		s = s[:len(s)-1]
	}
	return s
}
