package publisher

import (
	"context"
	"fmt"
	"strings"

	"github.com/NodeStoneDev/magneticflux/internal/config"
	"github.com/NodeStoneDev/magneticflux/internal/protocol"
	"github.com/NodeStoneDev/magneticflux/internal/signer"
)

// TargetStorage abstracts the underlying bucket storage driver (Local directory or S3-compatible bucket).
type TargetStorage interface {
	Name() string
	PutObject(ctx context.Context, relPath string, data []byte, contentType string) error
	Exists(ctx context.Context, relPath string) (bool, error)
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

// PublishAll publishes the build context across all enabled protocol versions (e.g. /v010)
// and all enabled buckets.
//
// Crucial NCP requirement:
//  1. Each bucket has its own `PublicBaseURL` (and optional custom trackers / inline settings),
//     so `latest.json` is rendered uniquely per (bucket, protocolVersion).
//  2. Each bucket's unique `latest.json` is signed independently with Minisign (`latest.json.minisig`).
//  3. Within each bucket, `.torrent` files are written/uploaded BEFORE `latest.json` and `latest.json.minisig`
//     so clients never encounter a 404 when fetching a newly announced torrent.
func PublishAll(
	ctx context.Context,
	buildCtx *protocol.BuildContext,
	builders []protocol.VersionBuilder,
	buckets []*BucketPublisher,
	defaultTrackers []string,
	keyPair *signer.KeyPair,
) error {
	for _, bp := range buckets {
		trackers := defaultTrackers
		if len(bp.Config.Trackers) > 0 {
			trackers = bp.Config.Trackers
		}

		bucketOpts := protocol.BucketDeliveryOptions{
			BucketName:    bp.Config.Name,
			PublicBaseURL: bp.Config.PublicBaseURL,
			Trackers:      trackers,
			InlineTorrent: bp.Config.InlineTorrent,
		}

		for _, vb := range builders {
			// Step 1: Upload / write all active .torrent files to `/<version>/<namespace>/torrents/<hash>.torrent`
			for _, mt := range buildCtx.MajorTorrents {
				relTorrentPath := vb.TorrentRelativePath(buildCtx.Namespace, mt.InfoHashV2)
				exists, err := bp.Storage.Exists(ctx, relTorrentPath)
				if err == nil && exists {
					continue
				}
				if err := bp.Storage.PutObject(ctx, relTorrentPath, mt.TorrentBytes, "application/x-bittorrent"); err != nil {
					return fmt.Errorf("bucket %q (%s) put torrent %s: %w", bp.Config.Name, vb.VersionDir(), relTorrentPath, err)
				}
			}

			// Step 2: Render bucket-specific latest.json for this protocol version
			nsclBytes, err := vb.BuildNSCL(buildCtx, bucketOpts)
			if err != nil {
				return fmt.Errorf("bucket %q (%s) build nscl: %w", bp.Config.Name, vb.VersionDir(), err)
			}

			// Step 3: Sign this bucket's specific latest.json with Minisign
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

			// Step 4: Publish latest.json and latest.json.minisig
			nsclRelPath := vb.NSCLRelativePath(buildCtx.Namespace)
			minisigRelPath := nsclRelPath + ".minisig"

			if err := bp.Storage.PutObject(ctx, nsclRelPath, nsclBytes, "application/json; charset=utf-8"); err != nil {
				return fmt.Errorf("bucket %q (%s) put %s: %w", bp.Config.Name, vb.VersionDir(), nsclRelPath, err)
			}
			if err := bp.Storage.PutObject(ctx, minisigRelPath, minisigBytes, "text/plain; charset=utf-8"); err != nil {
				return fmt.Errorf("bucket %q (%s) put %s: %w", bp.Config.Name, vb.VersionDir(), minisigRelPath, err)
			}
		}
	}
	return nil
}
