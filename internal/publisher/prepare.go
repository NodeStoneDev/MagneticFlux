package publisher

import (
	"context"
	"fmt"

	"github.com/NodeStoneDev/magneticflux/internal/protocol"
)

// ManifestArtifact is one rendered but unsigned latest.json for a (bucket, protocol) pair.
// In control-plane mode the Worker signs these exact bytes and publishes the manifest and its
// signature; the provider never writes the pointers itself.
type ManifestArtifact struct {
	BucketName          string
	Protocol            string
	FileType            string
	NsclRelativePath    string
	MinisigRelativePath string
	Content             []byte
	ContentType         string
	UntrustedComment    string
	TrustedComment      string
}

func bucketDeliveryOptions(bp *BucketPublisher, defaultTrackers []string) protocol.BucketDeliveryOptions {
	trackers := defaultTrackers
	if len(bp.Config.Trackers) > 0 {
		trackers = bp.Config.Trackers
	}
	return protocol.BucketDeliveryOptions{
		BucketName:    bp.Config.Name,
		PublicBaseURL: bp.Config.PublicBaseURL,
		ObjectPrefix:  bp.Config.Prefix,
		Trackers:      trackers,
		InlineTorrent: bp.Config.InlineTorrent,
	}
}

func untrustedCommentFor(buildCtx *protocol.BuildContext, bucketName string, vb protocol.VersionBuilder) string {
	return fmt.Sprintf("signature from %s for bucket %s (%s)", buildCtx.GeneratedBy, bucketName, vb.FileType())
}

func trustedCommentFor(buildCtx *protocol.BuildContext, bucketName string, vb protocol.VersionBuilder) string {
	date := buildCtx.GenerateDate.UTC().Format("2006-01-02T15:04:05Z")
	if vb.VersionDir() == "v012" {
		// v0.12 pins the recommended form: the namespace, revision and generation date are all
		// part of the signed trusted comment, and nothing deployment-specific leaks into it.
		return fmt.Sprintf(
			"namespace:%s revision:%d date:%s",
			buildCtx.Namespace,
			buildCtx.Revision,
			date,
		)
	}
	return fmt.Sprintf(
		"namespace:%s revision:%d date:%s protocol:%s bucket:%s",
		buildCtx.Namespace,
		buildCtx.Revision,
		date,
		vb.VersionDir(),
		bucketName,
	)
}

// MinisigPath returns the detached signature path for a manifest. v0.12 (draft) uses an
// immutable revisioned filename; /v011 and older keep the historical latest.json.minisig.
func MinisigPath(nsclRelPath, protocolVersion string, revision int64) string {
	if protocolVersion == "v012" {
		return fmt.Sprintf("%s.%d.minisig", nsclRelPath, revision)
	}
	return nsclRelPath + ".minisig"
}

// UploadImmutableObjects uploads everything a new manifest may point at, without touching
// pointer objects: all active .torrent files and each protocol's content-addressed side objects.
// It is shared by legacy publishing and control-plane mode (where only the final latest.json and
// .minisig writes belong to the Worker).
func UploadImmutableObjects(
	ctx context.Context,
	buildCtx *protocol.BuildContext,
	builders []protocol.VersionBuilder,
	buckets []*BucketPublisher,
) error {
	for _, bp := range buckets {
		if err := uploadTorrentObjects(ctx, buildCtx, bp); err != nil {
			return err
		}
		for _, vb := range builders {
			if err := uploadSideObjects(ctx, buildCtx, vb, bp); err != nil {
				return err
			}
		}
	}
	return nil
}

func uploadTorrentObjects(ctx context.Context, buildCtx *protocol.BuildContext, bp *BucketPublisher) error {
	for _, mt := range buildCtx.MajorTorrents {
		relTorrentPath := protocol.TorrentObjectPath(mt.InfoHashV2)
		if err := bp.Storage.PutObject(ctx, relTorrentPath, mt.TorrentBytes, "application/x-bittorrent"); err != nil {
			return fmt.Errorf("bucket %q put torrent %s: %w", bp.Config.Name, relTorrentPath, err)
		}
	}
	return nil
}

func uploadSideObjects(ctx context.Context, buildCtx *protocol.BuildContext, vb protocol.VersionBuilder, bp *BucketPublisher) error {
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
	return nil
}

// BuildManifests renders every (bucket, protocol) latest.json for a control-plane signing round.
// No object is uploaded and no signature is produced here.
func BuildManifests(
	buildCtx *protocol.BuildContext,
	builders []protocol.VersionBuilder,
	buckets []*BucketPublisher,
	defaultTrackers []string,
) ([]ManifestArtifact, error) {
	var out []ManifestArtifact
	for _, bp := range buckets {
		opts := bucketDeliveryOptions(bp, defaultTrackers)
		for _, vb := range builders {
			content, err := vb.BuildNSCL(buildCtx, opts)
			if err != nil {
				return nil, fmt.Errorf("bucket %q (%s) build nscl: %w", bp.Config.Name, vb.VersionDir(), err)
			}
			nsclPath := vb.NSCLRelativePath(buildCtx.Namespace)
			out = append(out, ManifestArtifact{
				BucketName:          bp.Config.Name,
				Protocol:            vb.VersionDir(),
				FileType:            vb.FileType(),
				NsclRelativePath:    nsclPath,
				MinisigRelativePath: MinisigPath(nsclPath, vb.VersionDir(), buildCtx.Revision),
				Content:             content,
				ContentType:         "application/json; charset=utf-8",
				UntrustedComment:    untrustedCommentFor(buildCtx, bp.Config.Name, vb),
				TrustedComment:      trustedCommentFor(buildCtx, bp.Config.Name, vb),
			})
		}
	}
	return out, nil
}
