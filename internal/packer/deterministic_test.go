package packer

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"
)

// fixtureFile builds the FileEntry for one file of the cross-implementation fixture in
// Compass docs/DETERMINISTIC_PACKAGING.md. The Merkle tree comes from the real packer so the test
// covers the short-final-block rule as well as the torrent bytes.
func fixtureFile(t *testing.T, name string, content []byte) FileEntry {
	t.Helper()
	merkle, err := ComputeFileMerkle(bytes.NewReader(content), 65536)
	if err != nil {
		t.Fatalf("ComputeFileMerkle(%s): %v", name, err)
	}
	return FileEntry{
		Segments: []string{"example.invalid", name},
		Merkle:   *merkle,
	}
}

func buildFixture(t *testing.T, mutate func(*TorrentOptions)) *BuiltTorrent {
	t.Helper()
	opts := TorrentOptions{
		Name:        "ncp-fixture",
		PieceLength: 65536,
		Policy:      PolicyNCPPackV1,
		NSSchemes:   []string{"https://"},
		Files: []FileEntry{
			fixtureFile(t, "a.txt", []byte("hello\n")),
			fixtureFile(t, "b.txt", []byte("world\n")),
		},
	}
	if mutate != nil {
		mutate(&opts)
	}
	built, err := BuildTorrent(opts)
	if err != nil {
		t.Fatalf("BuildTorrent fixture: %v", err)
	}
	return built
}

// The expected values are the cross-implementation fixture in Compass
// docs/DETERMINISTIC_PACKAGING.md section 7. Matching both the InfoHash and the whole-file SHA-256
// is required; matching only one would let a different top-level dictionary pass.
func TestDeterministicPackagingFixture(t *testing.T) {
	built := buildFixture(t, nil)
	const (
		wantInfoHash = "eff268a944a43a1a9e1235f4fc37bc342f8ac6f0c8f03fd242953ad511982633"
		wantBytes    = 429
		wantSHA256   = "d067b04775eb4bf45403d9e8762bfdc6f4856e775ae431da7a9a78ea7a92575a"
	)
	if built.InfoHashV2 != wantInfoHash {
		t.Errorf("InfoHash = %s, want %s", built.InfoHashV2, wantInfoHash)
	}
	if len(built.TorrentBytes) != wantBytes {
		t.Errorf("torrent length = %d, want %d", len(built.TorrentBytes), wantBytes)
	}
	sum := sha256.Sum256(built.TorrentBytes)
	if got := hex.EncodeToString(sum[:]); got != wantSHA256 {
		t.Errorf("torrent SHA-256 = %s, want %s", got, wantSHA256)
	}
}

// Every input the policy declares non-deterministic must be unable to change the bytes.
func TestDeterministicPolicyPinsAndOmitsDeploymentFields(t *testing.T) {
	base := buildFixture(t, nil)
	changed := buildFixture(t, func(opts *TorrentOptions) {
		opts.CreatedBy = "some other packer v9"
		opts.CreationDate = 1234567
		opts.Trackers = []string{"https://tracker.example/announce", "udp://other:1234/announce"}
		opts.NSMirrors = map[string][]string{"example.invalid": {"https://mirror.example"}}
		opts.WebSeedURLs = []string{"https://webseed.example/"}
	})
	if base.InfoHashV2 != changed.InfoHashV2 || !bytes.Equal(base.TorrentBytes, changed.TorrentBytes) {
		t.Fatalf("deterministic policy did not ignore deployment-specific inputs")
	}
	raw := string(base.TorrentBytes)
	if strings.Contains(raw, "creation date") {
		t.Error("deterministic torrent must not contain creation date")
	}
	if !strings.Contains(raw, "10:created by16:NodeStone Packer") {
		t.Errorf("deterministic torrent must use the fixed created by value, got %q", raw)
	}
	if !strings.Contains(raw, "8:announce35:https://tracker.nodest.one/announce") {
		t.Error("deterministic torrent must use the fixed announce URL")
	}
	if strings.Contains(raw, "ns-mirrors") || strings.Contains(raw, "url-list") {
		t.Error("deterministic torrent must not carry ns-mirrors or url-list")
	}
	if !strings.Contains(raw, "12:piece layersde") {
		t.Error("deterministic torrent must always write piece layers, even when empty")
	}
}

