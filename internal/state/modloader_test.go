package state

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func seedRecord(t *testing.T, dir string) ModloaderSeedRecord {
	t.Helper()
	hash := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	body := []byte("d8:announce0:e")
	torrentPath := filepath.Join(dir, "torrents", hash+".torrent")
	if err := os.MkdirAll(filepath.Dir(torrentPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(torrentPath, body, 0o644); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(body)
	return ModloaderSeedRecord{
		SeedName:         "fabric-1.21.4-0.16.14",
		InfoHashV2:       hash,
		TorrentLocalPath: torrentPath,
		TorrentSHA256:    hex.EncodeToString(sum[:]),
		EntryURLs:        []string{"https://maven.fabricmc.net/example"},
		PieceLength:      65536,
		ConfigDigest:     "digest-a",
	}
}

func TestModloaderSeedStateRoundTripAndRepack(t *testing.T) {
	dir := t.TempDir()
	s, err := LoadStore(filepath.Join(dir, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	rec := seedRecord(t, dir)
	needs, _ := s.NeedsSeedRepack(rec.SeedName, rec.PieceLength, rec.ConfigDigest)
	if !needs {
		t.Fatal("missing seed should need repack")
	}
	if err := s.UpdateSeed(rec); err != nil {
		t.Fatal(err)
	}
	if needs, got := s.NeedsSeedRepack(rec.SeedName, rec.PieceLength, rec.ConfigDigest); needs {
		t.Fatalf("fresh seed reported repack needed: %+v", got)
	}
	if got, ok := s.ModloaderSeed(rec.SeedName); !ok || got.InfoHashV2 != rec.InfoHashV2 {
		t.Fatalf("ModloaderSeed = %+v, %v", got, ok)
	}
	if needs, _ := s.NeedsSeedRepack(rec.SeedName, rec.PieceLength, "digest-b"); !needs {
		t.Fatal("digest change did not force repack")
	}
	if needs, _ := s.NeedsSeedRepack(rec.SeedName, 16384, rec.ConfigDigest); !needs {
		t.Fatal("piece change did not force repack")
	}
	if err := os.WriteFile(rec.TorrentLocalPath, []byte("tampered"), 0o644); err != nil {
		t.Fatal(err)
	}
	if needs, _ := s.NeedsSeedRepack(rec.SeedName, rec.PieceLength, rec.ConfigDigest); !needs {
		t.Fatal("tampered cached torrent did not force repack")
	}
	if err := os.Remove(rec.TorrentLocalPath); err != nil {
		t.Fatal(err)
	}
	if needs, _ := s.NeedsSeedRepack(rec.SeedName, rec.PieceLength, rec.ConfigDigest); !needs {
		t.Fatal("missing cached torrent did not force repack")
	}

	if !s.HasStaleModloaderSeeds(map[string]bool{"other": true}) {
		t.Fatal("stale seed not reported")
	}
	if err := s.PruneSeeds(map[string]bool{"other": true}); err != nil {
		t.Fatal(err)
	}
	if _, ok := s.ModloaderSeed(rec.SeedName); ok {
		t.Fatal("pruned seed still present")
	}
}

func TestLoadStoreDropsInvalidModloaderSeedRecords(t *testing.T) {
	dir := t.TempDir()
	good := seedRecord(t, dir)
	good.SeedName = "fabric-1.21.4-0.16.14"
	badHash := good
	badHash.SeedName = "fabric-1.21.3-0.16.14"
	badHash.InfoHashV2 = "short"
	keyMismatch := good
	keyMismatch.SeedName = "other-name"
	traversal := good
	traversal.SeedName = "../escape"
	missingURLs := good
	missingURLs.SeedName = "fabric-1.21.2-0.16.14"
	missingURLs.EntryURLs = nil
	badPiece := good
	badPiece.SeedName = "fabric-1.21.1-0.16.14"
	badPiece.PieceLength = 0
	badPath := good
	badPath.SeedName = "fabric-1.21.0-0.16.14"
	badPath.TorrentLocalPath = filepath.Join(dir, "torrents", "other.torrent")

	raw, err := json.Marshal(StateData{
		Revision: 3,
		ModloaderSeeds: map[string]ModloaderSeedRecord{
			good.SeedName:        good,
			badHash.SeedName:     badHash,
			"key-mismatch":       keyMismatch,
			traversal.SeedName:   traversal,
			missingURLs.SeedName: missingURLs,
			badPiece.SeedName:    badPiece,
			badPath.SeedName:     badPath,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "state.json")
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	s, err := LoadStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := s.DroppedRecords(); got != 6 {
		t.Fatalf("DroppedRecords = %d, want 6", got)
	}
	if _, ok := s.ModloaderSeed(good.SeedName); !ok {
		t.Fatal("valid seed record dropped")
	}
	for _, name := range []string{badHash.SeedName, "key-mismatch", traversal.SeedName, missingURLs.SeedName, badPiece.SeedName, badPath.SeedName} {
		if _, ok := s.ModloaderSeed(name); ok {
			t.Fatalf("invalid seed record %q kept", name)
		}
	}
}
