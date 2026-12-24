package modloader

import (
	"strings"
	"testing"
)

func mustFile(t *testing.T, rawURL string, facts ContentFacts) File {
	t.Helper()
	f, err := makeFile(rawURL, facts)
	if err != nil {
		t.Fatalf("makeFile(%s): %v", rawURL, err)
	}
	return f
}

func sha1Value(c byte) string   { return strings.Repeat(string(c), 40) }
func sha256Value(c byte) string { return strings.Repeat(string(c), 64) }

func TestCanonicalFilesURLDedupMergesFacts(t *testing.T) {
	a := mustFile(t, "https://example.com/a.jar", ContentFacts{Size: 10, SizeKnown: true, SHA1: sha1Value('a')})
	b := mustFile(t, "https://example.com/a.jar", ContentFacts{SHA256: sha256Value('b')})
	if a.URL != b.URL {
		t.Fatalf("test setup: URLs differ: %q %q", a.URL, b.URL)
	}
	files, err := canonicalFiles([]File{b, a})
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 1 {
		t.Fatalf("got %d files, want 1", len(files))
	}
	f := files[0]
	if f.Size != 10 || !f.SizeKnown || f.SHA1 != sha1Value('a') || f.SHA256 != sha256Value('b') {
		t.Fatalf("facts not merged: %+v", f)
	}
	if f.URL != "https://example.com/a.jar" {
		t.Fatalf("URL = %q", f.URL)
	}
}

func TestCanonicalFilesURLConflict(t *testing.T) {
	a := mustFile(t, "https://example.com/a.jar", ContentFacts{Size: 10, SizeKnown: true})
	b := mustFile(t, "https://example.com/a.jar", ContentFacts{Size: 11, SizeKnown: true})
	if _, err := canonicalFiles([]File{a, b}); err == nil || !strings.Contains(err.Error(), "conflicting sizes") {
		t.Fatalf("expected conflict error, got %v", err)
	}
	c := mustFile(t, "https://example.com/a.jar", ContentFacts{SHA1: sha1Value('a')})
	d := mustFile(t, "https://example.com/a.jar", ContentFacts{SHA1: sha1Value('b')})
	if _, err := canonicalFiles([]File{c, d}); err == nil || !strings.Contains(err.Error(), "conflicting sha1") {
		t.Fatalf("expected sha1 conflict error, got %v", err)
	}
}

func TestCanonicalFilesPathConflictKeepsSmallestSHA1(t *testing.T) {
	httpFile := mustFile(t, "http://example.com/a.jar", ContentFacts{SHA1: sha1Value('b')})
	httpsFile := mustFile(t, "https://example.com/a.jar", ContentFacts{SHA1: sha1Value('a')})
	if !equalSegments(httpFile.Path, httpsFile.Path) {
		t.Fatalf("test setup: paths differ: %v %v", httpFile.Path, httpsFile.Path)
	}
	files, err := canonicalFiles([]File{httpFile, httpsFile})
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 1 {
		t.Fatalf("got %d files, want 1", len(files))
	}
	if files[0].SHA1 != sha1Value('a') || files[0].URL != "https://example.com/a.jar" {
		t.Fatalf("kept %+v, want sha1 a / https URL", files[0])
	}
}

func TestCanonicalFilesSHA1DedupKeepsSmallestPathAndMerges(t *testing.T) {
	b := mustFile(t, "https://example.com/b.jar", ContentFacts{SHA1: sha1Value('a')})
	a := mustFile(t, "https://example.com/a.jar", ContentFacts{SHA1: sha1Value('a'), Size: 5, SizeKnown: true, SHA256: sha256Value('c')})
	files, err := canonicalFiles([]File{b, a})
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 1 {
		t.Fatalf("got %d files, want 1", len(files))
	}
	f := files[0]
	if f.URL != "https://example.com/a.jar" {
		t.Fatalf("URL = %q, want a.jar", f.URL)
	}
	if f.Size != 5 || !f.SizeKnown || f.SHA256 != sha256Value('c') {
		t.Fatalf("facts not merged: %+v", f)
	}
}

func TestCanonicalFilesSHA1DedupPrefersUnknownSmallestPath(t *testing.T) {
	// The candidate with the smaller path wins even when its facts are
	// sparse; facts from the other candidate still fill the gaps.
	smallSparse := mustFile(t, "https://example.com/a.jar", ContentFacts{SHA1: sha1Value('a')})
	largeKnown := mustFile(t, "https://example.com/z.jar", ContentFacts{SHA1: sha1Value('a'), Size: 9, SizeKnown: true})
	files, err := canonicalFiles([]File{largeKnown, smallSparse})
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 1 || files[0].URL != "https://example.com/a.jar" || files[0].Size != 9 || !files[0].SizeKnown {
		t.Fatalf("unexpected result: %+v", files)
	}
}

