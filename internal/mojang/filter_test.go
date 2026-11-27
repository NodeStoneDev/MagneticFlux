package mojang

import (
	"testing"

	"github.com/NodeStoneDev/magneticflux/internal/config"
)

func TestFilterAndGroupVersions(t *testing.T) {
	manifest := &VersionManifestV2{
		Versions: []ManifestVersionEntry{
			{ID: "24w46a", Type: "snapshot", URL: "https://piston-meta.mojang.com/v1/packages/01/24w46a.json"},
			{ID: "1.21.4", Type: "release", URL: "https://piston-meta.mojang.com/v1/packages/02/1.21.4.json"},
			{ID: "1.21.3", Type: "release", URL: "https://piston-meta.mojang.com/v1/packages/03/1.21.3.json"},
			{ID: "1.21.2", Type: "release", URL: "https://piston-meta.mojang.com/v1/packages/04/1.21.2.json"},
			{ID: "1.20.6", Type: "release", URL: "https://piston-meta.mojang.com/v1/packages/05/1.20.6.json"},
			{ID: "1.20.4", Type: "release", URL: "https://piston-meta.mojang.com/v1/packages/06/1.20.4.json"},
			{ID: "1.19.4", Type: "release", URL: "https://piston-meta.mojang.com/v1/packages/07/1.19.4.json"},
		},
	}

	// Test 1: Major whitelist ["1.21", "1.20"] with MaxVersionsPerMajor = 2
	groups := FilterAndGroupVersions(manifest, config.WhitelistConfig{
		AllowTypes:          []string{"release"},
		MajorVersions:       []string{"1.21", "1.20"},
		MaxVersionsPerMajor: 2,
	})
	if len(groups) != 2 {
		t.Fatalf("len(groups) = %d, want 2", len(groups))
	}
	if groups[0].Major != "1.21" || groups[0].TorrentName != "minecraft-1.21-full" || len(groups[0].Versions) != 2 {
		t.Errorf("unexpected group[0]: %+v", groups[0])
	}
	if groups[1].Major != "1.20" || groups[1].TorrentName != "minecraft-1.20-full" || len(groups[1].Versions) != 2 {
		t.Errorf("unexpected group[1]: %+v", groups[1])
	}

	// Test 2: ExactVersions override
	exactGroups := FilterAndGroupVersions(manifest, config.WhitelistConfig{
		ExactVersions: []string{"1.21.4"},
	})
	if len(exactGroups) != 1 || len(exactGroups[0].Versions) != 1 || exactGroups[0].Versions[0].ID != "1.21.4" {
		t.Errorf("unexpected exactGroups: %+v", exactGroups)
	}
}
