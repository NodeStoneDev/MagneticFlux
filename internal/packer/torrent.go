package packer

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"time"
)

// maxPathDepth bounds the bencode nesting depth a file tree can produce. Encoding is recursive
// (see writeBencode), so a pathologically deep path is a stack overflow, not a bad torrent.
const maxPathDepth = 64

// PolicyNCPPackV1 is the deterministic packaging policy identifier defined by NCP v0.12.
// An empty Policy string keeps the historical, non-deterministic packer behaviour used by
// v0.10/v0.11 deployments.
const PolicyNCPPackV1 = "ncp-pack-policy/1"

const deterministicTracker = "https://tracker.nodest.one/announce"

// isFileNode reports whether a file tree node is a BEP-52 file node, i.e. it carries the empty
// string key pointing at {"length": ...}. Such a node must never also hold child keys.
func isFileNode(node map[string]any) bool {
	_, ok := node[""]
	return ok
}

// validatePathSegment rejects segments that would either corrupt the tree or escape the cache
// directory. norm.NormalizeURL already enforces this for downloaded files, but BuildTorrent is a
// public entry point and must not depend on its caller having done so.
func validatePathSegment(seg string) error {
	switch {
	case seg == "":
		return fmt.Errorf("empty path segment")
	case seg == "." || seg == "..":
		return fmt.Errorf("path segment %q is a dot segment", seg)
	case strings.ContainsAny(seg, "/\\\x00"):
		return fmt.Errorf("path segment %q contains a path separator or NUL byte", seg)
	case len(seg) > 255:
		return fmt.Errorf("path segment of %d bytes exceeds the 255 byte limit", len(seg))
	}
	return nil
}

// validatePieceLayers enforces the BEP-52 shape of a piece layers value: one 32 byte hash per
// piece, where the piece count is ceil(length / pieceLength). A mismatch is not cosmetic —
// libtorrent and anacrolix both reject the torrent, so a truncated layer list would be published
// and then refused by every client.
func validatePieceLayers(segments []string, length int64, pieceLength int, layers []byte) error {
	if pieceLength <= 0 {
		return fmt.Errorf("invalid piece length %d", pieceLength)
	}
	pieces := (length + int64(pieceLength) - 1) / int64(pieceLength)
	want := int(pieces) * 32
	if len(layers) != want {
		return fmt.Errorf("file %v: piece layers is %d bytes, want %d (%d pieces of %d bytes at piece length %d)",
			segments, len(layers), want, pieces, length, pieceLength)
	}
	return nil
}

// FileEntry represents a single file to be placed into a BitTorrent v2 torrent's `info["file tree"]`.
type FileEntry struct {
	// Segments is the unescaped path hierarchy starting with normalized host[:port],
	// e.g. ["piston-meta.mojang.com", "v1", "packages", "17c54eb...", "1.21.4.json"]
	Segments []string
	Merkle   FileMerkleResult
}

// TorrentOptions holds parameters for constructing an NCP BitTorrent v2 `.torrent` file.
type TorrentOptions struct {
	Name         string              // e.g. "minecraft-1.21-full"
	PieceLength  int                 // power of 2 >= 16384, e.g. 16384 or 262144
	Policy       string              // empty for legacy bytes, or PolicyNCPPackV1 for deterministic v0.12 bytes
	CreatedBy    string              // default "NodeStone Packer v2"
	CreationDate int64               // unix timestamp
	NSSchemes    []string            // e.g. ["https://"]
	NSMirrors    map[string][]string // host -> mirror prefixes
	Trackers     []string            // optional announce / announce-list URLs
	WebSeedURLs  []string            // optional top-level url-list
	Files        []FileEntry
}

// BuiltTorrent contains the serialized `.torrent` bytes and its 64-hex InfoHash v2.
type BuiltTorrent struct {
	Name         string
	InfoHashV2   string
	TorrentBytes []byte
}

