package packer

import (
	"bytes"
	"strings"
	"testing"
)

func TestVerifyTorrentFixture(t *testing.T) {
	built := buildFixture(t, nil)
	got, err := VerifyTorrent(built.TorrentBytes)
	if err != nil {
		t.Fatalf("VerifyTorrent(fixture): %v", err)
	}
	if got.InfoHashV2 != built.InfoHashV2 || got.Name != "ncp-fixture" || got.FileCount != 2 || got.PieceLayerCnt != 0 {
		t.Fatalf("unexpected verification result: %+v", got)
	}
	hash, err := InfoHashFromTorrent(built.TorrentBytes)
	if err != nil || hash != built.InfoHashV2 {
		t.Fatalf("InfoHashFromTorrent = %q, %v; want %q", hash, err, built.InfoHashV2)
	}
}

func multiPieceTorrent(t *testing.T) *BuiltTorrent {
	t.Helper()
	content := bytes.Repeat([]byte("NodeStone-"), 3*BlockSize/9+4)
	merkle, err := ComputeFileMerkle(bytes.NewReader(content), BlockSize)
	if err != nil {
		t.Fatalf("ComputeFileMerkle: %v", err)
	}
	if len(merkle.PieceLayers) < 2*32 {
		t.Fatalf("test file must span multiple pieces, got %d layer bytes", len(merkle.PieceLayers))
	}
	built, err := BuildTorrent(TorrentOptions{
		Name:        "multi",
		PieceLength: BlockSize,
		Trackers:    []string{"https://tracker.example/announce"},
		Files: []FileEntry{{
			Segments: []string{"example.invalid", "big.bin"},
			Merkle:   *merkle,
		}},
	})
	if err != nil {
		t.Fatalf("BuildTorrent: %v", err)
	}
	return built
}

func TestVerifyTorrentChecksPieceLayers(t *testing.T) {
	built := multiPieceTorrent(t)
	if _, err := VerifyTorrent(built.TorrentBytes); err != nil {
		t.Fatalf("valid multi-piece torrent failed verification: %v", err)
	}

	decoded, err := decodeBencodeValue(built.TorrentBytes)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	top := decoded.(map[string]any)

	// Missing piece layers dictionary.
	saved := top["piece layers"]
	delete(top, "piece layers")
	missing, err := EncodeBencode(top)
	if err != nil {
		t.Fatalf("encode missing: %v", err)
	}
	if _, err := VerifyTorrent(missing); err == nil || !strings.Contains(err.Error(), "piece layers") {
		t.Fatalf("missing piece layers should fail verification, got %v", err)
	}
	top["piece layers"] = saved

	// Truncated layer bytes: one byte short of ceil(length/piece)*32.
	layers := top["piece layers"].(map[string]any)
	for root, raw := range layers {
		b := []byte(raw.(string))
		layers[root] = string(b[:len(b)-1])
	}
	truncated, err := EncodeBencode(top)
	if err != nil {
		t.Fatalf("encode truncated: %v", err)
	}
	if _, err := VerifyTorrent(truncated); err == nil || !strings.Contains(err.Error(), "piece layers is") {
		t.Fatalf("truncated piece layers should fail verification, got %v", err)
	}
}

func TestVerifyTorrentRejectsNonCanonicalBencode(t *testing.T) {
	built := buildFixture(t, nil)
	if _, err := VerifyTorrent(append(append([]byte{}, built.TorrentBytes...), 'x')); err == nil || !strings.Contains(err.Error(), "trailing") {
		t.Fatalf("trailing data should be rejected, got %v", err)
	}

	// Same top-level dictionary with the keys deliberately out of raw-byte order.
	unsorted := []byte("d1:bi1e1:ai2ee")
	if _, err := VerifyTorrent(unsorted); err == nil || !strings.Contains(err.Error(), "not strictly sorted") {
		t.Fatalf("unsorted dictionary keys should be rejected, got %v", err)
	}
	// i00e is a non-canonical integer.
	if _, err := VerifyTorrent([]byte("d4:infod1:ai00eee")); err == nil || !strings.Contains(err.Error(), "non-canonical") {
		t.Fatalf("non-canonical integer should be rejected, got %v", err)
	}
}
