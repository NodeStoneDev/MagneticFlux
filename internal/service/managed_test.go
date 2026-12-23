package service

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/NodeStoneDev/magneticflux/internal/config"
	"github.com/NodeStoneDev/magneticflux/internal/controlplane"
	"github.com/NodeStoneDev/magneticflux/internal/signer"
)

type fakeBootstrapClient struct {
	resp  *controlplane.BootstrapResponse
	err   error
	calls int
}

func (f *fakeBootstrapClient) Bootstrap(context.Context) (*controlplane.BootstrapResponse, error) {
	f.calls++
	if f.err != nil {
		return nil, f.err
	}
	return f.resp, nil
}

func managedTestBootstrap(t *testing.T, kp *signer.KeyPair, configJSON []byte, version int64, state string) *controlplane.BootstrapResponse {
	t.Helper()
	return &controlplane.BootstrapResponse{
		Name:                "worker-cn-s4",
		GeneratedBy:         "ncs-magneticflux-worker-cn-s4",
		Namespace:           "minecraft",
		Buckets:             []string{"asxz-r2"},
		ConfigVersion:       version,
		StateVersion:        state,
		RefreshAfterSeconds: 86400,
		Config:              configJSON,
		Credentials: map[string]controlplane.BootstrapCredentials{
			"asxz-r2": {
				Endpoint:       "https://account.r2.cloudflarestorage.com",
				Region:         "auto",
				Bucket:         "ncs",
				Prefix:         "",
				ForcePathStyle: true,
				AccessKey:      "managed-ak",
				SecretKey:      "managed-sk",
			},
		},
	}
}

func managedTestConfigJSON(t *testing.T, kp *signer.KeyPair) []byte {
	t.Helper()
	cfg := config.DefaultConfig()
	cfg.Server.WorkerID = "placeholder-worker"
	cfg.Server.Namespace = "placeholder-namespace"
	cfg.Server.PollInterval = "10m"
	cfg.Server.HTTPListen = ""
	cfg.Server.HTTPServeDir = ""
	cfg.Storage.CacheDir = t.TempDir()
	cfg.Storage.StateFile = t.TempDir() + "/state.json"
	cfg.Protocols.Enabled = []string{"v010", "v011"}
	cfg.Minisign.PrivateKeyPath = "./keys/minisign.key"
	cfg.Minisign.AutoGenerate = false
	cfg.ControlPlane = &config.ControlPlaneConfig{
		Enabled:        true,
		URL:            "https://stale.example",
		TokenEnv:       "STALE_TOKEN",
		PublicKey:      kp.PublicKeyString(),
		RequestTimeout: "30s",
	}
	// Stored config deliberately has stale env-var credential names; managed credentials must
	// override and clear them instead of letting the process environment win.
	cfg.Buckets = []config.BucketConfig{{
		Name:           "asxz-r2",
		Type:           "s3",
		Enabled:        true,
		PublicBaseURL:  "https://compass.nodest.one",
		Endpoint:       "https://stale-endpoint.example",
		Region:         "stale",
		Bucket:         "stale",
		AccessKeyEnv:   "STALE_S3_ACCESS",
		SecretKeyEnv:   "STALE_S3_SECRET",
		ForcePathStyle: false,
	}}
	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatalf("marshal managed test config: %v", err)
	}
	return raw
}

