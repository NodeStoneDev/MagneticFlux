package mojang

import (
	"strings"

	"github.com/NodeStoneDev/magneticflux/internal/config"
)

// VersionManifestV2 represents Mojang's top-level `version_manifest_v2.json`.
type VersionManifestV2 struct {
	Latest struct {
		Release  string `json:"release"`
		Snapshot string `json:"snapshot"`
	} `json:"latest"`
	Versions []ManifestVersionEntry `json:"versions"`
}

type ManifestVersionEntry struct {
	ID          string `json:"id"`
	Type        string `json:"type"` // "release", "snapshot", "old_beta", "old_alpha"
	URL         string `json:"url"`
	Time        string `json:"time"`
	ReleaseTime string `json:"releaseTime"`
	SHA1        string `json:"sha1"`
}

// MajorVersionGroup represents a grouped major version family (e.g., Major="1.21", TorrentName="minecraft-1.21-full").
type MajorVersionGroup struct {
	Major       string
	TorrentName string
	Versions    []ManifestVersionEntry
}

// ExtractMajorKey derives the major version family key for grouping into `minecraft-<major>-full`:
// - For standard release versions like "1.21", "1.21.1", "1.21.4", "1.20.6-rc1", "1.21.2-pre1" -> returns "1.21" or "1.20"
// - For snapshot versions like "24w45a" -> returns "snapshot-24w" (or matches explicit exact version)
func ExtractMajorKey(versionID string) string {
	id := strings.TrimSpace(versionID)
	// Strip pre-release or rc suffix first
	if idx := strings.IndexAny(id, "-_"); idx > 0 {
		id = id[:idx]
	}
	parts := strings.Split(id, ".")
	if len(parts) >= 2 && isDigits(parts[0]) && isDigits(parts[1]) {
		return parts[0] + "." + parts[1]
	}
	if len(id) >= 3 && id[2] == 'w' && isDigits(id[:2]) {
		return "snapshot-" + id[:3]
	}
	return id
}

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// FilterAndGroupVersions filters Mojang's version list using the configured whitelist
// and groups qualifying versions into MajorVersionGroup bundles (`minecraft-<major>-full`).
func FilterAndGroupVersions(manifest *VersionManifestV2, wl config.WhitelistConfig) []MajorVersionGroup {
	allowTypeMap := make(map[string]bool)
	for _, t := range wl.AllowTypes {
		allowTypeMap[strings.ToLower(strings.TrimSpace(t))] = true
	}

	exactMap := make(map[string]bool)
	for _, v := range wl.ExactVersions {
		trimmed := strings.TrimSpace(v)
		if trimmed != "" {
			exactMap[trimmed] = true
		}
	}

	majorWhitelistMap := make(map[string]bool)
	for _, m := range wl.MajorVersions {
		trimmed := strings.TrimSpace(m)
		if trimmed != "" {
			majorWhitelistMap[trimmed] = true
		}
	}

	var majorOrder []string
	grouped := make(map[string][]ManifestVersionEntry)

	for _, entry := range manifest.Versions {
		// 1. If exact_versions is configured, check exact match first
		if len(exactMap) > 0 {
			if !exactMap[entry.ID] {
				continue
			}
		} else {
			// 2. Check version type filter (if allow_types is specified)
			if len(allowTypeMap) > 0 && !allowTypeMap[strings.ToLower(entry.Type)] {
				continue
			}
		}

		majorKey := ExtractMajorKey(entry.ID)

		// 3. If major_versions whitelist is specified (and exact_versions wasn't overriding it), filter by majorKey
		if len(exactMap) == 0 && len(majorWhitelistMap) > 0 && !majorWhitelistMap[majorKey] {
			continue
		}

		if _, exists := grouped[majorKey]; !exists {
			if wl.MaxMajorGroups > 0 && len(majorOrder) >= wl.MaxMajorGroups {
				continue
			}
			majorOrder = append(majorOrder, majorKey)
		}

		if wl.MaxVersionsPerMajor > 0 && len(grouped[majorKey]) >= wl.MaxVersionsPerMajor {
			continue
		}

		grouped[majorKey] = append(grouped[majorKey], entry)
	}

	result := make([]MajorVersionGroup, 0, len(majorOrder))
	for _, majorKey := range majorOrder {
		result = append(result, MajorVersionGroup{
			Major:       majorKey,
			TorrentName: "minecraft-" + majorKey + "-full",
			Versions:    grouped[majorKey],
		})
	}
	return result
}
