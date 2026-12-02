package publisher

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/NodeStoneDev/magneticflux/internal/config"
	"github.com/NodeStoneDev/magneticflux/internal/protocol"
	"github.com/NodeStoneDev/magneticflux/internal/signer"
)

// TargetStorage abstracts the underlying bucket storage driver (Local directory or S3-compatible bucket).
type TargetStorage interface {
	Name() string
	PutObject(ctx context.Context, relPath string, data []byte, contentType string) error
	Exists(ctx context.Context, relPath string) (bool, error)
	// GetObject returns nil, nil when the object does not exist.
	GetObject(ctx context.Context, relPath string) ([]byte, error)
	// DeleteObject removes one object. A missing object is not an error.
	DeleteObject(ctx context.Context, relPath string) error
	// ListObjects returns every object whose path starts with relPrefix, as paths relative to the
	// bucket root (without the configured key prefix).
	ListObjects(ctx context.Context, relPrefix string) ([]string, error)
}

// BucketPublisher pairs a BucketConfig with its initialized TargetStorage.
type BucketPublisher struct {
	Config  config.BucketConfig
	Storage TargetStorage
}

// NewBucketPublishers initializes all enabled buckets from configuration.
func NewBucketPublishers(buckets []config.BucketConfig) ([]*BucketPublisher, error) {
	var out []*BucketPublisher
	for _, b := range buckets {
		if !b.Enabled {
			continue
		}
		var store TargetStorage
		switch strings.ToLower(strings.TrimSpace(b.Type)) {
		case "local", "":
			if strings.TrimSpace(b.LocalDir) == "" {
				return nil, fmt.Errorf("local bucket %q requires local_dir", b.Name)
			}
			store = NewLocalStorage(b.Name, b.LocalDir)
		case "s3":
			s3Store, err := NewS3Storage(b)
			if err != nil {
				return nil, fmt.Errorf("init s3 bucket %q: %w", b.Name, err)
			}
			store = s3Store
		default:
			return nil, fmt.Errorf("unsupported bucket type %q for bucket %q", b.Type, b.Name)
		}
		out = append(out, &BucketPublisher{
			Config:  b,
			Storage: store,
		})
	}
	return out, nil
}

// PublishAll publishes the build context across all enabled protocol versions (e.g. /v010, /v011)
// and all enabled buckets.
//
// Crucial NCP requirement:
//  1. Each bucket has its own `PublicBaseURL` (and optional custom trackers / inline settings),
//     so `latest.json` is rendered uniquely per (bucket, protocolVersion).
//  2. Each bucket's unique `latest.json` is signed independently with Minisign (`latest.json.minisig`).
//  3. Within each bucket, `.torrent` files AND the content-addressed shared objects (torrents, the
//     v0.11 `nsci` entry index document, externalised standalone files) are written/uploaded
//     BEFORE `latest.json` and `latest.json.minisig`, so clients never encounter a 404 for
//     anything the new manifest points at.
//
// Everything except `latest.json` and its signature is shared across protocol versions and
// namespaces: a torrent is stored once under `assets/torrents/` and referenced by every manifest
// that packs the same files, so adding a namespace or a second protocol version does not duplicate
// hundreds of megabytes of torrents.
//
// Publication is all-or-nothing: the caller keeps the revision marked as pending until this
// returns nil, and retries it on the next cycle. Bucket uploads are idempotent, so retrying a
// cycle whose first bucket already succeeded rewrites the same bytes.
func PublishAll(
	ctx context.Context,
	buildCtx *protocol.BuildContext,
	builders []protocol.VersionBuilder,
	buckets []*BucketPublisher,
	defaultTrackers []string,
	keyPair *signer.KeyPair,
) error {
	for _, bp := range buckets {
		if err := publishBucket(ctx, buildCtx, builders, bp, defaultTrackers, keyPair); err != nil {
			return err
		}
	}
	return nil
}

