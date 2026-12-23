package v012

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"path"
	"strings"
	"time"

	"github.com/NodeStoneDev/magneticflux/internal/norm"
	"github.com/NodeStoneDev/magneticflux/internal/protocol"
)

func init() {
	protocol.Register(&Builder{})
}

// Builder implements protocol.VersionBuilder for NCP v0.12.0 (`/v012`).
//
// v0.12 keeps the externalised `nsci` entry index and the content-addressed delivery containers
// introduced by v0.11, and adds the top-level `web_seed_mirrors` mount table. Mirrors live only
// in the manifest: changing a mirror must never change a torrent's InfoHash. The signature file
// for this protocol version is revisioned (`latest.json.<revision>.minisig`, see publisher).
type Builder struct{}

func (b *Builder) VersionDir() string {
	return "v012"
}

func (b *Builder) FileType() string {
	return "nscl/v0.12"
}

func (b *Builder) NSCLRelativePath(namespace string) string {
	return fmt.Sprintf("v012/%s/latest.json", namespace)
}

// The objects this version points at are all content-addressed and therefore shared: the same
// torrent serves every namespace and every protocol version, and an index document is one object
// no matter which namespace produced it. Only latest.json and its signature are per-namespace.
// Their keys are built by protocol.TorrentObjectPath, protocol.NsciObjectPath and
// protocol.DirectFileObjectPath.

// NSCLDocument is the NCP v0.12 manifest (`latest.json`).
type NSCLDocument struct {
	FileType     string `json:"filetype"`
	Namespace    string `json:"namespace"`
	Revision     int64  `json:"revision"`
	GeneratedBy  string `json:"generatedBy"`
	GenerateDate string `json:"generateDate"`
	// WebSeedMirrors maps a file-tree host to its mirror mount records. It is optional and
	// deliberately outside the torrent, so a mirror change does not alter any InfoHash.
	WebSeedMirrors map[string][]protocol.WebSeedMirror `json:"web_seed_mirrors,omitempty"`
	// NSCI is the pointer `sha256:<hex>` to the entry index document, not the map itself.
	NSCI   string      `json:"nsci"`
	Assets AssetsBlock `json:"assets"`
}

// AssetsBlock holds the two delivery containers. A hash may appear in exactly one of them;
// a manifest that lists the same hash twice is invalid.
type AssetsBlock struct {
	Torrents   map[string]TorrentRecord `json:"torrents"`
	DirectFile map[string]TorrentRecord `json:"direct_file"`
}

type TorrentRecord struct {
	Delivery DeliveryBlock `json:"delivery"`
}

// DeliveryBlock is the bucket-specific way to obtain one target. `integrated` carries no `type`:
// the container it sits in decides whether the payload is a `.torrent` or a file body.
type DeliveryBlock struct {
	Integrated *IntegratedPayload `json:"integrated,omitempty"`
	URL        []string           `json:"url,omitempty"`
	Magnetic   string             `json:"magnetic,omitempty"`
}

type IntegratedPayload struct {
	Payload string `json:"payload"`
}

// EntryIndexDocument is the externalised `NSFID -> Hash` map (`nsci` document).
type EntryIndexDocument struct {
	RawKV map[string]string `json:"raw_kv"`
}

// SideObjects publishes every content-addressed object this protocol version needs: the entry
// index document plus one object per top-level standalone file.
//
// Both are named after the SHA-256 of their own bytes, which is also the key they are announced
// under in `assets.direct_file`, so a client can verify exactly what the manifest promised and the
// publisher can skip an upload that is already in the bucket.
func (b *Builder) SideObjects(ctx *protocol.BuildContext) ([]protocol.SideObject, error) {
	indexDoc, hash, err := BuildEntryIndexDocument(ctx)
	if err != nil {
		return nil, err
	}
	objects := make([]protocol.SideObject, 0, 1+len(ctx.RawFiles))
	objects = append(objects, protocol.SideObject{
		RelativePath: protocol.NsciObjectPath(hash),
		SHA256Hex:    hash,
		Content:      indexDoc,
		ContentType:  "application/json; charset=utf-8",
	})

	for _, rf := range ctx.RawFiles {
		fileHash := strings.ToLower(rf.SHA256Hex)
		if fileHash == hash {
			// The index document is itself a direct_file entry; a standalone file that happens to
			// have identical bytes would be the same object under the same key.
			continue
		}
		if len(rf.Content) == 0 {
			return nil, fmt.Errorf("raw file %q has no content to publish", rf.NormalizedURL)
		}
		objects = append(objects, protocol.SideObject{
			RelativePath: protocol.DirectFileObjectPath(fileHash),
			SHA256Hex:    fileHash,
			Content:      rf.Content,
			ContentType:  contentTypeForURL(rf.NormalizedURL),
		})
	}
	return objects, nil
}

