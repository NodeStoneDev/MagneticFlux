package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/NodeStoneDev/magneticflux/internal/packer"
	"github.com/NodeStoneDev/magneticflux/internal/signer"
)

const (
	// DefaultWorkerID is the identity written into generatedBy and recorded in the state file.
	DefaultWorkerID = "magneticflux-worker-01"
	// DefaultNamespace is the NCP namespace published when none is configured.
	DefaultNamespace = "minecraft"

	// DefaultAssetsBaseURL serves Mojang asset objects. It used to be hard-coded inside the
	// downloader, which made mirrors and offline tests impossible without calling into Go code.
	DefaultAssetsBaseURL = "https://resources.download.minecraft.net"

	// DefaultConcurrency matches DefaultConfig().Mojang.Concurrency, so an unset value and a
	// zeroed one behave the same instead of silently picking a third number.
	DefaultConcurrency = 16

	// MinPollInterval stops a "1s" poll interval from hammering Mojang and the state file.
	MinPollInterval = 10 * time.Second
	// DefaultControlPlaneRequestTimeout bounds one Worker API call when
	// control_plane.request_timeout is omitted.
	DefaultControlPlaneRequestTimeout = 2 * time.Minute
	// MinRequestTimeout and MaxRequestTimeout bound a single upstream request.
	MinRequestTimeout = time.Second
	MaxRequestTimeout = 10 * time.Minute
	// MaxPieceLength stops a mistyped piece_length from producing multi-gigabyte piece layers.
	MaxPieceLength = 16 << 20
	// MaxConcurrency bounds download parallelism.
	MaxConcurrency = 256
)

