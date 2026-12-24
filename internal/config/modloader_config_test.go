package config

import (
	"path/filepath"
	"strings"
	"testing"
)

const validModloaderConfigJSON = `{
  "server": {"namespace": "modloader_fabric", "poll_interval": "10m", "http_listen": ""},
  "storage": {"cache_dir": "./cache", "state_file": "./state.json"},
  "protocols": {"enabled": ["v012"]},
  "packer": {
    "piece_length": 65536,
    "web_seed_mirrors": {
      "maven.fabricmc.net": [
        {"from": "", "to": ["https://mirror.example/bmclapi"], "note": "base"},
        {"from": "com/mojang/", "to": [], "note": "local"}
      ]
    }
  },
  "modloader": {
    "fabric_meta_base": "https://meta.fabricmc.net",
    "fabric_maven_base": "https://maven.fabricmc.net/"
  },
  "minisign": {"private_key_path": "./keys/minisign.key"},
  "buckets": [
    {"name": "local", "type": "local", "enabled": true, "public_base_url": "http://127.0.0.1:8080", "local_dir": "./out"}
  ]
}`

func decodeModloaderConfig(t *testing.T, body string) (*Config, error) {
	t.Helper()
	cfg, err := DecodeJSON([]byte(body), "test")
	if err != nil {
		t.Fatalf("DecodeJSON: %v", err)
	}
	return cfg, cfg.Validate()
}

func TestModloaderConfigValid(t *testing.T) {
	cfg, err := decodeModloaderConfig(t, validModloaderConfigJSON)
	if err != nil {
		t.Fatalf("valid mod-loader config rejected: %v", err)
	}
	if cfg.Packer.PieceLength != 65536 {
		t.Fatalf("piece = %d", cfg.Packer.PieceLength)
	}
	mounts := cfg.Packer.WebSeedMirrors["maven.fabricmc.net"]
	if len(mounts) != 2 || len(mounts[0].To) != 1 || mounts[1].From != "com/mojang/" || mounts[1].To == nil || len(mounts[1].To) != 0 {
		t.Fatalf("mounts = %#v", mounts)
	}
	if cfg.Modloader.FabricMetaBase != "https://meta.fabricmc.net" {
		t.Fatalf("fabric meta base = %q", cfg.Modloader.FabricMetaBase)
	}
}

func TestModloaderConfigEmptyWhitelistIsAllowed(t *testing.T) {
	body := strings.Replace(validModloaderConfigJSON, `"minisign"`, `"mojang": {"whitelist": {"allow_types": [], "major_versions": [], "exact_versions": [], "max_major_groups": 0, "max_versions_per_major": 0}}, "minisign"`, 1)
	cfg, err := decodeModloaderConfig(t, body)
	if err != nil {
		t.Fatalf("mod-loader config with empty whitelist rejected: %v", err)
	}
	if len(cfg.Mojang.Whitelist.AllowTypes) != 0 || len(cfg.Mojang.Whitelist.MajorVersions) != 0 {
		t.Fatalf("whitelist not empty: %+v", cfg.Mojang.Whitelist)
	}
}

func TestModloaderConfigRequiresOnlyV012(t *testing.T) {
	cfg, err := DecodeJSON([]byte(validModloaderConfigJSON), "test")
	if err != nil {
		t.Fatal(err)
	}
	cfg.Protocols.Enabled = []string{"v011"}
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "requires protocols.enabled") {
		t.Fatalf("v011 mod-loader config error = %v", err)
	}
	for _, enabled := range [][]string{{"v010", "v012"}, {"v012", "v011"}, {}} {
		cfg.Protocols.Enabled = enabled
		if err := cfg.Validate(); err == nil {
			t.Fatalf("protocols %v accepted for mod-loader namespace", enabled)
		}
	}
}

func TestModloaderConfigRequiresPieceLength65536(t *testing.T) {
	cfg, err := DecodeJSON([]byte(validModloaderConfigJSON), "test")
	if err != nil {
		t.Fatal(err)
	}
	cfg.Packer.PieceLength = 16384
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "must be 65536") {
		t.Fatalf("piece 16384 error = %v", err)
	}
}

func TestNonModloaderEmptyWhitelistStillRejected(t *testing.T) {
	body := strings.Replace(validModloaderConfigJSON, `"namespace": "modloader_fabric"`, `"namespace": "minecraft"`, 1)
	body = strings.Replace(body, `"protocols": {"enabled": ["v012"]}`, `"protocols": {"enabled": ["v011"]}`, 1)
	body = strings.Replace(body, `"minisign"`, `"mojang": {"whitelist": {"allow_types": [], "major_versions": [], "exact_versions": [], "max_major_groups": 0, "max_versions_per_major": 0}}, "minisign"`, 1)
	_, err := decodeModloaderConfig(t, body)
	if err == nil || !strings.Contains(err.Error(), "whitelist selects nothing") {
		t.Fatalf("empty whitelist for minecraft error = %v", err)
	}
}