// contentTypeForURL picks the media type an externalised standalone file is uploaded with. The
// object key deliberately carries no extension (the name is the hash), so the type has to come
// from the URL the file came from; a client hashes the bytes either way, but a bucket that serves
// `application/octet-stream` for everything makes the objects awkward to inspect by hand.
func contentTypeForURL(normalizedURL string) string {
	switch strings.ToLower(path.Ext(normalizedURL)) {
	case ".json":
		return "application/json; charset=utf-8"
	case ".txt", ".md":
		return "text/plain; charset=utf-8"
	default:
		return "application/octet-stream"
	}
}

// BuildEntryIndexDocument renders `{"raw_kv": {...}}` as compact JSON and returns it with its
// SHA-256, which is both its object name and the `nsci` pointer value.
//
// The document is serialised compactly on purpose: the hash is computed over these exact bytes,
// so the encoding is part of the protocol, and every client hashes what it downloaded rather than
// a re-serialisation of it.
func BuildEntryIndexDocument(ctx *protocol.BuildContext) ([]byte, string, error) {
	rawKV := make(map[string]string, len(ctx.RawFiles)+len(ctx.MajorTorrents))
	for _, rf := range ctx.RawFiles {
		nsfid, err := norm.URLToNSFID(rf.NormalizedURL)
		if err != nil {
			return nil, "", fmt.Errorf("encode raw file nsfid %q: %w", rf.NormalizedURL, err)
		}
		rawKV[nsfid] = strings.ToLower(rf.SHA256Hex)
	}
	for _, mt := range ctx.MajorTorrents {
		hash := strings.ToLower(mt.InfoHashV2)
		for _, entryURL := range mt.EntryURLs {
			nsfid, err := norm.URLToNSFID(entryURL)
			if err != nil {
				return nil, "", fmt.Errorf("encode entry url nsfid %q: %w", entryURL, err)
			}
			rawKV[nsfid] = hash
		}
	}

	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	// Compact, no indentation: the bytes are hashed, and a stable minimal encoding keeps the
	// object small and the hash reproducible.
	enc.SetEscapeHTML(false)
	if err := enc.Encode(EntryIndexDocument{RawKV: rawKV}); err != nil {
		return nil, "", fmt.Errorf("encode nsci document: %w", err)
	}
	doc := bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
	sum := sha256.Sum256(doc)
	return doc, hex.EncodeToString(sum[:]), nil
}