// namespacePattern is the only shape accepted for server.namespace. It becomes a directory
// name under every bucket, so anything that can escape or collide is rejected up front.
var namespacePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,62}$`)

type Config struct {
	Server       ServerConfig        `json:"server"`
	Storage      StorageConfig       `json:"storage"`
	Protocols    ProtocolsConfig     `json:"protocols"`
	Mojang       MojangConfig        `json:"mojang"`
	Modloader    ModloaderConfig     `json:"modloader,omitempty"`
	Packer       PackerConfig        `json:"packer"`
	Minisign     MinisignConfig      `json:"minisign"`
	Buckets      []BucketConfig      `json:"buckets"`
	ControlPlane *ControlPlaneConfig `json:"control_plane,omitempty"`
}

// ControlPlaneConfig enables the "Worker control plane" mode. In this mode the provider
// no longer signs or writes latest.json/.minisig itself; it asks the Worker for a lease and
// signatures, uploads immutable objects (torrents and side objects) itself, and lets the
// Worker publish the final pointers.
type ControlPlaneConfig struct {
	Enabled        bool   `json:"enabled"`
	URL            string `json:"url"`             // Worker base URL, e.g. "https://flux.nodest.one"
	TokenEnv       string `json:"token_env"`       // Environment variable holding the machine bearer token
	PublicKey      string `json:"public_key"`      // Pinned Minisign public key returned by the Worker
	RequestTimeout string `json:"request_timeout"` // Per-request timeout, e.g. "30s"; default 2m
}

// ControlPlaneEnabled reports whether the Worker control-plane mode is active. A missing block
// and an explicit {"enabled": false} both keep the legacy local-signing behaviour.
func (c *Config) ControlPlaneEnabled() bool {
	return c != nil && c.ControlPlane != nil && c.ControlPlane.Enabled
}

// ParsedRequestTimeout returns the configured Worker request timeout, falling back to the
// default for zero-value Configs. Validate rejects unparseable or non-positive values first.
func (c *ControlPlaneConfig) ParsedRequestTimeout() time.Duration {
	if c != nil && c.RequestTimeout != "" {
		if d, err := time.ParseDuration(c.RequestTimeout); err == nil && d > 0 {
			return d
		}
	}
	return DefaultControlPlaneRequestTimeout
}

// ResolvedToken reads the bearer token from the configured environment variable. Validate
// already requires the variable to be set so a missing or empty secret fails at startup.
func (c *ControlPlaneConfig) ResolvedToken() string {
	if c == nil || c.TokenEnv == "" {
		return ""
	}
	return os.Getenv(c.TokenEnv)
}

type ServerConfig struct {
	WorkerID     string `json:"worker_id"`
	Namespace    string `json:"namespace"`
	PollInterval string `json:"poll_interval"` // e.g. "10m", "30s"
	HTTPListen   string `json:"http_listen"`   // e.g. ":8080", empty to disable built-in HTTP server
	HTTPServeDir string `json:"http_serve_dir"`
}

// ParsedPollInterval returns the poll interval, falling back to ten minutes. Validate rejects
// unparseable and too-small values first, so the fallback only covers zero-value Configs.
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
	Enabled []string `json:"enabled"` // e.g. ["v011"] or ["v010", "v011"]
}

type MojangConfig struct {
	ManifestURL    string          `json:"manifest_url"`
	AssetsBaseURL  string          `json:"assets_base_url"` // Host serving asset objects; override to mirror or to point tests at a local server
	Concurrency    int             `json:"concurrency"`
	RequestTimeout string          `json:"request_timeout"`
	MaxAttempts    int             `json:"max_attempts"`          // Tries per artifact before it is declared failed (default 5, 1..20)
	StallTimeout   string          `json:"stall_timeout"`         // Abort a transfer only if no bytes arrive for this long (default 60s)
	MaxFilesPerVer int             `json:"max_files_per_version"` // Optional cap for testing (0 = unlimited, downloads all libraries + assets)
	Whitelist      WhitelistConfig `json:"whitelist"`
}

// DefaultMaxAttempts and DefaultStallTimeout mirror the engine defaults; Validate rejects values
// outside the ranges below so a deployment cannot retry forever or hang on a dead socket.
const (
	DefaultMaxAttempts  = 5
	MaxAttemptsLimit    = 20
	DefaultStallTimeout = "60s"
	MinStallTimeout     = 5 * time.Second
	MaxStallTimeout     = 10 * time.Minute
)

// ParsedStallTimeout returns how long a transfer may go without receiving bytes before it is
// abandoned. Unlike request_timeout this is a liveness check, not a total budget: a large artifact
// on a slow link keeps making progress and therefore keeps running.
func (m MojangConfig) ParsedStallTimeout() (time.Duration, error) {
	d, err := time.ParseDuration(m.StallTimeout)
	if err != nil {
		return 0, fmt.Errorf("mojang.stall_timeout %q is not a duration (e.g. \"60s\"): %w", m.StallTimeout, err)
	}
	return d, nil
}

// ParsedRequestTimeout returns the per-request timeout. Validate rejects unparseable values.
func (m MojangConfig) ParsedRequestTimeout() (time.Duration, error) {
	d, err := time.ParseDuration(m.RequestTimeout)
	if err != nil {
		return 0, fmt.Errorf("mojang.request_timeout %q is not a duration (e.g. \"60s\"): %w", m.RequestTimeout, err)
	}
	return d, nil
}

type WhitelistConfig struct {
	AllowTypes          []string `json:"allow_types"`            // e.g. ["release"] or ["release", "snapshot"]
	MajorVersions       []string `json:"major_versions"`         // e.g. ["1.20", "1.21"] -> packs into minecraft-1.20-full, minecraft-1.21-full
	ExactVersions       []string `json:"exact_versions"`         // e.g. ["1.21.4"] -> only pack these exact version IDs
	MaxMajorGroups      int      `json:"max_major_groups"`       // 0 = no limit, >0 = max number of major groups to pack
	MaxVersionsPerMajor int      `json:"max_versions_per_major"` // 0 = all matching versions in major group, >0 = newest N versions per major group
}

type PackerConfig struct {
	PieceLength    int                       `json:"piece_length"` // Power of 2 >= 16384 (default 16384; configurable e.g. 65536, 262144)
	CreatedBy      string                    `json:"created_by"`
	NSSchemes      []string                  `json:"ns_schemes"`
	NSMirrors      map[string][]string       `json:"ns_mirrors"`
	WebSeedMirrors map[string][]MirrorConfig `json:"web_seed_mirrors,omitempty"`
	Trackers       []string                  `json:"trackers"`
	WebSeedURLs    []string                  `json:"webseed_urls"` // Optional top-level url-list
}

// MirrorConfig is one NCP mount entry: it maps a longest-prefix matched
// subpath prefix (`from`) to mirror base URL templates (`to`). An entry with
// an empty `to` list explicitly blocks mirroring for the matched prefix.
type MirrorConfig struct {
	From string   `json:"from,omitempty"`
	To   []string `json:"to"`
	Note string   `json:"note,omitempty"`
}

// ModloaderConfig overrides the upstream endpoints used by mod-loader seed
// resolution. Empty fields keep the official public endpoints.
type ModloaderConfig struct {
	FabricMetaBase         string `json:"fabric_meta_base,omitempty"`
	FabricMavenBase        string `json:"fabric_maven_base,omitempty"`
	ForgePromotionsBase    string `json:"forge_promotions_base,omitempty"`
	ForgeMavenBase         string `json:"forge_maven_base,omitempty"`
	NeoForgeMavenBase      string `json:"neoforge_maven_base,omitempty"`
	MinecraftLibrariesBase string `json:"minecraft_libraries_base,omitempty"`
}

// IsZero reports whether no mod-loader upstream override is configured.
func (m ModloaderConfig) IsZero() bool {
	return m.FabricMetaBase == "" && m.FabricMavenBase == "" &&
		m.ForgePromotionsBase == "" && m.ForgeMavenBase == "" &&
		m.NeoForgeMavenBase == "" && m.MinecraftLibrariesBase == ""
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

// DefaultConfig returns the built-in defaults. They are a starting point, not a review badge:
// the value list is deliberately minimal and both whitelist and buckets must be revisited for
// a real deployment.
func DefaultConfig() *Config {
	return &Config{
		Server: ServerConfig{
			WorkerID:     DefaultWorkerID,
			Namespace:    DefaultNamespace,
			PollInterval: "10m",
			HTTPListen:   ":8080",
			HTTPServeDir: "./data/output/local-http",
		},
		Storage: StorageConfig{
			CacheDir:  "./data/cache",
			StateFile: "./data/state.json",
		},
		Protocols: ProtocolsConfig{
			Enabled: []string{"v011"},
		},
		Mojang: MojangConfig{
			ManifestURL:    "https://piston-meta.mojang.com/mc/game/version_manifest_v2.json",
			AssetsBaseURL:  DefaultAssetsBaseURL,
			Concurrency:    DefaultConcurrency,
			RequestTimeout: "60s",
			MaxAttempts:    DefaultMaxAttempts,
			StallTimeout:   DefaultStallTimeout,
			MaxFilesPerVer: 0,
			Whitelist: WhitelistConfig{
				AllowTypes:          []string{"release"},
				MajorVersions:       []string{"1.21"},
				ExactVersions:       []string{},
				MaxMajorGroups:      2,
				MaxVersionsPerMajor: 0,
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

// Load reads and validates a JSON configuration file. Unknown keys are rejected: a mistyped key
// used to be dropped silently and the built-in default was used instead, which is
// indistinguishable from a working configuration until the bill arrives.
func Load(path string) (*Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config %q: %w", path, err)
	}
	cfg, err := DecodeJSON(raw, path)
	if err != nil {
		return nil, err
	}
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("config %q: %w", path, err)
	}
	return cfg, nil
}

// DecodeJSON parses a JSON configuration into the built-in defaults and normalises nothing.
// Callers that must merge values before validation (the Worker-managed bootstrap flow fills in
// S3 credentials and safety-relevant identity fields) use DecodeJSON followed by Validate.
// Unknown keys and trailing data are still rejected exactly as in Load.
func DecodeJSON(raw []byte, source string) (*Config, error) {
	cfg := DefaultConfig()
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(cfg); err != nil {
		return nil, fmt.Errorf("parse config %q: %w", source, err)
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return nil, fmt.Errorf("parse config %q: unexpected trailing data after the top-level object", source)
	}
	return cfg, nil
}

// Validate normalises the configuration and rejects values that would produce a provider which
// starts successfully but publishes something wrong. Anything that can only be discovered by a
// client (an empty manifest, an unsupported protocol, a bucket that overwrites another) is a
// hard error here rather than a warning in the log.
func (c *Config) Validate() error {
	// --- server ---
	c.Server.WorkerID = strings.TrimSpace(c.Server.WorkerID)
	if c.Server.WorkerID == "" {
		c.Server.WorkerID = DefaultWorkerID
	}

	ns := strings.TrimSpace(c.Server.Namespace)
	if ns == "" {
		ns = DefaultNamespace
	}
	if !namespacePattern.MatchString(ns) || strings.Contains(ns, "..") {
		hint := ""
		if lower := strings.ToLower(ns); lower != ns && namespacePattern.MatchString(lower) {
			hint = fmt.Sprintf(" (did you mean %q?)", lower)
		}
		return fmt.Errorf("server.namespace %q is invalid%s: use 1-63 lowercase characters from [a-z0-9._-], starting with a letter or digit, and no \"..\" segment", c.Server.Namespace, hint)
	}
	c.Server.Namespace = ns

	if _, err := time.ParseDuration(c.Server.PollInterval); err != nil {
		return fmt.Errorf("server.poll_interval %q is not a duration (e.g. \"10m\", \"30s\"): %w", c.Server.PollInterval, err)
	}
	if d := c.Server.ParsedPollInterval(); d < MinPollInterval {
		return fmt.Errorf("server.poll_interval must be at least %s (got %s)", MinPollInterval, d)
	}

	c.Server.HTTPListen = strings.TrimSpace(c.Server.HTTPListen)
	c.Server.HTTPServeDir = strings.TrimSpace(c.Server.HTTPServeDir)

	// --- storage ---
	if strings.TrimSpace(c.Storage.CacheDir) == "" {
		return errors.New("storage.cache_dir must be set: an empty value would download into the working directory")
	}
	if strings.TrimSpace(c.Storage.StateFile) == "" {
		return errors.New("storage.state_file must be set: without it the revision restarts from 1 and clients reject every later manifest")
	}

	// --- protocols ---
	if len(c.Protocols.Enabled) == 0 {
		c.Protocols.Enabled = []string{"v011"}
	}
	for _, p := range c.Protocols.Enabled {
		switch strings.TrimSpace(p) {
		case "v010", "v011", "v012":
		default:
			return fmt.Errorf("protocols.enabled contains unsupported protocol %q (implemented: \"v010\", \"v011\", \"v012\")", p)
		}
	}

	// --- mojang ---
	if err := validateHTTPURL("mojang.manifest_url", c.Mojang.ManifestURL); err != nil {
		return err
	}
	if strings.TrimSpace(c.Mojang.AssetsBaseURL) == "" {
		c.Mojang.AssetsBaseURL = DefaultAssetsBaseURL
	}
	if err := validateHTTPURL("mojang.assets_base_url", c.Mojang.AssetsBaseURL); err != nil {
		return err
	}
	if c.Mojang.Concurrency == 0 {
		c.Mojang.Concurrency = DefaultConcurrency
	}
	if c.Mojang.Concurrency < 0 {
		return fmt.Errorf("mojang.concurrency must not be negative (got %d)", c.Mojang.Concurrency)
	}
	if c.Mojang.Concurrency > MaxConcurrency {
		return fmt.Errorf("mojang.concurrency must be at most %d (got %d)", MaxConcurrency, c.Mojang.Concurrency)
	}
	if _, err := c.Mojang.ParsedRequestTimeout(); err != nil {
		return err
	}
	if d, _ := c.Mojang.ParsedRequestTimeout(); d < MinRequestTimeout || d > MaxRequestTimeout {
		return fmt.Errorf("mojang.request_timeout must be between %s and %s (got %s)", MinRequestTimeout, MaxRequestTimeout, d)
	}
	if c.Mojang.MaxAttempts == 0 {
		c.Mojang.MaxAttempts = DefaultMaxAttempts
	}
	if c.Mojang.MaxAttempts < 1 || c.Mojang.MaxAttempts > MaxAttemptsLimit {
		return fmt.Errorf("mojang.max_attempts must be between 1 and %d (got %d): more retries hide a permanently broken upstream, fewer give up on a flaky one", MaxAttemptsLimit, c.Mojang.MaxAttempts)
	}
	if strings.TrimSpace(c.Mojang.StallTimeout) == "" {
		c.Mojang.StallTimeout = DefaultStallTimeout
	}
	stall, err := c.Mojang.ParsedStallTimeout()
	if err != nil {
		return err
	}
	if stall < MinStallTimeout || stall > MaxStallTimeout {
		return fmt.Errorf("mojang.stall_timeout must be between %s and %s (got %s)", MinStallTimeout, MaxStallTimeout, stall)
	}
	if c.Mojang.MaxFilesPerVer < 0 {
		return fmt.Errorf("mojang.max_files_per_version must not be negative (got %d): a negative cap disables the limit entirely", c.Mojang.MaxFilesPerVer)
	}

	wl := &c.Mojang.Whitelist
	wl.AllowTypes = trimNonEmpty(wl.AllowTypes)
	wl.MajorVersions = trimNonEmpty(wl.MajorVersions)
	wl.ExactVersions = trimNonEmpty(wl.ExactVersions)
	modloaderNamespace := isModloaderNamespace(ns)
	if !modloaderNamespace && len(wl.AllowTypes) == 0 && len(wl.MajorVersions) == 0 && len(wl.ExactVersions) == 0 {
		return errors.New("mojang.whitelist selects nothing: allow_types, major_versions and exact_versions are all empty. " +
			"An empty whitelist means every type, i.e. all 926 versions of the current Mojang catalogue and roughly 126 GiB of downloads; " +
			"list at least one type, major version or exact version explicitly")
	}
	if modloaderNamespace {
		if len(c.Protocols.Enabled) != 1 || strings.TrimSpace(c.Protocols.Enabled[0]) != "v012" {
			return fmt.Errorf("server.namespace %q is a mod-loader namespace and requires protocols.enabled to be exactly [\"v012\"]", ns)
		}
	}
	if wl.MaxMajorGroups < 0 {
		return fmt.Errorf("mojang.whitelist.max_major_groups must not be negative (got %d); use 0 for no limit", wl.MaxMajorGroups)
	}
	if wl.MaxVersionsPerMajor < 0 {
		return fmt.Errorf("mojang.whitelist.max_versions_per_major must not be negative (got %d); use 0 for every matching version", wl.MaxVersionsPerMajor)
	}
	if wl.MaxMajorGroups > 0 && len(wl.MajorVersions) > wl.MaxMajorGroups {
		return fmt.Errorf("mojang.whitelist.major_versions lists %d groups but max_major_groups is %d: %d group(s) would be dropped silently. Raise max_major_groups (0 = unlimited) or remove the extra entries",
			len(wl.MajorVersions), wl.MaxMajorGroups, len(wl.MajorVersions)-wl.MaxMajorGroups)
	}

	// --- packer ---
	if c.Packer.PieceLength <= 0 {
		c.Packer.PieceLength = packer.BlockSize
	}
	if c.Packer.PieceLength < packer.BlockSize || (c.Packer.PieceLength&(c.Packer.PieceLength-1)) != 0 {
		return fmt.Errorf("packer.piece_length must be a power of 2 and >= %d (got %d)", packer.BlockSize, c.Packer.PieceLength)
	}
	if c.Packer.PieceLength > MaxPieceLength {
		return fmt.Errorf("packer.piece_length must be at most %d (got %d): larger pieces multiply the piece-layer size every client has to hold in memory", MaxPieceLength, c.Packer.PieceLength)
	}
	if modloaderNamespace && c.Packer.PieceLength != 65536 {
		return fmt.Errorf("packer.piece_length must be 65536 for mod-loader namespaces (got %d): the fixed piece size keeps shared Minecraft libraries piece-aligned with the minecraft namespace", c.Packer.PieceLength)
	}
	if strings.TrimSpace(c.Packer.CreatedBy) == "" {
		return errors.New("packer.created_by must be set: it is part of the torrent info dictionary")
	}
	if len(c.Packer.NSSchemes) == 0 {
		return errors.New("packer.ns_schemes must contain at least one scheme, e.g. \"https://\"")
	}
	for _, s := range c.Packer.NSSchemes {
		if err := validateNSScheme(s); err != nil {
			return err
		}
	}
	c.Packer.Trackers = trimNonEmpty(c.Packer.Trackers)
	if len(c.Packer.Trackers) == 0 {
		return errors.New("packer.trackers must list at least one announce URL: NCP requires every delivery.magnetic to carry at least one &tr=, and a torrent built without announce is unusable for a client that has no peers yet")
	}
	for i, t := range c.Packer.Trackers {
		if err := validateTrackerURL(fmt.Sprintf("packer.trackers[%d]", i), t); err != nil {
			return err
		}
	}
	for host, mirrors := range c.Packer.NSMirrors {
		if strings.TrimSpace(host) == "" {
			return errors.New("packer.ns_mirrors contains an empty host key")
		}
		if host != strings.ToLower(host) {
			return fmt.Errorf("packer.ns_mirrors host %q must be lowercase: file-tree host directories are normalized lowercase and must match exactly", host)
		}
		for i, m := range mirrors {
			if err := validateHTTPURL(fmt.Sprintf("packer.ns_mirrors[%q][%d]", host, i), m); err != nil {
				return err
			}
			if strings.HasSuffix(m, "/") {
				return fmt.Errorf("packer.ns_mirrors[%q][%d] %q must not end with \"/\": mirror base URLs are concatenated as base + \"/\" + subpath", host, i, m)
			}
			u, _ := url.Parse(m)
			if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
				return fmt.Errorf("packer.ns_mirrors[%q][%d] %q must not carry userinfo, query or fragment", host, i, m)
			}
		}
	}
	for i, w := range c.Packer.WebSeedURLs {
		if err := validateHTTPURL(fmt.Sprintf("packer.webseed_urls[%d]", i), w); err != nil {
			return err
		}
	}
	for host, mounts := range c.Packer.WebSeedMirrors {
		if err := validateMirrorHost(fmt.Sprintf("packer.web_seed_mirrors host %q", host), host); err != nil {
			return err
		}
		seenFrom := make(map[string]bool, len(mounts))
		for i := range mounts {
			m := &mounts[i]
			field := fmt.Sprintf("packer.web_seed_mirrors[%q][%d]", host, i)
			if strings.HasPrefix(m.From, "/") {
				return fmt.Errorf("%s.from %q must not begin with \"/\": from values are subpath prefixes, not absolute paths", field, m.From)
			}
			if strings.ContainsAny(m.From, "?#\\") || strings.ContainsAny(m.From, " \t\r\n") {
				return fmt.Errorf("%s.from %q must not contain query, fragment, backslash or whitespace characters", field, m.From)
			}
			trimmedFrom := strings.TrimSuffix(m.From, "/")
			if trimmedFrom != "" {
				for _, seg := range strings.Split(trimmedFrom, "/") {
					if seg == "" || seg == "." || seg == ".." {
						return fmt.Errorf("%s.from %q contains an empty, \".\" or \"..\" segment", field, m.From)
					}
				}
			}
			if seenFrom[m.From] {
				return fmt.Errorf("%s.from %q is duplicated for host %q: each subpath must match at most one mount entry", field, m.From, host)
			}
			seenFrom[m.From] = true
			if m.To == nil {
				return fmt.Errorf("%s.to must be an array; use [] to explicitly stop mirroring for this prefix", field)
			}
			for j := range m.To {
				if err := validateMirrorBaseURL(fmt.Sprintf("%s.to[%d]", field, j), m.To[j]); err != nil {
					return err
				}
			}
		}
		c.Packer.WebSeedMirrors[host] = mounts
	}

	// --- modloader ---
	modloaderEndpoints := []struct {
		field string
		value string
	}{
		{"modloader.fabric_meta_base", c.Modloader.FabricMetaBase},
		{"modloader.fabric_maven_base", c.Modloader.FabricMavenBase},
		{"modloader.forge_promotions_base", c.Modloader.ForgePromotionsBase},
		{"modloader.forge_maven_base", c.Modloader.ForgeMavenBase},
		{"modloader.neoforge_maven_base", c.Modloader.NeoForgeMavenBase},
		{"modloader.minecraft_libraries_base", c.Modloader.MinecraftLibrariesBase},
	}
	for _, endpoint := range modloaderEndpoints {
		if endpoint.value == "" {
			continue
		}
		if err := validateHTTPURL(endpoint.field, endpoint.value); err != nil {
			return err
		}
	}

	// --- control plane ---
	if c.ControlPlaneEnabled() {
		c.ControlPlane.URL = strings.TrimRight(strings.TrimSpace(c.ControlPlane.URL), "/")
		c.ControlPlane.TokenEnv = strings.TrimSpace(c.ControlPlane.TokenEnv)
		c.ControlPlane.PublicKey = strings.TrimSpace(c.ControlPlane.PublicKey)
		c.ControlPlane.RequestTimeout = strings.TrimSpace(c.ControlPlane.RequestTimeout)
		if c.ControlPlane.URL == "" {
			return errors.New("control_plane.url must be set")
		}
		u, err := url.Parse(c.ControlPlane.URL)
		if err != nil {
			return fmt.Errorf("control_plane.url %q is not a valid URL: %w", c.ControlPlane.URL, err)
		}
		if u.Scheme != "http" && u.Scheme != "https" {
			return fmt.Errorf("control_plane.url %q must be an absolute http(s) URL", c.ControlPlane.URL)
		}
		if u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
			return fmt.Errorf("control_plane.url %q must be an origin URL without path, query, fragment or userinfo (e.g. \"https://flux.nodest.one\")", c.ControlPlane.URL)
		}
		if c.ControlPlane.TokenEnv == "" {
			return errors.New("control_plane.token_env must name the environment variable holding the machine bearer token")
		}
		if os.Getenv(c.ControlPlane.TokenEnv) == "" {
			return fmt.Errorf("control_plane.token_env %q is not set or empty; export the machine token before starting the provider", c.ControlPlane.TokenEnv)
		}
		if c.ControlPlane.RequestTimeout != "" {
			d, err := time.ParseDuration(c.ControlPlane.RequestTimeout)
			if err != nil || d <= 0 {
				return fmt.Errorf("control_plane.request_timeout %q is not a positive duration (e.g. \"30s\", \"2m\")", c.ControlPlane.RequestTimeout)
			}
		}
	}

	// --- minisign ---
	c.Minisign.PrivateKeyPath = strings.TrimSpace(c.Minisign.PrivateKeyPath)
	if c.ControlPlaneEnabled() {
		if c.ControlPlane.PublicKey == "" {
			return errors.New("control_plane.public_key must be set when control_plane.enabled is true: the provider verifies Worker signatures against it and pins it in state")
		}
		if _, err := signer.ParsePublicKey(c.ControlPlane.PublicKey); err != nil {
			return fmt.Errorf("control_plane.public_key: %w", err)
		}
	} else {
		if c.Minisign.PrivateKeyPath == "" {
			return errors.New("minisign.private_key_path must be set")
		}
	}

	// --- buckets ---
	activeBuckets := 0
	names := make(map[string]bool, len(c.Buckets))
	localDirs := make(map[string]string, len(c.Buckets))
	for i := range c.Buckets {
		b := &c.Buckets[i]
		b.Name = strings.TrimSpace(b.Name)
		b.Type = strings.ToLower(strings.TrimSpace(b.Type))
		b.PublicBaseURL = strings.TrimRight(strings.TrimSpace(b.PublicBaseURL), "/")
		b.Prefix = strings.Trim(strings.TrimSpace(b.Prefix), "/")
		b.LocalDir = strings.TrimSpace(b.LocalDir)
		b.Trackers = trimNonEmpty(b.Trackers)
		if len(b.Trackers) > 0 && !sameStrings(b.Trackers, c.Packer.Trackers) {
			// The .torrent is built once, from packer.trackers, and its announce list is part of the
			// published bytes. A bucket that advertises a different magnet list would contradict the
			// torrent it serves, so per-bucket trackers are no longer a supported knob.
			return fmt.Errorf("bucket %q sets its own trackers, which is not supported: the .torrent is built once from packer.trackers, so a different magnet list would contradict its announce list", b.Name)
		}

		if b.Name == "" {
			return fmt.Errorf("buckets[%d] has an empty name", i)
		}
		if names[b.Name] {
			return fmt.Errorf("duplicate bucket name %q", b.Name)
		}
		names[b.Name] = true

		switch b.Type {
		case "local":
			if b.LocalDir == "" {
				return fmt.Errorf("bucket %q (type local) must set local_dir", b.Name)
			}
			clean := filepath.Clean(b.LocalDir)
			if other, ok := localDirs[clean]; ok {
				return fmt.Errorf("buckets %q and %q share local_dir %q: they would overwrite each other's manifest and torrents", other, b.Name, clean)
			}
			localDirs[clean] = b.Name
			b.LocalDir = clean
		case "s3":
			if b.Bucket == "" {
				return fmt.Errorf("bucket %q (type s3) must set bucket", b.Name)
			}
			if b.Endpoint == "" {
				return fmt.Errorf("bucket %q (type s3) must set endpoint", b.Name)
			}
		default:
			return fmt.Errorf("bucket %q has unsupported type %q (want \"local\" or \"s3\")", b.Name, b.Type)
		}

		if !b.Enabled {
			continue
		}
		if c.ControlPlaneEnabled() && b.Type == "local" {
			return fmt.Errorf("bucket %q (type local) cannot be enabled in control_plane mode: the Worker publishes only S3/R2 pointers, so every enabled bucket must be S3-compatible", b.Name)
		}
		activeBuckets++
		if b.PublicBaseURL == "" {
			return fmt.Errorf("bucket %q has empty public_base_url", b.Name)
		}
		if err := validateHTTPURL(fmt.Sprintf("bucket %q public_base_url", b.Name), b.PublicBaseURL); err != nil {
			return err
		}
		if b.Type == "s3" && (b.ResolvedAccessKey() == "" || b.ResolvedSecretKey() == "") {
			return fmt.Errorf("bucket %q (type s3) has no credentials: set access_key/secret_key, or access_key_env/secret_key_env with the variables exported", b.Name)
		}
	}
	if activeBuckets == 0 {
		return errors.New("at least one enabled bucket is required in buckets configuration")
	}

	// The built-in HTTP server serves exactly one directory; if that is not a bucket's local_dir
	// the provider publishes successfully and every client gets a 404.
	if c.Server.HTTPListen != "" {
		if c.Server.HTTPServeDir == "" {
			if !c.ControlPlaneEnabled() {
				return errors.New("server.http_listen is set but server.http_serve_dir is empty")
			}
		} else {
			cleanServe := filepath.Clean(c.Server.HTTPServeDir)
			if _, ok := localDirs[cleanServe]; !ok {
				return fmt.Errorf("server.http_serve_dir %q is not the local_dir of any bucket: the built-in HTTP server would answer 404 for every published file", cleanServe)
			}
			c.Server.HTTPServeDir = cleanServe
		}
	}
	return nil
}

func trimNonEmpty(in []string) []string {
	out := in[:0]
	for _, s := range in {
		if s = strings.TrimSpace(s); s != "" {
			out = append(out, s)
		}
	}
	return out
}

// sameStrings reports whether two string slices hold the same values in the same order.
func sameStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func validateHTTPURL(field, raw string) error {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return fmt.Errorf("%s %q is not a valid URL: %w", field, raw, err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("%s %q must be an absolute http(s) URL", field, raw)
	}
	if u.Host == "" {
		return fmt.Errorf("%s %q has no host", field, raw)
	}
	return nil
}

func isModloaderNamespace(ns string) bool {
	switch ns {
	case "modloader_fabric", "modloader_forge", "modloader_neoforge":
		return true
	default:
		return false
	}
}

func validateMirrorHost(field, host string) error {
	if host == "" {
		return fmt.Errorf("%s is empty", field)
	}
	if host != strings.ToLower(host) {
		return fmt.Errorf("%s %q must be lowercase", field, host)
	}
	if strings.ContainsAny(host, "/?#\\") || strings.ContainsAny(host, " \t\r\n") {
		return fmt.Errorf("%s %q must be a bare host name without slashes, query, fragment or whitespace", field, host)
	}
	return nil
}

var mirrorTemplateVariables = map[string]bool{
	"PROVIDER_URL": true,
	"MANIFEST_URL": true,
	"NAMESPACE":    true,
	"REVISION":     true,
}

// validateMirrorBaseURL validates a mirror base URL template. Allowed
// variables are expanded to a harmless placeholder before parsing; literal
// "$", "$$${", unknown variables and malformed templates are rejected. The
// rules mirror the v012 NSCl mirror validator.
func validateMirrorBaseURL(field, raw string) error {
	if raw == "" {
		return fmt.Errorf("%s is empty", field)
	}
	if raw != strings.TrimSpace(raw) {
		return fmt.Errorf("%s %q must not have leading or trailing whitespace", field, raw)
	}
	if strings.HasSuffix(raw, "/") {
		return fmt.Errorf("%s %q must not end with \"/\": mirror base URLs are concatenated as base + \"/\" + subpath", field, raw)
	}
	if strings.ContainsAny(raw, " \t\r\n") {
		return fmt.Errorf("%s %q must not contain whitespace", field, raw)
	}
	var sample strings.Builder
	for i := 0; i < len(raw); {
		if raw[i] != '$' {
			sample.WriteByte(raw[i])
			i++
			continue
		}
		if i+1 < len(raw) && raw[i+1] == '$' {
			if i+2 < len(raw) && raw[i+2] == '{' {
				return fmt.Errorf("%s %q contains \"$${\": a literal dollar cannot precede a template variable", field, raw)
			}
			sample.WriteByte('$')
			i += 2
			continue
		}
		if i+1 >= len(raw) || raw[i+1] != '{' {
			return fmt.Errorf("%s %q contains a lone \"$\": use \"$$\" for a literal dollar sign", field, raw)
		}
		end := strings.IndexByte(raw[i+2:], '}')
		if end < 0 {
			return fmt.Errorf("%s %q has an unterminated template variable", field, raw)
		}
		name := raw[i+2 : i+2+end]
		if !mirrorTemplateVariables[name] {
			return fmt.Errorf("%s %q uses unknown template variable \"${%s}\" (allowed: ${PROVIDER_URL}, ${MANIFEST_URL}, ${NAMESPACE}, ${REVISION})", field, raw, name)
		}
		switch name {
		case "PROVIDER_URL", "MANIFEST_URL":
			// These built-ins expand to an absolute URL and may supply scheme/host.
			sample.WriteString("https://placeholder.invalid")
		default:
			sample.WriteString("placeholder")
		}
		i += 2 + end + 1
	}
	u, err := url.Parse(sample.String())
	if err != nil {
		return fmt.Errorf("%s %q is not a valid URL template: %w", field, raw, err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("%s %q must be an absolute http(s) URL template", field, raw)
	}
	if u.Host == "" {
		return fmt.Errorf("%s %q has no host", field, raw)
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("%s %q must not carry userinfo, query or fragment", field, raw)
	}
	return nil
}

// validateNSScheme checks the "https://" style values that go into the torrent's ns-schemes list.
// validateTrackerURL accepts the announce schemes BitTorrent actually uses. UDP trackers are the
// common case in the wild, so restricting this to http(s) rejected every real-world announce list.
func validateTrackerURL(field, raw string) error {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return fmt.Errorf("%s %q is not a URL: %w", field, raw, err)
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https", "udp":
	case "":
		return fmt.Errorf("%s %q has no scheme (expected http://, https:// or udp://)", field, raw)
	default:
		return fmt.Errorf("%s %q uses unsupported scheme %q (expected http://, https:// or udp://)", field, raw, u.Scheme)
	}
	if u.Hostname() == "" {
		return fmt.Errorf("%s %q has no host", field, raw)
	}
	if strings.EqualFold(u.Scheme, "udp") && u.Port() == "" {
		return fmt.Errorf("%s %q must carry an explicit port for a udp tracker (e.g. udp://tracker.example.com:6969/announce)", field, raw)
	}
	return nil
}

func validateNSScheme(raw string) error {
	s := strings.TrimSpace(raw)
	if !strings.HasSuffix(s, "://") {
		return fmt.Errorf("packer.ns_schemes entry %q must end with \"://\" (e.g. \"https://\")", raw)
	}
	switch strings.TrimSuffix(s, "://") {
	case "http", "https":
		return nil
	default:
		return fmt.Errorf("packer.ns_schemes entry %q must be \"http://\" or \"https://\"", raw)
	}
}
