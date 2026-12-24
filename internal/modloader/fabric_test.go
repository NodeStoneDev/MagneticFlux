package modloader

import (
	"strings"
	"testing"
)

const (
	intermediarySHA1   = "de610a8c6216662541bf345ba07ab8d099e1ec25"
	intermediarySHA256 = "6aea9971d72e14f03f2c167ee2c24edd5eb0a59fc3eaedcbdf5c2ad0f0c36786"
	loaderSHA1         = "7c7f9831e9f27b303d5d08decb5f4258a9f03296"
	loaderSHA256       = "d0c5a082e07410aaff9de7ab196aa6b4236002870f9ba3ad5c1260fcce5110ad"
)

func fabricFixtureFacts() map[string]ContentFacts {
	return map[string]ContentFacts{
		"net.fabricmc:intermediary:1.21.4": {
			Size: 701826, SizeKnown: true, SHA1: intermediarySHA1, SHA256: intermediarySHA256,
		},
		"net.fabricmc:fabric-loader:0.20.1": {
			Size: 1988880, SizeKnown: true, SHA1: loaderSHA1, SHA256: loaderSHA256,
		},
	}
}

func TestBuildFabricSeedFixture(t *testing.T) {
	profile := readFixture(t, "fabric", "profile_1.21.4.json")
	d, err := BuildFabricSeed(FabricSeedInput{
		Hot: FabricHot{
			Minecraft:   "1.21.4",
			Version:     "0.20.1",
			VersionKind: VersionKindStable,
		},
		ProfileJSON: profile,
		Facts:       fabricFixtureFacts(),
	}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if d.Namespace != NamespaceFabric || d.Name != "fabric-1.21.4-0.20.1" || d.Loader != LoaderFabric ||
		d.Minecraft != "1.21.4" || d.Version != "0.20.1" || d.VersionKind != VersionKindStable || d.PieceLength != DefaultPieceLength {
		t.Fatalf("unexpected descriptor header: %+v", d)
	}
	if len(d.Files) != 9 {
		t.Fatalf("got %d files, want 9", len(d.Files))
	}
	var total int64
	for _, f := range d.Files {
		if !f.SizeKnown {
			t.Fatalf("unknown size for %s", f.URL)
		}
		total += f.Size
	}
	if total != 4629268 {
		t.Fatalf("total bytes = %d, want 4629268", total)
	}
	assertSortedUnique(t, d)

	profileFile := descriptorFile(t, d, "https://meta.fabricmc.net/v2/versions/loader/1.21.4/0.20.1/profile/json")
	if profileFile.Size != 3252 || !profileFile.SizeKnown || profileFile.SHA1 == "" || profileFile.SHA256 == "" {
		t.Fatalf("profile file = %+v", profileFile)
	}
	if profileFile.Path[0] != "meta.fabricmc.net" {
		t.Fatalf("profile path = %v", profileFile.Path)
	}

	intermediary := descriptorFile(t, d, "https://maven.fabricmc.net/net/fabricmc/intermediary/1.21.4/intermediary-1.21.4.jar")
	if intermediary.Size != 701826 || intermediary.SHA1 != intermediarySHA1 || intermediary.SHA256 != intermediarySHA256 {
		t.Fatalf("intermediary file = %+v", intermediary)
	}
	loaderFile := descriptorFile(t, d, "https://maven.fabricmc.net/net/fabricmc/fabric-loader/0.20.1/fabric-loader-0.20.1.jar")
	if loaderFile.Size != 1988880 || loaderFile.SHA1 != loaderSHA1 || loaderFile.SHA256 != loaderSHA256 {
		t.Fatalf("loader file = %+v", loaderFile)
	}

	asm := descriptorFile(t, d, "https://maven.fabricmc.net/org/ow2/asm/asm/9.10.1/asm-9.10.1.jar")
	if asm.Size != 126151 || asm.SHA1 == "" || asm.SHA256 == "" {
		t.Fatalf("asm file = %+v", asm)
	}
	// The profile describes a repository base for every library; artifact
	// paths must come from coordinates.
	var mixin File
	for _, f := range d.Files {
		if strings.Contains(f.URL, "sponge-mixin") {
			mixin = f
		}
	}
	if mixin.URL == "" {
		t.Fatal("sponge-mixin file missing")
	}
	if !strings.Contains(mixin.URL, "0.17.5%2Bmixin.0.8.7") {
		t.Fatalf("sponge-mixin URL = %q, want percent-encoded plus", mixin.URL)
	}
	wantMixinPath := []string{"maven.fabricmc.net", "net", "fabricmc", "sponge-mixin", "0.17.5+mixin.0.8.7", "sponge-mixin-0.17.5+mixin.0.8.7.jar"}
	if strings.Join(mixin.Path, "|") != strings.Join(wantMixinPath, "|") {
		t.Fatalf("sponge-mixin path = %v, want %v", mixin.Path, wantMixinPath)
	}

	if len(d.Sources) != 3 {
		t.Fatalf("got %d sources, want 3", len(d.Sources))
	}
	wantKinds := []string{SourceKindFabricGameVersions, SourceKindFabricLoaders, SourceKindFabricProfile}
	for i, kind := range wantKinds {
		if d.Sources[i].Kind != kind {
			t.Errorf("source[%d].Kind = %q, want %q", i, d.Sources[i].Kind, kind)
		}
	}
	if d.Sources[1].URL != "https://meta.fabricmc.net/v2/versions/loader/1.21.4" ||
		d.Sources[2].URL != "https://meta.fabricmc.net/v2/versions/loader/1.21.4/0.20.1/profile/json" {
		t.Errorf("source URLs = %+v", d.Sources)
	}
}

func TestBuildFabricSeedRepositoryBaseAndDefaults(t *testing.T) {
	profile := `{
		"id":"fabric-loader-0.20.1-1.21.4",
		"inheritsFrom":"1.21.4",
		"libraries":[
			{"name":"example:mirrored:1","url":"https://mirror.example/repo/","sha1":"` + sha1Value('a') + `"},
			{"name":"example:defaulted:2"}
		]
	}`
	opts := Options{FabricMavenBase: "https://custom.example/maven/"}
	d, err := BuildFabricSeed(FabricSeedInput{
		Hot:         FabricHot{Minecraft: "1.21.4", Version: "0.20.1", VersionKind: VersionKindStable},
		ProfileJSON: []byte(profile),
	}, opts)
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Files) != 3 {
		t.Fatalf("got %d files, want 3", len(d.Files))
	}
	descriptorFile(t, d, "https://mirror.example/repo/example/mirrored/1/mirrored-1.jar")
	descriptorFile(t, d, "https://custom.example/maven/example/defaulted/2/defaulted-2.jar")
	descriptorFile(t, d, "https://meta.fabricmc.net/v2/versions/loader/1.21.4/0.20.1/profile/json")
	if d.Sources[0].URL != "https://meta.fabricmc.net/v2/versions/game" {
		t.Errorf("game versions source = %q", d.Sources[0].URL)
	}

	// Explicit hot URLs win over defaults.
	customProfileURL := "https://profile.example/p.json"
	d, err = BuildFabricSeed(FabricSeedInput{
		Hot: FabricHot{
			Minecraft:       "1.21.4",
			Version:         "0.20.1",
			VersionKind:     VersionKindStable,
			GameVersionsURL: "https://games.example/list",
			LoaderListURL:   "https://loaders.example/1.21.4",
			ProfileURL:      customProfileURL,
		},
		ProfileJSON: []byte(profile),
	}, opts)
	if err != nil {
		t.Fatal(err)
	}
	descriptorFile(t, d, customProfileURL)
	if d.Sources[0].URL != "https://games.example/list" || d.Sources[1].URL != "https://loaders.example/1.21.4" || d.Sources[2].URL != customProfileURL {
		t.Errorf("explicit source URLs ignored: %+v", d.Sources)
	}
}

