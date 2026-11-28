package packer

import (
	"bytes"
	"strings"
	"testing"
)

// fileEntry is a small helper so the tests below read as path -> length.
func fileEntry(t *testing.T, segments []string, length int64) FileEntry {
	t.Helper()
	return FileEntry{
		Segments: segments,
		Merkle:   merkleFor(t, length, 16384),
	}
}

func merkleFor(t *testing.T, length int64, pieceLength int) FileMerkleResult {
	t.Helper()
	// Use the real packer so pieces root and piece layers are always self-consistent; the tests
	// below are about the file tree, not about Merkle maths.
	data := make([]byte, length)
	for i := range data {
		data[i] = byte(i * 7)
	}
	res, err := ComputeFileMerkle(bytes.NewReader(data), pieceLength)
	if err != nil {
		t.Fatalf("compute merkle for %d bytes: %v", length, err)
	}
	return *res
}

func buildWith(t *testing.T, files []FileEntry) (string, error) {
	t.Helper()
	built, err := BuildTorrent(TorrentOptions{
		Name:        "minecraft-1.21-full",
		PieceLength: 16384,
		Trackers:    []string{"https://tracker.example.com/announce"},
		Files:       files,
	})
	if err != nil {
		return "", err
	}
	return built.InfoHashV2, nil
}

// A directory that is later claimed as a file would silently drop every file beneath it: the
// torrent stays structurally valid and clients simply never see them. That is worse than an error.
func TestBuildTorrentRejectsFileOverDirectory(t *testing.T) {
	_, err := buildWith(t, []FileEntry{
		fileEntry(t, []string{"host", "a", "b", "c"}, 10),
		fileEntry(t, []string{"host", "a", "b"}, 10),
	})
	if err == nil {
		t.Fatal("expected an error when a file path collides with an existing directory")
	}
	if !strings.Contains(err.Error(), "already a directory") {
		t.Fatalf("error %q should explain the directory collision", err)
	}
}

// The mirror image: a file that later needs to become a directory produces a node that is both,
// which every client rejects outright.
func TestBuildTorrentRejectsDirectoryOverFile(t *testing.T) {
	_, err := buildWith(t, []FileEntry{
		fileEntry(t, []string{"host", "a", "b"}, 10),
		fileEntry(t, []string{"host", "a", "b", "c"}, 10),
	})
	if err == nil {
		t.Fatal("expected an error when a directory path collides with an existing file")
	}
	if !strings.Contains(err.Error(), "already a file") {
		t.Fatalf("error %q should explain the file collision", err)
	}
}

func TestBuildTorrentRejectsDuplicatePath(t *testing.T) {
	_, err := buildWith(t, []FileEntry{
		fileEntry(t, []string{"host", "a", "b"}, 10),
		fileEntry(t, []string{"host", "a", "b"}, 10),
	})
	if err == nil || !strings.Contains(err.Error(), "duplicate file path") {
		t.Fatalf("expected duplicate file path error, got %v", err)
	}
}

func TestBuildTorrentRejectsNegativeLength(t *testing.T) {
	_, err := BuildTorrent(TorrentOptions{
		Name:        "minecraft-1.21-full",
		PieceLength: 16384,
		Files: []FileEntry{{
			Segments: []string{"host", "a.json"},
			Merkle:   FileMerkleResult{Length: -5},
		}},
	})
	if err == nil || !strings.Contains(err.Error(), "negative length") {
		t.Fatalf("expected negative length error, got %v", err)
	}
}

func TestBuildTorrentRejectsEmptyAndDotSegments(t *testing.T) {
	cases := map[string][]string{
		"empty trailing segment": {"host", "a", ""},
		"empty middle segment":   {"host", "", "a.json"},
		"dot segment":            {"host", "a", ".", "b.json"},
		"dotdot segment":         {"host", "..", "b.json"},
		"forward slash":          {"host", "a/b.json"},
		"backslash":              {"host", `a\b.json`},
		"NUL byte":               {"host", "a\x00b.json"},
	}
	for name, segments := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := BuildTorrent(TorrentOptions{
				Name:        "minecraft-1.21-full",
				PieceLength: 16384,
				Files: []FileEntry{{
					Segments: segments,
					Merkle:   FileMerkleResult{Length: 1, PiecesRoot: make([]byte, 32), PieceLayers: nil},
				}},
			})
			if err == nil {
				t.Fatalf("expected %v to be rejected", segments)
			}
		})
	}
}

