package v010

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/url"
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

func (b *Builder) TorrentRelativePath(namespace, infoHashV2 string) string {
	return fmt.Sprintf("v010/%s/torrents/%s.torrent", namespace, strings.ToLower(infoHashV2))
}

func (b *Builder) NSCLRelativePath(namespace string) string {
	return fmt.Sprintf("v010/%s/latest.json", namespace)
}

// NSCLDocument matches the exact JSON schema in PROTOCOL_SPECIFICATION.md Section 2 & 4.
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
	baseURL := strings.TrimRight(strings.TrimSpace(bucketOpts.PublicBaseURL), "/")
	for _, mt := range ctx.MajorTorrents {
		hash := strings.ToLower(mt.InfoHashV2)
		for _, entryURL := range mt.EntryURLs {
			nsfid, err := norm.URLToNSFID(entryURL)
			if err != nil {
				return nil, fmt.Errorf("encode entry url nsfid %q: %w", entryURL, err)
			}
			rawKV[nsfid] = hash
		}

		relTorrentPath := b.TorrentRelativePath(ctx.Namespace, hash)
		torrentHTTPURL := fmt.Sprintf("%s/%s", baseURL, relTorrentPath)

		delivery := DeliveryBlock{
			URL:      []string{torrentHTTPURL},
			Magnetic: buildMagnetURI(hash, mt.Name, bucketOpts.Trackers),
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

	return json.MarshalIndent(doc, "", "  ")
}

func buildMagnetURI(infoHashV2, displayName string, trackers []string) string {
	var sb strings.Builder
	sb.WriteString("magnet:?xt=urn:btmh:1220")
	sb.WriteString(strings.ToLower(infoHashV2))
	if displayName != "" {
		sb.WriteString("&dn=")
		sb.WriteString(url.QueryEscape(displayName))
	}
	for _, tr := range trackers {
		trimmed := strings.TrimSpace(tr)
		if trimmed != "" {
			sb.WriteString("&tr=")
			sb.WriteString(url.QueryEscape(trimmed))
		}
	}
	return sb.String()
}