func TestBuildFabricSeedErrors(t *testing.T) {
	profile := readFixture(t, "fabric", "profile_1.21.4.json")
	hot := FabricHot{Minecraft: "1.21.4", Version: "0.20.1", VersionKind: VersionKindStable}
	tests := []struct {
		name  string
		hot   FabricHot
		input FabricSeedInput
		want  string
	}{
		{"bad inherits", hot, FabricSeedInput{Hot: hot, ProfileJSON: []byte(`{"inheritsFrom":"1.21.3","libraries":[{"name":"a:b:1"}]}`)}, "inherits from"},
		{"no libraries", hot, FabricSeedInput{Hot: hot, ProfileJSON: []byte(`{"inheritsFrom":"1.21.4","libraries":[]}`)}, "has no libraries"},
		{"bad coordinate", hot, FabricSeedInput{Hot: hot, ProfileJSON: []byte(`{"inheritsFrom":"1.21.4","libraries":[{"name":"bad"}]}`)}, "Maven coordinate"},
		{"bad json", hot, FabricSeedInput{Hot: hot, ProfileJSON: []byte(`{`)}, "decode Fabric profile"},
		{"empty profile", hot, FabricSeedInput{Hot: hot}, "empty profile JSON"},
		{"wrong kind", FabricHot{Minecraft: "1.21.4", Version: "0.20.1", VersionKind: VersionKindLatest}, FabricSeedInput{Hot: FabricHot{Minecraft: "1.21.4", Version: "0.20.1", VersionKind: VersionKindLatest}, ProfileJSON: profile}, "not"},
		{"missing version", FabricHot{}, FabricSeedInput{Hot: FabricHot{}, ProfileJSON: profile}, "missing Minecraft"},
		{"fact conflict", hot, FabricSeedInput{Hot: hot, ProfileJSON: profile, Facts: map[string]ContentFacts{
			"org.ow2.asm:asm:9.10.1": {Size: 123, SizeKnown: true},
		}}, "conflicting sizes"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := BuildFabricSeed(tc.input, Options{})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want substring %q", err, tc.want)
			}
		})
	}
}