func (b *Builder) BuildNSCL(ctx *protocol.BuildContext, bucketOpts protocol.BucketDeliveryOptions) ([]byte, error) {
	if ctx.Revision < 0 {
		return nil, fmt.Errorf("revision must be a non-negative integer (got %d)", ctx.Revision)
	}
	mirrors, err := normalizeWebSeedMirrors(ctx.WebSeedMirrors)
	if err != nil {
		return nil, err
	}
	// The index document is rebuilt here rather than threaded through the caller: it is cheap,
	// and building it from the same BuildContext the side objects came from guarantees the
	// `nsci` pointer and the published object name can never drift apart.
	_, nsciHash, err := BuildEntryIndexDocument(ctx)
	if err != nil {
		return nil, err
	}

	torrents := make(map[string]TorrentRecord, len(ctx.MajorTorrents))
	directFiles := make(map[string]TorrentRecord, 1+len(ctx.RawFiles))

	// 1. Top-level standalone files (e.g. version_manifest_v2.json) -> assets.direct_file, delivered
	//    by URL to their content-addressed object rather than inlined. The spec allows either, but
	//    embedding a 30 KB Base64 blob in every manifest re-sends it on every revision and inflates
	//    a file that clients compare byte-for-byte; the object itself never changes, so its name
	//    never changes and it is cached once. A hash already claimed by a torrent must not be
	//    repeated here or the manifest is invalid.
	for _, rf := range ctx.RawFiles {
		hash := strings.ToLower(rf.SHA256Hex)
		if _, taken := torrents[hash]; taken {
			return nil, fmt.Errorf("hash %s appears in both assets.torrents and assets.direct_file", hash)
		}
		if _, taken := directFiles[hash]; taken {
			continue
		}
		fileRelPath := protocol.DirectFileObjectPath(hash)
		directFiles[hash] = TorrentRecord{
			Delivery: DeliveryBlock{
				URL: []string{protocol.ObjectURL(bucketOpts.PublicBaseURL, bucketOpts.ObjectPrefix, fileRelPath)},
			},
		}
	}

	// 2. Major-version full torrents (e.g. minecraft-1.21-full) -> assets.torrents, with this
	//    bucket's own delivery.url and delivery.magnetic.
	for _, mt := range ctx.MajorTorrents {
		hash := strings.ToLower(mt.InfoHashV2)
		if _, taken := directFiles[hash]; taken {
			return nil, fmt.Errorf("hash %s appears in both assets.torrents and assets.direct_file", hash)
		}
		relTorrentPath := protocol.TorrentObjectPath(hash)
		delivery := DeliveryBlock{
			URL:      []string{protocol.ObjectURL(bucketOpts.PublicBaseURL, bucketOpts.ObjectPrefix, relTorrentPath)},
			Magnetic: protocol.BuildMagnetURI(hash, mt.Name, bucketOpts.Trackers),
		}
		if bucketOpts.InlineTorrent && len(mt.TorrentBytes) > 0 {
			delivery.Integrated = &IntegratedPayload{Payload: base64.StdEncoding.EncodeToString(mt.TorrentBytes)}
		}
		torrents[hash] = TorrentRecord{Delivery: delivery}
	}

	// 3. The entry index document is itself a direct_file entry: same bucket-relative object, so
	//    a client that follows the `nsci` pointer lands on the bytes whose SHA-256 is the key.
	nsciRelPath := protocol.NsciObjectPath(nsciHash)
	if _, taken := torrents[nsciHash]; taken {
		return nil, fmt.Errorf("nsci document hash %s collides with a torrent infohash", nsciHash)
	}
	directFiles[nsciHash] = TorrentRecord{
		Delivery: DeliveryBlock{
			URL: []string{protocol.ObjectURL(bucketOpts.PublicBaseURL, bucketOpts.ObjectPrefix, nsciRelPath)},
		},
	}

	doc := NSCLDocument{
		FileType:       b.FileType(),
		Namespace:      ctx.Namespace,
		Revision:       ctx.Revision,
		GeneratedBy:    ctx.GeneratedBy,
		GenerateDate:   ctx.GenerateDate.UTC().Format(time.RFC3339),
		WebSeedMirrors: mirrors,
		NSCI:           "sha256:" + nsciHash,
		Assets: AssetsBlock{
			Torrents:   torrents,
			DirectFile: directFiles,
		},
	}

	// Encode without HTML escaping so "&" stays a literal ampersand in magnet links: the escaped
	// \u0026 form is equivalent JSON but no longer byte-comparable with the spec examples.
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(doc); err != nil {
		return nil, fmt.Errorf("encode nscl: %w", err)
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

// RawKVFromDocument decodes an entry index document. Exported for tests and verification tools.
func RawKVFromDocument(doc []byte) (map[string]string, error) {
	var parsed EntryIndexDocument
	if err := json.Unmarshal(doc, &parsed); err != nil {
		return nil, fmt.Errorf("decode nsci document: %w", err)
	}
	return parsed.RawKV, nil
}
