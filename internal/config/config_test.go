package config

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/NodeStoneDev/magneticflux/internal/signer"
)

// writeConfig writes raw JSON into a temporary file and returns its path.
func writeConfig(t *testing.T, body string) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}
	return path
}

// validConfigJSON is the smallest configuration that passes Validate: one enabled local bucket,
// a narrow whitelist, and the built-in HTTP server turned off so no serve_dir is required.
const validConfigJSON = `{
  "server": {"namespace": "minecraft", "poll_interval": "10m", "http_listen": ""},
  "storage": {"cache_dir": "./cache", "state_file": "./state.json"},
  "mojang": {
    "whitelist": {"allow_types": ["release"], "major_versions": ["1.21"]}
  },
  "minisign": {"private_key_path": "./keys/minisign.key"},
  "buckets": [
    {"name": "local", "type": "local", "enabled": true, "public_base_url": "http://127.0.0.1:8080", "local_dir": "./out"}
  ]
}`

func TestLoadExampleConfig(t *testing.T) {
	// The shipped example must stay loadable: users copy it verbatim as their first config.
	path := filepath.Join("..", "..", "configs", "config.example.json")
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("configs/config.example.json does not load: %v", err)
	}
	if cfg.Server.Namespace != "minecraft" {
		t.Fatalf("namespace = %q, want minecraft", cfg.Server.Namespace)
	}
	if cfg.Mojang.Whitelist.MaxVersionsPerMajor != 0 {
		t.Fatalf("max_versions_per_major = %d, want 0 (every matching version of the major group)", cfg.Mojang.Whitelist.MaxVersionsPerMajor)
	}
	if len(cfg.Packer.Trackers) != 1 || cfg.Packer.Trackers[0] != "https://tracker.nodest.one/announce" {
		t.Fatalf("trackers = %v, want the deterministic spec tracker https://tracker.nodest.one/announce", cfg.Packer.Trackers)
	}
}

func TestDefaultConfigUsesDeterministicTracker(t *testing.T) {
	cfg := DefaultConfig()
	want := "https://tracker.nodest.one/announce"
	if len(cfg.Packer.Trackers) != 1 || cfg.Packer.Trackers[0] != want {
		t.Fatalf("default trackers = %v, want [%s]", cfg.Packer.Trackers, want)
	}
	if strings.Contains(strings.Join(cfg.Packer.Trackers, ","), "tracker.nodestone.io") {
		t.Fatalf("default trackers still contain the non-deterministic tracker: %v", cfg.Packer.Trackers)
	}
}

func TestLoadControlPlaneExampleConfig(t *testing.T) {
	t.Setenv("MAGNETICFLUX_TOKEN", "test-token")
	t.Setenv("S3_ACCESS_KEY", "test-access")
	t.Setenv("S3_SECRET_KEY", "test-secret")
	path := filepath.Join("..", "..", "configs", "config.controlplane.example.json")
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("configs/config.controlplane.example.json does not load: %v", err)
	}
	if !cfg.ControlPlaneEnabled() {
		t.Fatal("control-plane example did not enable control_plane")
	}
	if got := cfg.ControlPlane.ParsedRequestTimeout(); got != 30*time.Second {
		t.Fatalf("request timeout = %s, want 30s", got)
	}
	if strings.Join(cfg.Protocols.Enabled, ",") != "v010,v011" {
		t.Fatalf("protocols = %v, want v010 and v011", cfg.Protocols.Enabled)
	}
}

func TestLoadRejectsUnknownFields(t *testing.T) {
	// A misspelled key used to be dropped silently, leaving the built-in default in place.
	path := writeConfig(t, strings.Replace(validConfigJSON, `"cache_dir"`, `"cache_dirr"`, 1))
	_, err := Load(path)
	if err == nil {
		t.Fatal("expected an error for an unknown field")
	}
	if !strings.Contains(err.Error(), "cache_dirr") {
		t.Fatalf("error should name the unknown field, got: %v", err)
	}
}

func TestLoadRejectsTrailingData(t *testing.T) {
	path := writeConfig(t, validConfigJSON+"{}")
	if _, err := Load(path); err == nil {
		t.Fatal("expected an error for trailing data after the top-level object")
	}
}

