package modloader

import "fmt"

// NeoForgeSeedInput is everything needed to build one NeoForge seed.
type NeoForgeSeedInput struct {
	Hot       NeoForgeHot
	Installer []byte
}

// BuildNeoForgeSeed builds the deterministic descriptor for one NeoForge
// installer.
func BuildNeoForgeSeed(input NeoForgeSeedInput, opts Options) (SeedDescriptor, error) {
	opts = opts.withDefaults()
	hot := input.Hot
	if hot.Minecraft == "" || hot.Version == "" {
		return SeedDescriptor{}, fmt.Errorf("NeoForge hot line is missing Minecraft or loader version")
	}
	if err := safeSegment(hot.Version); err != nil {
		return SeedDescriptor{}, fmt.Errorf("NeoForge version %q: %w", hot.Version, err)
	}
	installerURL := hot.InstallerURL
	if installerURL == "" {
		u, err := joinURL(opts.NeoForgeMavenBase, "net", "neoforged", "neoforge", hot.Version, "neoforge-"+hot.Version+"-installer.jar")
		if err != nil {
			return SeedDescriptor{}, err
		}
		installerURL = u
	}
	metadataURL := hot.MavenMetadataURL
	if metadataURL == "" {
		u, err := joinURL(opts.NeoForgeMavenBase, "net", "neoforged", "neoforge", "maven-metadata.xml")
		if err != nil {
			return SeedDescriptor{}, err
		}
		metadataURL = u
	}
	return buildInstallerSeed(
		LoaderNeoForge,
		hot.Minecraft,
		hot.Version,
		hot.VersionKind,
		installerURL,
		input.Installer,
		[]Source{
			{Kind: SourceKindNeoForgeMavenMetadata, URL: metadataURL},
			{Kind: SourceKindNeoForgeInstaller, URL: installerURL},
		},
		opts,
	)
}
