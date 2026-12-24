package modloader

const (
	// NamespaceFabric is the Fabric mod-loader seed namespace.
	NamespaceFabric = "modloader_fabric"
	// NamespaceForge is the Forge mod-loader seed namespace.
	NamespaceForge = "modloader_forge"
	// NamespaceNeoForge is the NeoForge mod-loader seed namespace.
	NamespaceNeoForge = "modloader_neoforge"

	// DefaultPieceLength is the fixed piece length for mod-loader seeds.
	DefaultPieceLength = 65536
)

// Loader identifies the mod loader within a seed descriptor.
type Loader string

const (
	LoaderFabric   Loader = "fabric"
	LoaderForge    Loader = "forge"
	LoaderNeoForge Loader = "neoforge"
)

// VersionKind values carried by a seed descriptor and hot-line candidates.
const (
	VersionKindStable      = "stable"
	VersionKindRecommended = "recommended"
	VersionKindLatest      = "latest"
	VersionKindBeta        = "beta"
)

// Provenance source kinds. A Source pairs one of these with the URL from which
// the corresponding upstream document or artifact came.
const (
	SourceKindFabricGameVersions    = "fabric_game_versions"
	SourceKindFabricLoaders         = "fabric_loaders"
	SourceKindFabricProfile         = "fabric_profile"
	SourceKindForgePromotions       = "forge_promotions"
	SourceKindForgeMavenMetadata    = "forge_maven_metadata"
	SourceKindForgeInstaller        = "forge_installer"
	SourceKindNeoForgeMavenMetadata = "neoforge_maven_metadata"
	SourceKindNeoForgeInstaller     = "neoforge_installer"
)

// File is one file in a seed's closure.
//
// Path is the normalized NCP file tree path, starting with the URL authority
// (for example "maven.fabricmc.net", "net", "fabricmc", ...). SizeKnown is
// false when the upstream metadata gave no length; SHA1 and SHA256 are empty
// when the upstream metadata gave no digest. Size is meaningful only when
// SizeKnown is true.
type File struct {
	Path      []string
	URL       string
	Size      int64
	SizeKnown bool
	SHA1      string
	SHA256    string
}

// Source records an upstream URL used to build a seed.
type Source struct {
	Kind string
	URL  string
}

// SeedDescriptor is the complete, deterministic input for one packed seed.
type SeedDescriptor struct {
	Namespace   string
	Name        string
	Loader      Loader
	Minecraft   string
	Version     string
	VersionKind string
	PieceLength int
	Files       []File
	Sources     []Source
}

// ContentFacts are the facts known about a file's content. Missing facts are
// represented by SizeKnown=false and empty hash strings.
type ContentFacts struct {
	Size      int64
	SizeKnown bool
	SHA1      string
	SHA256    string
}

// Default upstream endpoints. Mirror and test deployments override the
// corresponding Options fields; the official URLs remain the provenance of a
// descriptor built from Options defaults.
const (
	DefaultFabricMetaBase         = "https://meta.fabricmc.net"
	DefaultFabricMavenBase        = "https://maven.fabricmc.net/"
	DefaultForgePromotionsURL     = "https://files.minecraftforge.net/net/minecraftforge/forge/promotions_slim.json"
	DefaultForgeMavenBase         = "https://maven.minecraftforge.net/"
	DefaultNeoForgeMavenBase      = "https://maven.neoforged.net/releases/"
	DefaultMinecraftLibrariesBase = "https://libraries.minecraft.net/"
)

// Options are the upstream base URLs used by selectors and builders. Empty
// fields fall back to the corresponding Default* constant.
type Options struct {
	FabricMetaBase         string
	FabricMavenBase        string
	ForgePromotionsURL     string
	ForgeMavenBase         string
	NeoForgeMavenBase      string
	MinecraftLibrariesBase string
}

// DefaultOptions returns Options populated with the official upstream URLs.
func DefaultOptions() Options {
	return Options{
		FabricMetaBase:         DefaultFabricMetaBase,
		FabricMavenBase:        DefaultFabricMavenBase,
		ForgePromotionsURL:     DefaultForgePromotionsURL,
		ForgeMavenBase:         DefaultForgeMavenBase,
		NeoForgeMavenBase:      DefaultNeoForgeMavenBase,
		MinecraftLibrariesBase: DefaultMinecraftLibrariesBase,
	}
}

func (o Options) withDefaults() Options {
	d := DefaultOptions()
	if o.FabricMetaBase == "" {
		o.FabricMetaBase = d.FabricMetaBase
	}
	if o.FabricMavenBase == "" {
		o.FabricMavenBase = d.FabricMavenBase
	}
	if o.ForgePromotionsURL == "" {
		o.ForgePromotionsURL = d.ForgePromotionsURL
	}
	if o.ForgeMavenBase == "" {
		o.ForgeMavenBase = d.ForgeMavenBase
	}
	if o.NeoForgeMavenBase == "" {
		o.NeoForgeMavenBase = d.NeoForgeMavenBase
	}
	if o.MinecraftLibrariesBase == "" {
		o.MinecraftLibrariesBase = d.MinecraftLibrariesBase
	}
	return o
}
