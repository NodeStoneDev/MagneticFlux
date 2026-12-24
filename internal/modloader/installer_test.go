package modloader

import (
	"strings"
	"testing"
)

const (
	forgeInstaller1214URL = "https://maven.minecraftforge.net/net/minecraftforge/forge/1.21.4-54.1.22/forge-1.21.4-54.1.22-installer.jar"
	forgeInstaller152URL  = "https://maven.minecraftforge.net/net/minecraftforge/forge/1.5.2-7.8.1.738/forge-1.5.2-7.8.1.738-installer.jar"
	forgeInstaller1122URL = "https://maven.minecraftforge.net/net/minecraftforge/forge/1.12.2-14.23.5.2859/forge-1.12.2-14.23.5.2859-installer.jar"
	neoInstaller2161URL   = "https://maven.neoforged.net/releases/net/neoforged/neoforge/21.4.161/neoforge-21.4.161-installer.jar"
)

func TestBuildForgeSeedModernFixture(t *testing.T) {
	installer := installerFromFixture(t, "forge/installers/1.21.4-54.1.22", nil)
	d, err := BuildForgeSeed(ForgeSeedInput{
		Hot: ForgeHot{
			Minecraft:    "1.21.4",
			Version:      "54.1.22",
			VersionKind:  VersionKindRecommended,
			InstallerURL: forgeInstaller1214URL,
		},
		Installer: installer,
	}, Options{ForgePromotionsURL: "https://promos.example/promotions_slim.json"})
	if err != nil {
		t.Fatal(err)
	}
	if d.Namespace != NamespaceForge || d.Name != "forge-1.21.4-54.1.22" || d.Loader != LoaderForge ||
		d.Minecraft != "1.21.4" || d.Version != "54.1.22" || d.VersionKind != VersionKindRecommended || d.PieceLength != DefaultPieceLength {
		t.Fatalf("unexpected descriptor: %+v", d)
	}
	if len(d.Files) != 59 {
		t.Fatalf("got %d files, want 59 (installer + 58 libs)", len(d.Files))
	}
	assertSortedUnique(t, d)
	installerFile := descriptorFile(t, d, forgeInstaller1214URL)
	wantFacts := factsFromBytes(installer)
	if installerFile.SHA1 != wantFacts.SHA1 || installerFile.SHA256 != wantFacts.SHA256 || installerFile.Size != wantFacts.Size {
		t.Fatalf("installer file facts = %+v, want %+v", installerFile, wantFacts)
	}
	var total int64
	for _, f := range d.Files {
		if f.SHA1 == "" || !f.SizeKnown {
			t.Fatalf("file %s missing sha1/size", f.URL)
		}
		if strings.Contains(f.URL, "forge-1.21.4-54.1.22-client.jar") {
			t.Fatalf("local-generated client artifact included: %s", f.URL)
		}
		total += f.Size
	}
	if total != 16181682+int64(len(installer)) {
		t.Fatalf("total bytes = %d, want %d", total, 16181682+len(installer))
	}
	if len(d.Sources) != 3 || d.Sources[0].Kind != SourceKindForgePromotions || d.Sources[0].URL != "https://promos.example/promotions_slim.json" ||
		d.Sources[1].Kind != SourceKindForgeMavenMetadata || d.Sources[1].URL != "https://maven.minecraftforge.net/net/minecraftforge/forge/maven-metadata.xml" ||
		d.Sources[2].Kind != SourceKindForgeInstaller || d.Sources[2].URL != forgeInstaller1214URL {
		t.Fatalf("sources = %+v", d.Sources)
	}
}

