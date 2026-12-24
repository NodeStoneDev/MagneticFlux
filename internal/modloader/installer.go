package modloader

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"
)

const maxManifestBytes = 16 << 20

type installerArtifact struct {
	Path   string `json:"path"`
	URL    string `json:"url"`
	SHA1   string `json:"sha1"`
	SHA256 string `json:"sha256"`
	Size   *int64 `json:"size"`
}

type installerDownloads struct {
	Artifact    *installerArtifact           `json:"artifact"`
	Classifiers map[string]installerArtifact `json:"classifiers"`
}

type installerRule struct {
	Action string `json:"action"`
	OS     *struct {
		Name string `json:"name"`
	} `json:"os"`
}

type installerLibrary struct {
	Name      string              `json:"name"`
	URL       string              `json:"url"`
	SHA1      string              `json:"sha1"`
	SHA256    string              `json:"sha256"`
	Checksums []string            `json:"checksums"`
	Natives   map[string]string   `json:"natives"`
	Rules     []installerRule     `json:"rules"`
	Downloads *installerDownloads `json:"downloads"`
}

type installerVersionInfo struct {
	ID        string             `json:"id"`
	Libraries []installerLibrary `json:"libraries"`
}

type installerInstall struct {
	Path      string `json:"path"`
	FilePath  string `json:"filePath"`
	Version   string `json:"version"`
	Minecraft string `json:"minecraft"`
}

type installerProfile struct {
	Minecraft   string                `json:"minecraft"`
	Version     string                `json:"version"`
	JSON        string                `json:"json"`
	Libraries   []installerLibrary    `json:"libraries"`
	VersionInfo *installerVersionInfo `json:"versionInfo"`
	Install     *installerInstall     `json:"install"`
}

type installerVersionJSON struct {
	ID           string             `json:"id"`
	InheritsFrom string             `json:"inheritsFrom"`
	Libraries    []installerLibrary `json:"libraries"`
}

type installerManifests struct {
	Profile *installerProfile
	Version *installerVersionJSON
}

func cleanZipName(name string) string {
	name = strings.TrimPrefix(name, "/")
	for strings.HasPrefix(name, "./") {
		name = strings.TrimPrefix(name, "./")
	}
	return name
}

func readZipEntry(file *zip.File, limit int64) ([]byte, error) {
	rc, err := file.Open()
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", file.Name, err)
	}
	defer rc.Close()
	data, err := io.ReadAll(io.LimitReader(rc, limit+1))
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", file.Name, err)
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("%s exceeds %d bytes", file.Name, limit)
	}
	return data, nil
}

func readInstallerManifests(data []byte) (*installerManifests, map[string]bool, error) {
	if len(data) == 0 {
		return nil, nil, fmt.Errorf("installer is empty")
	}
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil, nil, fmt.Errorf("open installer zip: %w", err)
	}
	entries := make(map[string]*zip.File, len(zr.File))
	duplicates := make(map[string]bool)
	names := make(map[string]bool, len(zr.File))
	for _, f := range zr.File {
		name := cleanZipName(f.Name)
		names[name] = true
		if _, ok := entries[name]; ok {
			duplicates[name] = true
		} else {
			entries[name] = f
		}
	}
	profileFile, ok := entries["install_profile.json"]
	if !ok {
		return nil, nil, fmt.Errorf("installer has no install_profile.json")
	}
	if duplicates["install_profile.json"] {
		return nil, nil, fmt.Errorf("installer has duplicate install_profile.json entries")
	}
	profileData, err := readZipEntry(profileFile, maxManifestBytes)
	if err != nil {
		return nil, nil, err
	}
	var profile installerProfile
	if err := json.Unmarshal(profileData, &profile); err != nil {
		return nil, nil, fmt.Errorf("decode install_profile.json: %w", err)
	}
	manifests := &installerManifests{Profile: &profile}

	versionEntry := ""
	switch {
	case profile.JSON != "":
		versionEntry = cleanZipName(profile.JSON)
		if versionEntry == "" {
			return nil, nil, fmt.Errorf("install_profile.json has an empty json path")
		}
	case entries["version.json"] != nil:
		versionEntry = "version.json"
	}
	if versionEntry != "" {
		versionFile, ok := entries[versionEntry]
		if !ok {
			return nil, nil, fmt.Errorf("installer references missing version manifest %q", versionEntry)
		}
		if duplicates[versionEntry] {
			return nil, nil, fmt.Errorf("installer has duplicate %q entries", versionEntry)
		}
		versionData, err := readZipEntry(versionFile, maxManifestBytes)
		if err != nil {
			return nil, nil, err
		}
		var version installerVersionJSON
		if err := json.Unmarshal(versionData, &version); err != nil {
			return nil, nil, fmt.Errorf("decode %s: %w", versionEntry, err)
		}
		manifests.Version = &version
	}
	return manifests, names, nil
}