func TestBuildManagedConfigMergesCredentialsAndIdentity(t *testing.T) {
	t.Setenv("MAGNETICFLUX_TOKEN", "test-token")
	t.Setenv("STALE_S3_ACCESS", "wrong-env-ak")
	t.Setenv("STALE_S3_SECRET", "wrong-env-sk")
	kp, err := signer.GenerateKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	raw := managedTestConfigJSON(t, kp)
	resp := managedTestBootstrap(t, kp, raw, 3, "state-3")

	cfg, err := BuildManagedConfig(resp, "https://flux.nodest.one", "MAGNETICFLUX_TOKEN")
	if err != nil {
		t.Fatalf("BuildManagedConfig: %v", err)
	}
	if cfg.Server.WorkerID != resp.GeneratedBy || cfg.Server.Namespace != resp.Namespace {
		t.Fatalf("identity = (%q, %q), want (%q, %q)", cfg.Server.WorkerID, cfg.Server.Namespace, resp.GeneratedBy, resp.Namespace)
	}
	if cfg.ControlPlane == nil || cfg.ControlPlane.URL != "https://flux.nodest.one" || cfg.ControlPlane.TokenEnv != "MAGNETICFLUX_TOKEN" {
		t.Fatalf("control_plane = %+v", cfg.ControlPlane)
	}
	b := cfg.Buckets[0]
	if b.Endpoint != "https://account.r2.cloudflarestorage.com" || b.Bucket != "ncs" || b.Region != "auto" || !b.ForcePathStyle {
		t.Fatalf("bucket metadata was not replaced from credentials: %+v", b)
	}
	if b.AccessKey != "managed-ak" || b.SecretKey != "managed-sk" {
		t.Fatalf("bucket credentials = (%q, %q), want managed values", b.AccessKey, b.SecretKey)
	}
	if b.AccessKeyEnv != "" || b.SecretKeyEnv != "" {
		t.Fatalf("stale credential env names survived: %q %q", b.AccessKeyEnv, b.SecretKeyEnv)
	}
	if b.ResolvedAccessKey() != "managed-ak" || b.ResolvedSecretKey() != "managed-sk" {
		t.Fatalf("environment overrode managed credentials: (%q, %q)", b.ResolvedAccessKey(), b.ResolvedSecretKey())
	}
}

func TestBuildManagedConfigRejectsMismatches(t *testing.T) {
	t.Setenv("MAGNETICFLUX_TOKEN", "test-token")
	kp, err := signer.GenerateKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	baseRaw := managedTestConfigJSON(t, kp)

	withResp := func(mutate func(*controlplane.BootstrapResponse)) *controlplane.BootstrapResponse {
		resp := managedTestBootstrap(t, kp, baseRaw, 1, "state-1")
		mutate(resp)
		return resp
	}
	cases := map[string]*controlplane.BootstrapResponse{
		"missing response":       nil,
		"missing generatedBy":    withResp(func(r *controlplane.BootstrapResponse) { r.GeneratedBy = "" }),
		"missing config":         withResp(func(r *controlplane.BootstrapResponse) { r.Config = nil }),
		"missing stateVersion":   withResp(func(r *controlplane.BootstrapResponse) { r.StateVersion = "" }),
		"missing credentials":    withResp(func(r *controlplane.BootstrapResponse) { r.Credentials = nil }),
		"extra credential":       withResp(func(r *controlplane.BootstrapResponse) { r.Credentials["other"] = r.Credentials["asxz-r2"] }),
		"missing machine bucket": withResp(func(r *controlplane.BootstrapResponse) { r.Buckets = []string{"asxz-r2", "second"} }),
		"missing creds field":    withResp(func(r *controlplane.BootstrapResponse) { delete(r.Credentials, "asxz-r2") }),
		"incomplete creds": withResp(func(r *controlplane.BootstrapResponse) {
			c := r.Credentials["asxz-r2"]
			c.SecretKey = ""
			r.Credentials["asxz-r2"] = c
		}),
	}
	for name, resp := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := BuildManagedConfig(resp, "https://flux.nodest.one", "MAGNETICFLUX_TOKEN"); err == nil {
				t.Fatal("expected managed config rejection")
			}
		})
	}

	t.Run("unknown config field", func(t *testing.T) {
		var obj map[string]any
		if err := json.Unmarshal(baseRaw, &obj); err != nil {
			t.Fatal(err)
		}
		obj["surprise"] = true
		raw, err := json.Marshal(obj)
		if err != nil {
			t.Fatal(err)
		}
		resp := managedTestBootstrap(t, kp, raw, 1, "state-1")
		if _, err := BuildManagedConfig(resp, "https://flux.nodest.one", "MAGNETICFLUX_TOKEN"); err == nil || !strings.Contains(err.Error(), "surprise") {
			t.Fatalf("expected unknown field error, got %v", err)
		}
	})
}

