package modloader

import "fmt"

// ForgeSeedInput is everything needed to build one Forge seed.
type ForgeSeedInput struct {
	Hot       ForgeHot
	Installer []byte
}

// BuildForgeSeed builds the deterministic descriptor for one Forge installer.
func BuildForgeSeed(input ForgeSeedInput, opts Options) (SeedDescriptor, error) {
	opts = opts.withDefaults()
	hot := input.Hot
	if hot.Minecraft == "" || hot.Version == "" {
		return SeedDescriptor{}, fmt.Errorf("Forge hot line is missing Minecraft or loader version")
	}
	if hot.InstallerURL == "" {
		return SeedDescriptor{}, fmt.Errorf("Forge installer URL is empty")
	}
	promotionsURL := hot.PromotionsURL
	if promotionsURL == "" {
		promotionsURL = opts.ForgePromotionsURL
	}
	metadataURL := hot.MavenMetadataURL
	if metadataURL == "" {
		u, err := joinURL(opts.ForgeMavenBase, "net", "minecraftforge", "forge", "maven-metadata.xml")
		if err != nil {
			return SeedDescriptor{}, err
		}
		metadataURL = u
	}
	return buildInstallerSeed(
		LoaderForge,
		hot.Minecraft,
		hot.Version,
		hot.VersionKind,
		hot.InstallerURL,
		input.Installer,
		[]Source{
			{Kind: SourceKindForgePromotions, URL: promotionsURL},
			{Kind: SourceKindForgeMavenMetadata, URL: metadataURL},
			{Kind: SourceKindForgeInstaller, URL: hot.InstallerURL},
		},
		opts,
	)
}
