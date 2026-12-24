package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/NodeStoneDev/magneticflux/internal/modloader"
	"github.com/NodeStoneDev/magneticflux/internal/mojang"
	"github.com/NodeStoneDev/magneticflux/internal/packer"
	"github.com/NodeStoneDev/magneticflux/internal/protocol"
	"github.com/NodeStoneDev/magneticflux/internal/publisher"
	"github.com/NodeStoneDev/magneticflux/internal/state"
)

// modloaderHotSeed is one selected upstream hot line together with the fetch
// callback that resolves its complete seed descriptor on demand.
type modloaderHotSeed struct {
	Name  string
	fetch func(context.Context) (modloader.SeedDescriptor, error)
}

func modloaderLoaderForNamespace(namespace string) (modloader.Loader, bool) {
	switch namespace {
	case modloader.NamespaceFabric:
		return modloader.LoaderFabric, true
	case modloader.NamespaceForge:
		return modloader.LoaderForge, true
	case modloader.NamespaceNeoForge:
		return modloader.LoaderNeoForge, true
	default:
		return "", false
	}
}

func (s *ProviderService) isModloader() bool {
	_, ok := modloaderLoaderForNamespace(s.cfg.Server.Namespace)
	return ok
}

func modloaderSeedName(loader modloader.Loader, minecraft, version string) string {
	switch loader {
	case modloader.LoaderFabric:
		return "fabric-" + minecraft + "-" + version
	case modloader.LoaderForge:
		return "forge-" + minecraft + "-" + version
	default:
		return "neoforge-" + minecraft + "-" + version
	}
}