func TestValidateRejectsEmptyWhitelist(t *testing.T) {
	path := writeConfig(t, strings.Replace(validConfigJSON,
		`"whitelist": {"allow_types": ["release"], "major_versions": ["1.21"]}`,
		`"whitelist": {"allow_types": [], "major_versions": [], "exact_versions": []}`, 1))
	_, err := Load(path)
	if err == nil {
		t.Fatal("expected an error: an all-empty whitelist selects the whole catalogue")
	}
	for _, want := range []string{"926 versions", "126 GiB"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error should spell out the consequence (%q), got: %v", want, err)
		}
	}
}

func TestValidateRejectsMajorVersionsOverLimit(t *testing.T) {
	path := writeConfig(t, strings.Replace(validConfigJSON,
		`"major_versions": ["1.21"]`,
		`"major_versions": ["1.19", "1.20", "1.21"], "max_major_groups": 2`, 1))
	_, err := Load(path)
	if err == nil {
		t.Fatal("expected an error: three groups were requested but only two would be packed")
	}
	if !strings.Contains(err.Error(), "max_major_groups") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestValidateRejectsNegativeNumbers(t *testing.T) {
	cases := map[string]struct{ from, to, want string }{
		"negative max_versions_per_major": {`"major_versions": ["1.21"]`, `"major_versions": ["1.21"], "max_versions_per_major": -1`, "max_versions_per_major"},
		"negative max_major_groups":       {`"major_versions": ["1.21"]`, `"major_versions": ["1.21"], "max_major_groups": -2`, "max_major_groups"},
		"negative max_files_per_version":  {`"whitelist"`, `"max_files_per_version": -7, "whitelist"`, "max_files_per_version"},
		"negative concurrency":            {`"whitelist"`, `"concurrency": -100, "whitelist"`, "mojang.concurrency"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			path := writeConfig(t, strings.Replace(validConfigJSON, tc.from, tc.to, 1))
			_, err := Load(path)
			if err == nil {
				t.Fatalf("expected an error mentioning %s", tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

func TestValidateRejectsUnparseableDurations(t *testing.T) {
	cases := map[string]struct{ from, to string }{
		"poll_interval":   {`"poll_interval": "10m"`, `"poll_interval": "10 minutes"`},
		"request_timeout": {`"whitelist"`, `"request_timeout": "60 secs", "whitelist"`},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			path := writeConfig(t, strings.Replace(validConfigJSON, tc.from, tc.to, 1))
			_, err := Load(path)
			if err == nil {
				t.Fatalf("expected an error for an unparseable %s", name)
			}
			if !strings.Contains(err.Error(), name) {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

func TestValidateRejectsTooSmallPollInterval(t *testing.T) {
	path := writeConfig(t, strings.Replace(validConfigJSON, `"poll_interval": "10m"`, `"poll_interval": "1s"`, 1))
	if _, err := Load(path); err == nil {
		t.Fatal("expected an error for a 1s poll interval")
	}
}

func TestValidateRejectsBadNamespace(t *testing.T) {
	for _, ns := range []string{"MineCraft", "mine/../craft", "mine craft", "-minecraft", ""} {
		t.Run(ns, func(t *testing.T) {
			path := writeConfig(t, strings.Replace(validConfigJSON, `"namespace": "minecraft"`, `"namespace": "`+ns+`"`, 1))
			cfg, err := Load(path)
			if ns == "" {
				// An empty namespace falls back to the default rather than failing.
				if err != nil {
					t.Fatalf("empty namespace should be defaulted, got: %v", err)
				}
				if cfg.Server.Namespace != DefaultNamespace {
					t.Fatalf("namespace = %q, want %q", cfg.Server.Namespace, DefaultNamespace)
				}
				return
			}
			if err == nil {
				t.Fatalf("expected an error for namespace %q", ns)
			}
		})
	}
}

func TestValidateRejectsUnsupportedProtocol(t *testing.T) {
	body := strings.Replace(validConfigJSON, `"mojang": {`, `"protocols": {"enabled": ["v013"]}, "mojang": {`, 1)
	_, err := Load(writeConfig(t, body))
	if err == nil || !strings.Contains(err.Error(), "v013") {
		t.Fatalf("expected an unsupported-protocol error, got: %v", err)
	}
}

// All implemented protocol versions are selectable, and an empty list still defaults to the
// current one rather than failing.
func TestValidateAcceptsImplementedProtocols(t *testing.T) {
	for _, protocols := range [][]string{{"v010"}, {"v011"}, {"v012"}, {"v010", "v011", "v012"}} {
		quoted, err := json.Marshal(protocols)
		if err != nil {
			t.Fatalf("marshal %v: %v", protocols, err)
		}
		body := strings.Replace(validConfigJSON, `"mojang": {`, `"protocols": {"enabled": `+string(quoted)+`}, "mojang": {`, 1)
		cfg, err := Load(writeConfig(t, body))
		if err != nil {
			t.Fatalf("protocols %v should be accepted, got: %v", protocols, err)
		}
		if len(cfg.Protocols.Enabled) != len(protocols) {
			t.Fatalf("protocols %v round-tripped as %v", protocols, cfg.Protocols.Enabled)
		}
	}

	body := strings.Replace(validConfigJSON, `"mojang": {`, `"protocols": {"enabled": []}, "mojang": {`, 1)
	cfg, err := Load(writeConfig(t, body))
	if err != nil {
		t.Fatalf("an empty protocol list should fall back to the default, got: %v", err)
	}
	if len(cfg.Protocols.Enabled) != 1 || cfg.Protocols.Enabled[0] != "v011" {
		t.Fatalf("empty protocol list should default to [v011], got %v", cfg.Protocols.Enabled)
	}
}

func TestValidateRejectsPieceLengthAboveLimit(t *testing.T) {
	body := strings.Replace(validConfigJSON, `"mojang": {`, `"packer": {"piece_length": 1073741824}, "mojang": {`, 1)
	_, err := Load(writeConfig(t, body))
	if err == nil || !strings.Contains(err.Error(), "piece_length") {
		t.Fatalf("expected a piece_length error, got: %v", err)
	}
}

func TestValidateRejectsDuplicateBucketNames(t *testing.T) {
	body := strings.Replace(validConfigJSON,
		`{"name": "local", "type": "local", "enabled": true, "public_base_url": "http://127.0.0.1:8080", "local_dir": "./out"}`,
		`{"name": "local", "type": "local", "enabled": true, "public_base_url": "http://127.0.0.1:8080", "local_dir": "./out"},
		 {"name": "local", "type": "local", "enabled": false, "public_base_url": "http://a.example.com", "local_dir": "./out2"}`, 1)
	_, err := Load(writeConfig(t, body))
	if err == nil || !strings.Contains(err.Error(), "duplicate bucket name") {
		t.Fatalf("expected a duplicate-name error, got: %v", err)
	}
}

func TestValidateRejectsSharedLocalDir(t *testing.T) {
	body := strings.Replace(validConfigJSON,
		`{"name": "local", "type": "local", "enabled": true, "public_base_url": "http://127.0.0.1:8080", "local_dir": "./out"}`,
		`{"name": "local", "type": "local", "enabled": true, "public_base_url": "http://127.0.0.1:8080", "local_dir": "./out"},
		 {"name": "second", "type": "local", "enabled": true, "public_base_url": "http://a.example.com", "local_dir": "./out/"}`, 1)
	_, err := Load(writeConfig(t, body))
	if err == nil || !strings.Contains(err.Error(), "share local_dir") {
		t.Fatalf("expected a shared local_dir error, got: %v", err)
	}
}

func TestValidateRejectsUnknownBucketType(t *testing.T) {
	body := strings.Replace(validConfigJSON, `"type": "local"`, `"type": "gopher"`, 1)
	_, err := Load(writeConfig(t, body))
	if err == nil || !strings.Contains(err.Error(), "unsupported type") {
		t.Fatalf("expected an unsupported-type error, got: %v", err)
	}
}

func TestValidateRejectsS3BucketWithoutCredentials(t *testing.T) {
	body := strings.Replace(validConfigJSON,
		`{"name": "local", "type": "local", "enabled": true, "public_base_url": "http://127.0.0.1:8080", "local_dir": "./out"}`,
		`{"name": "local", "type": "local", "enabled": true, "public_base_url": "http://127.0.0.1:8080", "local_dir": "./out"},
		 {"name": "r2", "type": "s3", "enabled": true, "endpoint": "https://r2.example.com", "bucket": "b", "public_base_url": "https://cdn.example.com"}`, 1)
	_, err := Load(writeConfig(t, body))
	if err == nil || !strings.Contains(err.Error(), "no credentials") {
		t.Fatalf("expected a missing-credentials error, got: %v", err)
	}
}

func TestValidateResolvesBucketCredentialsFromEnv(t *testing.T) {
	t.Setenv("MF_TEST_AK", "ak-from-env")
	t.Setenv("MF_TEST_SK", "sk-from-env")
	body := strings.Replace(validConfigJSON,
		`{"name": "local", "type": "local", "enabled": true, "public_base_url": "http://127.0.0.1:8080", "local_dir": "./out"}`,
		`{"name": "local", "type": "local", "enabled": true, "public_base_url": "http://127.0.0.1:8080", "local_dir": "./out"},
		 {"name": "r2", "type": "s3", "enabled": true, "endpoint": "https://r2.example.com", "bucket": "b", "public_base_url": "https://cdn.example.com", "access_key_env": "MF_TEST_AK", "secret_key_env": "MF_TEST_SK"}`, 1)
	cfg, err := Load(writeConfig(t, body))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if got := cfg.Buckets[1].ResolvedAccessKey(); got != "ak-from-env" {
		t.Fatalf("resolved access key = %q, want ak-from-env", got)
	}
}

func TestValidateRejectsServeDirThatNoBucketWrites(t *testing.T) {
	// The classic deployment bug: the provider publishes into ./out but serves ./other, so every
	// client gets a 404 while /healthz says ok.
	body := strings.Replace(validConfigJSON, `"http_listen": ""`, `"http_listen": ":8080", "http_serve_dir": "./other"`, 1)
	_, err := Load(writeConfig(t, body))
	if err == nil || !strings.Contains(err.Error(), "http_serve_dir") {
		t.Fatalf("expected a serve_dir error, got: %v", err)
	}

	ok := strings.Replace(validConfigJSON, `"http_listen": ""`, `"http_listen": ":8080", "http_serve_dir": "./out/"`, 1)
	cfg, err := Load(writeConfig(t, ok))
	if err != nil {
		t.Fatalf("serve_dir pointing at a bucket local_dir should be accepted: %v", err)
	}
	if cfg.Server.HTTPServeDir != "out" && cfg.Server.HTTPServeDir != "./out" {
		t.Fatalf("serve_dir = %q, want it cleaned to the bucket local_dir", cfg.Server.HTTPServeDir)
	}
}

func TestValidateDefaultsWorkerIDToTheSameValueAsDefaultConfig(t *testing.T) {
	path := writeConfig(t, strings.Replace(validConfigJSON, `"namespace": "minecraft"`, `"namespace": "minecraft", "worker_id": ""`, 1))
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.Server.WorkerID != DefaultConfig().Server.WorkerID {
		t.Fatalf("worker_id default = %q, want %q", cfg.Server.WorkerID, DefaultConfig().Server.WorkerID)
	}
}

func TestValidateDefaultsConcurrencyToTheSameValueAsDefaultConfig(t *testing.T) {
	path := writeConfig(t, strings.Replace(validConfigJSON, `"whitelist"`, `"concurrency": 0, "whitelist"`, 1))
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.Mojang.Concurrency != DefaultConfig().Mojang.Concurrency {
		t.Fatalf("concurrency default = %d, want %d", cfg.Mojang.Concurrency, DefaultConfig().Mojang.Concurrency)
	}
}

// A magnet link without &tr= is a dead end for a client that has no peers yet, and the
// specification requires at least one. Empty trackers must therefore not reach the packer.
func TestValidateRejectsEmptyTrackers(t *testing.T) {
	path := writeConfig(t, strings.Replace(validConfigJSON,
		`"mojang": {`,
		`"packer": {"trackers": []},
  "mojang": {`, 1))
	_, err := Load(path)
	if err == nil {
		t.Fatal("expected an error for an empty tracker list")
	}
	if !strings.Contains(err.Error(), "packer.trackers") {
		t.Fatalf("error should name packer.trackers, got: %v", err)
	}
}

// The .torrent is built once from packer.trackers. A bucket that advertises a different magnet
// list would contradict the announce list inside the very torrent it serves.
func TestValidateRejectsPerBucketTrackers(t *testing.T) {
	path := writeConfig(t, strings.Replace(validConfigJSON,
		`"local_dir": "./out"}`,
		`"local_dir": "./out", "trackers": ["https://other.example.com/announce"]}`, 1))
	_, err := Load(path)
	if err == nil {
		t.Fatal("expected an error for bucket-specific trackers")
	}
	if !strings.Contains(err.Error(), "not supported") {
		t.Fatalf("error should explain that per-bucket trackers are unsupported, got: %v", err)
	}
}

// The same list spelled out on a bucket is harmless and must stay accepted, so an existing config
// that duplicated packer.trackers keeps loading.
func TestValidateAcceptsDuplicateOfGlobalTrackersOnBucket(t *testing.T) {
	global := DefaultConfig().Packer.Trackers[0]
	body := strings.Replace(validConfigJSON, `"mojang": {`, `"packer": {"trackers": ["`+global+`"]},
  "mojang": {`, 1)
	body = strings.Replace(body, `"local_dir": "./out"}`,
		`"local_dir": "./out", "trackers": ["`+global+`"]}`, 1)
	if _, err := Load(writeConfig(t, body)); err != nil {
		t.Fatalf("a bucket repeating packer.trackers must be accepted, got: %v", err)
	}
}

// UDP trackers are the common case in the wild. Restricting packer.trackers to http(s) rejected
// every real-world announce list, which is exactly the bug this pins down.
func TestValidateAcceptsUDPTrackers(t *testing.T) {
	path := writeConfig(t, strings.Replace(validConfigJSON,
		`"mojang": {`,
		`"packer": {"trackers": ["udp://tracker.opentrackr.org:1337/announce", "https://tracker.example.com/announce"]},
  "mojang": {`, 1))
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("udp:// tracker was rejected: %v", err)
	}
	if len(cfg.Packer.Trackers) != 2 {
		t.Fatalf("trackers = %v, want both entries kept", cfg.Packer.Trackers)
	}
}

func TestValidateRejectsUnsupportedTrackerScheme(t *testing.T) {
	for _, tracker := range []string{
		"ws://tracker.example.com/announce",
		"tracker.example.com/announce",
		"udp://tracker.example.com/announce", // udp needs an explicit port
	} {
		t.Run(tracker, func(t *testing.T) {
			path := writeConfig(t, strings.Replace(validConfigJSON,
				`"mojang": {`,
				`"packer": {"trackers": ["`+tracker+`"]},
  "mojang": {`, 1))
			if _, err := Load(path); err == nil {
				t.Fatalf("tracker %q was accepted", tracker)
			}
		})
	}
}

func TestValidateRejectsOutOfRangeRetrySettings(t *testing.T) {
	for _, tc := range []struct{ name, field, want string }{
		{"too many attempts", `"mojang": {"max_attempts": 21,`, "max_attempts"},
		{"negative attempts", `"mojang": {"max_attempts": -1,`, "max_attempts"},
		{"stall too small", `"mojang": {"stall_timeout": "1s",`, "stall_timeout"},
		{"stall unparseable", `"mojang": {"stall_timeout": "a minute",`, "stall_timeout"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := writeConfig(t, strings.Replace(validConfigJSON, `"mojang": {`, tc.field, 1))
			_, err := Load(path)
			if err == nil {
				t.Fatalf("%s was accepted", tc.name)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %q does not name %s", err, tc.want)
			}
		})
	}
}

func TestValidateDefaultsRetrySettings(t *testing.T) {
	cfg, err := Load(writeConfig(t, validConfigJSON))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Mojang.MaxAttempts != DefaultMaxAttempts {
		t.Fatalf("max_attempts = %d, want %d", cfg.Mojang.MaxAttempts, DefaultMaxAttempts)
	}
	if cfg.Mojang.StallTimeout != DefaultStallTimeout {
		t.Fatalf("stall_timeout = %q, want %q", cfg.Mojang.StallTimeout, DefaultStallTimeout)
	}
}

func controlPlaneConfigJSON(t *testing.T, publicKey, url, tokenEnv string, localBucket bool) string {
	t.Helper()
	bucket := `{"name":"r2","type":"s3","enabled":true,"public_base_url":"https://compass.nodest.one","bucket":"ncs","endpoint":"https://account.r2.cloudflarestorage.com","region":"auto","access_key":"ak","secret_key":"sk","force_path_style":true}`
	if localBucket {
		bucket = `{"name":"local","type":"local","enabled":true,"public_base_url":"https://local.example.com","local_dir":"./out"}`
	}
	return fmt.Sprintf(`{
  "server": {"worker_id":"w1","namespace":"minecraft","poll_interval":"10m","http_listen":":8080","http_serve_dir":""},
  "storage": {"cache_dir":"./cache","state_file":"./state.json"},
  "protocols": {"enabled":["v011"]},
  "mojang": {"whitelist":{"allow_types":["release"],"major_versions":["1.21"]}},
  "minisign": {"private_key_path":"./keys/minisign.key","auto_generate":false},
  "control_plane": {"enabled":true,"url":%q,"token_env":%q,"public_key":%q,"request_timeout":"30s"},
  "buckets": [%s]
}`, url, tokenEnv, publicKey, bucket)
}

func TestValidateControlPlaneConfig(t *testing.T) {
	kp, err := signer.GenerateKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("MF_CP_TOKEN", "token")

	cfg, err := Load(writeConfig(t, controlPlaneConfigJSON(t, kp.PublicKeyString(), "https://flux.nodest.one/", "MF_CP_TOKEN", false)))
	if err != nil {
		t.Fatalf("valid control-plane config rejected: %v", err)
	}
	if cfg.ControlPlane.URL != "https://flux.nodest.one" {
		t.Fatalf("control_plane.url = %q, want trailing slash trimmed", cfg.ControlPlane.URL)
	}
	if cfg.Server.HTTPServeDir != "" {
		t.Fatalf("empty http_serve_dir in control-plane mode was rewritten to %q", cfg.Server.HTTPServeDir)
	}

	t.Run("missing token env value", func(t *testing.T) {
		path := writeConfig(t, controlPlaneConfigJSON(t, kp.PublicKeyString(), "https://flux.nodest.one", "MF_CP_OTHER_TOKEN", false))
		_, err := Load(path)
		if err == nil || !strings.Contains(err.Error(), "MF_CP_OTHER_TOKEN") {
			t.Fatalf("expected missing token env error, got: %v", err)
		}
	})
	t.Run("URL with path", func(t *testing.T) {
		path := writeConfig(t, controlPlaneConfigJSON(t, kp.PublicKeyString(), "https://flux.nodest.one/api", "MF_CP_TOKEN", false))
		_, err := Load(path)
		if err == nil || !strings.Contains(err.Error(), "origin URL") {
			t.Fatalf("expected origin URL error, got: %v", err)
		}
	})
	t.Run("missing public key", func(t *testing.T) {
		path := writeConfig(t, controlPlaneConfigJSON(t, "", "https://flux.nodest.one", "MF_CP_TOKEN", false))
		_, err := Load(path)
		if err == nil || !strings.Contains(err.Error(), "control_plane.public_key") {
			t.Fatalf("expected public key error, got: %v", err)
		}
	})
	t.Run("invalid public key", func(t *testing.T) {
		path := writeConfig(t, controlPlaneConfigJSON(t, "not-a-key", "https://flux.nodest.one", "MF_CP_TOKEN", false))
		_, err := Load(path)
		if err == nil || !strings.Contains(err.Error(), "control_plane.public_key") {
			t.Fatalf("expected public key error, got: %v", err)
		}
	})
	t.Run("local bucket enabled", func(t *testing.T) {
		path := writeConfig(t, controlPlaneConfigJSON(t, kp.PublicKeyString(), "https://flux.nodest.one", "MF_CP_TOKEN", true))
		_, err := Load(path)
		if err == nil || !strings.Contains(err.Error(), "cannot be enabled in control_plane mode") {
			t.Fatalf("expected local-bucket rejection, got: %v", err)
		}
	})
}