func TestManagedManagerBootstrapRefreshAndClear(t *testing.T) {
	t.Setenv("MAGNETICFLUX_TOKEN", "test-token")
	kp, err := signer.GenerateKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	raw1 := managedTestConfigJSON(t, kp)
	resp1 := managedTestBootstrap(t, kp, raw1, 1, "state-1")
	client := &fakeBootstrapClient{resp: resp1}
	current := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	newCalls := 0
	mgr := NewManagedManager(client, "https://flux.nodest.one")
	mgr.now = func() time.Time { return current }
	mgr.logf = func(string, ...any) {}
	mgr.newService = func(cfg *config.Config) (*ProviderService, error) {
		newCalls++
		return &ProviderService{cfg: cfg, publicKey: cfg.ControlPlane.PublicKey}, nil
	}

	if err := mgr.Bootstrap(context.Background()); err != nil {
		t.Fatalf("Bootstrap: %v", err)
	}
	first := mgr.Service()
	if first == nil || newCalls != 1 {
		t.Fatalf("service=%v newCalls=%d", first, newCalls)
	}
	if got := mgr.NextRefresh(); !got.Equal(current.Add(24 * time.Hour)) {
		t.Fatalf("NextRefresh = %s, want %s", got, current.Add(24*time.Hour))
	}

	// Same stateVersion/configVersion: no rebuild, but the refresh deadline moves.
	current = current.Add(2 * time.Hour)
	changed, err := mgr.Refresh(context.Background())
	if err != nil || changed {
		t.Fatalf("unchanged Refresh = (%v, %v), want (false, nil)", changed, err)
	}
	if mgr.Service() != first || newCalls != 1 {
		t.Fatalf("unchanged refresh rebuilt service: ptrSame=%v newCalls=%d", mgr.Service() == first, newCalls)
	}
	if got := mgr.NextRefresh(); !got.Equal(current.Add(24 * time.Hour)) {
		t.Fatalf("NextRefresh after unchanged refresh = %s", got)
	}

	// Changed configVersion/stateVersion and credentials: rebuild with new secrets.
	resp2 := managedTestBootstrap(t, kp, raw1, 2, "state-2")
	cred := resp2.Credentials["asxz-r2"]
	cred.AccessKey = "rotated-ak"
	cred.SecretKey = "rotated-sk"
	resp2.Credentials["asxz-r2"] = cred
	resp2.RefreshAfterSeconds = 3600
	client.resp = resp2
	current = current.Add(30 * time.Minute)
	changed, err = mgr.Refresh(context.Background())
	if err != nil || !changed {
		t.Fatalf("changed Refresh = (%v, %v), want (true, nil)", changed, err)
	}
	second := mgr.Service()
	if second == nil || second == first || newCalls != 2 {
		t.Fatalf("service wasn't rebuilt: ptrSame=%v newCalls=%d", second == first, newCalls)
	}
	if second.cfg.Buckets[0].AccessKey != "rotated-ak" || second.cfg.Buckets[0].SecretKey != "rotated-sk" {
		t.Fatalf("new service did not receive rotated credentials")
	}
	if got := mgr.RefreshAfter(); got != time.Hour {
		t.Fatalf("RefreshAfter = %s, want 1h", got)
	}

	// Revoked token: manager clears everything and returns an error.
	client.err = &controlplane.APIError{StatusCode: 401, Code: "unauthorized", Message: "machine token is revoked"}
	_, err = mgr.Refresh(context.Background())
	if err == nil || !strings.Contains(err.Error(), "token") {
		t.Fatalf("revoked refresh error = %v", err)
	}
	if mgr.Service() != nil || mgr.Config() != nil {
		t.Fatal("revoked token did not clear managed service/config")
	}
	if !mgr.NextRefresh().IsZero() || mgr.RefreshAfter() != 0 {
		t.Fatal("revoked token did not clear refresh state")
	}
	if newCalls != 2 {
		t.Fatalf("newService called %d times after failure, want 2", newCalls)
	}
}