func TestBuildTorrentRejectsUnknownPolicy(t *testing.T) {
	opts := TorrentOptions{
		Name:        "x",
		PieceLength: 65536,
		Policy:      "ncp-pack-policy/2",
		Files:       []FileEntry{fixtureFile(t, "a.txt", []byte("hello\n"))},
	}
	if _, err := BuildTorrent(opts); err == nil || !strings.Contains(err.Error(), "unsupported pack policy") {
		t.Fatalf("expected unsupported policy error, got %v", err)
	}
}

// The policy id is part of the output contract: selecting it must change the produced bytes
// (the legacy path keeps its free-form metadata and optional fields).
func TestLegacyAndDeterministicPoliciesDiffer(t *testing.T) {
	files := []FileEntry{fixtureFile(t, "a.txt", []byte("hello\n"))}
	legacy, err := BuildTorrent(TorrentOptions{
		Name:         "policy-check",
		PieceLength:  65536,
		CreatedBy:    "NodeStone Packer",
		CreationDate: 1,
		NSSchemes:    []string{"https://"},
		Trackers:     []string{"https://tracker.nodest.one/announce"},
		Files:        files,
	})
	if err != nil {
		t.Fatalf("legacy BuildTorrent: %v", err)
	}
	deterministic, err := BuildTorrent(TorrentOptions{
		Name:        "policy-check",
		PieceLength: 65536,
		Policy:      PolicyNCPPackV1,
		NSSchemes:   []string{"https://"},
		Files:       files,
	})
	if err != nil {
		t.Fatalf("deterministic BuildTorrent: %v", err)
	}
	if bytes.Equal(legacy.TorrentBytes, deterministic.TorrentBytes) {
		t.Fatal("legacy and ncp-pack-policy/1 bytes must differ (creation date metadata)")
	}
	if !strings.Contains(string(legacy.TorrentBytes), "creation date") {
		t.Fatal("legacy torrent should keep its creation date")
	}
	if strings.Contains(string(deterministic.TorrentBytes), "creation date") {
		t.Fatal("deterministic torrent must omit its creation date")
	}
}

// BEP-52 hashes the final short 16 KiB block at its actual length; only the Merkle tree is
// padded with zero leaf hashes. The deterministic and legacy policies must agree on this, or
// compliant clients reject every file whose last block is short.
func TestMerkleShortBlockMatchesBEP52(t *testing.T) {
	content := []byte("hello\n")
	deterministic, err := ComputeFileMerkleForPolicy(bytes.NewReader(content), 65536, PolicyNCPPackV1)
	if err != nil {
		t.Fatalf("deterministic merkle: %v", err)
	}
	legacy, err := ComputeFileMerkleForPolicy(bytes.NewReader(content), 65536, "")
	if err != nil {
		t.Fatalf("legacy merkle: %v", err)
	}

	want := sha256.Sum256(content)
	if !bytes.Equal(deterministic.PiecesRoot, want[:]) {
		t.Errorf("deterministic root = %x, want sha256(short block) = %x", deterministic.PiecesRoot, want)
	}
	if !bytes.Equal(legacy.PiecesRoot, want[:]) {
		t.Errorf("legacy root = %x, want sha256(short block) = %x", legacy.PiecesRoot, want)
	}
	if !bytes.Equal(deterministic.PiecesRoot, legacy.PiecesRoot) {
		t.Fatal("deterministic and legacy roots disagree for a short block")
	}
	if _, err := ComputeFileMerkleForPolicy(bytes.NewReader(content), 65536, "ncp-pack-policy/2"); err == nil {
		t.Fatal("unknown policy must be rejected")
	}
}