// BuildTorrent constructs a BitTorrent v2 (BEP-52) `.torrent` file conforming to NCP specification.
func BuildTorrent(opts TorrentOptions) (*BuiltTorrent, error) {
	if opts.Name == "" {
		return nil, fmt.Errorf("torrent name cannot be empty")
	}
	if strings.ContainsAny(opts.Name, "/\\\x00") {
		return nil, fmt.Errorf("torrent name %q must not contain a path separator or NUL byte", opts.Name)
	}
	if opts.PieceLength < BlockSize || (opts.PieceLength&(opts.PieceLength-1)) != 0 {
		return nil, fmt.Errorf("invalid piece length %d", opts.PieceLength)
	}
	if len(opts.Files) == 0 {
		return nil, fmt.Errorf("cannot build torrent %q with zero files", opts.Name)
	}
	deterministic := opts.Policy == PolicyNCPPackV1
	if opts.Policy != "" && !deterministic {
		return nil, fmt.Errorf("unsupported pack policy %q (supported: %q)", opts.Policy, PolicyNCPPackV1)
	}
	if deterministic {
		// Everything deployment-specific is pinned or omitted by the policy; changing any of
		// these inputs must not move the InfoHash or the torrent bytes.
		opts.CreatedBy = "NodeStone Packer"
		opts.CreationDate = 0
		opts.NSMirrors = nil
		opts.Trackers = []string{deterministicTracker}
		opts.WebSeedURLs = nil
		if len(opts.NSSchemes) == 0 {
			opts.NSSchemes = []string{"https://"}
		}
	} else {
		if opts.CreatedBy == "" {
			opts.CreatedBy = "NodeStone Packer v2"
		}
		if opts.CreationDate == 0 {
			opts.CreationDate = time.Now().UTC().Unix()
		}
		if len(opts.NSSchemes) == 0 {
			opts.NSSchemes = []string{"https://"}
		}
	}

	fileTree := make(map[string]any)
	pieceLayers := make(map[string][]byte)

	for _, f := range opts.Files {
		if len(f.Segments) < 2 {
			return nil, fmt.Errorf("file segments must include at least host and filename: %v", f.Segments)
		}
		if len(f.Segments) > maxPathDepth {
			return nil, fmt.Errorf("file %v nests %d levels deep, the limit is %d", f.Segments, len(f.Segments), maxPathDepth)
		}
		if f.Merkle.Length < 0 {
			return nil, fmt.Errorf("file %v has negative length %d", f.Segments, f.Merkle.Length)
		}
		for _, seg := range f.Segments {
			if err := validatePathSegment(seg); err != nil {
				return nil, fmt.Errorf("file %v: %w", f.Segments, err)
			}
		}
		if deterministic && f.Segments[0] != strings.ToLower(f.Segments[0]) {
			// The first-level directory is the official host and is required to be lowercase:
			// lowercase is part of the deterministic key, not a display detail.
			return nil, fmt.Errorf("file %v: first-level host directory %q must be lowercase", f.Segments, f.Segments[0])
		}

		cur := fileTree
		for i := 0; i < len(f.Segments)-1; i++ {
			seg := f.Segments[i]
			next, exists := cur[seg]
			if !exists {
				child := make(map[string]any)
				cur[seg] = child
				cur = child
				continue
			}
			childMap, ok := next.(map[string]any)
			if !ok || isFileNode(childMap) {
				// Either the existing node is a plain leaf dictionary or a file node that we would
				// extend into a directory, which produces a node that is both a file and a
				// directory. libtorrent rejects that outright ("directory has file properties"),
				// so refuse to build it.
				return nil, fmt.Errorf("path conflict: %q is already a file, cannot also be a directory for %v", strings.Join(f.Segments[:i+1], "/"), f.Segments)
			}
			cur = childMap
		}

		fileName := f.Segments[len(f.Segments)-1]
		if existing, ok := cur[fileName]; ok {
			if existingMap, isMap := existing.(map[string]any); isMap && !isFileNode(existingMap) {
				// A directory already occupies this name. Overwriting it would silently drop every
				// file below it: the torrent stays structurally valid, the infohash is computed over
				// the truncated tree, and clients simply never see those files.
				return nil, fmt.Errorf("path conflict: %q is already a directory, cannot also be a file (%v)", strings.Join(f.Segments, "/"), f.Segments)
			}
			return nil, fmt.Errorf("duplicate file path %q", strings.Join(f.Segments, "/"))
		}

		leafMeta := map[string]any{
			"length": f.Merkle.Length,
		}
		if f.Merkle.Length > 0 {
			if len(f.Merkle.PiecesRoot) != 32 {
				return nil, fmt.Errorf("file %v has invalid pieces root length %d", f.Segments, len(f.Merkle.PiecesRoot))
			}
			leafMeta["pieces root"] = f.Merkle.PiecesRoot
			if f.Merkle.Length > int64(opts.PieceLength) {
				if err := validatePieceLayers(f.Segments, f.Merkle.Length, opts.PieceLength, f.Merkle.PieceLayers); err != nil {
					return nil, err
				}
				pieceLayers[string(f.Merkle.PiecesRoot)] = f.Merkle.PieceLayers
			} else if len(f.Merkle.PieceLayers) > 0 {
				return nil, fmt.Errorf("file %v has length %d <= piece length %d but %d bytes of piece layers: BEP-52 omits piece layers for single-piece files",
					f.Segments, f.Merkle.Length, opts.PieceLength, len(f.Merkle.PieceLayers))
			}
		} else if len(f.Merkle.PiecesRoot) != 0 || len(f.Merkle.PieceLayers) != 0 {
			return nil, fmt.Errorf("file %v has zero length but carries pieces root / piece layers", f.Segments)
		}

		// BEP-52 file node is a dictionary containing the empty string key "" -> {"length": ..., "pieces root": ...}
		cur[fileName] = map[string]any{
			"": leafMeta,
		}
	}

	infoDict := map[string]any{
		"file tree":    fileTree,
		"meta version": 2,
		"name":         opts.Name,
		"ns-schemes":   opts.NSSchemes,
		"piece length": opts.PieceLength,
	}
	if !deterministic && len(opts.NSMirrors) > 0 {
		infoDict["ns-mirrors"] = opts.NSMirrors
	}

	// Compute InfoHash v2 = SHA-256(Bencode(info))
	infoBencoded, err := EncodeBencode(infoDict)
	if err != nil {
		return nil, fmt.Errorf("bencode info dict: %w", err)
	}
	infoHashSum := sha256.Sum256(infoBencoded)
	infoHashHex := hex.EncodeToString(infoHashSum[:])

	topDict := map[string]any{
		"created by":   opts.CreatedBy,
		"info":         infoDict,
		"piece layers": pieceLayers, // Always included even if empty (`12:piece layersde`) per NCP Packer spec
	}
	if !deterministic {
		topDict["creation date"] = opts.CreationDate
	}

	if deterministic {
		topDict["announce"] = deterministicTracker
		topDict["announce-list"] = [][]string{{deterministicTracker}}
	} else if len(opts.Trackers) > 0 {
		topDict["announce"] = opts.Trackers[0]
		announceList := make([][]string, 0, len(opts.Trackers))
		for _, tr := range opts.Trackers {
			if tr != "" {
				announceList = append(announceList, []string{tr})
			}
		}
		if len(announceList) > 0 {
			topDict["announce-list"] = announceList
		}
	}

	if len(opts.WebSeedURLs) > 0 {
		topDict["url-list"] = opts.WebSeedURLs
	}

	torrentBytes, err := EncodeBencode(topDict)
	if err != nil {
		return nil, fmt.Errorf("bencode top dict: %w", err)
	}

	return &BuiltTorrent{
		Name:         opts.Name,
		InfoHashV2:   infoHashHex,
		TorrentBytes: torrentBytes,
	}, nil
}