func TestBuildForgeSeedLegacy152(t *testing.T) {
	embeddedName := "minecraftforge-universal-1.5.2-7.8.1.738.jar"
	installer := installerFromFixture(t, "forge/installers/1.5.2-7.8.1.738", map[string][]byte{
		embeddedName: []byte("embedded-universal"),
	})
	d, err := BuildForgeSeed(ForgeSeedInput{
		Hot: ForgeHot{
			Minecraft:    "1.5.2",
			Version:      "7.8.1.738",
			VersionKind:  VersionKindRecommended,
			InstallerURL: forgeInstaller152URL,
		},
		Installer: installer,
	}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Files) != 23 {
		t.Fatalf("got %d files, want 23", len(d.Files))
	}
	assertSortedUnique(t, d)
	urls := map[string]bool{}
	for _, f := range d.Files {
		urls[f.URL] = true
		if strings.Contains(f.URL, embeddedName) {
			t.Fatalf("embedded universal must be excluded: %s", f.URL)
		}
	}
	for _, bad := range []string{
		"https://libraries.minecraft.net/org/lwjgl/lwjgl/lwjgl-platform/2.9.1-nightly-20130708-debug3/lwjgl-platform-2.9.1-nightly-20130708-debug3-natives-linux.jar",
		"https://libraries.minecraft.net/org/lwjgl/lwjgl/lwjgl-platform/2.9.1-nightly-20130708-debug3/lwjgl-platform-2.9.1-nightly-20130708-debug3-natives-windows.jar",
	} {
		if urls[bad] {
			t.Fatalf("disallowed natives classifier included: %s", bad)
		}
	}
	for _, want := range []string{
		"https://libraries.minecraft.net/org/lwjgl/lwjgl/lwjgl-platform/2.9.1-nightly-20130708-debug3/lwjgl-platform-2.9.1-nightly-20130708-debug3-natives-osx.jar",
		"https://libraries.minecraft.net/org/lwjgl/lwjgl/lwjgl-platform/2.9.0/lwjgl-platform-2.9.0-natives-linux.jar",
		"https://libraries.minecraft.net/org/lwjgl/lwjgl/lwjgl-platform/2.9.0/lwjgl-platform-2.9.0-natives-windows.jar",
		"https://libraries.minecraft.net/org/lwjgl/lwjgl/lwjgl-platform/2.9.0/lwjgl-platform-2.9.0-natives-osx.jar",
		"https://libraries.minecraft.net/net/java/jinput/jinput-platform/2.0.5/jinput-platform-2.0.5-natives-windows.jar",
	} {
		if !urls[want] {
			t.Errorf("missing expected legacy file %s", want)
		}
	}
	argo := descriptorFile(t, d, "https://maven.minecraftforge.net/net/sourceforge/argo/argo/3.2-small/argo-3.2-small.jar")
	if argo.SHA1 != "58912ea2858d168c50781f956fa5b59f0f7c6b51" || argo.SizeKnown || argo.SHA256 != "" {
		t.Fatalf("argo facts = %+v", argo)
	}
	scala := descriptorFile(t, d, "https://maven.minecraftforge.net/org/scala-lang/scala-library/2.10.0-custom/scala-library-2.10.0-custom.jar")
	if scala.SHA1 != "458d046151ad179c85429ed7420ffb1eaf6ddf85" {
		t.Fatalf("scala facts = %+v", scala)
	}
	// The embedded universal library has no checksums; the builder must not
	// include it even though the archive contains it.
	// File count covers the deduplicated jinput-platform entries as well.
}

func TestBuildForgeSeed122(t *testing.T) {
	installer := installerFromFixture(t, "forge/installers/1.12.2-14.23.5.2859", nil)
	d, err := BuildForgeSeed(ForgeSeedInput{
		Hot: ForgeHot{
			Minecraft:    "1.12.2",
			Version:      "14.23.5.2859",
			VersionKind:  VersionKindRecommended,
			InstallerURL: forgeInstaller1122URL,
		},
		Installer: installer,
	}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Files) != 24 {
		t.Fatalf("got %d files, want 24", len(d.Files))
	}
	assertSortedUnique(t, d)
	for _, f := range d.Files {
		if strings.Contains(f.URL, "/forge-1.12.2-14.23.5.2859.jar") {
			t.Fatalf("local-generated Forge base artifact included: %s", f.URL)
		}
	}
	descriptorFile(t, d, "https://maven.minecraftforge.net/de/oceanlabs/mcp/mcp_config/1.12.2-20200226.224830/mcp_config-1.12.2-20200226.224830.zip")
}

