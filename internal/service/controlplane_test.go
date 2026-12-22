package service

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/NodeStoneDev/magneticflux/internal/config"
	"github.com/NodeStoneDev/magneticflux/internal/controlplane"
	"github.com/NodeStoneDev/magneticflux/internal/signer"
)

// fakeS3 is the smallest S3-compatible endpoint that covers the provider's immutable-object
// uploads (PUT/HEAD) and the best-effort prune listing (GET ?list-type=2).
type fakeS3 struct {
	srv     *httptest.Server
	mu      sync.Mutex
	objects map[string][]byte
}

func newFakeS3(t *testing.T) *fakeS3 {
	t.Helper()
	f := &fakeS3{objects: make(map[string][]byte)}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodHead:
			f.mu.Lock()
			_, ok := f.objects[r.URL.Path]
			f.mu.Unlock()
			if ok {
				w.WriteHeader(http.StatusOK)
			} else {
				w.WriteHeader(http.StatusNotFound)
			}
		case http.MethodPut:
			body, _ := io.ReadAll(r.Body)
			f.mu.Lock()
			f.objects[r.URL.Path] = body
			f.mu.Unlock()
			w.WriteHeader(http.StatusOK)
		case http.MethodDelete:
			f.mu.Lock()
			delete(f.objects, r.URL.Path)
			f.mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		case http.MethodGet:
			w.Header().Set("Content-Type", "application/xml")
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?>
<ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/">
  <Name>magneticflux-test</Name>
  <Prefix></Prefix>
  <KeyCount>0</KeyCount>
  <MaxKeys>1000</MaxKeys>
  <IsTruncated>false</IsTruncated>
</ListBucketResult>`))
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeS3) keysContaining(sub string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for k := range f.objects {
		if strings.Contains(k, sub) {
			out = append(out, k)
		}
	}
	return out
}

// fakeWorker implements the subset of the Worker API used by control-plane mode. Signing uses a
// real Minisign keypair so the provider's local signature verification is exercised end to end.
type fakeWorker struct {
	srv *httptest.Server
	kp  *signer.KeyPair

	mu                    sync.Mutex
	signKey               *signer.KeyPair
	namespace             string
	generatedBy           string
	buckets               []string
	publishedRevision     int64
	lastTriggerDigest     string
	leaseID               string
	leaseRevision         int64
	acquireMode           string
	signFailStatus        int
	signFailCode          string
	completeFailStatus    int
	completeFailCode      string
	heartbeatLeaseLost    bool
	acquireCalls          int
	heartbeatCalls        int
	signCalls             int
	completeCalls         int
	releaseCalls          int
	completeRequest       controlplane.CompleteRequest
	lastAcquireBase       int64
	lastAcquireForce      bool
	lastAcquireTrigger    string
	lastCompletePublished int64
}

func newFakeWorker(t *testing.T, kp *signer.KeyPair, generatedBy string, buckets []string) *fakeWorker {
	t.Helper()
	w := &fakeWorker{
		kp:                kp,
		signKey:           kp,
		namespace:         "minecraft",
		generatedBy:       generatedBy,
		buckets:           append([]string(nil), buckets...),
		acquireMode:       "",
		publishedRevision: 0,
	}
	w.srv = httptest.NewServer(http.HandlerFunc(w.serveHTTP))
	t.Cleanup(w.srv.Close)
	return w
}

func writeWorkerJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func writeWorkerError(w http.ResponseWriter, status int, code, message string, details any) {
	writeWorkerJSON(w, status, map[string]any{
		"error": map[string]any{"code": code, "message": message, "details": details},
	})
}

func (w *fakeWorker) serveHTTP(wr http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer test-token" {
		writeWorkerError(wr, http.StatusUnauthorized, "unauthorized", "missing bearer token", nil)
		return
	}
	switch r.URL.Path {
	case "/v1/status":
		w.mu.Lock()
		resp := map[string]any{
			"namespace":             w.namespace,
			"publishedRevision":     w.publishedRevision,
			"highestSignedRevision": w.publishedRevision,
			"lastTriggerDigest":     w.lastTriggerDigest,
			"machine": map[string]any{
				"name":        w.generatedBy,
				"generatedBy": w.generatedBy,
				"namespace":   w.namespace,
				"buckets":     w.buckets,
				"canForce":    true,
			},
		}
		w.mu.Unlock()
		writeWorkerJSON(wr, http.StatusOK, resp)
	case "/v1/locks/acquire":
		var req controlplane.AcquireRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeWorkerError(wr, http.StatusBadRequest, "invalid_request", err.Error(), nil)
			return
		}
		w.mu.Lock()
		w.acquireCalls++
		w.lastAcquireBase = req.BaseRevision
		w.lastAcquireForce = req.Force
		w.lastAcquireTrigger = req.TriggerDigest
		pub := w.publishedRevision
		mode := w.acquireMode
		lastTrigger := w.lastTriggerDigest
		if mode == "lock_held" {
			w.mu.Unlock()
			writeWorkerError(wr, http.StatusConflict, "lock_held", "another machine holds the build lease", map[string]any{
				"holder":    "other-machine",
				"expiresAt": time.Now().Add(5 * time.Minute).UTC().Format(time.RFC3339Nano),
			})
			return
		}
		if req.Namespace != w.namespace {
			w.mu.Unlock()
			writeWorkerError(wr, http.StatusForbidden, "namespace_mismatch", "namespace mismatch", nil)
			return
		}
		if req.BaseRevision != pub {
			w.mu.Unlock()
			writeWorkerError(wr, http.StatusConflict, "stale_revision", "baseRevision is stale", map[string]any{
				"publishedRevision":     pub,
				"highestSignedRevision": pub,
			})
			return
		}
		if mode == "already_published" || (!req.Force && lastTrigger == req.TriggerDigest && lastTrigger != "") {
			w.mu.Unlock()
			writeWorkerJSON(wr, http.StatusOK, map[string]any{
				"state":             "already_published",
				"publishedRevision": pub,
				"publishedAt":       time.Now().UTC().Format(time.RFC3339Nano),
				"publishedBy":       w.generatedBy,
				"triggerDigest":     req.TriggerDigest,
			})
			return
		}
		rev := pub + 1
		w.leaseID = fmt.Sprintf("lease-%d", w.acquireCalls)
		w.leaseRevision = rev
		w.lastTriggerDigest = req.TriggerDigest
		w.acquireMode = ""
		leaseID := w.leaseID
		expires := time.Now().Add(5 * time.Minute).UTC().Format(time.RFC3339Nano)
		w.mu.Unlock()
		writeWorkerJSON(wr, http.StatusOK, map[string]any{
			"state":                    "acquired",
			"leaseId":                  leaseID,
			"revision":                 rev,
			"namespace":                w.namespace,
			"generatedBy":              w.generatedBy,
			"expiresAt":                expires,
			"heartbeatIntervalSeconds": 180,
			"leaseTtlSeconds":          900,
			"publishedRevision":        pub,
		})
	case "/v1/locks/heartbeat":
		var req struct {
			LeaseID string `json:"leaseId"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.mu.Lock()
		w.heartbeatCalls++
		leaseID, leaseLost := w.leaseID, w.heartbeatLeaseLost
		w.mu.Unlock()
		if leaseLost || req.LeaseID != leaseID {
			writeWorkerError(wr, http.StatusConflict, "lease_lost", "lease lost", nil)
			return
		}
		writeWorkerJSON(wr, http.StatusOK, map[string]any{
			"leaseId":                  req.LeaseID,
			"expiresAt":                time.Now().Add(5 * time.Minute).UTC().Format(time.RFC3339Nano),
			"heartbeatIntervalSeconds": 180,
			"leaseTtlSeconds":          900,
		})
	case "/v1/locks/release":
		var req struct {
			LeaseID string `json:"leaseId"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.mu.Lock()
		w.releaseCalls++
		if w.leaseID == req.LeaseID {
			w.leaseID = ""
		}
		w.mu.Unlock()
		writeWorkerJSON(wr, http.StatusOK, map[string]any{"released": true})
	case "/v1/sign":
		var req controlplane.SignRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeWorkerError(wr, http.StatusBadRequest, "invalid_request", err.Error(), nil)
			return
		}
		w.mu.Lock()
		w.signCalls++
		failStatus, failCode := w.signFailStatus, w.signFailCode
		leaseID, leaseRev, signKey := w.leaseID, w.leaseRevision, w.signKey
		generatedBy := w.generatedBy
		w.mu.Unlock()
		if failStatus != 0 {
			writeWorkerError(wr, failStatus, failCode, "injected sign failure", nil)
			return
		}
		if req.LeaseID != leaseID || req.Revision != leaseRev {
			writeWorkerError(wr, http.StatusConflict, "lease_lost", "lease does not match revision", nil)
			return
		}
		var signatures []controlplane.Signature
		for _, item := range req.Items {
			nscl, err := base64.StdEncoding.DecodeString(item.NSCL)
			if err != nil {
				writeWorkerError(wr, http.StatusBadRequest, "invalid_base64", err.Error(), nil)
				return
			}
			var doc struct {
				Namespace    string `json:"namespace"`
				GeneratedBy  string `json:"generatedBy"`
				GenerateDate string `json:"generateDate"`
				Filetype     string `json:"filetype"`
				Revision     int64  `json:"revision"`
			}
			if err := json.Unmarshal(nscl, &doc); err != nil {
				writeWorkerError(wr, http.StatusBadRequest, "invalid_nscl", err.Error(), nil)
				return
			}
			date, err := time.Parse(time.RFC3339, doc.GenerateDate)
			if err != nil {
				writeWorkerError(wr, http.StatusBadRequest, "invalid_nscl", err.Error(), nil)
				return
			}
			if doc.GeneratedBy != generatedBy || doc.Namespace != w.namespace || doc.Revision != req.Revision {
				writeWorkerError(wr, http.StatusForbidden, "invalid_nscl", "nscl identity does not match machine/lease", nil)
				return
			}
			untrusted := fmt.Sprintf("signature from %s for bucket %s (%s)", doc.GeneratedBy, item.Bucket, doc.Filetype)
			trusted := fmt.Sprintf("namespace:%s revision:%d date:%s protocol:%s bucket:%s",
				doc.Namespace, doc.Revision, date.UTC().Format("2006-01-02T15:04:05Z"), item.Protocol, item.Bucket)
			rawSig, err := signKey.Sign(nscl, untrusted, trusted)
			if err != nil {
				writeWorkerError(wr, http.StatusInternalServerError, "signing_unavailable", err.Error(), nil)
				return
			}
			signatures = append(signatures, controlplane.Signature{
				Bucket:   item.Bucket,
				Protocol: item.Protocol,
				Minisig:  base64.StdEncoding.EncodeToString(rawSig),
			})
		}
		writeWorkerJSON(wr, http.StatusOK, map[string]any{
			"leaseId":    req.LeaseID,
			"revision":   req.Revision,
			"signatures": signatures,
		})
	case "/v1/locks/complete":
		var req controlplane.CompleteRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeWorkerError(wr, http.StatusBadRequest, "invalid_request", err.Error(), nil)
			return
		}
		w.mu.Lock()
		w.completeCalls++
		w.completeRequest = req
		failStatus, failCode := w.completeFailStatus, w.completeFailCode
		leaseID, leaseRev := w.leaseID, w.leaseRevision
		w.mu.Unlock()
		if failStatus != 0 {
			writeWorkerError(wr, failStatus, failCode, "injected complete failure", nil)
			return
		}
		if req.LeaseID != leaseID || req.Revision != leaseRev {
			writeWorkerError(wr, http.StatusConflict, "lease_lost", "lease does not match revision", nil)
			return
		}
		for _, m := range req.Manifests {
			nscl, err := base64.StdEncoding.DecodeString(m.NSCL)
			if err != nil {
				writeWorkerError(wr, http.StatusBadRequest, "invalid_base64", err.Error(), nil)
				return
			}
			sig, err := base64.StdEncoding.DecodeString(m.Minisig)
			if err != nil {
				writeWorkerError(wr, http.StatusBadRequest, "invalid_base64", err.Error(), nil)
				return
			}
			if _, err := signer.Verify(w.kp.PublicKeyString(), nscl, sig); err != nil {
				writeWorkerError(wr, http.StatusBadRequest, "invalid_minisig", err.Error(), nil)
				return
			}
		}
		w.mu.Lock()
		w.publishedRevision = req.Revision
		w.lastCompletePublished = req.Revision
		w.leaseID = ""
		w.mu.Unlock()
		writeWorkerJSON(wr, http.StatusOK, map[string]any{
			"completed":         true,
			"publishedRevision": req.Revision,
			"publishedAt":       time.Now().UTC().Format(time.RFC3339Nano),
			"publishedBy":       w.generatedBy,
		})
	default:
		http.NotFound(wr, r)
	}
}

func controlPlaneTestConfig(t *testing.T, tmpDir, manifestURL string, workerURL string, kp *signer.KeyPair, s3 *fakeS3, workerID string) *config.Config {
	t.Helper()
	cfg := tinyConfig(t, tmpDir, manifestURL, []config.BucketConfig{{
		Name:           "asxz-r2",
		Type:           "s3",
		Enabled:        true,
		Endpoint:       s3.srv.URL,
		Region:         "auto",
		Bucket:         "magneticflux-test",
		AccessKey:      "test-ak",
		SecretKey:      "test-sk",
		ForcePathStyle: true,
		PublicBaseURL:  "https://compass.nodest.one",
	}})
	cfg.Server.WorkerID = workerID
	cfg.Server.HTTPListen = ""
	cfg.Server.HTTPServeDir = ""
	cfg.Protocols.Enabled = []string{"v011"}
	cfg.ControlPlane = &config.ControlPlaneConfig{Enabled: true, URL: workerURL, TokenEnv: "MF_TEST_TOKEN", PublicKey: kp.PublicKeyString()}
	t.Setenv("MF_TEST_TOKEN", "test-token")
	return cfg
}

func TestControlPlaneEndToEndRevisionOwnership(t *testing.T) {
	kp, err := signer.GenerateKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	s3 := newFakeS3(t)
	upstream := newTinyUpstream(t)
	worker := newFakeWorker(t, kp, "ncs-magneticflux-worker-cn-s4", []string{"asxz-r2"})
	cfg := controlPlaneTestConfig(t, t.TempDir(), upstream.URL+"/mc/game/version_manifest_v2.json", worker.srv.URL, kp, s3, worker.generatedBy)

	svc, err := NewProviderService(cfg)
	if err != nil {
		t.Fatalf("NewProviderService: %v", err)
	}
	svc.SetAllowPrivateEgress(true)
	if svc.PublicKeyString() != kp.PublicKeyString() {
		t.Fatalf("public key = %q, want %q", svc.PublicKeyString(), kp.PublicKeyString())
	}

	updated, rev, err := svc.SyncOnce(context.Background(), false)
	if err != nil {
		t.Fatalf("SyncOnce: %v", err)
	}
	if !updated || rev != 1 {
		t.Fatalf("SyncOnce = (updated=%v, rev=%d), want (true, 1)", updated, rev)
	}

	worker.mu.Lock()
	acquireCalls, signCalls, completeCalls, releaseCalls := worker.acquireCalls, worker.signCalls, worker.completeCalls, worker.releaseCalls
	completeReq := worker.completeRequest
	worker.mu.Unlock()
	if acquireCalls != 1 || signCalls != 1 || completeCalls != 1 || releaseCalls != 0 {
		t.Fatalf("calls: acquire=%d sign=%d complete=%d release=%d, want 1/1/1/0", acquireCalls, signCalls, completeCalls, releaseCalls)
	}
	if len(completeReq.Manifests) != 1 {
		t.Fatalf("complete manifests = %d, want 1", len(completeReq.Manifests))
	}
	manifest := completeReq.Manifests[0]
	if manifest.Bucket != "asxz-r2" || manifest.Protocol != "v011" {
		t.Fatalf("complete manifest = %q/%q, want asxz-r2/v011", manifest.Bucket, manifest.Protocol)
	}
	nscl, err := base64.StdEncoding.DecodeString(manifest.NSCL)
	if err != nil {
		t.Fatalf("decode complete nscl: %v", err)
	}
	sig, err := base64.StdEncoding.DecodeString(manifest.Minisig)
	if err != nil {
		t.Fatalf("decode complete minisig: %v", err)
	}
	trusted, err := signer.Verify(kp.PublicKeyString(), nscl, sig)
	if err != nil {
		t.Fatalf("complete minisig does not verify: %v", err)
	}
	if !strings.Contains(trusted, "namespace:minecraft revision:1") {
		t.Fatalf("trusted comment missing expected revision: %q", trusted)
	}
	// The provider must upload immutable objects but never write latest.json or its signature in
	// control-plane mode; those writes belong to the Worker.
	if pointers := s3.keysContaining("latest.json"); len(pointers) != 0 {
		t.Fatalf("provider uploaded pointer objects %v; Worker must own latest.json and .minisig", pointers)
	}
	if tors := s3.keysContaining(".torrent"); len(tors) == 0 {
		t.Fatal("provider did not upload any .torrent immutable object")
	}
	if svc.store.Revision() != 1 || svc.store.PublishedRevision() != 1 || svc.store.PublishPending() {
		t.Fatalf("state: revision=%d published=%d pending=%v, want 1/1/false",
			svc.store.Revision(), svc.store.PublishedRevision(), svc.store.PublishPending())
	}

	// No upstream change: the second cycle must not contact the Worker at all.
	updated, rev, err = svc.SyncOnce(context.Background(), false)
	if err != nil {
		t.Fatalf("second SyncOnce: %v", err)
	}
	if updated || rev != 1 {
		t.Fatalf("second SyncOnce = (%v, %d), want (false, 1)", updated, rev)
	}
	worker.mu.Lock()
	if worker.acquireCalls != 1 {
		t.Fatalf("second cycle acquired the lease again: calls=%d, want 1", worker.acquireCalls)
	}
	worker.mu.Unlock()

	// Force publishing the same trigger must ask for a fresh revision.
	updated, rev, err = svc.SyncOnce(context.Background(), true)
	if err != nil {
		t.Fatalf("force SyncOnce: %v", err)
	}
	if !updated || rev != 2 {
		t.Fatalf("force SyncOnce = (%v, %d), want (true, 2)", updated, rev)
	}
	worker.mu.Lock()
	lastForce := worker.lastAcquireForce
	worker.mu.Unlock()
	if !lastForce {
		t.Fatal("force SyncOnce did not send force=true to acquire")
	}
}

func TestControlPlaneStaleRevisionRefresh(t *testing.T) {
	kp, err := signer.GenerateKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	s3 := newFakeS3(t)
	upstream := newTinyUpstream(t)
	worker := newFakeWorker(t, kp, "worker-a", []string{"asxz-r2"})
	cfg := controlPlaneTestConfig(t, t.TempDir(), upstream.URL+"/mc/game/version_manifest_v2.json", worker.srv.URL, kp, s3, worker.generatedBy)
	svc, err := NewProviderService(cfg)
	if err != nil {
		t.Fatal(err)
	}
	svc.SetAllowPrivateEgress(true)

	// Another machine published revision 1 between our startup status call and our acquire.
	worker.mu.Lock()
	worker.publishedRevision = 1
	worker.mu.Unlock()

	updated, rev, err := svc.SyncOnce(context.Background(), false)
	if err != nil {
		t.Fatalf("SyncOnce after stale revision: %v", err)
	}
	if !updated || rev != 2 {
		t.Fatalf("SyncOnce = (%v, %d), want (true, 2)", updated, rev)
	}
	worker.mu.Lock()
	if worker.acquireCalls != 2 {
		t.Fatalf("acquireCalls = %d, want 2 (initial stale + retry)", worker.acquireCalls)
	}
	if worker.lastAcquireBase != 1 {
		t.Fatalf("last acquire baseRevision = %d, want 1 after adopting Worker revision", worker.lastAcquireBase)
	}
	worker.mu.Unlock()
	if svc.store.PublishedRevision() != 2 {
		t.Fatalf("local PublishedRevision = %d, want 2", svc.store.PublishedRevision())
	}
}

func TestControlPlaneReconcileAdoptsWorkerRevision(t *testing.T) {
	kp, err := signer.GenerateKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	s3 := newFakeS3(t)
	upstream := newTinyUpstream(t)
	worker := newFakeWorker(t, kp, "worker-a", []string{"asxz-r2"})
	worker.publishedRevision = 5
	cfg := controlPlaneTestConfig(t, t.TempDir(), upstream.URL+"/mc/game/version_manifest_v2.json", worker.srv.URL, kp, s3, worker.generatedBy)
	svc, err := NewProviderService(cfg)
	if err != nil {
		t.Fatal(err)
	}
	svc.SetAllowPrivateEgress(true)
	if svc.store.PublishedRevision() != 5 || svc.store.Revision() != 5 {
		t.Fatalf("reconciled state = rev %d / published %d, want 5/5", svc.store.Revision(), svc.store.PublishedRevision())
	}
	if svc.store.PinnedSigningKey() != kp.PublicKeyString() {
		t.Fatalf("pinned key = %q, want config public key", svc.store.PinnedSigningKey())
	}

	// The Worker says this trigger is already published at revision 5: no build/sign may occur.
	worker.mu.Lock()
	worker.acquireMode = "already_published"
	worker.mu.Unlock()
	updated, rev, err := svc.SyncOnce(context.Background(), false)
	if err != nil {
		t.Fatalf("already-published SyncOnce: %v", err)
	}
	if updated || rev != 5 {
		t.Fatalf("already-published SyncOnce = (%v, %d), want (false, 5)", updated, rev)
	}
	worker.mu.Lock()
	if worker.signCalls != 0 || worker.completeCalls != 0 {
		t.Fatalf("already-published trigger still signed/completed: sign=%d complete=%d", worker.signCalls, worker.completeCalls)
	}
	worker.mu.Unlock()
}

func TestControlPlaneRejectsIdentityMismatchOnStartup(t *testing.T) {
	kp, err := signer.GenerateKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	upstream := newTinyUpstream(t)
	t.Setenv("MF_TEST_TOKEN", "test-token")
	cases := []struct {
		name    string
		prepare func(w *fakeWorker)
		want    string
	}{
		{
			name:    "generatedBy mismatch",
			prepare: func(w *fakeWorker) { w.generatedBy = "other-worker" },
			want:    "server.worker_id",
		},
		{
			name:    "bucket mismatch",
			prepare: func(w *fakeWorker) { w.buckets = []string{"other-bucket"} },
			want:    "bucket assignment",
		},
		{
			name:    "namespace mismatch",
			prepare: func(w *fakeWorker) { w.namespace = "other-namespace" },
			want:    "namespace",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s3 := newFakeS3(t)
			worker := newFakeWorker(t, kp, "worker-a", []string{"asxz-r2"})
			tc.prepare(worker)
			cfg := controlPlaneTestConfig(t, t.TempDir(), upstream.URL+"/mc/game/version_manifest_v2.json", worker.srv.URL, kp, s3, "worker-a")
			_, err := NewProviderService(cfg)
			if err == nil {
				t.Fatalf("NewProviderService succeeded, want error containing %q", tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want substring %q", err, tc.want)
			}
		})
	}
}

func TestControlPlaneRejectsRevisionRollbackOnStartup(t *testing.T) {
	kp, err := signer.GenerateKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	s3 := newFakeS3(t)
	upstream := newTinyUpstream(t)
	worker := newFakeWorker(t, kp, "worker-a", []string{"asxz-r2"})
	worker.publishedRevision = 5
	cfg := controlPlaneTestConfig(t, t.TempDir(), upstream.URL+"/mc/game/version_manifest_v2.json", worker.srv.URL, kp, s3, worker.generatedBy)
	if _, err := NewProviderService(cfg); err != nil {
		t.Fatal(err)
	}
	// A D1 restore that went backwards must be refused, not silently adopted.
	worker.mu.Lock()
	worker.publishedRevision = 4
	worker.mu.Unlock()
	_, err = NewProviderService(cfg)
	if err == nil {
		t.Fatal("NewProviderService succeeded with a lower Worker published revision; want rollback refusal")
	}
	if !strings.Contains(err.Error(), "refusing to roll back") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestControlPlaneLockHeldIsWaitNotFailure(t *testing.T) {
	kp, err := signer.GenerateKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	s3 := newFakeS3(t)
	upstream := newTinyUpstream(t)
	worker := newFakeWorker(t, kp, "worker-a", []string{"asxz-r2"})
	worker.acquireMode = "lock_held"
	cfg := controlPlaneTestConfig(t, t.TempDir(), upstream.URL+"/mc/game/version_manifest_v2.json", worker.srv.URL, kp, s3, worker.generatedBy)
	svc, err := NewProviderService(cfg)
	if err != nil {
		t.Fatal(err)
	}
	svc.SetAllowPrivateEgress(true)
	updated, rev, err := svc.SyncOnce(context.Background(), false)
	if err != nil {
		t.Fatalf("lock_held should be a non-error wait, got: %v", err)
	}
	if updated || rev != 0 {
		t.Fatalf("lock_held SyncOnce = (%v, %d), want (false, 0)", updated, rev)
	}
	if svc.store.PublishPending() {
		t.Fatal("lock_held must not mark a pending revision before a lease is granted")
	}
	worker.mu.Lock()
	defer worker.mu.Unlock()
	if worker.signCalls != 0 || worker.completeCalls != 0 {
		t.Fatalf("lock_held still signed/completed: %d/%d", worker.signCalls, worker.completeCalls)
	}
}

func TestControlPlaneSignatureVerificationFailureStopsBeforeComplete(t *testing.T) {
	providerKP, err := signer.GenerateKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	wrongKP, err := signer.GenerateKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	s3 := newFakeS3(t)
	upstream := newTinyUpstream(t)
	worker := newFakeWorker(t, providerKP, "worker-a", []string{"asxz-r2"})
	worker.signKey = wrongKP
	cfg := controlPlaneTestConfig(t, t.TempDir(), upstream.URL+"/mc/game/version_manifest_v2.json", worker.srv.URL, providerKP, s3, worker.generatedBy)
	svc, err := NewProviderService(cfg)
	if err != nil {
		t.Fatal(err)
	}
	svc.SetAllowPrivateEgress(true)
	updated, rev, err := svc.SyncOnce(context.Background(), false)
	if err == nil {
		t.Fatalf("SyncOnce accepted signatures from the wrong key: updated=%v rev=%d", updated, rev)
	}
	if !strings.Contains(err.Error(), "verify") {
		t.Fatalf("error should identify signature verification, got: %v", err)
	}
	worker.mu.Lock()
	defer worker.mu.Unlock()
	if worker.completeCalls != 0 {
		t.Fatalf("complete was called despite bad signatures: %d", worker.completeCalls)
	}
	if worker.releaseCalls != 0 {
		t.Fatal("lease was released after the Worker had already signed; pending revision must stay recoverable")
	}
	if !svc.store.PublishPending() {
		t.Fatal("signature failure should leave the revision pending for retry/operator inspection")
	}
}

func TestControlPlaneSignValidationFailureReleasesLease(t *testing.T) {
	kp, err := signer.GenerateKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	s3 := newFakeS3(t)
	upstream := newTinyUpstream(t)
	worker := newFakeWorker(t, kp, "worker-a", []string{"asxz-r2"})
	worker.signFailStatus = http.StatusBadRequest
	worker.signFailCode = "validation_failed"
	cfg := controlPlaneTestConfig(t, t.TempDir(), upstream.URL+"/mc/game/version_manifest_v2.json", worker.srv.URL, kp, s3, worker.generatedBy)
	svc, err := NewProviderService(cfg)
	if err != nil {
		t.Fatal(err)
	}
	svc.SetAllowPrivateEgress(true)
	if _, _, err := svc.SyncOnce(context.Background(), false); err == nil {
		t.Fatal("SyncOnce succeeded despite injected sign validation failure")
	}
	worker.mu.Lock()
	defer worker.mu.Unlock()
	if worker.releaseCalls != 1 {
		t.Fatalf("releaseCalls = %d, want 1 for a pre-sign validation failure", worker.releaseCalls)
	}
	if worker.completeCalls != 0 {
		t.Fatalf("completeCalls = %d, want 0", worker.completeCalls)
	}
	if !svc.store.PublishPending() {
		t.Fatal("failed publish should leave the revision pending")
	}
}

func TestControlPlaneCompleteFailureDoesNotRetryR2WriteFailure(t *testing.T) {
	kp, err := signer.GenerateKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	s3 := newFakeS3(t)
	upstream := newTinyUpstream(t)
	worker := newFakeWorker(t, kp, "worker-a", []string{"asxz-r2"})
	worker.completeFailStatus = http.StatusBadGateway
	worker.completeFailCode = "r2_write_failed"
	cfg := controlPlaneTestConfig(t, t.TempDir(), upstream.URL+"/mc/game/version_manifest_v2.json", worker.srv.URL, kp, s3, worker.generatedBy)
	svc, err := NewProviderService(cfg)
	if err != nil {
		t.Fatal(err)
	}
	svc.SetAllowPrivateEgress(true)
	if _, _, err := svc.SyncOnce(context.Background(), false); err == nil {
		t.Fatal("SyncOnce succeeded despite injected complete failure")
	}
	worker.mu.Lock()
	defer worker.mu.Unlock()
	if worker.completeCalls != 1 {
		t.Fatalf("completeCalls = %d, want 1 (r2_write_failed retains the claim and must not be retried blindly)", worker.completeCalls)
	}
	if worker.releaseCalls != 0 {
		t.Fatal("lease must not be released after signing; Worker owns the retained claim")
	}
}

func TestLeaseHeartbeatCancelsContextOnLeaseLost(t *testing.T) {
	kp, err := signer.GenerateKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	worker := newFakeWorker(t, kp, "worker-a", []string{"asxz-r2"})
	worker.leaseID = "lease-1"
	worker.heartbeatLeaseLost = true
	client, err := controlplane.NewClient(worker.srv.URL, "test-token", 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	hb := startLeaseHeartbeat(context.Background(), client, "lease-1", time.Now().Add(5*time.Second), 1, 2)
	select {
	case <-hb.ctx.Done():
	case <-time.After(4 * time.Second):
		t.Fatal("heartbeat did not cancel the lease context after lease_lost")
	}
	if hbErr := hb.Error(); hbErr == nil || !strings.Contains(hbErr.Error(), "lease_lost") {
		t.Fatalf("heartbeat error = %v, want lease_lost", hbErr)
	}
	hb.stop()
}

func TestSignErrorReleasePredicate(t *testing.T) {
	errf := func(status int, code string) error {
		return &controlplane.APIError{StatusCode: status, Code: code, Message: code}
	}
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"validation can release", errf(400, "invalid_request"), true},
		{"bucket auth can release", errf(403, "bucket_not_allowed"), true},
		{"lease lost keeps lease", errf(409, "lease_lost"), false},
		{"revision mismatch keeps lease", errf(409, "revision_mismatch"), false},
		{"publish in progress keeps lease", errf(409, "publish_in_progress"), false},
		{"publish claim lost keeps lease", errf(409, "publish_claim_lost"), false},
		{"unknown 5xx keeps lease", errf(500, "internal_error"), false},
		{"signing unavailable can release", errf(500, "signing_unavailable"), true},
		{"r2 write failure keeps lease", errf(502, "r2_write_failed"), false},
		{"transport ambiguity keeps lease", fmt.Errorf("connection reset"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := signErrorIsSafeToRelease(tc.err); got != tc.want {
				t.Fatalf("signErrorIsSafeToRelease(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}
