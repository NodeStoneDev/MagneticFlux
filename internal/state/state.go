package state

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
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
	TorrentSHA256    string   `json:"torrent_sha256"`     // SHA-256 of the cached .torrent bytes
	PackedVersions   []string `json:"packed_versions"`    // Sorted list of minor version IDs packed into this torrent
	EntryURLs        []string `json:"entry_urls"`         // Normalized official URLs of <version>.json and <asset_index>.json in this major package
	PieceLength      int      `json:"piece_length"`       // PieceLength used when packing
	ConfigDigest     string   `json:"config_digest"`      // Digest of the packer settings that shape the torrent bytes
	UpdatedAt        string   `json:"updated_at"`
}

// ModloaderSeedRecord tracks one per-seed torrent in a mod-loader namespace.
// Entries are keyed by seed name and never merged across seeds: a hot-set
// change may add or remove one seed without touching the others.
type ModloaderSeedRecord struct {
	SeedName         string   `json:"seed_name"`
	InfoHashV2       string   `json:"infohash_v2"`
	TorrentLocalPath string   `json:"torrent_local_path"`
	TorrentSHA256    string   `json:"torrent_sha256"`
	EntryURLs        []string `json:"entry_urls"`
	PieceLength      int      `json:"piece_length"`
	ConfigDigest     string   `json:"config_digest"`
	UpdatedAt        string   `json:"updated_at"`
}

// CachedFileMerkle stores precomputed BEP-52 Merkle hashes for a local cached file so re-packing
// a major version when a new point release comes out doesn't re-hash thousands of unchanged files.
type CachedFileMerkle struct {
	Size         int64  `json:"size"`
	ModTimeUnix  int64  `json:"mod_time_unix"` // UnixNano, despite the historical field name
	PieceLength  int    `json:"piece_length"`
	Policy       string `json:"policy,omitempty"` // empty for legacy BEP-52 leaves, PolicyNCPPackV1 for deterministic leaves
	SampleDigest string `json:"sample_digest"`    // SHA-256 over size + head + tail, a cheap content probe
	PiecesRoot   []byte `json:"pieces_root"`
	PieceLayers  []byte `json:"piece_layers"`
}

type StateData struct {
	Revision          int64                          `json:"revision"`
	PublishedRevision int64                          `json:"published_revision"`
	MajorGroups       map[string]MajorGroupRecord    `json:"major_groups"`
	ModloaderSeeds    map[string]ModloaderSeedRecord `json:"modloader_seeds,omitempty"`
	MerkleCache       map[string]CachedFileMerkle    `json:"merkle_cache"` // key: relative file path "<host>/<path>"
	// PublishPending is set before a revision is uploaded and cleared only after every bucket
	// accepted it. Without it "revision advanced" and "published" are the same bit, so one failed
	// upload silences every later cycle.
	PublishPending bool `json:"publish_pending"`
	// SigningKey pins the public key that produced the current manifest. A key that silently
	// changed would make every client reject the manifest while the provider reports success.
	SigningKey string `json:"signing_key,omitempty"`
	// LastPublishAttempt/LastPublishError feed the health endpoint.
	LastPublishAttempt string `json:"last_publish_attempt"`
	LastPublishError   string `json:"last_publish_error"`
}

type Store struct {
	mu   sync.Mutex
	path string
	data StateData
	// droppedRecords counts major-group records discarded because they failed validation on
	// load. Any such record forces a re-pack, which is the safe outcome: publishing a torrent
	// whose cached path or infohash is bogus is far worse than redoing the work.
	droppedRecords int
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
	if s.data.Revision < 0 {
		return nil, fmt.Errorf("parse state file %q: negative revision %d", path, s.data.Revision)
	}
	// The state file is the only thing that decides which torrent bytes get published, so a
	// record is trusted only if it is internally consistent. A record that is not is dropped,
	// which makes the next cycle re-pack that major group from scratch.
	for key, rec := range s.data.MajorGroups {
		if err := validateMajorGroupRecord(key, rec); err != nil {
			delete(s.data.MajorGroups, key)
			s.droppedRecords++
		}
	}
	for key, rec := range s.data.ModloaderSeeds {
		if err := validateModloaderSeedRecord(key, rec); err != nil {
			delete(s.data.ModloaderSeeds, key)
			s.droppedRecords++
		}
	}
	return s, nil
}