// buildInstallerSeed builds a Forge or NeoForge seed from an installer and
// its parsed manifests. The installer itself is part of the closure.
func buildInstallerSeed(loader Loader, minecraft, version, versionKind, installerURL string, installer []byte, sources []Source, opts Options) (SeedDescriptor, error) {
	opts = opts.withDefaults()
	var (
		namespace string
		prefix    string
		allowed   map[string]bool
	)
	switch loader {
	case LoaderForge:
		namespace, prefix = NamespaceForge, "forge-"
		allowed = map[string]bool{VersionKindRecommended: true, VersionKindLatest: true}
	case LoaderNeoForge:
		namespace, prefix = NamespaceNeoForge, "neoforge-"
		allowed = map[string]bool{VersionKindStable: true, VersionKindBeta: true}
	default:
		return SeedDescriptor{}, fmt.Errorf("unsupported installer loader %q", loader)
	}
	if minecraft == "" || version == "" {
		return SeedDescriptor{}, fmt.Errorf("%s hot line is missing Minecraft or loader version", loader)
	}
	if err := safeSegment(minecraft); err != nil {
		return SeedDescriptor{}, fmt.Errorf("%s Minecraft version %q: %w", loader, minecraft, err)
	}
	if err := safeSegment(version); err != nil {
		return SeedDescriptor{}, fmt.Errorf("%s loader version %q: %w", loader, version, err)
	}
	if !allowed[versionKind] {
		return SeedDescriptor{}, fmt.Errorf("%s version kind %q is not allowed", loader, versionKind)
	}
	if installerURL == "" {
		return SeedDescriptor{}, fmt.Errorf("%s installer URL is empty", loader)
	}
	if len(installer) == 0 {
		return SeedDescriptor{}, fmt.Errorf("%s installer body is empty", loader)
	}
	manifests, names, err := readInstallerManifests(installer)
	if err != nil {
		return SeedDescriptor{}, fmt.Errorf("%s installer: %w", loader, err)
	}
	profile := manifests.Profile
	if profile.Minecraft != "" && profile.Minecraft != minecraft {
		return SeedDescriptor{}, fmt.Errorf("%s installer minecraft %q does not match hot line %q", loader, profile.Minecraft, minecraft)
	}
	if profile.Install != nil {
		if profile.Install.Minecraft != "" && profile.Install.Minecraft != minecraft {
			return SeedDescriptor{}, fmt.Errorf("%s installer minecraft %q does not match hot line %q", loader, profile.Install.Minecraft, minecraft)
		}
		if profile.Install.FilePath != "" {
			embedded := cleanZipName(profile.Install.FilePath)
			if !names[embedded] {
				return SeedDescriptor{}, fmt.Errorf("%s installer declares embedded artifact %q, but it is absent from the archive", loader, profile.Install.FilePath)
			}
		}
	}
	if manifests.Version != nil && manifests.Version.InheritsFrom != "" && manifests.Version.InheritsFrom != minecraft {
		return SeedDescriptor{}, fmt.Errorf("%s version.json inheritsFrom %q does not match hot line %q", loader, manifests.Version.InheritsFrom, minecraft)
	}
	identity := make([]string, 0, 5)
	if profile.Version != "" {
		identity = append(identity, profile.Version)
	}
	if profile.Install != nil && profile.Install.Version != "" {
		identity = append(identity, profile.Install.Version)
	}
	if profile.VersionInfo != nil && profile.VersionInfo.ID != "" {
		identity = append(identity, profile.VersionInfo.ID)
	}
	if manifests.Version != nil && manifests.Version.ID != "" {
		identity = append(identity, manifests.Version.ID)
	}
	if len(identity) > 0 {
		found := false
		for _, id := range identity {
			if strings.Contains(id, version) {
				found = true
				break
			}
		}
		if !found {
			return SeedDescriptor{}, fmt.Errorf("%s installer version identity %v does not contain hot line version %q", loader, identity, version)
		}
	}

	installerFile, err := makeFile(installerURL, factsFromBytes(installer))
	if err != nil {
		return SeedDescriptor{}, fmt.Errorf("%s installer URL: %w", loader, err)
	}
	files := make([]File, 0, 64)
	files = append(files, installerFile)

	legacySkip := ""
	if profile.Install != nil && profile.Install.Path != "" && profile.Install.FilePath != "" {
		legacySkip = profile.Install.Path
	}
	libraryEntries := 0
	addLibraries := func(libs []installerLibrary) error {
		for i := range libs {
			libraryEntries++
			updated, err := addInstallerLibrary(files, &libs[i], opts, legacySkip)
			if err != nil {
				return err
			}
			files = updated
		}
		return nil
	}
	if manifests.Version != nil {
		if err := addLibraries(manifests.Version.Libraries); err != nil {
			return SeedDescriptor{}, fmt.Errorf("%s version.json: %w", loader, err)
		}
	}
	if profile.VersionInfo != nil {
		if err := addLibraries(profile.VersionInfo.Libraries); err != nil {
			return SeedDescriptor{}, fmt.Errorf("%s versionInfo: %w", loader, err)
		}
	}
	if err := addLibraries(profile.Libraries); err != nil {
		return SeedDescriptor{}, fmt.Errorf("%s install_profile.json: %w", loader, err)
	}
	if libraryEntries == 0 {
		return SeedDescriptor{}, fmt.Errorf("%s installer manifests list no libraries", loader)
	}
	files, err = canonicalFiles(files)
	if err != nil {
		return SeedDescriptor{}, fmt.Errorf("%s closure for %s/%s: %w", loader, minecraft, version, err)
	}
	sources, err = makeSources(sources)
	if err != nil {
		return SeedDescriptor{}, fmt.Errorf("%s sources: %w", loader, err)
	}
	return SeedDescriptor{
		Namespace:   namespace,
		Name:        prefix + minecraft + "-" + version,
		Loader:      loader,
		Minecraft:   minecraft,
		Version:     version,
		VersionKind: versionKind,
		PieceLength: DefaultPieceLength,
		Files:       files,
		Sources:     sources,
	}, nil
}