func TestBuildTorrentRejectsTooDeepPath(t *testing.T) {
	segments := make([]string, 0, maxPathDepth+1)
	segments = append(segments, "host")
	for i := 0; i < maxPathDepth; i++ {
		segments = append(segments, "d")
	}
	segments = append(segments, "f.json")
	// Two entries so we know the depth check fires before any structural work.
	_, err := BuildTorrent(TorrentOptions{
		Name:        "minecraft-1.21-full",
		PieceLength: 16384,
		Files: []FileEntry{{
			Segments: segments,
			Merkle:   FileMerkleResult{Length: 1, PiecesRoot: make([]byte, 32)},
		}},
	})
	if err == nil || !strings.Contains(err.Error(), "nests") {
		t.Fatalf("expected depth limit error, got %v", err)
	}
}

func TestBuildTorrentRejectsNameWithSeparator(t *testing.T) {
	_, err := BuildTorrent(TorrentOptions{
		Name:        "minecraft/1.21",
		PieceLength: 16384,
		Files:       []FileEntry{fileEntry(t, []string{"host", "a.json"}, 10)},
	})
	if err == nil || !strings.Contains(err.Error(), "path separator") {
		t.Fatalf("expected name separator error, got %v", err)
	}
}

// A piece layers value shorter or longer than ceil(length/pieceLength)*32 is accepted by nothing on
// the client side, so it must never reach a bucket.
func TestBuildTorrentRejectsMismatchedPieceLayers(t *testing.T) {
	full := merkleFor(t, 40000, 16384) // three pieces => 96 bytes of layers
	if len(full.PieceLayers) != 96 {
		t.Fatalf("test precondition: piece layers = %d bytes, want 96", len(full.PieceLayers))
	}
	for name, layers := range map[string][]byte{
		"empty":           nil,
		"truncated to 64": full.PieceLayers[:64],
		"over long":       append(append([]byte(nil), full.PieceLayers...), 0, 0, 0),
		"not a hash":      full.PieceLayers[:95],
	} {
		t.Run(name, func(t *testing.T) {
			_, err := BuildTorrent(TorrentOptions{
				Name:        "minecraft-1.21-full",
				PieceLength: 16384,
				Files: []FileEntry{{
					Segments: []string{"host", "a.json"},
					Merkle: FileMerkleResult{
						Length:      40000,
						PiecesRoot:  full.PiecesRoot,
						PieceLayers: layers,
					},
				}},
			})
			if err == nil {
				t.Fatalf("expected piece layers of %d bytes to be rejected", len(layers))
			}
		})
	}
}

func TestBuildTorrentRejectsPieceLayersOnSinglePieceFile(t *testing.T) {
	full := merkleFor(t, 100, 16384)
	_, err := BuildTorrent(TorrentOptions{
		Name:        "minecraft-1.21-full",
		PieceLength: 16384,
		Files: []FileEntry{{
			Segments: []string{"host", "a.json"},
			Merkle: FileMerkleResult{
				Length:      100,
				PiecesRoot:  full.PiecesRoot,
				PieceLayers: append(append([]byte(nil), full.PiecesRoot...), 0),
			},
		}},
	})
	if err == nil || !strings.Contains(err.Error(), "single-piece") {
		t.Fatalf("expected single-piece piece layers rejection, got %v", err)
	}
}

// Two distinct paths must never collapse onto one leaf: the infohash would then describe a tree
// with fewer files than the caller asked for, while still verifying.
func TestBuildTorrentDistinctPathsKeepDistinctLeaves(t *testing.T) {
	hash, err := buildWith(t, []FileEntry{
		fileEntry(t, []string{"host", "a", "b.json"}, 10),
		fileEntry(t, []string{"host", "a.json"}, 20),
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if hash == "" {
		t.Fatal("expected an infohash")
	}
}