func validateModloaderSeedName(name string) error {
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, `/\`) {
		return fmt.Errorf("unusable mod-loader seed name %q", name)
	}
	return nil
}

// fetchModloaderHotSeeds queries and selects the complete hot set for the
// configured namespace. Each returned entry resolves its descriptor lazily so
// unchanged seeds never download or parse upstream artifacts again.
func (s *ProviderService) fetchModloaderHotSeeds(ctx context.Context) ([]modloaderHotSeed, error) {
	namespace := s.cfg.Server.Namespace
	loader, ok := modloaderLoaderForNamespace(namespace)
	if !ok {
		return nil, fmt.Errorf("namespace %q is not a mod-loader namespace", namespace)
	}
	log.Printf("[Modloader] Fetching %s hot candidates from upstream ...", namespace)

	var entries []modloaderHotSeed
	switch loader {
	case modloader.LoaderFabric:
		hots, err := s.modloader.FetchFabricHot(ctx)
		if err != nil {
			return nil, fmt.Errorf("fetch Fabric hot set: %w", err)
		}
		for _, hot := range hots {
			hot := hot
			name := modloaderSeedName(loader, hot.Minecraft, hot.Version)
			entries = append(entries, modloaderHotSeed{
				Name: name,
				fetch: func(ctx context.Context) (modloader.SeedDescriptor, error) {
					return s.modloader.FetchFabricSeed(ctx, hot)
				},
			})
		}
	case modloader.LoaderForge:
		hots, err := s.modloader.FetchForgeHot(ctx)
		if err != nil {
			return nil, fmt.Errorf("fetch Forge hot set: %w", err)
		}
		for _, hot := range hots {
			hot := hot
			name := modloaderSeedName(loader, hot.Minecraft, hot.Version)
			entries = append(entries, modloaderHotSeed{
				Name: name,
				fetch: func(ctx context.Context) (modloader.SeedDescriptor, error) {
					return s.modloader.FetchForgeSeed(ctx, hot)
				},
			})
		}
	case modloader.LoaderNeoForge:
		hots, err := s.modloader.FetchNeoForgeHot(ctx)
		if err != nil {
			return nil, fmt.Errorf("fetch NeoForge hot set: %w", err)
		}
		for _, hot := range hots {
			hot := hot
			name := modloaderSeedName(loader, hot.Minecraft, hot.Version)
			entries = append(entries, modloaderHotSeed{
				Name: name,
				fetch: func(ctx context.Context) (modloader.SeedDescriptor, error) {
					return s.modloader.FetchNeoForgeSeed(ctx, hot)
				},
			})
		}
	}
	if len(entries) == 0 {
		return nil, fmt.Errorf("%s hot set is empty", namespace)
	}
	for _, entry := range entries {
		if err := validateModloaderSeedName(entry.Name); err != nil {
			return nil, err
		}
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name < entries[j].Name })
	log.Printf("[Modloader] %s hot set has %d seed(s)", namespace, len(entries))
	return entries, nil
}

func (s *ProviderService) modloaderNeedsBuild(hots []modloaderHotSeed, configDigest string) bool {
	active := make(map[string]bool, len(hots))
	for _, hot := range hots {
		active[hot.Name] = true
		if needs, _ := s.store.NeedsSeedRepack(hot.Name, s.cfg.Packer.PieceLength, configDigest); needs {
			return true
		}
	}
	return s.store.HasStaleModloaderSeeds(active)
}

func (s *ProviderService) modloaderTriggerDigest(hots []modloaderHotSeed, configDigest string) string {
	names := make([]string, 0, len(hots))
	for _, hot := range hots {
		names = append(names, hot.Name)
	}
	sort.Strings(names)
	protocols := append([]string(nil), s.cfg.Protocols.Enabled...)
	sort.Strings(protocols)

	payload := struct {
		PackerConfigDigest string   `json:"packer_config_digest"`
		Namespace          string   `json:"namespace"`
		Protocols          []string `json:"protocols"`
		Seeds              []string `json:"seeds"`
	}{
		PackerConfigDigest: configDigest,
		Namespace:          s.cfg.Server.Namespace,
		Protocols:          protocols,
		Seeds:              names,
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return "sha256:" + sha256SumHex([]byte(fmt.Sprintf("%#v", payload)))
	}
	return "sha256:" + sha256SumHex(raw)
}

// prepareModloader reconciles the persisted per-seed state with the current
// hot set. Unchanged seeds are reused from the torrent cache; missing or stale
// seeds are downloaded, hashed, packed and recorded. Stale seed records are
// removed from state only after every active seed has been prepared.
func (s *ProviderService) prepareModloader(ctx context.Context, hots []modloaderHotSeed, configDigest string) ([]protocol.TorrentArtifact, error) {
	loader, ok := modloaderLoaderForNamespace(s.cfg.Server.Namespace)
	if !ok {
		return nil, fmt.Errorf("namespace %q is not a mod-loader namespace", s.cfg.Server.Namespace)
	}
	if s.cfg.Packer.PieceLength != modloader.DefaultPieceLength {
		return nil, fmt.Errorf("mod-loader packaging requires piece length %d, got %d", modloader.DefaultPieceLength, s.cfg.Packer.PieceLength)
	}

	torrentsCacheDir := filepath.Join(s.cfg.Storage.CacheDir, "torrents")
	if err := os.MkdirAll(torrentsCacheDir, 0o755); err != nil {
		return nil, err
	}

	policy := s.packPolicy()
	if policy == "" {
		return nil, errors.New("mod-loader namespaces require the v0.12 deterministic pack policy")
	}

	active := make(map[string]bool, len(hots))
	artifacts := make([]protocol.TorrentArtifact, 0, len(hots))
	for _, hot := range hots {
		active[hot.Name] = true
		needs, cached := s.store.NeedsSeedRepack(hot.Name, s.cfg.Packer.PieceLength, configDigest)
		if !needs {
			torrentBytes, readErr := os.ReadFile(cached.TorrentLocalPath)
			if readErr == nil && isValidTorrentBytes(torrentBytes) {
				log.Printf("[Modloader] Seed %s is up-to-date (hash=%s), reusing cached torrent", hot.Name, shortHash(cached.InfoHashV2))
				artifacts = append(artifacts, protocol.TorrentArtifact{
					Name:         hot.Name,
					InfoHashV2:   cached.InfoHashV2,
					TorrentBytes: torrentBytes,
					EntryURLs:    append([]string(nil), cached.EntryURLs...),
				})
				continue
			}
		}

		descriptor, err := hot.fetch(ctx)
		if err != nil {
			return nil, fmt.Errorf("resolve mod-loader seed %s: %w", hot.Name, err)
		}
		if err := validateSeedDescriptor(descriptor, s.cfg.Server.Namespace, loader, hot.Name, s.cfg.Packer.PieceLength); err != nil {
			return nil, fmt.Errorf("mod-loader seed %s: %w", hot.Name, err)
		}

		log.Printf("[Modloader] Building seed %s (%d files) ...", hot.Name, len(descriptor.Files))
		items := make([]*mojang.DownloadItem, 0, len(descriptor.Files))
		for _, file := range descriptor.Files {
			if file.URL == "" {
				return nil, fmt.Errorf("mod-loader seed %s contains a file without a URL", hot.Name)
			}
			if !file.SizeKnown {
				return nil, fmt.Errorf("mod-loader seed %s file %s has no known size", hot.Name, file.URL)
			}
			if strings.TrimSpace(file.SHA1) == "" {
				return nil, fmt.Errorf("mod-loader seed %s file %s has no SHA-1", hot.Name, file.URL)
			}
			item, err := s.engine.BuildDownloadItem(file.URL, file.SHA1, file.Size, false)
			if err != nil {
				return nil, fmt.Errorf("mod-loader seed %s file %s: %w", hot.Name, file.URL, err)
			}
			if len(item.Segments) != len(file.Path) {
				return nil, fmt.Errorf("mod-loader seed %s file %s normalizes to %v, descriptor says %v",
					hot.Name, file.URL, item.Segments, file.Path)
			}
			for i := range item.Segments {
				if item.Segments[i] != file.Path[i] {
					return nil, fmt.Errorf("mod-loader seed %s file %s normalizes to %v, descriptor says %v",
						hot.Name, file.URL, item.Segments, file.Path)
				}
			}
			items = append(items, item)
		}
		if err := s.engine.DownloadBatch(ctx, items); err != nil {
			return nil, fmt.Errorf("download mod-loader seed %s: %w", hot.Name, err)
		}

		files := make([]packer.FileEntry, 0, len(items))
		entryURLs := make([]string, 0, len(items))
		for _, item := range items {
			merkle, err := s.store.GetOrComputeFileMerkle(item.RelKey, item.LocalPath, s.cfg.Packer.PieceLength, policy)
			if err != nil {
				return nil, fmt.Errorf("mod-loader seed %s file %s: merkle: %w", hot.Name, item.NormalizedURL, err)
			}
			files = append(files, packer.FileEntry{
				Segments: append([]string(nil), item.Segments...),
				Merkle:   *merkle,
			})
			entryURLs = append(entryURLs, item.NormalizedURL)
		}
		sort.Strings(entryURLs)
		entryURLs = dedupeSortedStrings(entryURLs)

		built, err := packer.BuildTorrent(packer.TorrentOptions{
			Name:        hot.Name,
			PieceLength: s.cfg.Packer.PieceLength,
			Policy:      policy,
			CreatedBy:   s.cfg.Packer.CreatedBy,
			NSSchemes:   s.cfg.Packer.NSSchemes,
			NSMirrors:   s.cfg.Packer.NSMirrors,
			Trackers:    s.cfg.Packer.Trackers,
			WebSeedURLs: s.cfg.Packer.WebSeedURLs,
			Files:       files,
		})
		if err != nil {
			return nil, fmt.Errorf("build torrent %s: %w", hot.Name, err)
		}
		torrentLocalPath := filepath.Join(torrentsCacheDir, built.InfoHashV2+".torrent")
		if err := writeFileAtomic(torrentLocalPath, built.TorrentBytes, 0o644); err != nil {
			return nil, fmt.Errorf("save cached torrent %s: %w", torrentLocalPath, err)
		}
		if err := s.store.UpdateSeed(state.ModloaderSeedRecord{
			SeedName:         hot.Name,
			InfoHashV2:       built.InfoHashV2,
			TorrentLocalPath: torrentLocalPath,
			TorrentSHA256:    sha256SumHex(built.TorrentBytes),
			EntryURLs:        append([]string(nil), entryURLs...),
			PieceLength:      s.cfg.Packer.PieceLength,
			ConfigDigest:     configDigest,
		}); err != nil {
			return nil, fmt.Errorf("save mod-loader seed state %s: %w", hot.Name, err)
		}
		artifacts = append(artifacts, protocol.TorrentArtifact{
			Name:         hot.Name,
			InfoHashV2:   built.InfoHashV2,
			TorrentBytes: built.TorrentBytes,
			EntryURLs:    append([]string(nil), entryURLs...),
		})
		log.Printf("[Modloader] Packed seed %s: %d files, hash=%s", hot.Name, len(files), shortHash(built.InfoHashV2))
	}

	if err := s.store.PruneSeeds(active); err != nil {
		return nil, fmt.Errorf("prune stale mod-loader seed state: %w", err)
	}
	return artifacts, nil
}

func validateSeedDescriptor(desc modloader.SeedDescriptor, namespace string, loader modloader.Loader, name string, pieceLength int) error {
	if desc.Namespace != namespace {
		return fmt.Errorf("descriptor namespace %q does not match configured namespace %q", desc.Namespace, namespace)
	}
	if desc.Name != name {
		return fmt.Errorf("descriptor name %q does not match expected seed name %q", desc.Name, name)
	}
	if desc.Loader != loader {
		return fmt.Errorf("descriptor loader %q does not match namespace loader %q", desc.Loader, loader)
	}
	if desc.PieceLength != pieceLength {
		return fmt.Errorf("descriptor piece length %d does not match configured %d", desc.PieceLength, pieceLength)
	}
	if len(desc.Files) == 0 {
		return errors.New("descriptor has no files")
	}
	return nil
}

// syncModloaderLocal runs one local-signing publish cycle for a mod-loader
// namespace. It never fetches the Mojang version manifest.
func (s *ProviderService) syncModloaderLocal(ctx context.Context, forcePublish bool) (bool, int64, error) {
	hots, err := s.fetchModloaderHotSeeds(ctx)
	if err != nil {
		return false, s.store.Revision(), err
	}
	configDigest := s.packerConfigDigest()
	if !forcePublish && s.store.Revision() > 0 && !s.store.PublishPending() && !s.modloaderNeedsBuild(hots, configDigest) {
		log.Printf("[Modloader] No hot-set or config changes (revision=%d, nothing pending). Skipping publish.", s.store.Revision())
		return false, s.store.Revision(), nil
	}

	if err := s.store.PinSigningKey(s.keyPair.PublicKeyString()); err != nil {
		return false, s.store.Revision(), err
	}
	newRev, err := s.store.NextRevision()
	if err != nil {
		return false, s.store.Revision(), fmt.Errorf("increment revision: %w", err)
	}
	if err := s.store.MarkPublishPending(); err != nil {
		return false, newRev, fmt.Errorf("mark publish pending: %w", err)
	}

	artifacts, err := s.prepareModloader(ctx, hots, configDigest)
	if err != nil {
		reason := fmt.Sprintf("prepare revision %d: %v", newRev, err)
		if recErr := s.store.RecordPublishFailure(reason); recErr != nil {
			log.Printf("[Publisher] WARNING: failed to record publish failure: %v", recErr)
		}
		return false, newRev, errors.New(reason)
	}

	buildCtx := &protocol.BuildContext{
		Namespace:      s.cfg.Server.Namespace,
		Revision:       newRev,
		GeneratedBy:    s.cfg.Server.WorkerID,
		GenerateDate:   time.Now().UTC(),
		RawFiles:       nil,
		MajorTorrents:  artifacts,
		WebSeedMirrors: s.webSeedMirrors(),
	}
	log.Printf("[Publisher] Publishing mod-loader revision %d across %d protocol(s) and %d bucket(s) ...",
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
	s.pruneStaleTorrents(buildCtx)
	return true, newRev, nil
}

// syncModloaderControlPlane runs one Worker-leased publish cycle for a
// mod-loader namespace.
func (s *ProviderService) syncModloaderControlPlane(ctx context.Context, forcePublish bool) (bool, int64, error) {
	hots, err := s.fetchModloaderHotSeeds(ctx)
	if err != nil {
		return false, s.store.Revision(), err
	}
	configDigest := s.packerConfigDigest()
	if !forcePublish && s.store.Revision() > 0 && !s.store.PublishPending() && !s.modloaderNeedsBuild(hots, configDigest) {
		log.Printf("[ControlPlane] No mod-loader hot-set or config changes (revision=%d, nothing pending). Skipping acquire/publish.", s.store.Revision())
		return false, s.store.Revision(), nil
	}
	triggerDigest := s.modloaderTriggerDigest(hots, configDigest)
	return s.controlPlanePublish(ctx, forcePublish, triggerDigest, nil, func(leaseCtx context.Context) ([]protocol.TorrentArtifact, error) {
		return s.prepareModloader(leaseCtx, hots, configDigest)
	})
}
