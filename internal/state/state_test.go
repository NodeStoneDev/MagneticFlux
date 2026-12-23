package state

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const validHash = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func validRecord(hash, torrentPath string) MajorGroupRecord {
	return MajorGroupRecord{
		Major:            "1.21",
		TorrentName:      "minecraft-1.21-full",
		InfoHashV2:       hash,
		TorrentLocalPath: torrentPath,
		PackedVersions:   []string{"1.21", "1.21.1"},
		PieceLength:      16384,
	}
}

func writeStateFile(t *testing.T, dir string, data StateData) string {
	t.Helper()
	path := filepath.Join(dir, "state.json")
	raw, err := json.Marshal(data)
	if err != nil {
		t.Fatalf("marshal state: %v", err)
	}
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		t.Fatalf("write state: %v", err)
	}
	return path
}

// TestLoadStoreKeepsConsistentRecord ensures a coherent record survives a load/store round trip,
// so the validation added for hostile or corrupted state files does not throw away good data.
func TestLoadStoreKeepsConsistentRecord(t *testing.T) {
	dir := t.TempDir()
	torrentPath := filepath.Join(dir, "torrents", validHash+".torrent")
	path := writeStateFile(t, dir, StateData{
		Revision:    7,
		MajorGroups: map[string]MajorGroupRecord{"1.21": validRecord(validHash, torrentPath)},
	})

	s, err := LoadStore(path)
	if err != nil {
		t.Fatalf("LoadStore: %v", err)
	}
	if got := s.DroppedRecords(); got != 0 {
		t.Fatalf("DroppedRecords = %d, want 0", got)
	}
	if _, ok := s.data.MajorGroups["1.21"]; !ok {
		t.Fatal("consistent record was discarded")
	}
}

// TestLoadStoreDropsTamperedRecords is the regression guard for state poisoning: a record whose
// cached torrent path or infohash is not self-consistent must be discarded so the next cycle
// re-packs, instead of the publisher uploading whatever file the record points at.
func TestLoadStoreDropsTamperedRecords(t *testing.T) {
	dir := t.TempDir()
	torrents := filepath.Join(dir, "torrents")
	good := validRecord(validHash, filepath.Join(torrents, validHash+".torrent"))
	good.Major = "1.20"

	shortHash := validRecord("abc", filepath.Join(torrents, "abc.torrent"))

	// A record pointing at the minisign private key, with a plausible infohash alongside: the
	// base-name check is what makes this unusable.
	keyPath := filepath.Join(dir, "torrents", "minisign.key")
	pointerToKey := validRecord(validHash, keyPath)

	mismatched := validRecord(validHash, filepath.Join(torrents, strings.Repeat("f", 64)+".torrent"))

	badName := validRecord(validHash, filepath.Join(torrents, validHash+".torrent"))
	badName.TorrentName = "../escape"

	badPieceLength := validRecord(validHash, filepath.Join(torrents, validHash+".torrent"))
	badPieceLength.PieceLength = 16383

	badVersion := validRecord(validHash, filepath.Join(torrents, validHash+".torrent"))
	badVersion.PackedVersions = []string{"1.21", "../etc/passwd"}

	upperHash := validRecord(strings.ToUpper(validHash), filepath.Join(torrents, strings.ToUpper(validHash)+".torrent"))

	path := writeStateFile(t, dir, StateData{
		Revision: 3,
		MajorGroups: map[string]MajorGroupRecord{
			"1.20":           good,
			"short":          shortHash,
			"key":            pointerToKey,
			"mismatch":       mismatched,
			"badname":        badName,
			"badpiecelength": badPieceLength,
			"badversion":     badVersion,
			"upperhash":      upperHash,
		},
	})

	// Make the "key" record internally consistent apart from its basename.
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var data StateData
	if err := json.Unmarshal(raw, &data); err != nil {
		t.Fatal(err)
	}
	fixed := data.MajorGroups["key"]
	fixed.Major = "key"
	fixed.InfoHashV2 = validHash
	fixed.TorrentLocalPath = keyPath
	data.MajorGroups["key"] = fixed
	raw, err = json.Marshal(data)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		t.Fatal(err)
	}

	s, err := LoadStore(path)
	if err != nil {
		t.Fatalf("LoadStore: %v", err)
	}
	if _, ok := s.data.MajorGroups["short"]; ok {
		t.Error("record with an unusable infohash survived")
	}
	if _, ok := s.data.MajorGroups["key"]; ok {
		t.Error("record pointing at a non-torrent file survived")
	}
	if _, ok := s.data.MajorGroups["mismatch"]; ok {
		t.Error("record whose torrent path does not match its infohash survived")
	}
	if _, ok := s.data.MajorGroups["badname"]; ok {
		t.Error("record with a traversal torrent name survived")
	}
	if _, ok := s.data.MajorGroups["badpiecelength"]; ok {
		t.Error("record with a non-power-of-two piece length survived")
	}
	if _, ok := s.data.MajorGroups["badversion"]; ok {
		t.Error("record with a traversal version id survived")
	}
	if _, ok := s.data.MajorGroups["upperhash"]; ok {
		t.Error("record with a non-canonical infohash survived")
	}
	if got := s.DroppedRecords(); got != 7 {
		t.Errorf("DroppedRecords = %d, want 7", got)
	}
}