func addInstallerLibrary(files []File, lib *installerLibrary, opts Options, legacySkip string) ([]File, error) {
	context := lib.Name
	if context == "" {
		context = "<unnamed library>"
	}
	if lib.Downloads != nil {
		hasArtifact := lib.Downloads.Artifact != nil
		if !hasArtifact && len(lib.Downloads.Classifiers) == 0 {
			return nil, fmt.Errorf("library %s has downloads but no artifact or classifiers", context)
		}
		if hasArtifact {
			art := lib.Downloads.Artifact
			if art.URL == "" {
				// Local-generated artifacts have no downloadable URL and are
				// excluded from the closure.
			} else {
				f, err := artifactFile(art)
				if err != nil {
					return nil, fmt.Errorf("library %s artifact: %w", context, err)
				}
				files = append(files, f)
			}
		}
		classifiers := make([]string, 0, len(lib.Downloads.Classifiers))
		for classifier := range lib.Downloads.Classifiers {
			classifiers = append(classifiers, classifier)
		}
		sort.Strings(classifiers)
		for _, classifier := range classifiers {
			art := lib.Downloads.Classifiers[classifier]
			if art.URL == "" {
				return nil, fmt.Errorf("library %s classifier %q has an empty URL", context, classifier)
			}
			f, err := artifactFile(&art)
			if err != nil {
				return nil, fmt.Errorf("library %s classifier %q: %w", context, classifier, err)
			}
			files = append(files, f)
		}
		return files, nil
	}

	if lib.Name == "" {
		return nil, fmt.Errorf("library has neither downloads nor a Maven name")
	}
	if legacySkip != "" && lib.Name == legacySkip {
		return files, nil
	}
	coord, err := parseMavenCoordinate(lib.Name)
	if err != nil {
		return nil, fmt.Errorf("library %s: %w", lib.Name, err)
	}
	base := lib.URL
	if base == "" {
		base = opts.MinecraftLibrariesBase
	}
	if len(lib.Natives) != 0 {
		allowedOS, restricted := nativesAllowedOS(lib.Rules)
		seen := make(map[string]bool, len(lib.Natives))
		classifiers := make([]string, 0, len(lib.Natives))
		for osName, classifier := range lib.Natives {
			if restricted {
				if _, ok := allowedOS[osName]; !ok {
					continue
				}
			}
			if classifier == "" {
				return nil, fmt.Errorf("library %s has an empty natives classifier", lib.Name)
			}
			if !seen[classifier] {
				seen[classifier] = true
				classifiers = append(classifiers, classifier)
			}
		}
		if len(classifiers) == 0 {
			return nil, fmt.Errorf("library %s: rules leave no natives classifier", lib.Name)
		}
		sort.Strings(classifiers)
		for _, classifier := range classifiers {
			url, err := mavenURL(base, coord, classifier)
			if err != nil {
				return nil, fmt.Errorf("library %s natives classifier %q: %w", lib.Name, classifier, err)
			}
			f, err := makeFile(url, ContentFacts{})
			if err != nil {
				return nil, fmt.Errorf("library %s natives classifier %q: %w", lib.Name, classifier, err)
			}
			files = append(files, f)
		}
		return files, nil
	}
	sha1Value, err := legacyLibrarySHA1(lib)
	if err != nil {
		return nil, fmt.Errorf("library %s: %w", lib.Name, err)
	}
	url, err := mavenURL(base, coord, coord.Classifier)
	if err != nil {
		return nil, fmt.Errorf("library %s: %w", lib.Name, err)
	}
	f, err := makeFile(url, ContentFacts{SHA1: sha1Value})
	if err != nil {
		return nil, fmt.Errorf("library %s: %w", lib.Name, err)
	}
	files = append(files, f)
	return files, nil
}

