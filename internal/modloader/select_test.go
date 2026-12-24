package modloader

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestSelectFabricHotFixture(t *testing.T) {
	games := readFixture(t, "fabric", "game_versions.json")
	loaders := readFixture(t, "fabric", "loaders_1.21.4.json")
	listings := FabricListings{GameVersions: games, Loaders: map[string][]byte{}}
	var parsed []fabricGameVersion
	if err := json.Unmarshal(games, &parsed); err != nil {
		t.Fatal(err)
	}
	for _, g := range parsed {
		if g.Stable {
			listings.Loaders[g.Version] = loaders
		}
	}
	hots, err := SelectFabricHot(listings, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if len(hots) != 6 {
		t.Fatalf("got %d hots, want 6", len(hots))
	}
	wantMC := []string{"1.14", "1.14.4", "1.20.1", "1.21.4", "26.4", "26.4.1"}
	for i, hot := range hots {
		if hot.Minecraft != wantMC[i] || hot.Version != "0.20.1" || hot.VersionKind != VersionKindStable {
			t.Errorf("hot[%d] = %+v, want MC %s loader 0.20.1", i, hot, wantMC[i])
		}
		if hot.ProfileURL != "https://meta.fabricmc.net/v2/versions/loader/"+hot.Minecraft+"/0.20.1/profile/json" {
			t.Errorf("hot[%d] profile URL = %q", i, hot.ProfileURL)
		}
	}
	if hots[3].GameVersionsURL != "https://meta.fabricmc.net/v2/versions/game" || hots[3].LoaderListURL != "https://meta.fabricmc.net/v2/versions/loader/1.21.4" {
		t.Errorf("source URLs missing: %+v", hots[3])
	}
	// Selection must not mutate the input map.
	if len(listings.Loaders) != 6 {
		t.Fatalf("input map mutated: %d entries", len(listings.Loaders))
	}
}

func TestSelectFabricHotChoosesNewestStableLoader(t *testing.T) {
	games := `[{"version":"1.21.4","stable":true},{"version":"1.21.5-snapshot","stable":false},{"version":"1.20.1","stable":true}]`
	loaders := `[
		{"loader":{"version":"0.19.5","stable":true}},
		{"loader":{"version":"0.20.1","stable":true}},
		{"loader":{"version":"0.21.0-beta","stable":false}},
		{"loader":{"version":"0.20.0","stable":true}}
	]`
	hots, err := SelectFabricHot(FabricListings{
		GameVersions: []byte(games),
		Loaders: map[string][]byte{
			"1.21.4": []byte(loaders),
			"1.20.1": []byte(loaders),
		},
	}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if len(hots) != 2 || hots[0].Minecraft != "1.20.1" || hots[1].Minecraft != "1.21.4" {
		t.Fatalf("unexpected hots: %+v", hots)
	}
	if hots[1].Version != "0.20.1" {
		t.Fatalf("loader = %s, want 0.20.1", hots[1].Version)
	}
}

func TestSelectFabricHotErrorsAndSkips(t *testing.T) {
	// All loaders for a stable game version are unstable: line skipped.
	hots, err := SelectFabricHot(FabricListings{
		GameVersions: []byte(`[{"version":"1.21.4","stable":true},{"version":"1.20.1","stable":true}]`),
		Loaders: map[string][]byte{
			"1.21.4": []byte(`[{"loader":{"version":"0.21.0-beta","stable":false}}]`),
			"1.20.1": []byte(`[{"loader":{"version":"0.20.1","stable":true}}]`),
		},
	}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if len(hots) != 1 || hots[0].Minecraft != "1.20.1" {
		t.Fatalf("unexpected hots: %+v", hots)
	}
	if _, err := SelectFabricHot(FabricListings{
		GameVersions: []byte(`[{"version":"1.21.4","stable":true}]`),
		Loaders:      map[string][]byte{"1.21.4": []byte(`[{"loader":{"version":"0.21.0-beta","stable":false}}]`)},
	}, Options{}); err == nil || !strings.Contains(err.Error(), "no stable Fabric game version") {
		t.Fatalf("expected no-stable error, got %v", err)
	}
	if _, err := SelectFabricHot(FabricListings{
		GameVersions: []byte(`[{"version":"1.21.4","stable":true}]`),
		Loaders:      map[string][]byte{},
	}, Options{}); err == nil || !strings.Contains(err.Error(), "missing Fabric loader list") {
		t.Fatalf("expected missing loaders error, got %v", err)
	}
	if _, err := SelectFabricHot(FabricListings{GameVersions: []byte(`[]`), Loaders: map[string][]byte{}}, Options{}); err == nil {
		t.Fatal("empty game versions should fail")
	}
}

func TestSelectForgeHotFixture(t *testing.T) {
	hots, err := SelectForgeHot(ForgeListings{
		Promotions:    readFixture(t, "forge", "promotions_slim.json"),
		MavenMetadata: readFixture(t, "forge", "maven-metadata.xml"),
	}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if len(hots) != 79 {
		t.Fatalf("got %d hots, want 79", len(hots))
	}
	counts := map[string]int{}
	byMC := map[string]ForgeHot{}
	for _, hot := range hots {
		counts[hot.VersionKind]++
		byMC[hot.Minecraft] = hot
		if hot.InstallerURL == "" || hot.MavenMetadataURL != "https://maven.minecraftforge.net/net/minecraftforge/forge/maven-metadata.xml" {
			t.Errorf("bad URLs on %+v", hot)
		}
	}
	if counts[VersionKindRecommended] != 41 || counts[VersionKindLatest] != 38 {
		t.Errorf("kind counts = %v, want 41 recommended / 38 latest", counts)
	}
	if hot := byMC["1.21.4"]; hot.Version != "54.1.22" || hot.VersionKind != VersionKindRecommended ||
		hot.InstallerURL != "https://maven.minecraftforge.net/net/minecraftforge/forge/1.21.4-54.1.22/forge-1.21.4-54.1.22-installer.jar" {
		t.Errorf("1.21.4 hot = %+v", hot)
	}
	if hot := byMC["26.4.1"]; hot.Version != "68.0.1" || hot.VersionKind != VersionKindLatest ||
		hot.InstallerURL != "https://maven.minecraftforge.net/net/minecraftforge/forge/26.4.1-68.0.1/forge-26.4.1-68.0.1-installer.jar" {
		t.Errorf("26.4.1 hot = %+v", hot)
	}
	if hot := byMC["1.7.10"]; hot.Version != "10.13.4.1614" || hot.VersionKind != VersionKindRecommended ||
		hot.InstallerURL != "https://maven.minecraftforge.net/net/minecraftforge/forge/1.7.10-10.13.4.1614-1.7.10/forge-1.7.10-10.13.4.1614-1.7.10-installer.jar" {
		t.Errorf("1.7.10 hot = %+v", hot)
	}
	if hot := byMC["1.5.2"]; hot.Version != "7.8.1.738" || hot.VersionKind != VersionKindRecommended {
		t.Errorf("1.5.2 hot = %+v", hot)
	}
	if hot := byMC["1.1"]; hot.Version != "1.3.4.29" || hot.VersionKind != VersionKindLatest {
		t.Errorf("1.1 hot = %+v", hot)
	}
	if byMC["1.1"].InstallerURL != "https://maven.minecraftforge.net/net/minecraftforge/forge/1.1-1.3.4.29/forge-1.1-1.3.4.29-installer.jar" {
		t.Errorf("1.1 installer URL = %q", byMC["1.1"].InstallerURL)
	}
	// Ordering is numeric by Minecraft version.
	for i := 1; i < len(hots); i++ {
		if compareVersionish(hots[i-1].Minecraft, hots[i].Minecraft) > 0 {
			t.Fatalf("hots not sorted at %d: %s before %s", i, hots[i-1].Minecraft, hots[i].Minecraft)
		}
	}
}

func TestSelectForgeHotPrefixAndErrors(t *testing.T) {
	promos := `{"promos":{"1.10-recommended":"12.18.0.2000","1.7.10-latest":"10.13.4.1614"}}`
	meta := func(dirs ...string) []byte {
		var b strings.Builder
		b.WriteString("<metadata><versioning><versions>")
		for _, d := range dirs {
			b.WriteString("<version>")
			b.WriteString(d)
			b.WriteString("</version>")
		}
		b.WriteString("</versions></versioning></metadata>")
		return []byte(b.String())
	}
	hots, err := SelectForgeHot(ForgeListings{
		Promotions: []byte(promos),
		MavenMetadata: meta(
			"1.10-12.18.0.2000-1.10.0",
			"1.10-12.18.0.2000-extra-longer",
			"1.7.10-10.13.4.1614-1.7.10",
			"1.12.2-14.23.5.2859",
		),
	}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if len(hots) != 2 {
		t.Fatalf("got %d hots, want 2", len(hots))
	}
	if hots[0].Minecraft != "1.7.10" || hots[0].VersionKind != VersionKindLatest || hots[0].Version != "10.13.4.1614" {
		t.Errorf("hots[0] = %+v", hots[0])
	}
	if hots[1].InstallerURL != "https://maven.minecraftforge.net/net/minecraftforge/forge/1.10-12.18.0.2000-extra-longer/forge-1.10-12.18.0.2000-extra-longer-installer.jar" {
		t.Errorf("longest prefix not selected: %q", hots[1].InstallerURL)
	}
	if _, err := SelectForgeHot(ForgeListings{
		Promotions:    []byte(`{"promos":{"1.21.4-recommended":"54.1.22"}}`),
		MavenMetadata: meta("1.21.4-54.1.23"),
	}, Options{}); err == nil || !strings.Contains(err.Error(), "no directory") {
		t.Fatalf("expected missing directory error, got %v", err)
	}
	if _, err := SelectForgeHot(ForgeListings{
		Promotions:    []byte(`{"promos":{}}`),
		MavenMetadata: meta("1.21.4-54.1.22"),
	}, Options{}); err == nil {
		t.Fatal("empty promotions should fail")
	}
	if _, err := SelectForgeHot(ForgeListings{
		Promotions:    []byte(`{"promos":{"1.21.4-recommended":"54.1.22"}}`),
		MavenMetadata: []byte(`<metadata></metadata>`),
	}, Options{}); err == nil {
		t.Fatal("empty metadata should fail")
	}
}

func TestSelectNeoForgeHotFixture(t *testing.T) {
	hots, err := SelectNeoForgeHot(readFixture(t, "neoforge", "maven-metadata.xml"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	want := []struct {
		mc, version, kind string
	}{
		{"1.20.2", "20.2.93", VersionKindStable},
		{"1.20.3", "20.3.8-beta", VersionKindBeta},
		{"1.20.4", "20.4.253", VersionKindStable},
		{"1.20.5", "20.5.21-beta", VersionKindBeta},
		{"1.20.6", "20.6.144", VersionKindStable},
		{"1.21", "21.0.167", VersionKindStable},
		{"1.21.1", "21.1.268", VersionKindStable},
		{"1.21.2", "21.2.1-beta", VersionKindBeta},
		{"1.21.3", "21.3.100", VersionKindStable},
		{"1.21.4", "21.4.161", VersionKindStable},
		{"1.21.5", "21.5.101", VersionKindStable},
		{"1.21.6", "21.6.20-beta", VersionKindBeta},
		{"1.21.7", "21.7.25-beta", VersionKindBeta},
		{"1.21.8", "21.8.57", VersionKindStable},
		{"1.21.9", "21.9.16-beta", VersionKindBeta},
		{"1.21.10", "21.10.64", VersionKindStable},
		{"1.21.11", "21.11.48", VersionKindStable},
		{"26.1", "26.1.0.19-beta", VersionKindBeta},
		{"26.1.1", "26.1.1.15-beta", VersionKindBeta},
		{"26.1.2", "26.1.2.130", VersionKindStable},
		{"26.2", "26.2.0.95", VersionKindStable},
		{"26.3", "26.3.0.119", VersionKindStable},
		{"26.4", "26.4.0.34-beta", VersionKindBeta},
		{"26.4.1", "26.4.1.5-beta", VersionKindBeta},
	}
	if len(hots) != len(want) {
		t.Fatalf("got %d hots, want %d", len(hots), len(want))
	}
	for i, w := range want {
		hot := hots[i]
		if hot.Minecraft != w.mc || hot.Version != w.version || hot.VersionKind != w.kind {
			t.Errorf("hots[%d] = %+v, want %+v", i, hot, w)
		}
		if hot.InstallerURL != "https://maven.neoforged.net/releases/net/neoforged/neoforge/"+w.version+"/neoforge-"+w.version+"-installer.jar" {
			t.Errorf("hots[%d] installer URL = %q", i, hot.InstallerURL)
		}
	}
}

func TestSelectNeoForgeHotSynthetic(t *testing.T) {
	meta := []byte(`<metadata><versioning><versions>
		<version>21.4.161</version>
		<version>21.4.170-beta</version>
		<version>21.0.5</version>
		<version>26.1.0.0-alpha.1+snapshot-1</version>
		<version>26.1.0.3-beta</version>
		<version>26.1.2.0</version>
		<version>26.1.2.130</version>
		<version>0.25w14craftmine.3-beta</version>
		<version>22.1.0</version>
	</versions></versioning></metadata>`)
	hots, err := SelectNeoForgeHot(meta, Options{})
	if err != nil {
		t.Fatal(err)
	}
	want := []struct{ mc, version, kind string }{
		{"1.21", "21.0.5", VersionKindStable},
		{"1.21.4", "21.4.170-beta", VersionKindBeta},
		{"1.22.1", "22.1.0", VersionKindStable},
		{"26.1", "26.1.0.3-beta", VersionKindBeta},
		{"26.1.2", "26.1.2.130", VersionKindStable},
	}
	if len(hots) != len(want) {
		t.Fatalf("got %d hots: %+v", len(hots), hots)
	}
	for i, w := range want {
		if hots[i].Minecraft != w.mc || hots[i].Version != w.version || hots[i].VersionKind != w.kind {
			t.Errorf("hots[%d] = %+v, want %+v", i, hots[i], w)
		}
	}
	// Same numeric core: a release sorts after its pre-release.
	hots, err = SelectNeoForgeHot([]byte(`<metadata><versioning><versions>
		<version>21.4.161-beta</version><version>21.4.161</version>
	</versions></versioning></metadata>`), Options{})
	if err != nil || len(hots) != 1 || hots[0].Version != "21.4.161" || hots[0].VersionKind != VersionKindStable {
		t.Fatalf("stable tie-break failed: %+v %v", hots, err)
	}
	if _, err := SelectNeoForgeHot([]byte(`<metadata><versioning><versions><version>0.25w14craftmine.3-beta</version></versions></versioning></metadata>`), Options{}); err == nil {
		t.Fatal("no eligible versions should fail")
	}
}