func publishBucket(
	ctx context.Context,
	buildCtx *protocol.BuildContext,
	builders []protocol.VersionBuilder,
	bp *BucketPublisher,
	defaultTrackers []string,
	keyPair *signer.KeyPair,
) error {
	trackers := defaultTrackers
	if len(bp.Config.Trackers) > 0 {
		trackers = bp.Config.Trackers
	}

	bucketOpts := protocol.BucketDeliveryOptions{
		BucketName:    bp.Config.Name,
		PublicBaseURL: bp.Config.PublicBaseURL,
		ObjectPrefix:  bp.Config.Prefix,
		Trackers:      trackers,
		InlineTorrent: bp.Config.InlineTorrent,
	}

	// Step 1: Upload / write all active .torrent files to the shared `assets/torrents/` directory.
	// This happens once per bucket rather than once per protocol version: the key is the infohash,
	// which does not mention the namespace or the protocol, so every version announces the same
	// object.
	// The bytes are always uploaded rather than skipped on an `Exists` check: `announce`,
	// `ns-mirrors`, `url-list` and `creation date` live outside the info dictionary, so a torrent
	// can keep its infohash while its bytes change, and an object left in the bucket would
	// silently keep advertising the old trackers.
	for _, mt := range buildCtx.MajorTorrents {
		relTorrentPath := protocol.TorrentObjectPath(mt.InfoHashV2)
		if err := bp.Storage.PutObject(ctx, relTorrentPath, mt.TorrentBytes, "application/x-bittorrent"); err != nil {
			return fmt.Errorf("bucket %q put torrent %s: %w", bp.Config.Name, relTorrentPath, err)
		}
	}

	for _, vb := range builders {
		// Step 2: Publish the content-addressed objects this protocol version depends on (for
		// v0.11 the externalised `nsci` entry index document and the standalone files). They must
		// be readable in the bucket before the manifest that points at them, otherwise a client
		// that reads the new revision resolves the `nsci` pointer to a 404 and falls back to
		// direct HTTPS for every single entry in it.
		sideObjects, err := vb.SideObjects(buildCtx)
		if err != nil {
			return fmt.Errorf("bucket %q (%s) build side objects: %w", bp.Config.Name, vb.VersionDir(), err)
		}
		for _, so := range sideObjects {
			if so.RelativePath == "" || len(so.Content) == 0 {
				return fmt.Errorf("bucket %q (%s) produced an empty side object", bp.Config.Name, vb.VersionDir())
			}
			// A side object is named after the hash of its own bytes, so if it is already in the
			// bucket it is already correct; re-uploading it every revision would be pure waste.
			exists, existsErr := bp.Storage.Exists(ctx, so.RelativePath)
			if existsErr != nil {
				return fmt.Errorf("bucket %q (%s) stat side object %s: %w", bp.Config.Name, vb.VersionDir(), so.RelativePath, existsErr)
			}
			if exists {
				continue
			}
			contentType := so.ContentType
			if contentType == "" {
				contentType = "application/octet-stream"
			}
			if err := bp.Storage.PutObject(ctx, so.RelativePath, so.Content, contentType); err != nil {
				return fmt.Errorf("bucket %q (%s) put side object %s: %w", bp.Config.Name, vb.VersionDir(), so.RelativePath, err)
			}
		}

		// Step 3: Render bucket-specific latest.json for this protocol version
		nsclBytes, err := vb.BuildNSCL(buildCtx, bucketOpts)
		if err != nil {
			return fmt.Errorf("bucket %q (%s) build nscl: %w", bp.Config.Name, vb.VersionDir(), err)
		}

		// Step 4: Sign this bucket's specific latest.json with Minisign
		untrustedComment := fmt.Sprintf("signature from %s for bucket %s (%s)", buildCtx.GeneratedBy, bp.Config.Name, vb.FileType())
		trustedComment := fmt.Sprintf(
			"namespace:%s revision:%d date:%s protocol:%s bucket:%s",
			buildCtx.Namespace,
			buildCtx.Revision,
			buildCtx.GenerateDate.UTC().Format("2006-01-02T15:04:05Z"),
			vb.VersionDir(),
			bp.Config.Name,
		)
		minisigBytes, err := keyPair.Sign(nsclBytes, untrustedComment, trustedComment)
		if err != nil {
			return fmt.Errorf("bucket %q (%s) sign nscl: %w", bp.Config.Name, vb.VersionDir(), err)
		}

		// Step 5: Publish latest.json and latest.json.minisig. The manifest goes first because a
		// client that reads the new manifest before the signature arrives can retry, whereas a
		// signature that never arrives at all is a permanent break.
		nsclRelPath := vb.NSCLRelativePath(buildCtx.Namespace)
		minisigRelPath := nsclRelPath + ".minisig"

		if err := bp.Storage.PutObject(ctx, nsclRelPath, nsclBytes, "application/json; charset=utf-8"); err != nil {
			return fmt.Errorf("bucket %q (%s) put %s: %w", bp.Config.Name, vb.VersionDir(), nsclRelPath, err)
		}
		if err := putWithRetry(ctx, bp.Storage, minisigRelPath, minisigBytes, "text/plain; charset=utf-8"); err != nil {
			return fmt.Errorf("bucket %q (%s) put %s: %w", bp.Config.Name, vb.VersionDir(), minisigRelPath, err)
		}
		// Confirm the pair is readable before the watermark advances: a manifest without a
		// signature is exactly the state this provider must never record as published.
		ok, err := bp.Storage.Exists(ctx, minisigRelPath)
		if err != nil {
			return fmt.Errorf("bucket %q (%s) stat signature %s after upload: %w", bp.Config.Name, vb.VersionDir(), minisigRelPath, err)
		}
		if !ok {
			return fmt.Errorf("bucket %q (%s) signature %s is not readable after upload", bp.Config.Name, vb.VersionDir(), minisigRelPath)
		}
	}
	return nil
}

// putWithRetry retries a small metadata upload a few times; transient 5xx responses and dropped
// connections otherwise leave a manifest published without its signature.
func putWithRetry(ctx context.Context, storage TargetStorage, relPath string, data []byte, contentType string) error {
	backoff := []time.Duration{100 * time.Millisecond, 300 * time.Millisecond, 900 * time.Millisecond}
	var lastErr error
	for attempt := 0; attempt <= len(backoff); attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(backoff[attempt-1]):
			}
		}
		lastErr = storage.PutObject(ctx, relPath, data, contentType)
		if lastErr == nil {
			return nil
		}
	}
	return lastErr
}