// nativesAllowedOS reports whether a legacy library's rules are an allow-only
// OS restriction. In that case only natives classifiers for the named OSes are
// part of the closure; other rules keep every classifier.
func nativesAllowedOS(rules []installerRule) (map[string]bool, bool) {
	if len(rules) == 0 {
		return nil, false
	}
	allowed := make(map[string]bool)
	for _, rule := range rules {
		if rule.Action != "allow" {
			return nil, false
		}
		if rule.OS == nil || rule.OS.Name == "" {
			return nil, false
		}
		allowed[rule.OS.Name] = true
	}
	if len(allowed) == 0 {
		return nil, false
	}
	return allowed, true
}

func artifactFile(art *installerArtifact) (File, error) {
	facts := ContentFacts{SHA1: art.SHA1, SHA256: art.SHA256}
	if art.Size != nil {
		facts.Size = *art.Size
		facts.SizeKnown = true
	}
	return makeFile(art.URL, facts)
}

func legacyLibrarySHA1(lib *installerLibrary) (string, error) {
	if lib.SHA1 != "" {
		return normalizeHash("sha1", lib.SHA1, 40)
	}
	for _, sum := range lib.Checksums {
		if len(sum) != 40 {
			continue
		}
		if h, err := normalizeHash("sha1", sum, 40); err == nil {
			return h, nil
		}
	}
	return "", nil
}
