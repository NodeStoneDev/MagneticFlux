package packer

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"testing"
)

// topLevelValue returns the raw bencoded value stored under key in the top-level dictionary.
//
// It exists so tests can make claims about the *bytes* of a torrent — which part of them the infohash
// covers, and whether `piece layers` really sits outside `info` — without re-implementing the encoder.
func topLevelValue(t *testing.T, data []byte, key string) []byte {
	t.Helper()
	if len(data) == 0 || data[0] != 'd' {
		t.Fatalf("torrent does not start with a dictionary: %q", data[:1])
	}
	rest := data[1:]
	for len(rest) > 0 && rest[0] != 'e' {
		rawKey, afterKey, err := decodeBencode(rest, 0)
		if err != nil {
			t.Fatalf("decoding top-level key: %v", err)
		}
		name, ok := rawKey.(string)
		if !ok {
			t.Fatalf("top-level key is %T, want string", rawKey)
		}
		_, afterValue, err := decodeBencode(afterKey, 0)
		if err != nil {
			t.Fatalf("decoding value of %q: %v", name, err)
		}
		if name == key {
			return afterKey[:len(afterKey)-len(afterValue)]
		}
		rest = afterValue
	}
	return nil
}

// TestInfoHashCoversExactlyTheInfoDict is the claim a BitTorrent client relies on: the v2 infohash is
// SHA-256 over the bencoded `info` dictionary and nothing else.
//
// A mutation that hashed `info || 0x00`, or the whole torrent, or `info` with a different key order,
// used to pass the entire suite. This compares against the bytes actually emitted.
func TestInfoHashCoversExactlyTheInfoDict(t *testing.T) {
	bt := buildSmallTorrent(t)

	info := topLevelValue(t, bt.TorrentBytes, "info")
	if len(info) == 0 {
		t.Fatal("torrent has no info dictionary")
	}
	sum := sha256.Sum256(info)
	if got := hex.EncodeToString(sum[:]); got != bt.InfoHashV2 {
		t.Errorf("infohash does not cover the info dict alone:\nhash(info) = %s\nreported  = %s", got, bt.InfoHashV2)
	}

	// The infohash must not be the hash of the whole torrent either — that would pass the check above
	// only by coincidence, so pin it explicitly.
	whole := sha256.Sum256(bt.TorrentBytes)
	if hex.EncodeToString(whole[:]) == bt.InfoHashV2 {
		t.Error("infohash equals SHA-256 of the entire torrent; it must cover only info")
	}
}

// TestPieceLayersSitAtTopLevel pins BEP-52 placement. Moving `piece layers` inside `info` changes
// every infohash and makes compliant clients reject the torrent, yet the encoder's own output was
// never checked for it.
func TestPieceLayersSitAtTopLevel(t *testing.T) {
	bt := buildSmallTorrent(t)

	top := topLevelValue(t, bt.TorrentBytes, "piece layers")
	if top == nil {
		t.Fatal("no top-level piece layers key")
	}

	infoRaw := topLevelValue(t, bt.TorrentBytes, "info")
	info, _, err := decodeBencode(infoRaw, 0)
	if err != nil {
		t.Fatalf("decoding info: %v", err)
	}
	infoDict, ok := info.(map[string]any)
	if !ok {
		t.Fatalf("info decoded to %T, want dict", info)
	}
	if _, nested := infoDict["piece layers"]; nested {
		t.Error("piece layers must not live inside info: it would change every infohash")
	}
}

// TestMerkleRootIsThePlainSHA256OfASinglePiece pins the leaf hash. Padding the leaf (for example
// SHA256(piece || piece), or appending zero bytes) produces a plausible-looking root that no other
// implementation agrees with, and the previous suite never noticed.
func TestMerkleRootIsThePlainSHA256OfASinglePiece(t *testing.T) {
	piece := bytes.Repeat([]byte{0x5a}, BlockSize)
	res, err := ComputeFileMerkle(bytes.NewReader(piece), BlockSize)
	if err != nil {
		t.Fatalf("ComputeFileMerkle: %v", err)
	}
	want := sha256.Sum256(piece)
	if !bytes.Equal(res.PiecesRoot, want[:]) {
		t.Errorf("pieces root for a single-block file = %x, want sha256(piece) = %x", res.PiecesRoot, want)
	}
	if len(res.PieceLayers) != 0 {
		t.Errorf("a file of exactly one piece must not emit piece layers, got %d bytes", len(res.PieceLayers))
	}
}