func TestCanonicalFilesSorts(t *testing.T) {
	files, err := canonicalFiles([]File{
		mustFile(t, "https://b.example/x", ContentFacts{}),
		mustFile(t, "https://a.example/z", ContentFacts{}),
		mustFile(t, "https://a.example/y", ContentFacts{}),
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 3 {
		t.Fatalf("len = %d", len(files))
	}
	if got := strings.Join([]string{files[0].URL, files[1].URL, files[2].URL}, " "); got != "https://a.example/y https://a.example/z https://b.example/x" {
		t.Fatalf("order = %s", got)
	}
	for i := 1; i < len(files); i++ {
		if compareFile(files[i-1], files[i]) >= 0 {
			t.Fatalf("not sorted at %d", i)
		}
	}
}

func TestFactsValidation(t *testing.T) {
	if _, err := normalizeFacts(ContentFacts{Size: -1}); err == nil {
		t.Fatal("negative size should fail")
	}
	f, err := normalizeFacts(ContentFacts{Size: 3, SHA1: strings.ToUpper(sha1Value('a'))})
	if err != nil {
		t.Fatal(err)
	}
	if !f.SizeKnown || f.Size != 3 || f.SHA1 != sha1Value('a') {
		t.Fatalf("unexpected facts: %+v", f)
	}
	unknown, err := normalizeFacts(ContentFacts{Size: 0})
	if err != nil || unknown.SizeKnown {
		t.Fatalf("zero size should be unknown: %+v %v", unknown, err)
	}
	if _, err := normalizeFacts(ContentFacts{SHA1: "abc"}); err == nil {
		t.Fatal("short sha1 should fail")
	}
	if _, err := normalizeFacts(ContentFacts{SHA256: strings.Repeat("z", 64)}); err == nil {
		t.Fatal("non-hex sha256 should fail")
	}
	if _, err := makeFile("https://example.com/a.jar?x=1", ContentFacts{}); err == nil {
		t.Fatal("URL with query should fail")
	}
	if _, err := makeFile("https://example.com/a.jar", ContentFacts{Size: 1, SizeKnown: false}); err != nil {
		t.Fatal(err)
	}
}

func TestMavenCoordinateAndURL(t *testing.T) {
	c, err := parseMavenCoordinate("net.fabricmc:sponge-mixin:0.17.5+mixin.0.8.7")
	if err != nil {
		t.Fatal(err)
	}
	if c.Group != "net.fabricmc" || c.Artifact != "sponge-mixin" || c.Version != "0.17.5+mixin.0.8.7" || c.Classifier != "" || c.Extension != "jar" {
		t.Fatalf("unexpected coordinate: %+v", c)
	}
	raw, err := mavenURL("https://maven.fabricmc.net/", c, "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(raw, "0.17.5%2Bmixin.0.8.7") {
		t.Fatalf("URL = %q, want percent-encoded plus", raw)
	}
	f, err := makeFile(raw, ContentFacts{})
	if err != nil {
		t.Fatal(err)
	}
	wantPath := []string{"maven.fabricmc.net", "net", "fabricmc", "sponge-mixin", "0.17.5+mixin.0.8.7", "sponge-mixin-0.17.5+mixin.0.8.7.jar"}
	if strings.Join(f.Path, "|") != strings.Join(wantPath, "|") {
		t.Fatalf("path = %v, want %v", f.Path, wantPath)
	}

	legacy, err := parseMavenCoordinate("net.minecraftforge:forge:1.5.2-7.8.1.738")
	if err != nil {
		t.Fatal(err)
	}
	url, err := mavenURL("https://libraries.minecraft.net/", legacy, "")
	if err != nil {
		t.Fatal(err)
	}
	if url != "https://libraries.minecraft.net/net/minecraftforge/forge/1.5.2-7.8.1.738/forge-1.5.2-7.8.1.738.jar" {
		t.Fatalf("legacy URL = %q", url)
	}

	classifier, err := parseMavenCoordinate("org.lwjgl.lwjgl:lwjgl-platform:2.9.0:natives-windows@zip")
	if err != nil {
		t.Fatal(err)
	}
	url, err = mavenURL("https://libraries.minecraft.net/", classifier, "natives-windows")
	if err != nil {
		t.Fatal(err)
	}
	if url != "https://libraries.minecraft.net/org/lwjgl/lwjgl/lwjgl-platform/2.9.0/lwjgl-platform-2.9.0-natives-windows.zip" {
		t.Fatalf("classifier URL = %q", url)
	}

	for _, bad := range []string{"a:b", "a:b:c:", "a::1", ":b:1", "a:b:1:"} {
		if _, err := parseMavenCoordinate(bad); err == nil {
			t.Errorf("parseMavenCoordinate(%q) should fail", bad)
		}
	}
	if _, err := joinURL("https://example.com/", "..", "x"); err == nil {
		t.Fatal("joinURL should reject dot-dot segment")
	}
	if _, err := joinURL("https://example.com/", "a", ""); err == nil {
		t.Fatal("joinURL should reject empty segment")
	}
}

func TestMakeSources(t *testing.T) {
	sources, err := makeSources([]Source{
		{Kind: SourceKindFabricProfile, URL: "https://meta.fabricmc.net/v2/versions/loader/1.21.4/0.20.1/profile/json"},
		{Kind: SourceKindFabricGameVersions, URL: "https://meta.fabricmc.net/v2/versions/game"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(sources) != 2 || sources[0].Kind != SourceKindFabricProfile || sources[0].URL == "" {
		t.Fatalf("unexpected sources: %+v", sources)
	}
	if _, err := makeSources([]Source{{Kind: "", URL: "https://example.com"}}); err == nil {
		t.Fatal("empty source kind should fail")
	}
	if _, err := makeSources([]Source{{Kind: SourceKindFabricGameVersions, URL: ""}}); err == nil {
		t.Fatal("empty source URL should fail")
	}
}
