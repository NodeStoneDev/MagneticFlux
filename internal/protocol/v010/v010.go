package v010

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/NodeStoneDev/magneticflux/internal/norm"
	"github.com/NodeStoneDev/magneticflux/internal/protocol"
)

func init() {
	protocol.Register(&Builder{})
}

// Builder implements protocol.VersionBuilder for NCP v0.10.0 (`/v010`).
type Builder struct{}

func (b *Builder) VersionDir() string {
	return "v010"
}

func (b *Builder) FileType() string {
	return "nscl/v0.10"
}

func (b *Builder) NSCLRelativePath(namespace string) string {
	return fmt.Sprintf("v010/%s/latest.json", namespace)
}

// A torrent's key is not version-specific any more, so there is no TorrentRelativePath method:
// both v0.10 and v0.11 build it with protocol.TorrentObjectPath.

// NSCLDocument matches the NCP v0.10 manifest schema defined by
// docs/PROTOCOL_SPECIFICATION.md in NodeStoneDev/Compass (sections 2 and 4).
type NSCLDocument struct {
	FileType     string      `json:"filetype"`
	Namespace    string      `json:"namespace"`
	Revision     int64       `json:"revision"`
	GeneratedBy  string      `json:"generatedBy"`
	GenerateDate string      `json:"generateDate"`
	NSCI         NSCISection `json:"nsci"`
	Assets       AssetsBlock `json:"assets"`
}

type NSCISection struct {
	RawKV map[string]string `json:"raw_kv"`
}

type AssetsBlock struct {
	Torrents map[string]TorrentRecord `json:"torrents"`
}

type TorrentRecord struct {
	Delivery DeliveryBlock `json:"delivery"`
}

type DeliveryBlock struct {
	Integrated *IntegratedPayload `json:"integrated,omitempty"`
	URL        []string           `json:"url,omitempty"`
	Magnetic   string             `json:"magnetic,omitempty"`
}

type IntegratedPayload struct {
	Type    string `json:"type,omitempty"`
	Payload string `json:"payload"`
}

// SideObjects implements protocol.VersionBuilder. v0.10 keeps the entry map inline in
// `latest.json`, so there is nothing content-addressed to publish next to the manifest.
func (b *Builder) SideObjects(_ *protocol.BuildContext) ([]protocol.SideObject, error) {
	return nil, nil
}

func (b *Builder) BuildNSCL(ctx *protocol.BuildContext, bucketOpts protocol.BucketDeliveryOptions) ([]byte, error) {
	rawKV := make(map[string]string)
	torrents := make(map[string]TorrentRecord)

	// 1. Top-level standalone files (e.g. version_manifest_v2.json) -> raw_file integrated delivery
	for _, rf := range ctx.RawFiles {
		nsfid, err := norm.URLToNSFID(rf.NormalizedURL)
		if err != nil {
			return nil, fmt.Errorf("encode raw file nsfid %q: %w", rf.NormalizedURL, err)
		}
		hash := strings.ToLower(rf.SHA256Hex)
		rawKV[nsfid] = hash
		torrents[hash] = TorrentRecord{
			Delivery: DeliveryBlock{
				Integrated: &IntegratedPayload{
					Type:    "raw_file",
					Payload: base64.StdEncoding.EncodeToString(rf.Content),
				},
			},
		}
	}

	// 2. Major version full torrents (e.g. minecraft-1.21-full) -> bucket-specific delivery.url + delivery.magnetic
	for _, mt := range ctx.MajorTorrents {
		hash := strings.ToLower(mt.InfoHashV2)
		for _, entryURL := range mt.EntryURLs {
			nsfid, err := norm.URLToNSFID(entryURL)
			if err != nil {
				return nil, fmt.Errorf("encode entry url nsfid %q: %w", entryURL, err)
			}
			rawKV[nsfid] = hash
		}

		relTorrentPath := protocol.TorrentObjectPath(hash)
		// The object key inside the bucket carries the configured prefix, so the URL handed to
		// clients must carry it too; otherwise every prefix != "" deployment serves a 404 here
		// and clients silently fall back to direct HTTPS.
		torrentHTTPURL := protocol.ObjectURL(bucketOpts.PublicBaseURL, bucketOpts.ObjectPrefix, relTorrentPath)

		delivery := DeliveryBlock{
			URL:      []string{torrentHTTPURL},
			Magnetic: protocol.BuildMagnetURI(hash, mt.Name, bucketOpts.Trackers),
		}
		if bucketOpts.InlineTorrent && len(mt.TorrentBytes) > 0 {
			delivery.Integrated = &IntegratedPayload{
				Type:    "torrent",
				Payload: base64.StdEncoding.EncodeToString(mt.TorrentBytes),
			}
		}

		torrents[hash] = TorrentRecord{
			Delivery: delivery,
		}
	}

	doc := NSCLDocument{
		FileType:     b.FileType(),
		Namespace:    ctx.Namespace,
		Revision:     ctx.Revision,
		GeneratedBy:  ctx.GeneratedBy,
		GenerateDate: ctx.GenerateDate.UTC().Format(time.RFC3339),
		NSCI: NSCISection{
			RawKV: rawKV,
		},
		Assets: AssetsBlock{
			Torrents: torrents,
		},
	}

	// Encode without HTML escaping so that "&" stays a literal ampersand: the escaped \u0026 form
	// is equivalent JSON but no longer byte-identical to the examples in the specification, which
	// makes diffing a published manifest against the spec needlessly confusing.
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(doc); err != nil {
		return nil, fmt.Errorf("encode nscl: %w", err)
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}
