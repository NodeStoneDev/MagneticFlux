package modloader

import (
	"encoding/json"
	"encoding/xml"
	"fmt"
	"sort"
	"strings"
)

// FabricListings holds the raw upstream documents needed to select Fabric hot
// versions: the game-version list and, per stable Minecraft version, the
// loader list for that version.
type FabricListings struct {
	GameVersions []byte
	Loaders      map[string][]byte
}

// FabricHot is one selected Fabric hot line.
type FabricHot struct {
	Minecraft       string
	Version         string
	VersionKind     string
	GameVersionsURL string
	LoaderListURL   string
	ProfileURL      string
}

type fabricGameVersion struct {
	Version string `json:"version"`
	Stable  bool   `json:"stable"`
}

type fabricLoaderEntry struct {
	Loader struct {
		Version string `json:"version"`
		Stable  bool   `json:"stable"`
	} `json:"loader"`
}

func parseFabricGameVersions(data []byte) ([]fabricGameVersion, error) {
	var versions []fabricGameVersion
	if err := json.Unmarshal(data, &versions); err != nil {
		return nil, fmt.Errorf("decode Fabric game versions: %w", err)
	}
	if len(versions) == 0 {
		return nil, fmt.Errorf("Fabric game versions list is empty")
	}
	for _, v := range versions {
		if v.Version == "" {
			return nil, fmt.Errorf("Fabric game version entry has an empty version")
		}
	}
	return versions, nil
}

func parseFabricLoaderList(data []byte) ([]fabricLoaderEntry, error) {
	var entries []fabricLoaderEntry
	if err := json.Unmarshal(data, &entries); err != nil {
		return nil, fmt.Errorf("decode Fabric loader list: %w", err)
	}
	return entries, nil
}

func fabricGameVersionsURL(opts Options) (string, error) {
	return joinURL(opts.FabricMetaBase, "v2", "versions", "game")
}

func fabricLoaderListURL(opts Options, minecraft string) (string, error) {
	return joinURL(opts.FabricMetaBase, "v2", "versions", "loader", minecraft)
}

func fabricProfileURL(opts Options, minecraft, loader string) (string, error) {
	return joinURL(opts.FabricMetaBase, "v2", "versions", "loader", minecraft, loader, "profile", "json")
}

// SelectFabricHot selects the latest stable loader for every stable Minecraft
// version. Lines with no stable loader are skipped.
func SelectFabricHot(listings FabricListings, opts Options) ([]FabricHot, error) {
	opts = opts.withDefaults()
	games, err := parseFabricGameVersions(listings.GameVersions)
	if err != nil {
		return nil, err
	}
	gameVersionsURL, err := fabricGameVersionsURL(opts)
	if err != nil {
		return nil, err
	}
	seen := make(map[string]bool, len(games))
	hots := make([]FabricHot, 0, len(games))
	for _, game := range games {
		if !game.Stable {
			continue
		}
		if err := safeSegment(game.Version); err != nil {
			return nil, fmt.Errorf("Fabric game version %q: %w", game.Version, err)
		}
		if seen[game.Version] {
			return nil, fmt.Errorf("duplicate Fabric game version %q", game.Version)
		}
		seen[game.Version] = true
		loaderData, ok := listings.Loaders[game.Version]
		if !ok {
			return nil, fmt.Errorf("missing Fabric loader list for Minecraft %s", game.Version)
		}
		entries, err := parseFabricLoaderList(loaderData)
		if err != nil {
			return nil, fmt.Errorf("Minecraft %s: %w", game.Version, err)
		}
		best := ""
		for _, entry := range entries {
			if !entry.Loader.Stable {
				continue
			}
			v := entry.Loader.Version
			if v == "" {
				return nil, fmt.Errorf("Minecraft %s: Fabric loader entry has an empty version", game.Version)
			}
			if best == "" || compareVersionish(v, best) > 0 {
				best = v
			}
		}
		if best == "" {
			continue
		}
		if err := safeSegment(best); err != nil {
			return nil, fmt.Errorf("Fabric loader version %q: %w", best, err)
		}
		loaderURL, err := fabricLoaderListURL(opts, game.Version)
		if err != nil {
			return nil, err
		}
		profileURL, err := fabricProfileURL(opts, game.Version, best)
		if err != nil {
			return nil, err
		}
		hots = append(hots, FabricHot{
			Minecraft:       game.Version,
			Version:         best,
			VersionKind:     VersionKindStable,
			GameVersionsURL: gameVersionsURL,
			LoaderListURL:   loaderURL,
			ProfileURL:      profileURL,
		})
	}
	if len(hots) == 0 {
		return nil, fmt.Errorf("no stable Fabric game version has a stable loader")
	}
	sort.Slice(hots, func(i, j int) bool {
		if c := compareVersionish(hots[i].Minecraft, hots[j].Minecraft); c != 0 {
			return c < 0
		}
		return compareVersionish(hots[i].Version, hots[j].Version) < 0
	})
	return hots, nil
}

