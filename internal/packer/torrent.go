package packer

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"time"
)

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
	if opts.PieceLength < BlockSize || (opts.PieceLength&(opts.PieceLength-1)) != 0 {
		return nil, fmt.Errorf("invalid piece length %d", opts.PieceLength)
	}
	if len(opts.Files) == 0 {
		return nil, fmt.Errorf("cannot build torrent %q with zero files", opts.Name)
	}
	if opts.CreatedBy == "" {
		opts.CreatedBy = "NodeStone Packer v2"
	}
	if opts.CreationDate == 0 {
		opts.CreationDate = time.Now().UTC().Unix()
	}
	if len(opts.NSSchemes) == 0 {
		opts.NSSchemes = []string{"https://"}
	}

	fileTree := make(map[string]any)
	pieceLayers := make(map[string][]byte)

	for _, f := range opts.Files {
		if len(f.Segments) < 2 {
			return nil, fmt.Errorf("file segments must include at least host and filename: %v", f.Segments)
		}
		cur := fileTree
		for i := 0; i < len(f.Segments)-1; i++ {
			seg := f.Segments[i]
			if seg == "" {
				return nil, fmt.Errorf("empty path segment in %v", f.Segments)
			}
			next, exists := cur[seg]
			if !exists {
				child := make(map[string]any)
				cur[seg] = child
				cur = child
			} else {
				childMap, ok := next.(map[string]any)
				if !ok {
					return nil, fmt.Errorf("path conflict at segment %q in %v", seg, f.Segments)
				}
				cur = childMap
			}
		}

		fileName := f.Segments[len(f.Segments)-1]
		leafMeta := map[string]any{
			"length": f.Merkle.Length,
		}
		if f.Merkle.Length > 0 {
			if len(f.Merkle.PiecesRoot) != 32 {
				return nil, fmt.Errorf("file %v has invalid pieces root length %d", f.Segments, len(f.Merkle.PiecesRoot))
			}
			leafMeta["pieces root"] = f.Merkle.PiecesRoot
			if f.Merkle.Length > int64(opts.PieceLength) {
				if len(f.Merkle.PieceLayers) == 0 {
					return nil, fmt.Errorf("file %v length %d > pieceLength %d but piece layers is empty", f.Segments, f.Merkle.Length, opts.PieceLength)
				}
				pieceLayers[string(f.Merkle.PiecesRoot)] = f.Merkle.PieceLayers
			}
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
	if len(opts.NSMirrors) > 0 {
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
		"created by":    opts.CreatedBy,
		"creation date": opts.CreationDate,
		"info":          infoDict,
		"piece layers":  pieceLayers, // Always included even if empty (`12:piece layersde`) per NCP Packer spec
	}

	if len(opts.Trackers) > 0 {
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