func TestLoadStoreRejectsNegativeRevision(t *testing.T) {
	dir := t.TempDir()
	path := writeStateFile(t, dir, StateData{Revision: -1})
	if _, err := LoadStore(path); err == nil {
		t.Fatal("expected a negative-revision error, got nil")
	}
}

// TestSaveLeavesNoStagingFile proves the atomic writer cleans up after itself and leaves a
// parseable file behind.
func TestSaveLeavesNoStagingFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	s, err := LoadStore(path)
	if err != nil {
		t.Fatalf("LoadStore: %v", err)
	}
	if _, err := s.NextRevision(); err != nil {
		t.Fatalf("NextRevision: %v", err)
	}
	if _, err := s.NextRevision(); err != nil {
		t.Fatalf("NextRevision: %v", err)
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.Name() != "state.json" {
			t.Errorf("unexpected leftover file %q", e.Name())
		}
	}

	reloaded, err := LoadStore(path)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if got := reloaded.Revision(); got != 2 {
		t.Errorf("revision after reload = %d, want 2", got)
	}
}

// TestGetOrComputeFileMerkleRecomputesOnPieceLengthChange is the regression guard for a stale-cache
// bug: a file hashed at one piece length was returned verbatim when a different piece length was
// requested, because the mismatch only skipped re-validation instead of invalidating the entry.
// BuildTorrent then rejected the wrong-sized piece layers ("piece layers is N bytes, want M"),
// so changing packer.piece_length could not repack any major group that had already been packed.
func TestGetOrComputeFileMerkleRecomputesOnPieceLengthChange(t *testing.T) {
	dir := t.TempDir()
	blob := make([]byte, 910232) // spans multiple 256 KiB pieces, like a real library jar
	for i := range blob {
		blob[i] = byte(i * 7)
	}
	fp := filepath.Join(dir, "blob.bin")
	if err := os.WriteFile(fp, blob, 0o644); err != nil {
		t.Fatal(err)
	}

	s, err := LoadStore(filepath.Join(dir, "state.json"))
	if err != nil {
		t.Fatalf("LoadStore: %v", err)
	}

	small, err := s.GetOrComputeFileMerkle("host/blob.bin", fp, 16384)
	if err != nil {
		t.Fatalf("compute 16384: %v", err)
	}
	wantSmall := ((len(blob) + 16384 - 1) / 16384) * 32
	if len(small.PieceLayers) != wantSmall {
		t.Fatalf("16384 piece layers = %d bytes, want %d", len(small.PieceLayers), wantSmall)
	}

	big, err := s.GetOrComputeFileMerkle("host/blob.bin", fp, 262144)
	if err != nil {
		t.Fatalf("compute 262144: %v", err)
	}
	wantBig := ((len(blob) + 262144 - 1) / 262144) * 32
	if len(big.PieceLayers) != wantBig {
		t.Fatalf("after piece_length change piece layers = %d bytes, want %d (stale cache returned)", len(big.PieceLayers), wantBig)
	}
	if len(big.PieceLayers) == len(small.PieceLayers) {
		t.Fatalf("piece layers identical across piece lengths (%d bytes): cache was not invalidated", len(big.PieceLayers))
	}
}

// The Merkle cache must distinguish the legacy BEP-52 leaf form from the deterministic policy's
// zero-padded final block; otherwise switching a deployment to v0.12 would reuse the old roots.
func TestGetOrComputeFileMerkleRecomputesOnPolicyChange(t *testing.T) {
	dir := t.TempDir()
	blob := []byte("hello\n")
	fp := filepath.Join(dir, "blob.bin")
	if err := os.WriteFile(fp, blob, 0o644); err != nil {
		t.Fatal(err)
	}
	s, err := LoadStore(filepath.Join(dir, "state.json"))
	if err != nil {
		t.Fatalf("LoadStore: %v", err)
	}

	legacyDefault, err := s.GetOrComputeFileMerkle("host/blob.bin", fp, 16384)
	if err != nil {
		t.Fatalf("legacy compute: %v", err)
	}
	legacyExplicit, err := s.GetOrComputeFileMerkle("host/blob.bin", fp, 16384, "")
	if err != nil {
		t.Fatalf("legacy explicit compute: %v", err)
	}
	if string(legacyDefault.PiecesRoot) != string(legacyExplicit.PiecesRoot) {
		t.Fatal("default and explicit legacy policy disagree")
	}
	padded, err := s.GetOrComputeFileMerkle("host/blob.bin", fp, 16384, "ncp-pack-policy/1")
	if err != nil {
		t.Fatalf("padded compute: %v", err)
	}
	if string(padded.PiecesRoot) == string(legacyDefault.PiecesRoot) {
		t.Fatal("policy change did not invalidate the Merkle cache")
	}
}