func TestBuildNeoForgeSeedFixtures(t *testing.T) {
	tests := []struct {
		dir         string
		mc          string
		version     string
		kind        string
		wantFiles   int
		libSum      int64
		wantNeoform bool
	}{
		{"21.4.161", "1.21.4", "21.4.161", VersionKindStable, 71, 26516861, true},
		{"26.3.0.119", "26.3", "26.3.0.119", VersionKindStable, 31, 13407436, false},
		{"26.4.1.5-beta", "26.4.1", "26.4.1.5-beta", VersionKindBeta, 30, 12524282, false},
	}
	for _, tc := range tests {
		t.Run(tc.version, func(t *testing.T) {
			installer := installerFromFixture(t, "neoforge/installers/"+tc.dir, nil)
			d, err := BuildNeoForgeSeed(NeoForgeSeedInput{
				Hot: NeoForgeHot{
					Minecraft:   tc.mc,
					Version:     tc.version,
					VersionKind: tc.kind,
				},
				Installer: installer,
			}, Options{})
			if err != nil {
				t.Fatal(err)
			}
			if d.Namespace != NamespaceNeoForge || d.Name != "neoforge-"+tc.mc+"-"+tc.version || d.Loader != LoaderNeoForge ||
				d.Minecraft != tc.mc || d.Version != tc.version || d.VersionKind != tc.kind || d.PieceLength != DefaultPieceLength {
				t.Fatalf("unexpected descriptor header: %+v", d)
			}
			if len(d.Files) != tc.wantFiles {
				t.Fatalf("got %d files, want %d", len(d.Files), tc.wantFiles)
			}
			assertSortedUnique(t, d)
			installerURL := "https://maven.neoforged.net/releases/net/neoforged/neoforge/" + tc.version + "/neoforge-" + tc.version + "-installer.jar"
			installerFile := descriptorFile(t, d, installerURL)
			wantFacts := factsFromBytes(installer)
			if installerFile.SHA1 != wantFacts.SHA1 || installerFile.SHA256 != wantFacts.SHA256 || installerFile.Size != wantFacts.Size {
				t.Fatalf("installer file = %+v, want %+v", installerFile, wantFacts)
			}
			var total int64
			hasNeoform := false
			for _, f := range d.Files {
				if f.SHA1 == "" || !f.SizeKnown {
					t.Fatalf("file %s missing sha1/size", f.URL)
				}
				if strings.Contains(f.URL, "neoform") && strings.HasSuffix(f.URL, ".zip") {
					hasNeoform = true
				}
				total += f.Size
			}
			if tc.wantNeoform && !hasNeoform {
				t.Error("neoform zip missing from NeoForge closure")
			}
			if total != tc.libSum+int64(len(installer)) {
				t.Fatalf("total bytes = %d, want %d", total, tc.libSum+int64(len(installer)))
			}
			if len(d.Sources) != 2 || d.Sources[0].Kind != SourceKindNeoForgeMavenMetadata || d.Sources[1].Kind != SourceKindNeoForgeInstaller ||
				d.Sources[0].URL != "https://maven.neoforged.net/releases/net/neoforged/neoforge/maven-metadata.xml" || d.Sources[1].URL != installerURL {
				t.Fatalf("sources = %+v", d.Sources)
			}
		})
	}
}