// ForgeListings holds the Forge promotions and maven-metadata documents.
type ForgeListings struct {
	Promotions    []byte
	MavenMetadata []byte
}

// ForgeHot is one selected Forge hot line. Version is the promotion version
// (without a possible directory suffix); InstallerURL is the resolved
// installer endpoint.
type ForgeHot struct {
	Minecraft        string
	Version          string
	VersionKind      string
	PromotionsURL    string
	MavenMetadataURL string
	InstallerURL     string
}

type mavenMetadataXML struct {
	Versioning struct {
		Latest   string   `xml:"latest"`
		Release  string   `xml:"release"`
		Versions []string `xml:"versions>version"`
	} `xml:"versioning"`
}

func parseMavenMetadata(data []byte) ([]string, error) {
	var meta mavenMetadataXML
	if err := xml.Unmarshal(data, &meta); err != nil {
		return nil, fmt.Errorf("decode maven-metadata.xml: %w", err)
	}
	if len(meta.Versioning.Versions) == 0 {
		return nil, fmt.Errorf("maven-metadata.xml has no versions")
	}
	for _, v := range meta.Versioning.Versions {
		if v == "" {
			return nil, fmt.Errorf("maven-metadata.xml has an empty version")
		}
	}
	return meta.Versioning.Versions, nil
}

// SelectForgeHot selects the recommended-forge fallback-to-latest line for
// every Minecraft version in promotions_slim.json, resolving the installer
// directory against maven-metadata.xml. It returns every candidate line;
// the caller can filter it against actually reachable installers.
func SelectForgeHot(listings ForgeListings, opts Options) ([]ForgeHot, error) {
	opts = opts.withDefaults()
	var promosJSON struct {
		Promos map[string]string `json:"promos"`
	}
	if err := json.Unmarshal(listings.Promotions, &promosJSON); err != nil {
		return nil, fmt.Errorf("decode Forge promotions: %w", err)
	}
	if len(promosJSON.Promos) == 0 {
		return nil, fmt.Errorf("Forge promotions list is empty")
	}
	dirs, err := parseMavenMetadata(listings.MavenMetadata)
	if err != nil {
		return nil, err
	}
	metadataURL, err := joinURL(opts.ForgeMavenBase, "net", "minecraftforge", "forge", "maven-metadata.xml")
	if err != nil {
		return nil, err
	}
	type promoLine struct {
		recommended    string
		hasRecommended bool
		latest         string
	}
	lines := make(map[string]promoLine)
	for key, value := range promosJSON.Promos {
		idx := strings.LastIndexByte(key, '-')
		if idx <= 0 {
			continue
		}
		mc, kind := key[:idx], key[idx+1:]
		if kind != VersionKindRecommended && kind != VersionKindLatest {
			continue
		}
		if value == "" {
			return nil, fmt.Errorf("Forge promotion %q has an empty version", key)
		}
		line := lines[mc]
		if kind == VersionKindRecommended {
			line.recommended = value
			line.hasRecommended = true
		} else {
			line.latest = value
		}
		lines[mc] = line
	}
	if len(lines) == 0 {
		return nil, fmt.Errorf("Forge promotions contain no recommended or latest entries")
	}
	mcs := make([]string, 0, len(lines))
	for mc := range lines {
		mcs = append(mcs, mc)
	}
	sort.Slice(mcs, func(i, j int) bool { return compareVersionish(mcs[i], mcs[j]) < 0 })
	hots := make([]ForgeHot, 0, len(mcs))
	for _, mc := range mcs {
		line := lines[mc]
		version, versionKind := line.latest, VersionKindLatest
		if line.hasRecommended {
			version, versionKind = line.recommended, VersionKindRecommended
		}
		if version == "" {
			return nil, fmt.Errorf("Forge line %s has no usable promotion version", mc)
		}
		if err := safeSegment(mc); err != nil {
			return nil, fmt.Errorf("Forge Minecraft version %q: %w", mc, err)
		}
		dir, err := selectForgeDirectory(mc, version, dirs)
		if err != nil {
			return nil, err
		}
		if err := safeSegment(dir); err != nil {
			return nil, fmt.Errorf("Forge installer directory %q: %w", dir, err)
		}
		installerURL, err := joinURL(opts.ForgeMavenBase, "net", "minecraftforge", "forge", dir, "forge-"+dir+"-installer.jar")
		if err != nil {
			return nil, err
		}
		hots = append(hots, ForgeHot{
			Minecraft:        mc,
			Version:          version,
			VersionKind:      versionKind,
			PromotionsURL:    opts.ForgePromotionsURL,
			MavenMetadataURL: metadataURL,
			InstallerURL:     installerURL,
		})
	}
	return hots, nil
}

