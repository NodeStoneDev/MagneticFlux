package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/NodeStoneDev/magneticflux/internal/config"
	"github.com/NodeStoneDev/magneticflux/internal/mojang"
	"github.com/NodeStoneDev/magneticflux/internal/norm"
	"github.com/NodeStoneDev/magneticflux/internal/packer"
	"github.com/NodeStoneDev/magneticflux/internal/protocol"
	_ "github.com/NodeStoneDev/magneticflux/internal/protocol/v010"
	"github.com/NodeStoneDev/magneticflux/internal/publisher"
	"github.com/NodeStoneDev/magneticflux/internal/signer"
	"github.com/NodeStoneDev/magneticflux/internal/state"
)

// ProviderService orchestrates the complete lifecycle:
// 1. Poll Mojang's version_manifest_v2.json
// 2. Filter versions via Whitelist and group into `minecraft-<major>-full`
// 3. Check if any major group has new unpacked versions (or if force/initial publish is needed)
// 4. Download missing files to the persistent local asset pool (`<cache_dir>/files/<host>/<unescaped_path>`)
// 5. Compute/retrieve cached BEP-52 Merkle hashes and pack BitTorrent v2 `.torrent` files
// 6. Build bucket-specific NSCL (`latest.json`) across all enabled NCP protocol versions (`/v010`, ...)
// 7. Sign each bucket's NSCL with Minisign and upload/write to all configured buckets (Local HTTP dir + S3 buckets)
type ProviderService struct {
	cfg      *config.Config
	store    *state.Store
	engine   *mojang.Engine
	keyPair  *signer.KeyPair
	builders []protocol.VersionBuilder
	buckets  []*publisher.BucketPublisher
}

func NewProviderService(cfg *config.Config) (*ProviderService, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}

	store, err := state.LoadStore(cfg.Storage.StateFile)
	if err != nil {
		return nil, err
	}

	reqTimeout, err := time.ParseDuration(cfg.Mojang.RequestTimeout)
	if err != nil || reqTimeout <= 0 {
		reqTimeout = 60 * time.Second
	}
	engine := mojang.NewEngine(
		cfg.Storage.CacheDir,
		cfg.Mojang.Concurrency,
		reqTimeout,
		cfg.Mojang.MaxFilesPerVer,
	)

	kp, err := signer.LoadPrivateKey(cfg.Minisign.PrivateKeyPath, cfg.Minisign.AutoGenerate)
	if err != nil {
		return nil, err
	}

	var builders []protocol.VersionBuilder
	for _, protoName := range cfg.Protocols.Enabled {
		vb, err := protocol.Get(protoName)
		if err != nil {
			return nil, err
		}
		builders = append(builders, vb)
	}

	buckets, err := publisher.NewBucketPublishers(cfg.Buckets)
	if err != nil {
		return nil, err
	}

	return &ProviderService{
		cfg:      cfg,
		store:    store,
		engine:   engine,
		keyPair:  kp,
		builders: builders,
		buckets:  buckets,
	}, nil
}

func (s *ProviderService) PublicKeyString() string {
	return s.keyPair.PublicKeyString()
}

func (s *ProviderService) SetAssetsBaseURL(url string) {
	s.engine.SetAssetsBaseURL(url)
}

// SetAllowPrivateEgress lets downloads reach non-public addresses. Tests only; production
// deployments must keep the egress guard enabled.
func (s *ProviderService) SetAllowPrivateEgress(allow bool) {
	s.engine.SetAllowPrivateEgress(allow)
}

