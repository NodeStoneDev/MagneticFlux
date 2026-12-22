package service

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/NodeStoneDev/magneticflux/internal/controlplane"
	"github.com/NodeStoneDev/magneticflux/internal/signer"
)

// TestManagedEndToEndAgainstFakeWorker exercises the complete token-only path: bootstrap JSON
// -> BuildManagedConfig -> real NewProviderService -> SyncOnce -> credential rotation refresh.
// The Worker's other endpoints are served by the existing fakeWorker.
func TestManagedEndToEndAgainstFakeWorker(t *testing.T) {
	t.Setenv("MAGNETICFLUX_TOKEN", "test-token")
	kp, err := signer.GenerateKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	s3 := newFakeS3(t)
	upstream := newTinyUpstream(t)
	worker := newFakeWorker(t, kp, "ncs-magneticflux-worker-cn-s4", []string{"asxz-r2"})

	cfg := controlPlaneTestConfig(t, t.TempDir(), upstream.URL+"/mc/game/version_manifest_v2.json", worker.srv.URL, kp, s3, worker.generatedBy)
	cfg.ControlPlane.URL = "https://stale.invalid"
	cfg.ControlPlane.TokenEnv = "STALE_TOKEN"
	rawCfg, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}

	makeResp := func(version int64, state, ak, sk string) *controlplane.BootstrapResponse {
		return &controlplane.BootstrapResponse{
			Name:                "worker-cn-s4",
			GeneratedBy:         worker.generatedBy,
			Namespace:           worker.namespace,
			Buckets:             []string{"asxz-r2"},
			ConfigVersion:       version,
			StateVersion:        state,
			RefreshAfterSeconds: 3600,
			Config:              rawCfg,
			Credentials: map[string]controlplane.BootstrapCredentials{
				"asxz-r2": {
					Endpoint:       s3.srv.URL,
					Region:         "auto",
					Bucket:         "magneticflux-test",
					Prefix:         "",
					ForcePathStyle: true,
					AccessKey:      ak,
					SecretKey:      sk,
				},
			},
		}
	}

	var (
		mu      sync.Mutex
		current = makeResp(1, "state-1", "managed-ak", "managed-sk")
		revoked bool
	)
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/provider/bootstrap", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-token" {
			writeWorkerError(w, http.StatusUnauthorized, "unauthorized", "missing bearer token", nil)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		if revoked {
			writeWorkerError(w, http.StatusUnauthorized, "unauthorized", "machine token is revoked", nil)
			return
		}
		writeWorkerJSON(w, http.StatusOK, current)
	})
	mux.HandleFunc("/", worker.serveHTTP)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	client, err := controlplane.NewClient(srv.URL, "test-token", 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	mgr := NewManagedManager(client, srv.URL)
	mgr.logf = func(string, ...any) {}
	if err := mgr.Bootstrap(context.Background()); err != nil {
		t.Fatalf("managed Bootstrap: %v", err)
	}
	svc := mgr.Service()
	if svc == nil {
		t.Fatal("managed Bootstrap left no service")
	}
	if got := svc.cfg.Buckets[0].AccessKey; got != "managed-ak" {
		t.Fatalf("managed bucket access key = %q, want managed-ak", got)
	}
	svc.SetAllowPrivateEgress(true)
	updated, rev, err := svc.SyncOnce(context.Background(), false)
	if err != nil {
		t.Fatalf("managed SyncOnce: %v", err)
	}
	if !updated || rev != 1 {
		t.Fatalf("managed SyncOnce = (%v, %d), want (true, 1)", updated, rev)
	}

	mu.Lock()
	current = makeResp(2, "state-2", "rotated-ak", "rotated-sk")
	mu.Unlock()
	changed, err := mgr.Refresh(context.Background())
	if err != nil {
		t.Fatalf("managed Refresh after rotation: %v", err)
	}
	if !changed {
		t.Fatal("managed Refresh did not detect rotated credentials")
	}
	svc2 := mgr.Service()
	if svc2 == nil || svc2 == svc {
		t.Fatal("managed Refresh did not rebuild the service")
	}
	if got := svc2.cfg.Buckets[0].AccessKey; got != "rotated-ak" {
		t.Fatalf("rotated access key = %q, want rotated-ak", got)
	}
	if got := svc2.cfg.Buckets[0].SecretKey; got != "rotated-sk" {
		t.Fatalf("rotated secret key = %q, want rotated-sk", got)
	}

	mu.Lock()
	revoked = true
	mu.Unlock()
	if _, err := mgr.Refresh(context.Background()); err == nil {
		t.Fatal("refresh with revoked token should fail")
	}
	if mgr.Service() != nil || mgr.Config() != nil {
		t.Fatal("revoked token refresh did not clear managed service/config")
	}
}
