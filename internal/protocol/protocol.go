package protocol

import (
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
)

// RawFileArtifact represents a top-level standalone file (such as `version_manifest_v2.json`)
// that a client fetches as a whole and never needs anything inside of.
//
// Under v0.10 such a file is delivered by `delivery.integrated` with `type: "raw_file"`; under
// v0.11 it becomes an `assets.direct_file` entry (the container itself decides the payload type,
// so no `type` field is emitted).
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
	// WebSeedMirrors is the host -> mount table published as `web_seed_mirrors` by v0.12.
	// Older protocol versions ignore it. The host keys are the first-level file-tree
	// directories; each mount replaces a URL prefix (`from`) with WebSeed base URLs (`to`).
	WebSeedMirrors map[string][]WebSeedMirror
}

// WebSeedMirror is one `web_seed_mirrors[host]` mount record. From is optional and defaults to
// the empty string; To is required (but may be empty); Note is optional.
type WebSeedMirror struct {
	From string   `json:"from,omitempty"`
	To   []string `json:"to"`
	Note string   `json:"note,omitempty"`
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

// SideObject is a bucket object that is published next to the manifest, addressed by the hash of
// its own bytes rather than by the revision: an entry index document (>= v0.11), for example.
//
// Publishing these content-addressed objects is what keeps `latest.json` small and lets a CDN and
// the client cache them across revisions: an unchanged index keeps its SHA-256, so its object is
// already in the bucket and already in every client's cache.
type SideObject struct {
	// RelativePath is the object key inside the bucket, e.g. "assets/nsci/<sha>.json".
	RelativePath string
	// SHA256Hex is the lowercase hex SHA-256 of Content, i.e. the name of the object.
	SHA256Hex string
	Content   []byte
	// ContentType is the media type used for the upload.
	ContentType string
}

// VersionBuilder defines the modular interface for an NCP protocol version (e.g. /v010, /v011).
type VersionBuilder interface {
	// VersionDir returns the URL/directory prefix for this protocol version (e.g. "v011").
	VersionDir() string

	// FileType returns the NSCL filetype header (e.g. "nscl/v0.11").
	FileType() string

	// NSCLRelativePath returns the relative path within the bucket for latest.json,
	// e.g. "v011/minecraft/latest.json".
	//
	// This object and its matching `.minisig` are the only per-(protocol, namespace) objects.
	// Torrents, entry index documents and standalone files are shared across namespaces and
	// protocol versions and live under SharedAssetsPrefix (see TorrentObjectPath).
	NSCLRelativePath(namespace string) string

	// SideObjects returns the content-addressed objects this protocol version publishes next to
	// the manifest. The publisher uploads every one of them BEFORE latest.json, so a client that
	// reads the new manifest can always resolve the pointers it contains. v0.10 has none.
	SideObjects(ctx *BuildContext) ([]SideObject, error)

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
