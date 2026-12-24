package modloader

import (
	"encoding/json"
	"fmt"
)

// FabricSeedInput is everything needed to build one Fabric seed. Facts may
// supply size/digests for libraries whose profile entries omit them (notably
// intermediary and fabric-loader); facts for libraries already described by
// the profile are merged and must agree with it.
type FabricSeedInput struct {
	Hot         FabricHot
	ProfileJSON []byte
	Facts       map[string]ContentFacts
}

type fabricProfile struct {
	ID           string                 `json:"id"`
	InheritsFrom string                 `json:"inheritsFrom"`
	Libraries    []fabricProfileLibrary `json:"libraries"`
}

type fabricProfileLibrary struct {
	Name   string `json:"name"`
	URL    string `json:"url"`
	SHA1   string `json:"sha1"`
	SHA256 string `json:"sha256"`
	Size   *int64 `json:"size"`
}

// BuildFabricSeed builds the deterministic descriptor for one Fabric profile.
func BuildFabricSeed(input FabricSeedInput, opts Options) (SeedDescriptor, error) {
	opts = opts.withDefaults()
	hot := input.Hot
	if hot.Minecraft == "" || hot.Version == "" {
		return SeedDescriptor{}, fmt.Errorf("Fabric hot line is missing Minecraft or loader version")
	}
	if err := safeSegment(hot.Minecraft); err != nil {
		return SeedDescriptor{}, fmt.Errorf("Fabric Minecraft version %q: %w", hot.Minecraft, err)
	}
	if err := safeSegment(hot.Version); err != nil {
		return SeedDescriptor{}, fmt.Errorf("Fabric loader version %q: %w", hot.Version, err)
	}
	if hot.VersionKind != "" && hot.VersionKind != VersionKindStable {
		return SeedDescriptor{}, fmt.Errorf("Fabric hot line version kind %q is not %q", hot.VersionKind, VersionKindStable)
	}
	if len(input.ProfileJSON) == 0 {
		return SeedDescriptor{}, fmt.Errorf("Fabric %s/%s: empty profile JSON", hot.Minecraft, hot.Version)
	}
	if hot.GameVersionsURL == "" {
		u, err := fabricGameVersionsURL(opts)
		if err != nil {
			return SeedDescriptor{}, err
		}
		hot.GameVersionsURL = u
	}
	if hot.LoaderListURL == "" {
		u, err := fabricLoaderListURL(opts, hot.Minecraft)
		if err != nil {
			return SeedDescriptor{}, err
		}
		hot.LoaderListURL = u
	}
	if hot.ProfileURL == "" {
		u, err := fabricProfileURL(opts, hot.Minecraft, hot.Version)
		if err != nil {
			return SeedDescriptor{}, err
		}
		hot.ProfileURL = u
	}

	var profile fabricProfile
	if err := json.Unmarshal(input.ProfileJSON, &profile); err != nil {
		return SeedDescriptor{}, fmt.Errorf("decode Fabric profile for %s/%s: %w", hot.Minecraft, hot.Version, err)
	}
	if profile.InheritsFrom != hot.Minecraft {
		return SeedDescriptor{}, fmt.Errorf("Fabric profile inherits from %q, want %q", profile.InheritsFrom, hot.Minecraft)
	}
	if len(profile.Libraries) == 0 {
		return SeedDescriptor{}, fmt.Errorf("Fabric profile for %s/%s has no libraries", hot.Minecraft, hot.Version)
	}
	files := make([]File, 0, len(profile.Libraries)+1)
	for _, lib := range profile.Libraries {
		if lib.Name == "" {
			return SeedDescriptor{}, fmt.Errorf("Fabric profile library has an empty name")
		}
		coord, err := parseMavenCoordinate(lib.Name)
		if err != nil {
			return SeedDescriptor{}, fmt.Errorf("Fabric profile library %q: %w", lib.Name, err)
		}
		// Fabric profile entries name a Maven repository base rather than a
		// complete artifact URL; the artifact path always comes from the
		// coordinate.
		repositoryBase := lib.URL
		if repositoryBase == "" {
			repositoryBase = opts.FabricMavenBase
		}
		rawURL, err := mavenURL(repositoryBase, coord, coord.Classifier)
		if err != nil {
			return SeedDescriptor{}, fmt.Errorf("Fabric profile library %q: %w", lib.Name, err)
		}
		facts := ContentFacts{SHA1: lib.SHA1, SHA256: lib.SHA256}
		if lib.Size != nil {
			facts.Size = *lib.Size
			facts.SizeKnown = true
		}
		if stamp, ok := input.Facts[lib.Name]; ok {
			facts, err = mergeFacts(facts, stamp)
			if err != nil {
				return SeedDescriptor{}, fmt.Errorf("Fabric profile library %q facts: %w", lib.Name, err)
			}
		}
		file, err := makeFile(rawURL, facts)
		if err != nil {
			return SeedDescriptor{}, fmt.Errorf("Fabric profile library %q: %w", lib.Name, err)
		}
		files = append(files, file)
	}

	profileFile, err := makeFile(hot.ProfileURL, factsFromBytes(input.ProfileJSON))
	if err != nil {
		return SeedDescriptor{}, fmt.Errorf("Fabric profile JSON: %w", err)
	}
	files = append(files, profileFile)
	files, err = canonicalFiles(files)
	if err != nil {
		return SeedDescriptor{}, fmt.Errorf("Fabric closure for %s/%s: %w", hot.Minecraft, hot.Version, err)
	}
	sources, err := makeSources([]Source{
		{Kind: SourceKindFabricGameVersions, URL: hot.GameVersionsURL},
		{Kind: SourceKindFabricLoaders, URL: hot.LoaderListURL},
		{Kind: SourceKindFabricProfile, URL: hot.ProfileURL},
	})
	if err != nil {
		return SeedDescriptor{}, fmt.Errorf("Fabric sources: %w", err)
	}

	return SeedDescriptor{
		Namespace:   NamespaceFabric,
		Name:        "fabric-" + hot.Minecraft + "-" + hot.Version,
		Loader:      LoaderFabric,
		Minecraft:   hot.Minecraft,
		Version:     hot.Version,
		VersionKind: VersionKindStable,
		PieceLength: DefaultPieceLength,
		Files:       files,
		Sources:     sources,
	}, nil
}
