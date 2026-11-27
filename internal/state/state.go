package state

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"sync"
	"time"

	"github.com/NodeStoneDev/magneticflux/internal/packer"
)

// MajorGroupRecord tracks the currently packed state of a major version group (e.g. "1.21" -> "minecraft-1.21-full").
type MajorGroupRecord struct {
	Major            string   `json:"major"`              // e.g. "1.21"
	TorrentName      string   `json:"torrent_name"`       // e.g. "minecraft-1.21-full"
	InfoHashV2       string   `json:"infohash_v2"`        // 64-char hex BT v2 infohash
	TorrentLocalPath string   `json:"torrent_local_path"` // Cached .torrent path on local disk
	PackedVersions   []string `json:"packed_versions"`    // Sorted list of minor version IDs packed into this torrent
	EntryURLs        []string `json:"entry_urls"`         // Normalized official URLs of <version>.json and <asset_index>.json in this major package
	PieceLength      int      `json:"piece_length"`       // PieceLength used when packing
	UpdatedAt        string   `json:"updated_at"`
}

// CachedFileMerkle stores precomputed BEP-52 Merkle hashes for a local cached file so re-packing
// a major version when a new point release comes out doesn't re-hash thousands of unchanged files.
type CachedFileMerkle struct {
	Size        int64  `json:"size"`
	ModTimeUnix int64  `json:"mod_time_unix"`
	PieceLength int    `json:"piece_length"`
	PiecesRoot  []byte `json:"pieces_root"`
	PieceLayers []byte `json:"piece_layers"`
}

type StateData struct {
	Revision           int64                       `json:"revision"`
	LastManifestSHA256 string                      `json:"last_manifest_sha256"`
	MajorGroups        map[string]MajorGroupRecord `json:"major_groups"`
	MerkleCache        map[string]CachedFileMerkle `json:"merkle_cache"` // key: relative file path "<host>/<path>"
}

type Store struct {
	mu   sync.Mutex
	path string
	data StateData
}

func LoadStore(path string) (*Store, error) {
	s := &Store{
		path: path,
		data: StateData{
			Revision:    0,
			MajorGroups: make(map[string]MajorGroupRecord),
			MerkleCache: make(map[string]CachedFileMerkle),
		},
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return s, nil
		}
		return nil, fmt.Errorf("read state file %q: %w", path, err)
	}
	if err := json.Unmarshal(raw, &s.data); err != nil {
		return nil, fmt.Errorf("parse state file %q: %w", path, err)
	}
	if s.data.MajorGroups == nil {
		s.data.MajorGroups = make(map[string]MajorGroupRecord)
	}
	if s.data.MerkleCache == nil {
		s.data.MerkleCache = make(map[string]CachedFileMerkle)
	}
	return s, nil
}

func (s *Store) Save() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.saveLocked()
}

func (s *Store) saveLocked() error {
	if err := os.MkdirAll(filepath.Dir(s.path), 0o755); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(s.data, "", "  ")
	if err != nil {
		return err
	}
	tmpPath := s.path + ".tmp"
	if err := os.WriteFile(tmpPath, raw, 0o644); err != nil {
		return err
	}
	return os.Rename(tmpPath, s.path)
}

func (s *Store) Revision() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.data.Revision
}

func (s *Store) NextRevision(lastManifestSHA string) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.data.Revision++
	s.data.LastManifestSHA256 = lastManifestSHA
	if err := s.saveLocked(); err != nil {
		return 0, err
	}
	return s.data.Revision, nil
}

// NeedsRepack checks if a major version group needs to be packed or re-packed.
// It returns true if:
// - The major group has never been packed
// - The sorted list of target minor versions differs from PackedVersions
// - The configured pieceLength changed
// - The cached .torrent file on disk is missing
func (s *Store) NeedsRepack(major string, targetVersions []string, pieceLength int) (bool, MajorGroupRecord) {
	s.mu.Lock()
	defer s.mu.Unlock()

	rec, ok := s.data.MajorGroups[major]
	if !ok {
		return true, MajorGroupRecord{}
	}
	if rec.PieceLength != pieceLength {
		return true, rec
	}
	sortedTarget := append([]string(nil), targetVersions...)
	sort.Strings(sortedTarget)
	sortedPacked := append([]string(nil), rec.PackedVersions...)
	sort.Strings(sortedPacked)

	if !reflect.DeepEqual(sortedTarget, sortedPacked) {
		return true, rec
	}
	if rec.TorrentLocalPath == "" {
		return true, rec
	}
	if _, err := os.Stat(rec.TorrentLocalPath); err != nil {
		return true, rec
	}
	return false, rec
}

func (s *Store) UpdateMajorGroup(rec MajorGroupRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	sorted := append([]string(nil), rec.PackedVersions...)
	sort.Strings(sorted)
	rec.PackedVersions = sorted
	rec.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	s.data.MajorGroups[rec.Major] = rec
	return s.saveLocked()
}

// PruneMajorGroups keeps only the active major groups in state and removes any obsolete ones.
func (s *Store) PruneMajorGroups(activeMajors map[string]bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	changed := false
	for k := range s.data.MajorGroups {
		if !activeMajors[k] {
			delete(s.data.MajorGroups, k)
			changed = true
		}
	}
	if changed {
		return s.saveLocked()
	}
	return nil
}

// GetOrComputeFileMerkle checks if a local file's Merkle hashes are already cached for the given
// size, mtime, and pieceLength; if not, it computes and caches them.
func (s *Store) GetOrComputeFileMerkle(relKey, fullPath string, pieceLength int) (*packer.FileMerkleResult, error) {
	st, err := os.Stat(fullPath)
	if err != nil {
		return nil, err
	}

	s.mu.Lock()
	cached, ok := s.data.MerkleCache[relKey]
	s.mu.Unlock()

	if ok && cached.Size == st.Size() && cached.ModTimeUnix == st.ModTime().UnixNano() && cached.PieceLength == pieceLength {
		return &packer.FileMerkleResult{
			Length:      cached.Size,
			PiecesRoot:  cached.PiecesRoot,
			PieceLayers: cached.PieceLayers,
		}, nil
	}

	res, err := packer.ComputeFileMerkleFromPath(fullPath, pieceLength)
	if err != nil {
		return nil, err
	}

	s.mu.Lock()
	s.data.MerkleCache[relKey] = CachedFileMerkle{
		Size:        res.Length,
		ModTimeUnix: st.ModTime().UnixNano(),
		PieceLength: pieceLength,
		PiecesRoot:  res.PiecesRoot,
		PieceLayers: res.PieceLayers,
	}
	s.mu.Unlock()

	return res, nil
}