func TestModloaderConfigRejectsBadEndpointsAndMirrors(t *testing.T) {
	cases := []struct {
		name string
		body string
		want string
	}{
		{"bad endpoint scheme", strings.Replace(validModloaderConfigJSON, `"fabric_meta_base": "https://meta.fabricmc.net"`, `"fabric_meta_base": "ftp://meta.fabricmc.net"`, 1), "modloader.fabric_meta_base"},
		{"uppercase mirror host", strings.Replace(validModloaderConfigJSON, `"maven.fabricmc.net"`, `"Maven.FabricMC.net"`, 1), "must be lowercase"},
		{"duplicate from", validModloaderConfigJSON, "duplicated"},
		{"missing to", strings.Replace(validModloaderConfigJSON, `{"from": "com/mojang/", "to": [], "note": "local"}`, `{"from": "com/mojang/", "note": "local"}`, 1), "must be an array"},
		{"leading slash from", strings.Replace(validModloaderConfigJSON, `"from": "com/mojang/"`, `"from": "/com/mojang/"`, 1), "must not begin"},
		{"trailing slash mirror", strings.Replace(validModloaderConfigJSON, `"https://mirror.example/bmclapi"`, `"https://mirror.example/bmclapi/"`, 1), "must not end"},
		{"unknown template", strings.Replace(validModloaderConfigJSON, `"https://mirror.example/bmclapi"`, `"https://mirror.example/${NOPE}"`, 1), "unknown template variable"},
		{"lone dollar", strings.Replace(validModloaderConfigJSON, `"https://mirror.example/bmclapi"`, `"https://mirror.example/price$"`, 1), "lone \"$\""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := tc.body
			if tc.name == "duplicate from" {
				body = strings.Replace(body, `{"from": "com/mojang/", "to": [], "note": "local"}`, `{"from": "", "to": [], "note": "duplicate"}`, 1)
			}
			_, err := decodeModloaderConfig(t, body)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want containing %q", err, tc.want)
			}
		})
	}
}

func TestModloaderConfigAcceptsMirrorTemplate(t *testing.T) {
	body := strings.Replace(validModloaderConfigJSON, `"https://mirror.example/bmclapi"`, `"https://$${literal}.mirror.example/${NAMESPACE}/${PROVIDER_URL}?x=$$"`, 1)
	if _, err := decodeModloaderConfig(t, body); err == nil {
		t.Fatal("mirror template with query was accepted")
	}
	body = strings.Replace(validModloaderConfigJSON, `"https://mirror.example/bmclapi"`, `"https://mirror.example/${NAMESPACE}/${PROVIDER_URL}"`, 1)
	if _, err := decodeModloaderConfig(t, body); err != nil {
		t.Fatalf("valid mirror template rejected: %v", err)
	}
	body = strings.Replace(validModloaderConfigJSON, `"https://mirror.example/bmclapi"`, `"${PROVIDER_URL}/bmclapi"`, 1)
	if _, err := decodeModloaderConfig(t, body); err != nil {
		t.Fatalf("PROVIDER_URL-rooted mirror template rejected: %v", err)
	}
	body = strings.Replace(validModloaderConfigJSON, `"https://mirror.example/bmclapi"`, `"https://mirror.example/$${NAMESPACE}"`, 1)
	if _, err := decodeModloaderConfig(t, body); err == nil || !strings.Contains(err.Error(), "literal dollar cannot precede") {
		t.Fatalf("\"$${\" template error = %v", err)
	}
}

func TestLoadModloaderExampleConfigs(t *testing.T) {
	for _, name := range []string{
		"config.modloader-fabric.example.json",
		"config.modloader-forge.example.json",
		"config.modloader-neoforge.example.json",
	} {
		path := filepath.Join("..", "..", "configs", name)
		cfg, err := Load(path)
		if err != nil {
			t.Fatalf("%s does not load: %v", name, err)
		}
		if !strings.HasPrefix(cfg.Server.Namespace, "modloader_") {
			t.Fatalf("%s namespace = %q", name, cfg.Server.Namespace)
		}
		if len(cfg.Packer.WebSeedMirrors) == 0 {
			t.Fatalf("%s has no web_seed_mirrors", name)
		}
		if len(cfg.Mojang.Whitelist.AllowTypes) != 0 && !strings.Contains(strings.Join(cfg.Mojang.Whitelist.MajorVersions, ","), "1.21") {
			t.Fatalf("%s unexpected whitelist %+v", name, cfg.Mojang.Whitelist)
		}
		if len(cfg.Packer.Trackers) != 1 || cfg.Packer.Trackers[0] != "https://tracker.nodest.one/announce" {
			t.Fatalf("%s trackers = %v, want the deterministic spec tracker", name, cfg.Packer.Trackers)
		}
		if cfg.Packer.CreatedBy != "NodeStone Packer" {
			t.Fatalf("%s created_by = %q, want NodeStone Packer", name, cfg.Packer.CreatedBy)
		}
	}
}