func TestBuildInstallerSeedManifestErrors(t *testing.T) {
	forgeHot := ForgeHot{Minecraft: "1.21.4", Version: "54.1.22", VersionKind: VersionKindRecommended, InstallerURL: forgeInstaller1214URL}
	installer1214 := installerFromFixture(t, "forge/installers/1.21.4-54.1.22", nil)

	// Missing embedded artifact declared by a legacy install profile.
	legacyNoEmbedded := installerFromFixture(t, "forge/installers/1.5.2-7.8.1.738", nil)
	if _, err := BuildForgeSeed(ForgeSeedInput{
		Hot:       ForgeHot{Minecraft: "1.5.2", Version: "7.8.1.738", VersionKind: VersionKindRecommended, InstallerURL: forgeInstaller152URL},
		Installer: legacyNoEmbedded,
	}, Options{}); err == nil || !strings.Contains(err.Error(), "declares embedded artifact") {
		t.Fatalf("missing embedded artifact: err = %v", err)
	}

	// Version kind validation.
	if _, err := BuildForgeSeed(ForgeSeedInput{Hot: ForgeHot{Minecraft: "1.21.4", Version: "54.1.22", VersionKind: VersionKindStable, InstallerURL: forgeInstaller1214URL}, Installer: installer1214}, Options{}); err == nil || !strings.Contains(err.Error(), "not allowed") {
		t.Fatalf("forge kind validation: err = %v", err)
	}
	if _, err := BuildNeoForgeSeed(NeoForgeSeedInput{Hot: NeoForgeHot{Minecraft: "1.21.4", Version: "21.4.161", VersionKind: VersionKindRecommended}, Installer: installerFromFixture(t, "neoforge/installers/21.4.161", nil)}, Options{}); err == nil || !strings.Contains(err.Error(), "not allowed") {
		t.Fatalf("neoforge kind validation: err = %v", err)
	}

	// Minecraft mismatch between hot line and profile.
	if _, err := BuildForgeSeed(ForgeSeedInput{Hot: ForgeHot{Minecraft: "1.21.3", Version: "54.1.22", VersionKind: VersionKindRecommended, InstallerURL: forgeInstaller1214URL}, Installer: installer1214}, Options{}); err == nil || !strings.Contains(err.Error(), "does not match hot line") {
		t.Fatalf("minecraft mismatch: err = %v", err)
	}

	// Version identity must contain the hot-line version.
	if _, err := BuildForgeSeed(ForgeSeedInput{Hot: ForgeHot{Minecraft: "1.21.4", Version: "99.0.0", VersionKind: VersionKindRecommended, InstallerURL: forgeInstaller1214URL}, Installer: installer1214}, Options{}); err == nil || !strings.Contains(err.Error(), "version identity") {
		t.Fatalf("identity mismatch: err = %v", err)
	}

	// Corrupt archive.
	if _, err := BuildForgeSeed(ForgeSeedInput{Hot: forgeHot, Installer: []byte("not a zip")}, Options{}); err == nil || !strings.Contains(err.Error(), "open installer zip") {
		t.Fatalf("corrupt archive: err = %v", err)
	}

	// Missing install_profile.json.
	if _, err := BuildForgeSeed(ForgeSeedInput{Hot: forgeHot, Installer: makeZipBytes(t, map[string][]byte{"other.txt": []byte("x")})}, Options{}); err == nil || !strings.Contains(err.Error(), "has no install_profile.json") {
		t.Fatalf("missing install_profile: err = %v", err)
	}

	// Referenced version manifest missing.
	profileOnly := makeZipBytes(t, map[string][]byte{"install_profile.json": []byte(`{"minecraft":"1.21.4","version":"1.21.4-forge-54.1.22","json":"/missing.json","libraries":[{"name":"x:y:1","downloads":{"artifact":{"url":"https://example.com/a.jar"}}}]}`)})
	if _, err := BuildForgeSeed(ForgeSeedInput{Hot: forgeHot, Installer: profileOnly}, Options{}); err == nil || !strings.Contains(err.Error(), "references missing version manifest") {
		t.Fatalf("missing version manifest: err = %v", err)
	}

	// version.json inheritsFrom mismatch.
	badInherits := makeZipBytes(t, map[string][]byte{
		"install_profile.json": []byte(`{"minecraft":"1.21.4","version":"1.21.4-forge-54.1.22","json":"/version.json","libraries":[{"name":"x:y:1","downloads":{"artifact":{"url":"https://example.com/a.jar"}}}]}`),
		"version.json":         []byte(`{"id":"1.21.4-forge-54.1.22","inheritsFrom":"1.21.3","libraries":[]}`),
	})
	if _, err := BuildForgeSeed(ForgeSeedInput{Hot: forgeHot, Installer: badInherits}, Options{}); err == nil || !strings.Contains(err.Error(), "inheritsFrom") {
		t.Fatalf("inheritsFrom mismatch: err = %v", err)
	}

	// Empty classifier URL.
	emptyClassifier := makeZipBytes(t, map[string][]byte{
		"install_profile.json": []byte(`{"minecraft":"1.21.4","version":"1.21.4-forge-54.1.22","libraries":[{"name":"x:y:1","downloads":{"artifact":{"url":"https://example.com/a.jar"},"classifiers":{"natives":{"url":""}}}}]}`),
	})
	if _, err := BuildForgeSeed(ForgeSeedInput{Hot: forgeHot, Installer: emptyClassifier}, Options{}); err == nil || !strings.Contains(err.Error(), "empty URL") {
		t.Fatalf("empty classifier URL: err = %v", err)
	}

	// Empty downloads object and no libraries.
	emptyDownloads := makeZipBytes(t, map[string][]byte{
		"install_profile.json": []byte(`{"minecraft":"1.21.4","version":"1.21.4-forge-54.1.22","libraries":[{"name":"x:y:1","downloads":{}}]}`),
	})
	if _, err := BuildForgeSeed(ForgeSeedInput{Hot: forgeHot, Installer: emptyDownloads}, Options{}); err == nil || !strings.Contains(err.Error(), "no artifact or classifiers") {
		t.Fatalf("empty downloads: err = %v", err)
	}
	noLibraries := makeZipBytes(t, map[string][]byte{
		"install_profile.json": []byte(`{"minecraft":"1.21.4","version":"1.21.4-forge-54.1.22","libraries":[]}`),
	})
	if _, err := BuildForgeSeed(ForgeSeedInput{Hot: forgeHot, Installer: noLibraries}, Options{}); err == nil || !strings.Contains(err.Error(), "no libraries") {
		t.Fatalf("no libraries: err = %v", err)
	}
}