// DroppedRecords reports how many invalid major-group records were discarded at load time.
func (s *Store) DroppedRecords() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.droppedRecords
}

func validateMajorGroupRecord(key string, rec MajorGroupRecord) error {
	if key == "" {
		return errors.New("empty major group key")
	}
	if rec.Major != key {
		return fmt.Errorf("major %q does not match its key %q", rec.Major, key)
	}
	if rec.TorrentName == "" || strings.ContainsAny(rec.TorrentName, `/\`) ||
		rec.TorrentName == "." || rec.TorrentName == ".." {
		return fmt.Errorf("unusable torrent name %q", rec.TorrentName)
	}
	if !isLowerHex64(rec.InfoHashV2) {
		return fmt.Errorf("infohash_v2 %q is not 64 lowercase hex characters", rec.InfoHashV2)
	}
	// The cached torrent lives at <dir>/<infohash>.torrent; anything else would let a corrupted
	// or hostile state file point the publisher at an arbitrary file (a private key, say).
	if rec.TorrentLocalPath == "" ||
		filepath.Base(rec.TorrentLocalPath) != rec.InfoHashV2+".torrent" {
		return fmt.Errorf("torrent_local_path %q does not match infohash %q", rec.TorrentLocalPath, rec.InfoHashV2)
	}
	if rec.PieceLength <= 0 || rec.PieceLength&(rec.PieceLength-1) != 0 {
		return fmt.Errorf("piece_length %d is not a positive power of two", rec.PieceLength)
	}
	for _, v := range rec.PackedVersions {
		if v == "" || strings.ContainsAny(v, `/\`) || v == "." || v == ".." {
			return fmt.Errorf("unusable packed version id %q", v)
		}
	}
	return nil
}

func validateModloaderSeedRecord(key string, rec ModloaderSeedRecord) error {
	if key == "" {
		return errors.New("empty modloader seed key")
	}
	if rec.SeedName != key {
		return fmt.Errorf("seed_name %q does not match its key %q", rec.SeedName, key)
	}
	if strings.ContainsAny(rec.SeedName, `/\`) || rec.SeedName == "." || rec.SeedName == ".." {
		return fmt.Errorf("unusable seed name %q", rec.SeedName)
	}
	if !isLowerHex64(rec.InfoHashV2) {
		return fmt.Errorf("infohash_v2 %q is not 64 lowercase hex characters", rec.InfoHashV2)
	}
	if rec.TorrentLocalPath == "" ||
		filepath.Base(rec.TorrentLocalPath) != rec.InfoHashV2+".torrent" {
		return fmt.Errorf("torrent_local_path %q does not match infohash %q", rec.TorrentLocalPath, rec.InfoHashV2)
	}
	if rec.PieceLength <= 0 || rec.PieceLength&(rec.PieceLength-1) != 0 {
		return fmt.Errorf("piece_length %d is not a positive power of two", rec.PieceLength)
	}
	if len(rec.EntryURLs) == 0 {
		return errors.New("entry_urls must not be empty")
	}
	for _, entryURL := range rec.EntryURLs {
		if entryURL == "" {
			return errors.New("entry_urls contains an empty URL")
		}
	}
	return nil
}

func isLowerHex64(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func (s *Store) saveLocked() error {
	if err := os.MkdirAll(filepath.Dir(s.path), 0o755); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(s.data, "", "  ")
	if err != nil {
		return err
	}
	// A fixed ".tmp" name lets two processes (or a leftover from a killed run) clobber each
	// other's staging file; the rename then fails or publishes the wrong bytes.
	tmpPath := fmt.Sprintf("%s.tmp.%d.%d", s.path, os.Getpid(), time.Now().UnixNano())
	f, err := os.Create(tmpPath)
	if err != nil {
		return err
	}
	if _, err := f.Write(raw); err != nil {
		_ = f.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	// Without the fsync a crash can leave a renamed-but-empty file behind on some filesystems.
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, s.path); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}

func (s *Store) Revision() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.data.Revision
}

// PublishedRevision is the highest revision that every bucket confirmed.
func (s *Store) PublishedRevision() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.data.PublishedRevision
}

// MarkPublishPending records, before any upload starts, that the current revision is not yet
// live everywhere. The poll loop consults PublishPending() instead of Revision() alone, so a
// publish that failed half way is retried on the next cycle instead of being skipped forever.
func (s *Store) MarkPublishPending() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.data.PublishPending = true
	s.data.LastPublishAttempt = time.Now().UTC().Format(time.RFC3339)
	return s.saveLocked()
}

// PublishPending reports whether the current revision still needs to be published.
func (s *Store) PublishPending() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.data.PublishPending
}

// MarkPublished clears the pending flag once every bucket accepted the revision.
func (s *Store) MarkPublished(revision int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.data.PublishPending = false
	if revision > s.data.PublishedRevision {
		s.data.PublishedRevision = revision
	}
	s.data.LastPublishAttempt = time.Now().UTC().Format(time.RFC3339)
	s.data.LastPublishError = ""
	return s.saveLocked()
}

// RecordPublishFailure stores the last publish error for the health endpoint; the pending flag
// stays set, so the next cycle tries again.
func (s *Store) RecordPublishFailure(reason string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.data.LastPublishAttempt = time.Now().UTC().Format(time.RFC3339)
	s.data.LastPublishError = reason
	return s.saveLocked()
}

// HealthSnapshot is a consistent view of the publishing state.
type HealthSnapshot struct {
	Revision           int64  `json:"revision"`
	PublishedRevision  int64  `json:"published_revision"`
	PublishPending     bool   `json:"publish_pending"`
	LastPublishAttempt string `json:"last_publish_attempt,omitempty"`
	LastPublishError   string `json:"last_publish_error,omitempty"`
}

func (s *Store) Health() HealthSnapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	return HealthSnapshot{
		Revision:           s.data.Revision,
		PublishedRevision:  s.data.PublishedRevision,
		PublishPending:     s.data.PublishPending,
		LastPublishAttempt: s.data.LastPublishAttempt,
		LastPublishError:   s.data.LastPublishError,
	}
}

// AdoptRevision raises the stored revision to rev when a manifest that is already live in a
// bucket claims a higher revision. A client refuses a manifest whose revision is lower than the
// one it has cached, so a lost or rolled-back state file must never be allowed to publish a
// smaller number: the live manifests win, and the cycle publishes rev+1.
func (s *Store) AdoptRevision(rev int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if rev <= s.data.Revision {
		return nil
	}
	s.data.Revision = rev
	s.data.PublishPending = true
	return s.saveLocked()
}

// AdoptPublishedRevision records a revision that the Worker control plane reports as already
// published (for example by another provider machine, or by this provider before a restart).
// It never lowers a local pending revision: an unfinished local attempt at revision N must keep
// PublishPending set while the Worker still serves an older revision, so the next cycle retries.
func (s *Store) AdoptPublishedRevision(rev int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if rev < 0 {
		return fmt.Errorf("negative published revision %d", rev)
	}
	if rev > s.data.PublishedRevision {
		s.data.PublishedRevision = rev
	}
	if s.data.PublishedRevision > s.data.Revision {
		s.data.Revision = s.data.PublishedRevision
	}
	if s.data.PublishedRevision >= s.data.Revision && s.data.PublishPending {
		s.data.PublishPending = false
		s.data.LastPublishError = ""
	}
	return s.saveLocked()
}

// BeginControlPlaneRevision records the revision assigned by the Worker for the current
// attempt. A lower number than the local state would roll clients back, so it is rejected.
func (s *Store) BeginControlPlaneRevision(rev int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if rev <= 0 {
		return fmt.Errorf("invalid assigned revision %d", rev)
	}
	if rev < s.data.Revision {
		return fmt.Errorf("worker assigned revision %d but local state is already at revision %d: refusing to roll back", rev, s.data.Revision)
	}
	s.data.Revision = rev
	s.data.PublishPending = true
	s.data.LastPublishAttempt = time.Now().UTC().Format(time.RFC3339)
	s.data.LastPublishError = ""
	return s.saveLocked()
}

// PinnedSigningKey returns the public key recorded by the first successful publish.
func (s *Store) PinnedSigningKey() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.data.SigningKey
}

// PinSigningKey records the signing public key on first publish and refuses to change it later.
// A silent key change makes every client reject the manifest while the provider still reports
// success, so this is a hard stop rather than a warning.
func (s *Store) PinSigningKey(key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if key == "" {
		return errors.New("refusing to pin an empty signing key")
	}
	if s.data.SigningKey == "" {
		s.data.SigningKey = key
		return s.saveLocked()
	}
	if s.data.SigningKey != key {
		return fmt.Errorf("signing key changed: state records %q, provider is using %q; restore the original key or clear state.signing_key deliberately", s.data.SigningKey, key)
	}
	return nil
}

func (s *Store) NextRevision() (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.data.Revision++
	if err := s.saveLocked(); err != nil {
		return 0, err
	}
	return s.data.Revision, nil
}

// NeedsRepack checks if a major version group needs to be packed or re-packed.
// It returns true if:
// - The major group has never been packed
// - The sorted list of target minor versions differs from PackedVersions
// - The configured pieceLength or any other torrent-shaping setting changed
// - The cached .torrent file on disk is missing, unreadable or does not match its recorded digest
func (s *Store) NeedsRepack(major string, targetVersions []string, pieceLength int, configDigest string) (bool, MajorGroupRecord) {
	s.mu.Lock()
	defer s.mu.Unlock()

	rec, ok := s.data.MajorGroups[major]
	if !ok {
		return true, MajorGroupRecord{}
	}
	if rec.PieceLength != pieceLength {
		return true, rec
	}
	// trackers / ns-schemes / ns-mirrors / webseed all live outside the info dictionary, so they
	// change the torrent bytes without changing the infohash; without this check the published
	// torrent keeps advertising the old trackers.
	if configDigest != "" && rec.ConfigDigest != configDigest {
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
	// A truncated or swapped cache file is worse than a missing one: it would be published
	// verbatim. Verify it against the digest recorded when it was written.
	if rec.TorrentSHA256 != "" {
		if _, err := os.Stat(rec.TorrentLocalPath); err == nil {
			if sum, err := fileSHA256(rec.TorrentLocalPath); err != nil || sum != rec.TorrentSHA256 {
				return true, rec
			}
		}
	}
	return false, rec
}

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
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

// NeedsSeedRepack reports whether the named mod-loader seed must be rebuilt.
// A missing record, a changed packer configuration, a changed piece length, or
// a missing/tampered cached torrent all force a rebuild.
func (s *Store) NeedsSeedRepack(seedName string, pieceLength int, configDigest string) (bool, ModloaderSeedRecord) {
	s.mu.Lock()
	defer s.mu.Unlock()

	rec, ok := s.data.ModloaderSeeds[seedName]
	if !ok {
		return true, ModloaderSeedRecord{}
	}
	if rec.PieceLength != pieceLength {
		return true, rec
	}
	if configDigest != "" && rec.ConfigDigest != configDigest {
		return true, rec
	}
	if rec.TorrentLocalPath == "" {
		return true, rec
	}
	if _, err := os.Stat(rec.TorrentLocalPath); err != nil {
		return true, rec
	}
	if rec.TorrentSHA256 != "" {
		if sum, err := fileSHA256(rec.TorrentLocalPath); err != nil || sum != rec.TorrentSHA256 {
			return true, rec
		}
	}
	return false, rec
}

// ModloaderSeed returns the stored record for seedName.
func (s *Store) ModloaderSeed(seedName string) (ModloaderSeedRecord, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.data.ModloaderSeeds[seedName]
	return rec, ok
}

// HasStaleModloaderSeeds reports whether state still lists a seed that is no
// longer in the active hot set.
func (s *Store) HasStaleModloaderSeeds(active map[string]bool) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for name := range s.data.ModloaderSeeds {
		if !active[name] {
			return true
		}
	}
	return false
}

// UpdateSeed records a newly built seed torrent.
func (s *Store) UpdateSeed(rec ModloaderSeedRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.data.ModloaderSeeds == nil {
		s.data.ModloaderSeeds = make(map[string]ModloaderSeedRecord)
	}
	rec.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	s.data.ModloaderSeeds[rec.SeedName] = rec
	return s.saveLocked()
}

// PruneSeeds removes seed records that are no longer part of the hot set.
func (s *Store) PruneSeeds(active map[string]bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	changed := false
	for name := range s.data.ModloaderSeeds {
		if !active[name] {
			delete(s.data.ModloaderSeeds, name)
			changed = true
		}
	}
	if changed {
		return s.saveLocked()
	}
	return nil
}

// sampleDigest hashes the size plus the head and tail of a file. It is far cheaper than a full
// hash but still detects replaced content, which size+mtime alone does not (a restored backup or
// `rsync -t` keeps both identical while the bytes differ).
func sampleDigest(path string, size int64) (string, error) {
	const window = 64 << 10
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()

	h := sha256.New()
	fmt.Fprintf(h, "%d:", size)
	head := int64(window)
	if size < head {
		head = size
	}
	if _, err := io.CopyN(h, f, head); err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	if size > window {
		if _, err := f.Seek(-int64(window), io.SeekEnd); err != nil {
			return "", err
		}
		if _, err := io.CopyN(h, f, window); err != nil {
			return "", err
		}
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// GetOrComputeFileMerkle checks if a local file's Merkle hashes are already cached for the given
// size, mtime, sample digest and pieceLength; if not, it computes and caches them.
func (s *Store) GetOrComputeFileMerkle(relKey, fullPath string, pieceLength int, policies ...string) (*packer.FileMerkleResult, error) {
	policy := ""
	if len(policies) > 0 {
		policy = policies[0]
	}
	st, err := os.Stat(fullPath)
	if err != nil {
		return nil, err
	}

	s.mu.Lock()
	cached, ok := s.data.MerkleCache[relKey]
	s.mu.Unlock()

	if ok && cached.Size == st.Size() && cached.ModTimeUnix == st.ModTime().UnixNano() && cached.PieceLength == pieceLength && cached.Policy == policy {
		// Even with a matching size and mtime the content may have been replaced, so compare a
		// cheap content probe before trusting the cached Merkle root.
		if cached.SampleDigest == "" {
			ok = false
		} else if digest, err := sampleDigest(fullPath, st.Size()); err != nil || digest != cached.SampleDigest {
			ok = false
		}
	} else {
		// A cached entry exists but does not match this request — most importantly a piece_length
		// change. It must be treated as a miss: falling through with ok==true would return Merkle
		// hashes computed at the old piece length, which BuildTorrent then rejects ("piece layers
		// is N bytes, want M") or, worse, silently pack at the wrong granularity.
		ok = false
	}
	if ok {
		return &packer.FileMerkleResult{
			Length:      cached.Size,
			PiecesRoot:  cached.PiecesRoot,
			PieceLayers: cached.PieceLayers,
		}, nil
	}

	res, err := packer.ComputeFileMerkleFromPathForPolicy(fullPath, pieceLength, policy)
	if err != nil {
		return nil, err
	}
	digest, err := sampleDigest(fullPath, st.Size())
	if err != nil {
		return nil, err
	}

	s.mu.Lock()
	s.data.MerkleCache[relKey] = CachedFileMerkle{
		Size:         res.Length,
		ModTimeUnix:  st.ModTime().UnixNano(),
		PieceLength:  pieceLength,
		Policy:       policy,
		SampleDigest: digest,
		PiecesRoot:   res.PiecesRoot,
		PieceLayers:  res.PieceLayers,
	}
	s.mu.Unlock()

	return res, nil
}
