package config

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/NodeStoneDev/magneticflux/internal/packer"
)

type Config struct {
	Server    ServerConfig    `json:"server"`
	Storage   StorageConfig   `json:"storage"`
	Protocols ProtocolsConfig `json:"protocols"`
	Mojang    MojangConfig    `json:"mojang"`
	Packer    PackerConfig    `json:"packer"`
	Minisign  MinisignConfig  `json:"minisign"`
	Buckets   []BucketConfig  `json:"buckets"`
}

type ServerConfig struct {
	WorkerID     string `json:"worker_id"`
	Namespace    string `json:"namespace"`
	PollInterval string `json:"poll_interval"` // e.g. "10m", "30s"
	HTTPListen   string `json:"http_listen"`   // e.g. ":8080", empty to disable built-in HTTP server
	HTTPServeDir string `json:"http_serve_dir"`
}

func (s ServerConfig) ParsedPollInterval() time.Duration {
	d, err := time.ParseDuration(s.PollInterval)
	if err != nil || d <= 0 {
		return 10 * time.Minute
	}
	return d
}

type StorageConfig struct {
	CacheDir  string `json:"cache_dir"`  // Permanent storage for downloaded upstream files: <cache_dir>/files/<host>/<path>
	StateFile string `json:"state_file"` // JSON state file tracking revision, packed major groups, and file Merkle cache
}

type ProtocolsConfig struct {
	Enabled []string `json:"enabled"` // e.g. ["v010"]
}

type MojangConfig struct {
	ManifestURL    string          `json:"manifest_url"`
	Concurrency    int             `json:"concurrency"`
	RequestTimeout string          `json:"request_timeout"`
	MaxFilesPerVer int             `json:"max_files_per_version"` // Optional cap for testing (0 = unlimited, downloads all libraries + assets)
	Whitelist      WhitelistConfig `json:"whitelist"`
}

type WhitelistConfig struct {
	AllowTypes          []string `json:"allow_types"`            // e.g. ["release"] or ["release", "snapshot"]
	MajorVersions       []string `json:"major_versions"`         // e.g. ["1.20", "1.21"] -> packs into minecraft-1.20-full, minecraft-1.21-full
	ExactVersions       []string `json:"exact_versions"`         // e.g. ["1.21.4"] -> only pack these exact version IDs
	MaxMajorGroups      int      `json:"max_major_groups"`       // 0 = no limit, >0 = max number of major groups to pack
	MaxVersionsPerMajor int      `json:"max_versions_per_major"` // 0 = all matching versions in major group, >0 = newest N versions per major group
}

type PackerConfig struct {
	PieceLength int                 `json:"piece_length"` // Power of 2 >= 16384 (default 16384; configurable e.g. 65536, 262144)
	CreatedBy   string              `json:"created_by"`
	NSSchemes   []string            `json:"ns_schemes"`
	NSMirrors   map[string][]string `json:"ns_mirrors"`
	Trackers    []string            `json:"trackers"`
	WebSeedURLs []string            `json:"webseed_urls"` // Optional top-level url-list
}

type MinisignConfig struct {
	PrivateKeyPath string `json:"private_key_path"`
	AutoGenerate   bool   `json:"auto_generate"` // Automatically generate a keypair on first startup if private_key_path does not exist
}

type BucketConfig struct {
	Name          string   `json:"name"`
	Type          string   `json:"type"` // "local" or "s3"
	Enabled       bool     `json:"enabled"`
	PublicBaseURL string   `json:"public_base_url"` // Bucket-specific public HTTP prefix, e.g. "https://cdn-a.example.com"
	Trackers      []string `json:"trackers"`        // Optional bucket-specific tracker override
	InlineTorrent bool     `json:"inline_torrent"`  // Optional: also embed torrent in delivery.integrated

	// For Type == "local" (HTTP delivery via output directory)
	LocalDir string `json:"local_dir"`

	// For Type == "s3" (AWS S3 / Cloudflare R2 / Aliyun OSS / Tencent COS / MinIO)
	Endpoint       string `json:"endpoint"`
	Region         string `json:"region"`
	Bucket         string `json:"bucket"`
	Prefix         string `json:"prefix"`
	AccessKey      string `json:"access_key"`
	SecretKey      string `json:"secret_key"`
	AccessKeyEnv   string `json:"access_key_env"`
	SecretKeyEnv   string `json:"secret_key_env"`
	ForcePathStyle bool   `json:"force_path_style"`
}