// SyncOnce executes a single poll-pack-sign-publish cycle.
// It returns (updated bool, revision int64, err error).
func (s *ProviderService) SyncOnce(ctx context.Context, forcePublish bool) (bool, int64, error) {
	log.Printf("[Poller] Fetching Mojang manifest from %s ...", s.cfg.Mojang.ManifestURL)
	manifestBytes, err := s.engine.FetchRaw(ctx, s.cfg.Mojang.ManifestURL)
	if err != nil {
		return false, s.store.Revision(), fmt.Errorf("fetch manifest: %w", err)
	}

	manifestSHA := sha256SumHex(manifestBytes)
	normManifestURL, _, err := norm.NormalizeURL(s.cfg.Mojang.ManifestURL)
	if err != nil {
		return false, s.store.Revision(), fmt.Errorf("normalize manifest url: %w", err)
	}

	var manifest mojang.VersionManifestV2
	if err := json.Unmarshal(manifestBytes, &manifest); err != nil {
		return false, s.store.Revision(), fmt.Errorf("decode manifest json: %w", err)
	}

	groups := mojang.FilterAndGroupVersions(&manifest, s.cfg.Mojang.Whitelist)
	log.Printf("[Filter] Whitelist matched %d major version group(s)", len(groups))

	anyGroupRepacked := false
	activeMajors := make(map[string]bool)
	var majorArtifacts []protocol.TorrentArtifact

	torrentsCacheDir := filepath.Join(s.cfg.Storage.CacheDir, "torrents")
	if err := os.MkdirAll(torrentsCacheDir, 0o755); err != nil {
		return false, s.store.Revision(), err
	}

	for _, grp := range groups {
		activeMajors[grp.Major] = true

		targetVerIDs := make([]string, 0, len(grp.Versions))
		for _, v := range grp.Versions {
			targetVerIDs = append(targetVerIDs, v.ID)
		}

		needsRepack, cachedRec := s.store.NeedsRepack(grp.Major, targetVerIDs, s.cfg.Packer.PieceLength)
		if !needsRepack {
			// Load already-packed torrent from local cache
			tBytes, readErr := os.ReadFile(cachedRec.TorrentLocalPath)
			if readErr == nil && len(tBytes) > 0 {
				log.Printf("[Packer] Major group %s (%s) is up-to-date (versions=%v, hash=%s), reusing cached torrent",
					grp.Major, grp.TorrentName, cachedRec.PackedVersions, shortHash(cachedRec.InfoHashV2))
				majorArtifacts = append(majorArtifacts, protocol.TorrentArtifact{
					Major:        grp.Major,
					Name:         cachedRec.TorrentName,
					InfoHashV2:   cachedRec.InfoHashV2,
					TorrentBytes: tBytes,
					EntryURLs:    cachedRec.EntryURLs,
				})
				continue
			}
			needsRepack = true
		}

		log.Printf("[Packer] Resolving & downloading files for major group %s (%s), target versions: %v ...",
			grp.Major, grp.TorrentName, targetVerIDs)

		items, err := s.engine.ResolveAndDownloadMajorGroup(ctx, grp)
		if err != nil {
			return false, s.store.Revision(), fmt.Errorf("resolve/download major group %s: %w", grp.Major, err)
		}

		log.Printf("[Packer] Computing BEP-52 Merkle tree (piece_length=%d) for %d file(s) in %s ...",
			s.cfg.Packer.PieceLength, len(items), grp.TorrentName)

		fileEntries := make([]packer.FileEntry, 0, len(items))
		var entryURLs []string

		for _, it := range items {
			merkleRes, err := s.store.GetOrComputeFileMerkle(it.RelKey, it.LocalPath, s.cfg.Packer.PieceLength)
			if err != nil {
				return false, s.store.Revision(), fmt.Errorf("compute merkle for %s: %w", it.LocalPath, err)
			}
			fileEntries = append(fileEntries, packer.FileEntry{
				Segments: it.Segments,
				Merkle:   *merkleRes,
			})
			if it.IsEntryFile {
				entryURLs = append(entryURLs, it.NormalizedURL)
			}
		}
		sort.Strings(entryURLs)

		built, err := packer.BuildTorrent(packer.TorrentOptions{
			Name:         grp.TorrentName,
			PieceLength:  s.cfg.Packer.PieceLength,
			CreatedBy:    s.cfg.Packer.CreatedBy,
			CreationDate: time.Now().UTC().Unix(),
			NSSchemes:    s.cfg.Packer.NSSchemes,
			NSMirrors:    s.cfg.Packer.NSMirrors,
			Trackers:     s.cfg.Packer.Trackers,
			WebSeedURLs:  s.cfg.Packer.WebSeedURLs,
			Files:        fileEntries,
		})
		if err != nil {
			return false, s.store.Revision(), fmt.Errorf("build torrent %s: %w", grp.TorrentName, err)
		}

		torrentLocalPath := filepath.Join(torrentsCacheDir, built.InfoHashV2+".torrent")
		if err := writeFileAtomic(torrentLocalPath, built.TorrentBytes, 0o644); err != nil {
			return false, s.store.Revision(), fmt.Errorf("save cached torrent %s: %w", torrentLocalPath, err)
		}

		rec := state.MajorGroupRecord{
			Major:            grp.Major,
			TorrentName:      grp.TorrentName,
			InfoHashV2:       built.InfoHashV2,
			TorrentLocalPath: torrentLocalPath,
			PackedVersions:   targetVerIDs,
			EntryURLs:        entryURLs,
			PieceLength:      s.cfg.Packer.PieceLength,
		}
		if err := s.store.UpdateMajorGroup(rec); err != nil {
			return false, s.store.Revision(), fmt.Errorf("save major group state %s: %w", grp.Major, err)
		}

		log.Printf("[Packer] Built %s -> InfoHash v2: %s (%d files, %d entry manifests)",
			built.Name, built.InfoHashV2, len(fileEntries), len(entryURLs))

		majorArtifacts = append(majorArtifacts, protocol.TorrentArtifact{
			Major:        grp.Major,
			Name:         built.Name,
			InfoHashV2:   built.InfoHashV2,
			TorrentBytes: built.TorrentBytes,
			EntryURLs:    entryURLs,
		})
		anyGroupRepacked = true
	}

	if err := s.store.PruneMajorGroups(activeMajors); err != nil {
		log.Printf("[Packer] WARNING: failed to prune stale major groups: %v", err)
	}

	if !anyGroupRepacked && !forcePublish && s.store.Revision() > 0 {
		log.Printf("[Poller] No new unpacked versions in whitelist (current revision=%d). Skipping publish.", s.store.Revision())
		return false, s.store.Revision(), nil
	}

	newRev, err := s.store.NextRevision(manifestSHA)
	if err != nil {
		return false, s.store.Revision(), fmt.Errorf("increment revision: %w", err)
	}

	buildCtx := &protocol.BuildContext{
		Namespace:    s.cfg.Server.Namespace,
		Revision:     newRev,
		GeneratedBy:  s.cfg.Server.WorkerID,
		GenerateDate: time.Now().UTC(),
		RawFiles: []protocol.RawFileArtifact{
			{
				NormalizedURL: normManifestURL,
				SHA256Hex:     manifestSHA,
				Content:       manifestBytes,
			},
		},
		MajorTorrents: majorArtifacts,
	}

	log.Printf("[Publisher] Publishing revision %d across %d protocol(s) and %d bucket(s) ...",
		newRev, len(s.builders), len(s.buckets))

	if err := publisher.PublishAll(ctx, buildCtx, s.builders, s.buckets, s.cfg.Packer.Trackers, s.keyPair); err != nil {
		return false, newRev, fmt.Errorf("publish revision %d: %w", newRev, err)
	}

	log.Printf("[Publisher] Successfully published revision %d (Minisign Public Key: %s)",
		newRev, s.keyPair.PublicKeyString())

	return true, newRev, nil
}

func sha256SumHex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// shortHash renders an infohash for logs without assuming it has any particular length: a
// poisoned or half-written state file could otherwise panic the whole poll cycle.
func shortHash(sum string) string {
	if len(sum) <= 12 {
		return sum
	}
	return sum[:12]
}

// writeFileAtomic writes data to path via a unique temporary file, fsyncs it and renames it into
// place, so a crash or a concurrent reader never observes a truncated file.
func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	tmpPath := fmt.Sprintf("%s.tmp.%d.%d", path, os.Getpid(), time.Now().UnixNano())
	f, err := os.OpenFile(tmpPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}