func TestBuildInstallerSeedSkipsEmptyMainArtifactURLs(t *testing.T) {
	installer := makeZipBytes(t, map[string][]byte{
		"install_profile.json": []byte(`{
			"minecraft":"1.21.4","version":"1.21.4-forge-1.0",
			"libraries":[
				{"name":"net.minecraftforge:forge:1.21.4-1.0:client","downloads":{"artifact":{"path":"x.jar","url":"","sha1":"` + sha1Value('a') + `","size":1}}},
				{"name":"x:y:1","downloads":{"artifact":{"url":"https://example.com/a.jar","sha1":"` + sha1Value('b') + `","size":2}}}
			]
		}`),
	})
	d, err := BuildForgeSeed(ForgeSeedInput{
		Hot:       ForgeHot{Minecraft: "1.21.4", Version: "1.0", VersionKind: VersionKindRecommended, InstallerURL: forgeInstaller1214URL},
		Installer: installer,
	}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Files) != 2 {
		t.Fatalf("got %d files, want installer + one URL artifact", len(d.Files))
	}
	descriptorFile(t, d, "https://example.com/a.jar")
}

func TestNativesAllowedOS(t *testing.T) {
	osRule := func(action, name string) installerRule {
		r := installerRule{Action: action}
		r.OS = &struct {
			Name string `json:"name"`
		}{Name: name}
		return r
	}
	allowed, restricted := nativesAllowedOS([]installerRule{osRule("allow", "osx")})
	if !restricted || !allowed["osx"] || len(allowed) != 1 {
		t.Fatalf("allow-only osx: allowed=%v restricted=%v", allowed, restricted)
	}
	if _, restricted := nativesAllowedOS([]installerRule{{Action: "allow"}}); restricted {
		t.Fatal("unconditional allow must not be restricted")
	}
	if _, restricted := nativesAllowedOS([]installerRule{osRule("allow", "osx"), osRule("disallow", "osx")}); restricted {
		t.Fatal("disallow rules must not be treated as restricted allow-only")
	}
	if _, restricted := nativesAllowedOS(nil); restricted {
		t.Fatal("empty rules must not be restricted")
	}
}

func TestLegacyLibrarySHA1(t *testing.T) {
	lib := installerLibrary{Checksums: []string{"abc", strings.Repeat("z", 40), sha1Value('a'), sha1Value('b')}}
	got, err := legacyLibrarySHA1(&lib)
	if err != nil || got != sha1Value('a') {
		t.Fatalf("legacyLibrarySHA1 = %q, %v", got, err)
	}
	lib = installerLibrary{SHA1: strings.ToUpper(sha1Value('c')), Checksums: []string{sha1Value('a')}}
	got, err = legacyLibrarySHA1(&lib)
	if err != nil || got != sha1Value('c') {
		t.Fatalf("explicit sha1 = %q, %v", got, err)
	}
	lib = installerLibrary{Checksums: []string{"abc"}}
	got, err = legacyLibrarySHA1(&lib)
	if err != nil || got != "" {
		t.Fatalf("no valid checksums = %q, %v", got, err)
	}
}