// TestMerkleRootOfTwoBlocksIsTheParentHash checks the interior node too: two leaves are combined by
// hashing their concatenation, with no length prefix or extra salt.
func TestMerkleRootOfTwoBlocksIsTheParentHash(t *testing.T) {
	blockA := bytes.Repeat([]byte{0x01}, BlockSize)
	blockB := bytes.Repeat([]byte{0x02}, BlockSize)
	content := append(append([]byte{}, blockA...), blockB...)

	res, err := ComputeFileMerkle(bytes.NewReader(content), 2*BlockSize)
	if err != nil {
		t.Fatalf("ComputeFileMerkle: %v", err)
	}

	leafA := sha256.Sum256(blockA)
	leafB := sha256.Sum256(blockB)
	pair := append(append([]byte{}, leafA[:]...), leafB[:]...)
	want := sha256.Sum256(pair)

	if !bytes.Equal(res.PiecesRoot, want[:]) {
		t.Errorf("pieces root = %x, want sha256(leafA || leafB) = %x", res.PiecesRoot, want)
	}
}

// TestBencodeOrdersKeysByRawBytes pins canonical ordering: Go's map iteration is random, so the
// encoder must sort, and it must sort by byte value rather than by any locale-aware rule.
func TestBencodeOrdersKeysByRawBytes(t *testing.T) {
	// Ordering that differs between "raw bytes" and "lowercased" or "length then bytes":
	// 'Z'(0x5A) < '_'(0x5F) < 'a'(0x61) < "中"(0xE4...).
	value := map[string]any{"a": 1, "Z": 2, "中": 3, "_": 4}
	encoded, err := EncodeBencode(value)
	if err != nil {
		t.Fatalf("EncodeBencode: %v", err)
	}

	idxZ := bytes.Index(encoded, []byte("1:Z"))
	idxUnderscore := bytes.Index(encoded, []byte("1:_"))
	idxA := bytes.Index(encoded, []byte("1:a"))
	idxWide := bytes.Index(encoded, []byte("3:中"))
	for name, idx := range map[string]int{"Z": idxZ, "_": idxUnderscore, "a": idxA, "中": idxWide} {
		if idx < 0 {
			t.Fatalf("key %q missing from encoded output %q", name, encoded)
		}
	}
	if !(idxZ < idxUnderscore && idxUnderscore < idxA && idxA < idxWide) {
		t.Errorf("keys are not ordered by raw byte value: Z@%d _@%d a@%d 中@%d", idxZ, idxUnderscore, idxA, idxWide)
	}
}

// TestBencodeIntegersHaveNoPadding pins the integer form. "i007e" decodes to 7 but is not canonical,
// and two providers would then disagree about the infohash of an identical file tree.
func TestBencodeIntegersHaveNoPadding(t *testing.T) {
	encoded, err := EncodeBencode(map[string]any{"n": int64(7)})
	if err != nil {
		t.Fatalf("EncodeBencode: %v", err)
	}
	if bytes.Contains(encoded, []byte("i007e")) || bytes.Contains(encoded, []byte("i+7e")) {
		t.Errorf("integer is not canonical: %q", encoded)
	}
	if !bytes.Contains(encoded, []byte("i7e")) {
		t.Errorf("expected i7e in %q", encoded)
	}
}

// buildSmallTorrent builds a two-file torrent whose second file spans several pieces, which is what
// makes it carry `piece layers` at all.
func buildSmallTorrent(t *testing.T) *BuiltTorrent {
	t.Helper()

	small := bytes.Repeat([]byte("a"), 1024)
	smallMerkle, err := ComputeFileMerkle(bytes.NewReader(small), BlockSize)
	if err != nil {
		t.Fatalf("ComputeFileMerkle(small): %v", err)
	}
	big := bytes.Repeat([]byte("b"), 3*BlockSize+17)
	bigMerkle, err := ComputeFileMerkle(bytes.NewReader(big), BlockSize)
	if err != nil {
		t.Fatalf("ComputeFileMerkle(big): %v", err)
	}

	bt, err := BuildTorrent(TorrentOptions{
		Name:         "minecraft-1.21-full",
		PieceLength:  BlockSize,
		CreatedBy:    "MagneticFlux test",
		CreationDate: 1795264834,
		NSSchemes:    []string{"https://"},
		Trackers:     []string{"https://tracker.example/announce"},
		Files: []FileEntry{
			{Segments: []string{"h.example.com", "v1", "small.json"}, Merkle: *smallMerkle},
			{Segments: []string{"h.example.com", "v1", "big.jar"}, Merkle: *bigMerkle},
		},
	})
	if err != nil {
		t.Fatalf("BuildTorrent: %v", err)
	}
	return bt
}
