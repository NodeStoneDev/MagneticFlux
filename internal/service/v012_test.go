package service

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/NodeStoneDev/magneticflux/internal/config"
	"github.com/NodeStoneDev/magneticflux/internal/packer"
	"github.com/NodeStoneDev/magneticflux/internal/protocol"
	"github.com/NodeStoneDev/magneticflux/internal/protocol/v011"
	"github.com/NodeStoneDev/magneticflux/internal/protocol/v012"
	"github.com/NodeStoneDev/magneticflux/internal/signer"
)

func TestPackPolicyActivatesOnlyWithV012(t *testing.T) {
	cases := []struct {
		name     string
		builders []protocol.VersionBuilder
		want     string
	}{
		{"v011 only", []protocol.VersionBuilder{&v011.Builder{}}, ""},
		{"v012 only", []protocol.VersionBuilder{&v012.Builder{}}, packer.PolicyNCPPackV1},
		{"v010/v011/v012", []protocol.VersionBuilder{&v011.Builder{}, &v012.Builder{}}, packer.PolicyNCPPackV1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc := &ProviderService{builders: tc.builders}
			if got := svc.packPolicy(); got != tc.want {
				t.Fatalf("packPolicy() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestWebSeedMirrorsConversion(t *testing.T) {
	svc := &ProviderService{cfg: &config.Config{Packer: config.PackerConfig{
		NSMirrors: map[string][]string{
			"libraries.minecraft.net": {"https://mirror1.example/maven", "https://mirror2.example/maven"},
			"piston-meta.mojang.com":  {},
		},
	}}}
	got := svc.webSeedMirrors()
	libs := got["libraries.minecraft.net"]
	if len(libs) != 1 || libs[0].From != "" || len(libs[0].To) != 2 {
		t.Fatalf("libraries mounts = %+v, want one mount with both prefixes", libs)
	}
	piston := got["piston-meta.mojang.com"]
	if len(piston) != 1 || piston[0].To == nil || len(piston[0].To) != 0 {
		t.Fatalf("piston mounts = %+v, want one explicit empty mount", piston)
	}
}

func TestV012TrustedCommentNamespaceExtraction(t *testing.T) {
	expected := "namespace:minecraft revision:7 date:2026-11-28T12:00:00Z"
	if got := trustedCommentNamespace(expected); got != "minecraft" {
		t.Fatalf("trustedCommentNamespace = %q, want minecraft", got)
	}
	if !hasTrustedCommentField(expected, "namespace", "minecraft") {
		t.Fatal("recommended v0.12 comment must carry the namespace field")
	}
	// A Worker that keeps the v0.11-style extra fields is still accepted as long as the
	// mandatory namespace token is present and exact.
	legacyStyle := "namespace:minecraft revision:7 date:2026-11-28T12:00:00Z protocol:v012 bucket:r2"
	if !hasTrustedCommentField(legacyStyle, "namespace", "minecraft") {
		t.Fatal("legacy-style comment with namespace field should be accepted for v0.12")
	}
	if hasTrustedCommentField(strings.ReplaceAll(expected, "namespace:minecraft", "namespace:minecraftx"), "namespace", "minecraft") {
		t.Fatal("namespace token must match exactly, not as a prefix")
	}
}

// A managed-mode deployment configured with only v012 must complete a full sync: the Worker
// signs the v0.12 manifest, the provider accepts the signature (its trusted comment carries the
// required namespace even when it keeps the older extra fields), and no protocol-specific
// assumption outside the config stops the cycle.
func TestManagedModeWithOnlyV012(t *testing.T) {
	kp, err := signer.GenerateKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	s3 := newFakeS3(t)
	upstream := newTinyUpstream(t)
	worker := newFakeWorker(t, kp, "ncs-magneticflux-worker-cn-s4", []string{"asxz-r2"})
	cfg := controlPlaneTestConfig(t, t.TempDir(), upstream.URL+"/mc/game/version_manifest_v2.json", worker.srv.URL, kp, s3, worker.generatedBy)
	cfg.Protocols.Enabled = []string{"v012"}

	svc, err := NewProviderService(cfg)
	if err != nil {
		t.Fatalf("NewProviderService: %v", err)
	}
	svc.SetAllowPrivateEgress(true)
	updated, rev, err := svc.SyncOnce(context.Background(), false)
	if err != nil {
		t.Fatalf("SyncOnce with only v012: %v", err)
	}
	if !updated || rev != 1 {
		t.Fatalf("SyncOnce = (updated=%v, rev=%d), want (true, 1)", updated, rev)
	}

	worker.mu.Lock()
	completeReq := worker.completeRequest
	worker.mu.Unlock()
	if len(completeReq.Manifests) != 1 || completeReq.Manifests[0].Protocol != "v012" {
		t.Fatalf("complete manifests = %+v, want one v012 manifest", completeReq.Manifests)
	}
	manifest := completeReq.Manifests[0]
	nscl, err := base64.StdEncoding.DecodeString(manifest.NSCL)
	if err != nil {
		t.Fatalf("decode nscl: %v", err)
	}
	var doc struct {
		FileType       string `json:"filetype"`
		Namespace      string `json:"namespace"`
		Revision       int64  `json:"revision"`
		WebSeedMirrors map[string][]struct {
			From string   `json:"from,omitempty"`
			To   []string `json:"to"`
		} `json:"web_seed_mirrors"`
	}
	if err := json.Unmarshal(nscl, &doc); err != nil {
		t.Fatalf("decode v012 manifest: %v", err)
	}
	if doc.FileType != "nscl/v0.12" || doc.Namespace != "minecraft" || doc.Revision != 1 {
		t.Fatalf("unexpected v012 manifest header: %+v", doc)
	}
	if len(doc.WebSeedMirrors) == 0 {
		t.Fatal("v012 manifest must carry the configured web_seed_mirrors table")
	}
	sig, err := base64.StdEncoding.DecodeString(manifest.Minisig)
	if err != nil {
		t.Fatalf("decode minisig: %v", err)
	}
	trusted, err := signer.Verify(kp.PublicKeyString(), nscl, sig)
	if err != nil {
		t.Fatalf("Worker signature does not verify: %v", err)
	}
	if !hasTrustedCommentField(trusted, "namespace", "minecraft") {
		t.Fatalf("trusted comment lacks namespace: %q", trusted)
	}
}

// In legacy (non-managed) publishing a v012-only deployment must write the revisioned signature
// next to latest.json and must not create the legacy .minisig pointer.
func TestLocalPublishV012OnlyUsesRevisionedSignature(t *testing.T) {
	upstream := newTinyUpstream(t)
	tmpDir := t.TempDir()
	outDir := filepath.Join(tmpDir, "output", "local")
	cfg := tinyConfig(t, tmpDir, upstream.URL+"/mc/game/version_manifest_v2.json", []config.BucketConfig{{
		Name:          "local",
		Type:          "local",
		Enabled:       true,
		LocalDir:      outDir,
		PublicBaseURL: "https://cdn.example.com",
	}})
	cfg.Protocols.Enabled = []string{"v012"}

	svc, err := NewProviderService(cfg)
	if err != nil {
		t.Fatalf("NewProviderService: %v", err)
	}
	svc.SetAllowPrivateEgress(true)
	updated, rev, err := svc.SyncOnce(context.Background(), false)
	if err != nil {
		t.Fatalf("SyncOnce with only v012: %v", err)
	}
	if !updated || rev != 1 {
		t.Fatalf("SyncOnce = (updated=%v, rev=%d), want (true, 1)", updated, rev)
	}

	nscl, err := os.ReadFile(filepath.Join(outDir, "v012", "minecraft", "latest.json"))
	if err != nil {
		t.Fatalf("read v012 manifest: %v", err)
	}
	sigPath := filepath.Join(outDir, "v012", "minecraft", "latest.json.1.minisig")
	sig, err := os.ReadFile(sigPath)
	if err != nil {
		t.Fatalf("read revisioned v012 signature: %v", err)
	}
	if _, err := os.Stat(filepath.Join(outDir, "v012", "minecraft", "latest.json.minisig")); !os.IsNotExist(err) {
		t.Fatalf("legacy latest.json.minisig should not exist for v012 (stat err=%v)", err)
	}
	if _, err := os.Stat(filepath.Join(outDir, "v011")); !os.IsNotExist(err) {
		t.Fatalf("v011 output should not exist when only v012 is enabled (stat err=%v)", err)
	}
	if !strings.Contains(string(nscl), `"filetype": "nscl/v0.12"`) {
		t.Fatalf("manifest filetype is not nscl/v0.12:\n%s", nscl)
	}
	if !strings.Contains(string(nscl), `"revision": 1`) {
		t.Fatalf("manifest revision is not a JSON integer:\n%s", nscl)
	}
	if !strings.Contains(string(nscl), `"web_seed_mirrors": {`) {
		t.Fatalf("manifest is missing web_seed_mirrors:\n%s", nscl)
	}
	trusted, err := signer.Verify(svc.PublicKeyString(), nscl, sig)
	if err != nil {
		t.Fatalf("v012 signature does not verify: %v", err)
	}
	if !hasTrustedCommentField(trusted, "namespace", "minecraft") {
		t.Fatalf("v012 trusted comment lacks namespace: %q", trusted)
	}
}
