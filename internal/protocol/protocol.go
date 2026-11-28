package protocol

import (
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
)

// RawFileArtifact represents a top-level standalone file (such as `version_manifest_v2.json`)
// delivered via `delivery.integrated` with `type: "raw_file"`.
type RawFileArtifact struct {
	NormalizedURL string
	SHA256Hex     string
	Content       []byte
}

// TorrentArtifact represents a packed BitTorrent v2 major-version torrent (`minecraft-<major>-full`).
type TorrentArtifact struct {
	Major        string   // e.g. "1.21"
	Name         string   // e.g. "minecraft-1.21-full"
	InfoHashV2   string   // 64-char lowercase hex BT v2 infohash
	TorrentBytes []byte   // Raw .torrent content
	EntryURLs    []string // Official URLs of <version>.json and <asset_index>.json included in this torrent
}

// BuildContext holds the canonical build state from a poll/pack cycle, independent of protocol version or target bucket.
type BuildContext struct {
	Namespace     string
	Revision      int64
	GeneratedBy   string
	GenerateDate  time.Time
	RawFiles      []RawFileArtifact
	MajorTorrents []TorrentArtifact
}

// BucketDeliveryOptions captures bucket-specific URL and delivery parameters.
// Because different buckets have different public base URLs (or inline policies),
// each bucket receives a uniquely rendered NSCL (`latest.json`) and its own Minisign signature.
type BucketDeliveryOptions struct {
	BucketName    string
	PublicBaseURL string   // e.g. "https://cdn-hk.example.com"
	ObjectPrefix  string   // key prefix inside the bucket, mirrored in delivery.url
	Trackers      []string // Tracker announce URLs for magnet links
	InlineTorrent bool     // Whether to also include base64 torrent payload in delivery.integrated
}

// VersionBuilder defines the modular interface for an NCP protocol version (e.g. /v010).
type VersionBuilder interface {
	// VersionDir returns the URL/directory prefix for this protocol version (e.g. "v010").
	VersionDir() string

	// FileType returns the NSCL filetype header (e.g. "nscl/v0.10", "nscl/v0.11").
	FileType() string

	// TorrentRelativePath returns the relative path within the bucket where a torrent should be stored,
	// e.g. "v010/minecraft/torrents/<torrenthash>.torrent".
	TorrentRelativePath(namespace, infoHashV2 string) string

	// NSCLRelativePath returns the relative path within the bucket for latest.json,
	// e.g. "v010/minecraft/latest.json".
	NSCLRelativePath(namespace string) string

	// BuildNSCL renders the bucket-specific `latest.json` bytes for this protocol version.
	BuildNSCL(ctx *BuildContext, bucketOpts BucketDeliveryOptions) ([]byte, error)
}

var (
	regMu    sync.RWMutex
	registry = make(map[string]VersionBuilder)
)

// Register registers a modular protocol VersionBuilder (e.g. "v010").
func Register(b VersionBuilder) {
	regMu.Lock()
	defer regMu.Unlock()
	registry[strings.ToLower(strings.TrimSpace(b.VersionDir()))] = b
}

// Get retrieves a registered VersionBuilder by its version directory name (e.g. "v010").
func Get(versionDir string) (VersionBuilder, error) {
	regMu.RLock()
	defer regMu.RUnlock()
	key := strings.ToLower(strings.Trim(strings.TrimSpace(versionDir), "/"))
	b, ok := registry[key]
	if !ok {
		return nil, fmt.Errorf("unknown NCP protocol version %q (registered: %v)", versionDir, RegisteredVersions())
	}
	return b, nil
}

// RegisteredVersions returns a sorted list of all registered NCP protocol version keys.
func RegisteredVersions() []string {
	regMu.RLock()
	defer regMu.RUnlock()
	keys := make([]string, 0, len(registry))
	for k := range registry {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