func (b BucketConfig) ResolvedAccessKey() string {
	if b.AccessKeyEnv != "" {
		if v := os.Getenv(b.AccessKeyEnv); v != "" {
			return v
		}
	}
	return b.AccessKey
}

func (b BucketConfig) ResolvedSecretKey() string {
	if b.SecretKeyEnv != "" {
		if v := os.Getenv(b.SecretKeyEnv); v != "" {
			return v
		}
	}
	return b.SecretKey
}

// DefaultConfig returns a production-ready default configuration.
func DefaultConfig() *Config {
	return &Config{
		Server: ServerConfig{
			WorkerID:     "compass-worker-hk-01",
			Namespace:    "minecraft",
			PollInterval: "10m",
			HTTPListen:   ":8080",
			HTTPServeDir: "./data/output/local-http",
		},
		Storage: StorageConfig{
			CacheDir:  "./data/cache",
			StateFile: "./data/state.json",
		},
		Protocols: ProtocolsConfig{
			Enabled: []string{"v010"},
		},
		Mojang: MojangConfig{
			ManifestURL:    "https://piston-meta.mojang.com/mc/game/version_manifest_v2.json",
			Concurrency:    16,
			RequestTimeout: "60s",
			MaxFilesPerVer: 0,
			Whitelist: WhitelistConfig{
				AllowTypes:          []string{"release"},
				MajorVersions:       []string{"1.21"},
				ExactVersions:       []string{},
				MaxMajorGroups:      2,
				MaxVersionsPerMajor: 2,
			},
		},
		Packer: PackerConfig{
			PieceLength: 16384,
			CreatedBy:   "NodeStone Packer v2",
			NSSchemes:   []string{"https://"},
			NSMirrors: map[string][]string{
				"libraries.minecraft.net":          {"https://bmclapi2.bangbang93.com/maven"},
				"piston-data.mojang.com":           {"https://bmclapi2.bangbang93.com"},
				"piston-meta.mojang.com":           {"https://bmclapi2.bangbang93.com"},
				"resources.download.minecraft.net": {"https://bmclapi2.bangbang93.com/assets"},
			},
			Trackers: []string{
				"https://tracker.nodestone.io/announce",
			},
		},
		Minisign: MinisignConfig{
			PrivateKeyPath: "./data/keys/minisign.key",
			AutoGenerate:   true,
		},
		Buckets: []BucketConfig{
			{
				Name:          "local-http",
				Type:          "local",
				Enabled:       true,
				LocalDir:      "./data/output/local-http",
				PublicBaseURL: "http://127.0.0.1:8080",
			},
		},
	}
}

// Load reads and validates a JSON configuration file.
func Load(path string) (*Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config %q: %w", path, err)
	}
	cfg := DefaultConfig()
	if err := json.Unmarshal(raw, cfg); err != nil {
		return nil, fmt.Errorf("parse config %q: %w", path, err)
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

func (c *Config) Validate() error {
	if strings.TrimSpace(c.Server.Namespace) == "" {
		c.Server.Namespace = "minecraft"
	}
	if strings.TrimSpace(c.Server.WorkerID) == "" {
		c.Server.WorkerID = "compass-worker-01"
	}
	if c.Packer.PieceLength <= 0 {
		c.Packer.PieceLength = packer.BlockSize
	}
	if c.Packer.PieceLength < packer.BlockSize || (c.Packer.PieceLength&(c.Packer.PieceLength-1)) != 0 {
		return fmt.Errorf("packer.piece_length must be a power of 2 and >= %d (got %d)", packer.BlockSize, c.Packer.PieceLength)
	}
	if len(c.Protocols.Enabled) == 0 {
		c.Protocols.Enabled = []string{"v010"}
	}
	if c.Mojang.Concurrency <= 0 {
		c.Mojang.Concurrency = 8
	}
	activeBuckets := 0
	for i := range c.Buckets {
		b := &c.Buckets[i]
		b.PublicBaseURL = strings.TrimRight(strings.TrimSpace(b.PublicBaseURL), "/")
		if b.Enabled {
			activeBuckets++
			if b.PublicBaseURL == "" {
				return fmt.Errorf("bucket %q has empty public_base_url", b.Name)
			}
		}
	}
	if activeBuckets == 0 {
		return fmt.Errorf("at least one enabled bucket is required in buckets configuration")
	}
	return nil
}
