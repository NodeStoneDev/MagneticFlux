package v012

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/NodeStoneDev/magneticflux/internal/protocol"
)

func testContext() *protocol.BuildContext {
	return &protocol.BuildContext{
		Namespace:    "minecraft",
		Revision:     7,
		GeneratedBy:  "magneticflux-worker-01",
		GenerateDate: time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC),
		RawFiles: []protocol.RawFileArtifact{
			{
				NormalizedURL: "https://piston-meta.mojang.com/mc/game/version_manifest_v2.json",
				SHA256Hex:     strings.Repeat("ab", 32),
				Content:       []byte(`{"latest":{"release":"1.21.4"}}`),
			},
		},
		MajorTorrents: []protocol.TorrentArtifact{
			{
				Major:        "1.21",
				Name:         "minecraft-1.21-full",
				InfoHashV2:   strings.Repeat("cd", 32),
				TorrentBytes: []byte("d4:infod4:name1:xe"),
				EntryURLs:    []string{"https://piston-meta.mojang.com/v1/packages/x/1.21.4.json"},
			},
		},
		WebSeedMirrors: map[string][]protocol.WebSeedMirror{
			"libraries.minecraft.net": {
				{To: []string{"https://bmclapi2.bangbang93.com/maven"}},
			},
			"piston-meta.mojang.com": {
				{From: "v1/", To: []string{"${PROVIDER_URL}/mirror"}},
				{From: "com/mojang/", To: []string{}},
			},
		},
	}
}

func testBucket() protocol.BucketDeliveryOptions {
	return protocol.BucketDeliveryOptions{
		BucketName:    "r2",
		PublicBaseURL: "https://cdn.example.com",
		ObjectPrefix:  "mirror",
		Trackers:      []string{"https://tracker.example.com/announce"},
	}
}

func TestBuilderRegistrationAndPaths(t *testing.T) {
	vb, err := protocol.Get("v012")
	if err != nil {
		t.Fatalf("v012 is not registered: %v", err)
	}
	if vb.VersionDir() != "v012" || vb.FileType() != "nscl/v0.12" {
		t.Fatalf("v012 metadata = %q / %q", vb.VersionDir(), vb.FileType())
	}
	if got, want := vb.NSCLRelativePath("minecraft"), "v012/minecraft/latest.json"; got != want {
		t.Fatalf("NSCLRelativePath = %q, want %q", got, want)
	}
}

func TestBuildNSCLWritesV012HeaderAndMirrors(t *testing.T) {
	raw, err := (&Builder{}).BuildNSCL(testContext(), testBucket())
	if err != nil {
		t.Fatalf("BuildNSCL: %v", err)
	}
	var doc NSCLDocument
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if doc.FileType != "nscl/v0.12" || doc.Namespace != "minecraft" || doc.Revision != 7 {
		t.Fatalf("unexpected header: %+v", doc)
	}
	if doc.GenerateDate != "2026-11-28T12:00:00Z" {
		t.Fatalf("generateDate = %q, want ISO 8601 UTC", doc.GenerateDate)
	}
	if doc.NSCI == "" || doc.Assets.Torrents == nil || doc.Assets.DirectFile == nil {
		t.Fatalf("v0.12 manifest must keep nsci and both delivery containers")
	}
	libraries := doc.WebSeedMirrors["libraries.minecraft.net"]
	if len(libraries) != 1 || len(libraries[0].To) != 1 || libraries[0].To[0] != "https://bmclapi2.bangbang93.com/maven" {
		t.Fatalf("libraries mirror = %+v", libraries)
	}
	if libraries[0].From != "" {
		t.Fatalf("omitted from must stay empty, got %q", libraries[0].From)
	}
	piston := doc.WebSeedMirrors["piston-meta.mojang.com"]
	if len(piston) != 2 || piston[0].From != "v1/" || piston[1].To == nil || len(piston[1].To) != 0 {
		t.Fatalf("piston mirror = %+v (empty to must be present as [])", piston)
	}
	if !strings.Contains(string(raw), `"web_seed_mirrors": {`) {
		t.Error("web_seed_mirrors must be a top-level object")
	}
	// Revision is a JSON integer, never a string/float/exponent.
	if !strings.Contains(string(raw), `"revision": 7,`) {
		t.Errorf("revision is not a plain JSON integer:\n%s", raw)
	}
}

func TestBuildNSCLOmitsAbsentMirrors(t *testing.T) {
	ctx := testContext()
	ctx.WebSeedMirrors = nil
	raw, err := (&Builder{}).BuildNSCL(ctx, testBucket())
	if err != nil {
		t.Fatalf("BuildNSCL: %v", err)
	}
	if strings.Contains(string(raw), "web_seed_mirrors") {
		t.Fatalf("absent mirror table must be omitted:\n%s", raw)
	}
}

func TestBuildNSCLRejectsNegativeRevision(t *testing.T) {
	ctx := testContext()
	ctx.Revision = -1
	if _, err := (&Builder{}).BuildNSCL(ctx, testBucket()); err == nil || !strings.Contains(err.Error(), "revision") {
		t.Fatalf("expected negative revision error, got %v", err)
	}
}

func TestBuildNSCLRejectsInvalidMirrorTables(t *testing.T) {
	cases := map[string]map[string][]protocol.WebSeedMirror{
		"uppercase host": {
			"Piston-Meta.Mojang.com": {{To: []string{"https://mirror.example"}}},
		},
		"duplicate from": {
			"piston-meta.mojang.com": {
				{To: []string{"https://mirror1.example"}},
				{From: "", To: []string{"https://mirror2.example"}},
			},
		},
		"trailing slash": {
			"piston-meta.mojang.com": {{To: []string{"https://mirror.example/"}}},
		},
		"query": {
			"piston-meta.mojang.com": {{To: []string{"https://mirror.example?a=b"}}},
		},
		"userinfo": {
			"piston-meta.mojang.com": {{To: []string{"https://user:pass@mirror.example"}}},
		},
		"unknown variable": {
			"piston-meta.mojang.com": {{To: []string{"${PROVIDER_URL}/${lower}"}}},
		},
		"empty base": {
			"piston-meta.mojang.com": {{To: []string{""}}},
		},
	}
	for name, table := range cases {
		t.Run(name, func(t *testing.T) {
			ctx := testContext()
			ctx.WebSeedMirrors = table
			if _, err := (&Builder{}).BuildNSCL(ctx, testBucket()); err == nil {
				t.Fatalf("expected mirror table error for %s", name)
			}
		})
	}
}

// An unusable `from` is defined as never matching, not as an invalid host list, so the packer
// must preserve it rather than refusing to publish the host.
func TestBuildNSCLAcceptsNeverMatchingFrom(t *testing.T) {
	ctx := testContext()
	ctx.WebSeedMirrors = map[string][]protocol.WebSeedMirror{
		"piston-meta.mojang.com": {{From: "/bad/../prefix", To: []string{"https://mirror.example"}}},
	}
	if _, err := (&Builder{}).BuildNSCL(ctx, testBucket()); err != nil {
		t.Fatalf("never-matching from must not invalidate the host list: %v", err)
	}
}