func TestManagedManagerBootstrapFailuresLeaveNothing(t *testing.T) {
	t.Setenv("MAGNETICFLUX_TOKEN", "test-token")
	kp, err := signer.GenerateKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	raw := managedTestConfigJSON(t, kp)

	t.Run("worker unreachable", func(t *testing.T) {
		client := &fakeBootstrapClient{err: errors.New("dial tcp: connection refused")}
		mgr := NewManagedManager(client, "https://flux.nodest.one")
		mgr.logf = func(string, ...any) {}
		mgr.newService = func(*config.Config) (*ProviderService, error) {
			t.Fatal("newService must not run when bootstrap fails")
			return nil, nil
		}
		if err := mgr.Bootstrap(context.Background()); err == nil || !strings.Contains(err.Error(), "cleared") {
			t.Fatalf("Bootstrap error = %v", err)
		}
		if mgr.Service() != nil || mgr.Config() != nil {
			t.Fatal("failed bootstrap kept managed state")
		}
	})

	t.Run("new service fails", func(t *testing.T) {
		resp := managedTestBootstrap(t, kp, raw, 1, "state-1")
		client := &fakeBootstrapClient{resp: resp}
		mgr := NewManagedManager(client, "https://flux.nodest.one")
		mgr.logf = func(string, ...any) {}
		mgr.newService = func(*config.Config) (*ProviderService, error) {
			return nil, errors.New("worker /v1/status rejected token")
		}
		if err := mgr.Bootstrap(context.Background()); err == nil {
			t.Fatal("expected bootstrap service failure")
		}
		if mgr.Service() != nil || mgr.Config() != nil {
			t.Fatal("failed service initialization kept managed state")
		}
	})

	t.Run("listener change requires restart", func(t *testing.T) {
		resp1 := managedTestBootstrap(t, kp, raw, 1, "state-1")
		client := &fakeBootstrapClient{resp: resp1}
		mgr := NewManagedManager(client, "https://flux.nodest.one")
		mgr.logf = func(string, ...any) {}
		mgr.newService = func(cfg *config.Config) (*ProviderService, error) {
			return &ProviderService{cfg: cfg, publicKey: cfg.ControlPlane.PublicKey}, nil
		}
		if err := mgr.Bootstrap(context.Background()); err != nil {
			t.Fatalf("Bootstrap: %v", err)
		}
		var obj map[string]any
		if err := json.Unmarshal(raw, &obj); err != nil {
			t.Fatal(err)
		}
		server := obj["server"].(map[string]any)
		server["http_listen"] = ":9090"
		raw2, err := json.Marshal(obj)
		if err != nil {
			t.Fatal(err)
		}
		resp2 := managedTestBootstrap(t, kp, raw2, 2, "state-2")
		client.resp = resp2
		if _, err := mgr.Refresh(context.Background()); err == nil || !strings.Contains(err.Error(), "restart required") {
			t.Fatalf("listener change error = %v", err)
		}
		if mgr.Service() != nil || mgr.Config() != nil {
			t.Fatal("listener change did not fail closed")
		}
	})

	t.Run("identity change fails closed", func(t *testing.T) {
		resp1 := managedTestBootstrap(t, kp, raw, 1, "state-1")
		client := &fakeBootstrapClient{resp: resp1}
		mgr := NewManagedManager(client, "https://flux.nodest.one")
		mgr.logf = func(string, ...any) {}
		mgr.newService = func(cfg *config.Config) (*ProviderService, error) {
			return &ProviderService{cfg: cfg, publicKey: cfg.ControlPlane.PublicKey}, nil
		}
		if err := mgr.Bootstrap(context.Background()); err != nil {
			t.Fatalf("Bootstrap: %v", err)
		}
		resp2 := managedTestBootstrap(t, kp, raw, 2, "state-2")
		resp2.GeneratedBy = "another-worker"
		client.resp = resp2
		if _, err := mgr.Refresh(context.Background()); err == nil || !strings.Contains(err.Error(), "identity") {
			t.Fatalf("identity change error = %v", err)
		}
		if mgr.Service() != nil || mgr.Config() != nil {
			t.Fatal("identity change did not fail closed")
		}
	})
}

func TestNeedsCredentialRefresh(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"worker 401", &controlplane.APIError{StatusCode: 401, Code: "unauthorized", Message: "revoked"}, true},
		{"worker 403", &controlplane.APIError{StatusCode: 403, Code: "namespace_mismatch"}, true},
		{"worker 500", &controlplane.APIError{StatusCode: 500, Code: "internal"}, false},
		{"s3 put 403", errors.New(`PUT https://example/object failed with status 403: denied`), true},
		{"s3 get 401", errors.New(`GET https://example/object failed with status 401: denied`), true},
		{"other", errors.New("dial tcp: timeout"), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := NeedsCredentialRefresh(tc.err); got != tc.want {
				t.Fatalf("NeedsCredentialRefresh(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}
