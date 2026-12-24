package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/NodeStoneDev/magneticflux/internal/config"
	"github.com/NodeStoneDev/magneticflux/internal/controlplane"
	"github.com/NodeStoneDev/magneticflux/internal/fetchmirror"
	"github.com/NodeStoneDev/magneticflux/internal/modloader"
	"github.com/NodeStoneDev/magneticflux/internal/mojang"
	"github.com/NodeStoneDev/magneticflux/internal/norm"
	"github.com/NodeStoneDev/magneticflux/internal/packer"
	"github.com/NodeStoneDev/magneticflux/internal/protocol"
	_ "github.com/NodeStoneDev/magneticflux/internal/protocol/v010"
	_ "github.com/NodeStoneDev/magneticflux/internal/protocol/v011"
	_ "github.com/NodeStoneDev/magneticflux/internal/protocol/v012"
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
// 6. Build bucket-specific NSCL (`latest.json`) across all enabled NCP protocol versions (`/v011`, ...)
// 7. Sign each bucket's NSCL with Minisign and upload/write to all configured buckets (Local HTTP dir + S3 buckets)
type ProviderService struct {
	cfg       *config.Config
	store     *state.Store
	engine    *mojang.Engine
	modloader *modloader.Client
	keyPair   *signer.KeyPair
	control   *controlplane.Client
	publicKey string
	builders  []protocol.VersionBuilder
	buckets   []*publisher.BucketPublisher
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
	if base := strings.TrimSpace(cfg.Mojang.AssetsBaseURL); base != "" {
		engine.SetAssetsBaseURL(base)
	}
	if d, dErr := cfg.Mojang.ParsedStallTimeout(); dErr == nil {
		engine.SetRetryPolicy(cfg.Mojang.MaxAttempts, d)
	}
	// The same mount table that is published into NSCL is also the provider's own
	// fallback list. A single shared Table lets the engine and mod-loader client
	// share per-host degradation state; empty configuration keeps HTTP behavior
	// unchanged.
	fetchMirrors := newFetchMirrorTable(cfg.Packer.WebSeedMirrors)
	engine.SetFetchMirrors(fetchMirrors)

	// In control-plane mode the Worker owns signing and pointers. The provider only reads the
	// configured public key (to verify returned signatures) and never needs the private key.
	var (
		kp        *signer.KeyPair
		publicKey string
	)
	if !cfg.ControlPlaneEnabled() {
		keyExisted := fileExists(cfg.Minisign.PrivateKeyPath)
		loaded, loadErr := signer.LoadPrivateKey(cfg.Minisign.PrivateKeyPath, cfg.Minisign.AutoGenerate)
		if loadErr != nil {
			return nil, loadErr
		}
		kp = loaded
		publicKey = kp.PublicKeyString()
		if cfg.Minisign.AutoGenerate && !keyExisted {
			log.Printf("[Minisign] WARNING: no signing key at %s, so a new one was generated (%s). "+
				"Everything signed with it will be rejected by clients that trust the previous key. "+
				"Keep the key outside the data volume, mount it read-only, and set minisign.auto_generate=false.",
				cfg.Minisign.PrivateKeyPath, kp.Fingerprint())
		}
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

	svc := &ProviderService{
		cfg:    cfg,
		store:  store,
		engine: engine,
		modloader: modloader.NewClient(engine.HTTPClient(), modloader.Options{
			FabricMetaBase:         cfg.Modloader.FabricMetaBase,
			FabricMavenBase:        cfg.Modloader.FabricMavenBase,
			ForgePromotionsURL:     cfg.Modloader.ForgePromotionsBase,
			ForgeMavenBase:         cfg.Modloader.ForgeMavenBase,
			NeoForgeMavenBase:      cfg.Modloader.NeoForgeMavenBase,
			MinecraftLibrariesBase: cfg.Modloader.MinecraftLibrariesBase,
		}),
		keyPair:   kp,
		publicKey: publicKey,
		builders:  builders,
		buckets:   buckets,
	}
	svc.modloader.FetchMirrors = fetchMirrors
	// The v0.12 protocol activates ncp-pack-policy/1, including its input-closure and
	// content-deduplication rules. Legacy-only deployments keep the engine's historical
	// first-wins closure so their torrents stay byte-identical.
	if svc.packPolicy() != "" {
		engine.SetDeterministicClosure(true)
	}

	// state.json is the only record of the revision this provider has reached. If it is lost or
	// restored from an old backup while the buckets still serve revision N, starting again at 1
	// would make every client reject the manifest permanently. Reconcile upwards before serving.
	reconcileCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if cfg.ControlPlaneEnabled() {
		client, clientErr := controlplane.NewClient(cfg.ControlPlane.URL, cfg.ControlPlane.ResolvedToken(), cfg.ControlPlane.ParsedRequestTimeout())
		if clientErr != nil {
			return nil, clientErr
		}
		pub, pubErr := signer.ParsePublicKey(cfg.ControlPlane.PublicKey)
		if pubErr != nil {
			return nil, pubErr
		}
		svc.control = client
		svc.publicKey = pub.PublicKeyString()
		if err := svc.reconcileControlPlane(reconcileCtx); err != nil {
			return nil, err
		}
		if err := store.PinSigningKey(svc.publicKey); err != nil {
			return nil, err
		}
		return svc, nil
	}
	if err := svc.reconcilePublishedRevisions(reconcileCtx); err != nil {
		return nil, err
	}

	return svc, nil
}

// manifestHeader is the small subset of an NSCL needed to reconcile revisions.
type manifestHeader struct {
	FileType  string `json:"filetype"`
	Namespace string `json:"namespace"`
	Revision  int64  `json:"revision"`
}

// reconcilePublishedRevisions compares the manifests that are already live in the configured
// buckets with the revision recorded in state.json and adopts the higher one.
func (s *ProviderService) reconcilePublishedRevisions(ctx context.Context) error {
	if len(s.buckets) == 0 || len(s.builders) == 0 {
		return nil
	}
	var (
		highest int64
		source  string
	)
	for _, bp := range s.buckets {
		for _, vb := range s.builders {
			relPath := vb.NSCLRelativePath(s.cfg.Server.Namespace)
			data, err := bp.Storage.GetObject(ctx, relPath)
			if err != nil {
				log.Printf("[Reconcile] WARNING: cannot read %s from bucket %q: %v", relPath, bp.Config.Name, err)
				continue
			}
			if len(data) == 0 {
				continue
			}
			var hdr manifestHeader
			if err := json.Unmarshal(data, &hdr); err != nil {
				return fmt.Errorf("bucket %q serves an unparseable manifest at %s: %w", bp.Config.Name, relPath, err)
			}
			if hdr.Namespace != s.cfg.Server.Namespace {
				return fmt.Errorf("bucket %q serves namespace %q at %s but this provider publishes namespace %q; refusing to publish over a foreign manifest",
					bp.Config.Name, hdr.Namespace, relPath, s.cfg.Server.Namespace)
			}
			if hdr.Revision > highest {
				highest = hdr.Revision
				source = fmt.Sprintf("%s (%s)", bp.Config.Name, relPath)
			}
		}
	}
	if highest <= s.store.Revision() {
		return nil
	}
	log.Printf("[Reconcile] WARNING: buckets already serve revision %d from %s, but state records only %d; adopting %d so no client sees a revision going backwards",
		highest, source, s.store.Revision(), highest)
	if err := s.store.AdoptRevision(highest); err != nil {
		return fmt.Errorf("adopt published revision %d: %w", highest, err)
	}
	return nil
}

func (s *ProviderService) PublicKeyString() string {
	if s.publicKey != "" {
		return s.publicKey
	}
	if s.keyPair == nil {
		return ""
	}
	return s.keyPair.PublicKeyString()
}

// SetAllowPrivateEgress lets downloads reach non-public addresses. Tests only; production
// deployments must keep the egress guard enabled.
func (s *ProviderService) SetAllowPrivateEgress(allow bool) {
	s.engine.SetAllowPrivateEgress(allow)
}

// SyncOnce executes a single poll-pack-sign-publish cycle.
// It returns (updated bool, revision int64, err error).
func (s *ProviderService) SyncOnce(ctx context.Context, forcePublish bool) (bool, int64, error) {
	if s.isModloader() {
		if s.control != nil {
			return s.syncModloaderControlPlane(ctx, forcePublish)
		}
		return s.syncModloaderLocal(ctx, forcePublish)
	}
	if s.control != nil {
		return s.syncControlPlane(ctx, forcePublish)
	}

	cycle, err := s.fetchManifestCycle(ctx)
	if err != nil {
		return false, s.store.Revision(), err
	}
	anyGroupRepacked, majorArtifacts, err := s.packMajorGroups(ctx, cycle.Groups, cycle.ConfigDigest)
	if err != nil {
		return false, s.store.Revision(), err
	}

	// Skipping is only safe when nothing was re-packed AND nothing is left unpublished. The
	// pending flag is what makes a half-finished publish recoverable: Revision alone had already
	// been advanced before the upload, so a failed publish used to be skipped forever.
	if !anyGroupRepacked && !forcePublish && s.store.Revision() > 0 && !s.store.PublishPending() {
		log.Printf("[Poller] No new unpacked versions in whitelist (revision=%d, nothing pending). Skipping publish.", s.store.Revision())
		return false, s.store.Revision(), nil
	}

	if err := s.store.PinSigningKey(s.keyPair.PublicKeyString()); err != nil {
		return false, s.store.Revision(), err
	}

	newRev, err := s.store.NextRevision()
	if err != nil {
		return false, s.store.Revision(), fmt.Errorf("increment revision: %w", err)
	}
	// Record "not published yet" before the first byte goes out, so a crash or a bucket failure
	// leaves the intent behind for the next cycle instead of a silent success.
	if err := s.store.MarkPublishPending(); err != nil {
		return false, newRev, fmt.Errorf("mark publish pending: %w", err)
	}

	buildCtx := &protocol.BuildContext{
		Namespace:    s.cfg.Server.Namespace,
		Revision:     newRev,
		GeneratedBy:  s.cfg.Server.WorkerID,
		GenerateDate: time.Now().UTC(),
		RawFiles: []protocol.RawFileArtifact{
			{
				NormalizedURL: cycle.NormalizedManifestURL,
				SHA256Hex:     cycle.ManifestSHA,
				Content:       cycle.ManifestBytes,
			},
		},
		MajorTorrents:  majorArtifacts,
		WebSeedMirrors: s.webSeedMirrors(),
	}

	log.Printf("[Publisher] Publishing revision %d across %d protocol(s) and %d bucket(s) ...",
		newRev, len(s.builders), len(s.buckets))

	if err := publisher.PublishAll(ctx, buildCtx, s.builders, s.buckets, s.cfg.Packer.Trackers, s.keyPair); err != nil {
		reason := fmt.Sprintf("publish revision %d: %v", newRev, err)
		if recErr := s.store.RecordPublishFailure(reason); recErr != nil {
			log.Printf("[Publisher] WARNING: failed to record publish failure: %v", recErr)
		}
		return false, newRev, errors.New(reason)
	}

	if err := s.store.MarkPublished(newRev); err != nil {
		return true, newRev, fmt.Errorf("record publish success: %w", err)
	}

	log.Printf("[Publisher] Successfully published revision %d to %d bucket(s) (Minisign Public Key: %s)",
		newRev, len(s.buckets), s.keyPair.PublicKeyString())

	// NCP asks the server to retire torrents that no longer appear in the published manifest. This
	// is best effort and deliberately after MarkPublished: a bucket that refuses to delete an old
	// object must not turn a successful publish into a failed one.
	s.pruneStaleTorrents(buildCtx)

	return true, newRev, nil
}

// manifestCycle is one fetched, filtered Mojang manifest plus the values derived from it that
// both the legacy publisher and the control-plane publisher need.
type manifestCycle struct {
	ManifestBytes         []byte
	ManifestSHA           string
	NormalizedManifestURL string
	ConfigDigest          string
	Groups                []mojang.MajorVersionGroup
}

func (s *ProviderService) fetchManifestCycle(ctx context.Context) (*manifestCycle, error) {
	log.Printf("[Poller] Fetching Mojang manifest from %s ...", s.cfg.Mojang.ManifestURL)
	manifestBytes, err := s.engine.FetchRaw(ctx, s.cfg.Mojang.ManifestURL)
	if err != nil {
		return nil, fmt.Errorf("fetch manifest: %w", err)
	}

	normManifestURL, _, err := norm.NormalizeURL(s.cfg.Mojang.ManifestURL)
	if err != nil {
		return nil, fmt.Errorf("normalize manifest url: %w", err)
	}

	var manifest mojang.VersionManifestV2
	if err := json.Unmarshal(manifestBytes, &manifest); err != nil {
		return nil, fmt.Errorf("decode manifest json: %w", err)
	}

	groups := mojang.FilterAndGroupVersions(&manifest, s.cfg.Mojang.Whitelist)
	log.Printf("[Filter] Whitelist matched %d major version group(s)", len(groups))
	if len(groups) == 0 {
		// Publishing here would delete every torrent from every client's cache (the manifest lists
		// no hashes, so the client drops everything it saved) and sign it as a legitimate update.
		// A whitelist that matches nothing is almost always a typo in a version id.
		return nil, fmt.Errorf("whitelist matched no major version group: check whitelist.allow_types/major_versions/exact_versions against %s. Refusing to publish an empty manifest over existing torrents", s.cfg.Mojang.ManifestURL)
	}

	return &manifestCycle{
		ManifestBytes:         manifestBytes,
		ManifestSHA:           sha256SumHex(manifestBytes),
		NormalizedManifestURL: normManifestURL,
		ConfigDigest:          s.packerConfigDigest(),
		Groups:                groups,
	}, nil
}

// packMajorGroups reuses cached torrents when the version set and packer configuration are
// unchanged and downloads/repacks the rest. It returns whether at least one group was rebuilt.
func (s *ProviderService) packMajorGroups(ctx context.Context, groups []mojang.MajorVersionGroup, configDigest string) (bool, []protocol.TorrentArtifact, error) {
	anyGroupRepacked := false
	activeMajors := make(map[string]bool)
	var majorArtifacts []protocol.TorrentArtifact

	torrentsCacheDir := filepath.Join(s.cfg.Storage.CacheDir, "torrents")
	if err := os.MkdirAll(torrentsCacheDir, 0o755); err != nil {
		return false, nil, err
	}

	for _, grp := range groups {
		activeMajors[grp.Major] = true
		targetVerIDs := targetVersionIDs(grp)

		needsRepack, cachedRec := s.store.NeedsRepack(grp.Major, targetVerIDs, s.cfg.Packer.PieceLength, configDigest)
		if !needsRepack {
			// Load already-packed torrent from local cache
			tBytes, readErr := os.ReadFile(cachedRec.TorrentLocalPath)
			if readErr == nil && len(tBytes) > 0 && isValidTorrentBytes(tBytes) {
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
			// Falling through repacks unconditionally; the flag is recomputed below.
		}

		log.Printf("[Packer] Resolving & downloading files for major group %s (%s), target versions: %v ...",
			grp.Major, grp.TorrentName, targetVerIDs)

		items, err := s.engine.ResolveAndDownloadMajorGroup(ctx, grp)
		if err != nil {
			return false, nil, fmt.Errorf("resolve/download major group %s: %w", grp.Major, err)
		}

		log.Printf("[Packer] Computing BEP-52 Merkle tree (piece_length=%d) for %d file(s) in %s ...",
			s.cfg.Packer.PieceLength, len(items), grp.TorrentName)

		fileEntries := make([]packer.FileEntry, 0, len(items))
		var entryURLs []string

		for _, it := range items {
			merkleRes, err := s.store.GetOrComputeFileMerkle(it.RelKey, it.LocalPath, s.cfg.Packer.PieceLength, s.packPolicy())
			if err != nil {
				return false, nil, fmt.Errorf("compute merkle for %s: %w", it.LocalPath, err)
			}
			fileEntries = append(fileEntries, packer.FileEntry{
				Segments: it.Segments,
				Merkle:   *merkleRes,
			})
			if it.IsEntryFile {
				if s.packPolicy() != "" && len(it.EntryURLs) > 0 {
					entryURLs = append(entryURLs, it.EntryURLs...)
				} else {
					entryURLs = append(entryURLs, it.NormalizedURL)
				}
			}
		}
		sort.Strings(entryURLs)
		if s.packPolicy() != "" {
			entryURLs = dedupeSortedStrings(entryURLs)
		}

		built, err := packer.BuildTorrent(packer.TorrentOptions{
			Name:         grp.TorrentName,
			PieceLength:  s.cfg.Packer.PieceLength,
			Policy:       s.packPolicy(),
			CreatedBy:    s.cfg.Packer.CreatedBy,
			CreationDate: time.Now().UTC().Unix(),
			NSSchemes:    s.cfg.Packer.NSSchemes,
			NSMirrors:    s.cfg.Packer.NSMirrors,
			Trackers:     s.cfg.Packer.Trackers,
			WebSeedURLs:  s.cfg.Packer.WebSeedURLs,
			Files:        fileEntries,
		})
		if err != nil {
			return false, nil, fmt.Errorf("build torrent %s: %w", grp.TorrentName, err)
		}

		torrentLocalPath := filepath.Join(torrentsCacheDir, built.InfoHashV2+".torrent")
		if err := writeFileAtomic(torrentLocalPath, built.TorrentBytes, 0o644); err != nil {
			return false, nil, fmt.Errorf("save cached torrent %s: %w", torrentLocalPath, err)
		}

		rec := state.MajorGroupRecord{
			Major:            grp.Major,
			TorrentName:      grp.TorrentName,
			InfoHashV2:       built.InfoHashV2,
			TorrentLocalPath: torrentLocalPath,
			TorrentSHA256:    sha256SumHex(built.TorrentBytes),
			PackedVersions:   targetVerIDs,
			EntryURLs:        entryURLs,
			PieceLength:      s.cfg.Packer.PieceLength,
			ConfigDigest:     configDigest,
		}
		if err := s.store.UpdateMajorGroup(rec); err != nil {
			return false, nil, fmt.Errorf("save major group state %s: %w", grp.Major, err)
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
	return anyGroupRepacked, majorArtifacts, nil
}

func targetVersionIDs(grp mojang.MajorVersionGroup) []string {
	ids := make([]string, 0, len(grp.Versions))
	for _, v := range grp.Versions {
		ids = append(ids, v.ID)
	}
	return ids
}

// dedupeSortedStrings collapses adjacent duplicates in an already-sorted slice while preserving
// order. Deterministic packaging uses it after folding duplicate entry URLs onto one leaf.
func dedupeSortedStrings(values []string) []string {
	if len(values) < 2 {
		return values
	}
	out := values[:1]
	for _, value := range values[1:] {
		if value != out[len(out)-1] {
			out = append(out, value)
		}
	}
	return out
}

// pruneStaleTorrents deletes `.torrent` objects in the shared `assets/torrents/` directory that are
// not referenced by any published manifest. It only ever touches that directory.
//
// Torrents are shared across namespaces and protocol versions, so the live set is the union over
// every manifest currently stored in the bucket (`<protocol>/<namespace>/latest.json`) plus the
// manifest just published. Scanning only this provider's own manifest is unsafe with multiple
// providers sharing a bucket: whichever namespace publishes last would delete every other
// namespace's torrents.
//
// v0.11 also publishes content-addressed side objects (`assets/nsci/<sha256>.json`,
// `assets/files/<sha256>`). They are deliberately NOT pruned: an object's name is the hash of its
// bytes, so a stale one can never be served for a fresh pointer, and deleting a hash an old
// `latest.json` still references would break clients that cached that revision. Leaving them costs
// a few hundred KB and keeps every published revision resolvable.
//
// The manifest scan is fail-closed: an unreadable or malformed manifest aborts pruning for the
// bucket instead of risking deletion of a torrent that another namespace still announces.
func (s *ProviderService) pruneStaleTorrents(buildCtx *protocol.BuildContext) {
	live := make(map[string]bool, len(buildCtx.MajorTorrents))
	for _, mt := range buildCtx.MajorTorrents {
		live[protocol.TorrentObjectPath(mt.InfoHashV2)] = true
	}
	dir := protocol.TorrentObjectDir()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	for _, bp := range s.buckets {
		sharedLive, manifestCount, err := publishedManifestTorrents(ctx, bp.Storage)
		if err != nil {
			log.Printf("[Prune] WARNING: bucket %q scan published manifests: %v; skipping torrent prune", bp.Config.Name, err)
			continue
		}
		objects, err := bp.Storage.ListObjects(ctx, dir)
		if err != nil {
			log.Printf("[Prune] WARNING: bucket %q list %s: %v", bp.Config.Name, dir, err)
			continue
		}
		var modified map[string]time.Time
		if lister, ok := bp.Storage.(interface {
			ListObjectsWithLastModified(context.Context, string) (map[string]time.Time, error)
		}); ok {
			modified, err = lister.ListObjectsWithLastModified(ctx, dir)
			if err != nil {
				log.Printf("[Prune] WARNING: bucket %q list times %s: %v; skipping torrent prune", bp.Config.Name, dir, err)
				continue
			}
		}
		for _, obj := range objects {
			if !strings.HasSuffix(obj, ".torrent") || live[obj] || sharedLive[obj] {
				continue
			}
			// With several namespaces in one bucket, another provider may have just uploaded
			// this torrent and not yet published the manifest that references it. Keep recently
			// written objects for a grace period so a concurrent publish cannot have its
			// torrents deleted before its pointer lands. Single-namespace buckets keep the
			// immediate retirement semantics.
			if modTime, ok := modified[obj]; ok && manifestCount > 1 && time.Since(modTime) < torrentPruneGrace {
				log.Printf("[Prune] bucket %q kept recent torrent %s (modified %s ago)", bp.Config.Name, obj, time.Since(modTime).Round(time.Second))
				continue
			}
			if err := bp.Storage.DeleteObject(ctx, obj); err != nil {
				log.Printf("[Prune] WARNING: bucket %q delete %s: %v", bp.Config.Name, obj, err)
				continue
			}
			log.Printf("[Prune] bucket %q removed retired torrent %s", bp.Config.Name, obj)
		}
	}
}

// torrentPruneGrace protects torrents uploaded moments ago by a provider that is still finishing
// its manifest/sign/complete round trip. Torrents are shared across namespaces, so another
// provider pruning concurrently must not treat those not-yet-announced uploads as stale.
const torrentPruneGrace = time.Hour

// publishedManifestTorrents returns every torrent object path referenced by a
// `<protocol>/<namespace>/latest.json` manifest currently present in the bucket. The shared
// `assets/torrents/` directory holds torrents for every namespace, so pruning must preserve the
// union of all published manifests, not only the namespace that just published.
func publishedManifestTorrents(ctx context.Context, storage publisher.TargetStorage) (map[string]bool, int, error) {
	objects, err := storage.ListObjects(ctx, "")
	if err != nil {
		return nil, 0, err
	}
	live := make(map[string]bool)
	manifestCount := 0
	for _, obj := range objects {
		if !strings.HasSuffix(obj, "/latest.json") {
			continue
		}
		raw, err := storage.GetObject(ctx, obj)
		if err != nil {
			return nil, 0, fmt.Errorf("read manifest %s: %w", obj, err)
		}
		if raw == nil {
			continue
		}
		manifestCount++
		var manifest struct {
			Assets struct {
				Torrents map[string]json.RawMessage `json:"torrents"`
			} `json:"assets"`
		}
		if err := json.Unmarshal(raw, &manifest); err != nil {
			return nil, 0, fmt.Errorf("parse manifest %s: %w", obj, err)
		}
		for infoHash := range manifest.Assets.Torrents {
			live[protocol.TorrentObjectPath(infoHash)] = true
		}
	}
	return live, manifestCount, nil
}

// packerConfigDigest captures every setting that shapes the torrent bytes. trackers, ns-schemes,
// ns-mirrors and webseed URLs sit outside the info dictionary, so changing them changes the
// published file without changing the infohash.
func (s *ProviderService) packerConfigDigest() string {
	var modloaderConfig any
	if !s.cfg.Modloader.IsZero() {
		modloaderConfig = s.cfg.Modloader
	}
	payload := struct {
		PieceLength    int      `json:"piece_length"`
		Policy         string   `json:"policy,omitempty"`
		Closure        string   `json:"closure,omitempty"`
		CreatedBy      string   `json:"created_by"`
		NSSchemes      []string `json:"ns_schemes"`
		Trackers       []string `json:"trackers"`
		WebSeedURLs    []string `json:"webseed_urls"`
		NSMirrors      any      `json:"ns_mirrors"`
		WebSeedMirrors any      `json:"web_seed_mirrors,omitempty"`
		Modloader      any      `json:"modloader,omitempty"`
	}{
		PieceLength:    s.cfg.Packer.PieceLength,
		Policy:         s.packPolicy(),
		Closure:        s.deterministicClosureRevision(),
		CreatedBy:      s.cfg.Packer.CreatedBy,
		NSSchemes:      s.cfg.Packer.NSSchemes,
		Trackers:       s.cfg.Packer.Trackers,
		WebSeedURLs:    s.cfg.Packer.WebSeedURLs,
		NSMirrors:      s.cfg.Packer.NSMirrors,
		WebSeedMirrors: s.cfg.Packer.WebSeedMirrors,
		Modloader:      modloaderConfig,
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return ""
	}
	return sha256SumHex(raw)
}

// deterministicClosureRevision forces a one-time repack when the deterministic input-closure
// rules change. Older v0.12 runs used first-wins closure and no logging file, so reusing their
// state cache would publish a non-conforming torrent. Legacy v0.10/v0.11 digests omit the field.
const deterministicClosureRevision = "v012-logging-sha1-dedupe-min-sha1"

func (s *ProviderService) deterministicClosureRevision() string {
	if s.packPolicy() == "" {
		return ""
	}
	return deterministicClosureRevision
}

// Health reports the publishing state for the /healthz endpoint.
func (s *ProviderService) Health() state.HealthSnapshot {
	return s.store.Health()
}

// packPolicy activates deterministic packaging as soon as v0.12 is enabled: v0.12 manifests
// advertise torrents built under ncp-pack-policy/1, and a deployment that also serves v0.10/v0.11
// shares those same torrent objects across all protocol versions.
func (s *ProviderService) packPolicy() string {
	for _, vb := range s.builders {
		if vb.VersionDir() == "v012" {
			return packer.PolicyNCPPackV1
		}
	}
	return ""
}

// webSeedMirrors converts the configured legacy host -> URL-prefix table into the mount table
// carried by v0.12 manifests. Older builders ignore the field.
func (s *ProviderService) webSeedMirrors() map[string][]protocol.WebSeedMirror {
	if len(s.cfg.Packer.WebSeedMirrors) > 0 {
		out := make(map[string][]protocol.WebSeedMirror, len(s.cfg.Packer.WebSeedMirrors))
		for host, mounts := range s.cfg.Packer.WebSeedMirrors {
			list := make([]protocol.WebSeedMirror, 0, len(mounts))
			for _, mount := range mounts {
				to := append([]string(nil), mount.To...)
				if to == nil {
					to = []string{}
				}
				list = append(list, protocol.WebSeedMirror{From: mount.From, To: to, Note: mount.Note})
			}
			out[host] = list
		}
		return out
	}
	if len(s.cfg.Packer.NSMirrors) == 0 {
		return nil
	}
	out := make(map[string][]protocol.WebSeedMirror, len(s.cfg.Packer.NSMirrors))
	for host, urls := range s.cfg.Packer.NSMirrors {
		// The legacy table is host -> URL prefixes: all prefixes cover the whole subpath, so
		// they become one mount with from omitted ("") and every prefix in its `to` list.
		to := make([]string, 0, len(urls))
		to = append(to, urls...)
		out[host] = []protocol.WebSeedMirror{{To: to}}
	}
	return out
}

// newFetchMirrorTable converts the validated configuration mount table into the
// provider-side fallback table. The returned pointer is shared by the engine and
// the mod-loader client so both observe the same host cooldowns.
func newFetchMirrorTable(mirrors map[string][]config.MirrorConfig) *fetchmirror.Table {
	if len(mirrors) == 0 {
		return nil
	}
	hosts := make(map[string][]fetchmirror.Mount, len(mirrors))
	for host, mounts := range mirrors {
		converted := make([]fetchmirror.Mount, len(mounts))
		for i, m := range mounts {
			converted[i] = fetchmirror.Mount{From: m.From, To: append([]string(nil), m.To...)}
		}
		hosts[host] = converted
	}
	return fetchmirror.NewTable(hosts, fetchmirror.Options{})
}

// isValidTorrentBytes is a cheap sanity check on a cached torrent before it is re-published: a
// truncated or foreign file must never be uploaded just because a path existed.
func isValidTorrentBytes(b []byte) bool {
	if len(b) < 2 {
		return false
	}
	// A bencoded torrent is a dictionary: it starts with 'd' and ends with 'e'.
	return b[0] == 'd' && b[len(b)-1] == 'e'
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

// fileExists reports whether path names an existing file. It is only used to tell "the operator
// gave us a key" from "we just invented an identity", so anything that cannot be stat'ed counts as
// absent and lets LoadPrivateKey produce the real error.
func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}