func selectForgeDirectory(minecraft, version string, dirs []string) (string, error) {
	base := minecraft + "-" + version
	best := ""
	for _, dir := range dirs {
		if dir != base && !strings.HasPrefix(dir, base+"-") {
			continue
		}
		if len(dir) > len(best) {
			best = dir
		}
	}
	if best == "" {
		return "", fmt.Errorf("Forge maven-metadata has no directory for %s", base)
	}
	return best, nil
}

// NeoForgeHot is one selected NeoForge hot line.
type NeoForgeHot struct {
	Minecraft        string
	Version          string
	VersionKind      string
	MavenMetadataURL string
	InstallerURL     string
}

type neoCandidate struct {
	raw       string
	minecraft string
	numeric   string
	kind      string
}

func compareNeoCandidates(a, b neoCandidate) int {
	return compareVersionish(a.raw, b.raw)
}

// SelectNeoForgeHot selects, for every Minecraft line found in the metadata,
// the greatest eligible (stable or -beta) version on that line.
func SelectNeoForgeHot(metadata []byte, opts Options) ([]NeoForgeHot, error) {
	opts = opts.withDefaults()
	versions, err := parseMavenMetadata(metadata)
	if err != nil {
		return nil, err
	}
	metadataURL, err := joinURL(opts.NeoForgeMavenBase, "net", "neoforged", "neoforge", "maven-metadata.xml")
	if err != nil {
		return nil, err
	}
	best := make(map[string]neoCandidate)
	for _, raw := range versions {
		mc, numeric, kind, ok := parseNeoForgeVersion(raw)
		if !ok {
			continue
		}
		cand := neoCandidate{raw: raw, minecraft: mc, numeric: numeric, kind: kind}
		if cur, exists := best[mc]; !exists || compareNeoCandidates(cand, cur) > 0 {
			best[mc] = cand
		}
	}
	if len(best) == 0 {
		return nil, fmt.Errorf("NeoForge metadata contains no eligible versions")
	}
	mcs := make([]string, 0, len(best))
	for mc := range best {
		mcs = append(mcs, mc)
	}
	sort.Slice(mcs, func(i, j int) bool { return compareVersionish(mcs[i], mcs[j]) < 0 })
	hots := make([]NeoForgeHot, 0, len(mcs))
	for _, mc := range mcs {
		cand := best[mc]
		if err := safeSegment(mc); err != nil {
			return nil, fmt.Errorf("NeoForge Minecraft version %q: %w", mc, err)
		}
		if err := safeSegment(cand.raw); err != nil {
			return nil, fmt.Errorf("NeoForge version %q: %w", cand.raw, err)
		}
		installerURL, err := joinURL(opts.NeoForgeMavenBase, "net", "neoforged", "neoforge", cand.raw, "neoforge-"+cand.raw+"-installer.jar")
		if err != nil {
			return nil, err
		}
		hots = append(hots, NeoForgeHot{
			Minecraft:        mc,
			Version:          cand.raw,
			VersionKind:      cand.kind,
			MavenMetadataURL: metadataURL,
			InstallerURL:     installerURL,
		})
	}
	return hots, nil
}
