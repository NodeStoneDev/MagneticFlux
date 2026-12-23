package packer

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strconv"
)

// VerifiedTorrent is the result of checking a `.torrent` file with VerifyTorrent.
type VerifiedTorrent struct {
	InfoHashV2    string
	Name          string
	FileCount     int
	PieceLayerCnt int
}

// InfoHashFromTorrent decodes a `.torrent` file and returns the v2 InfoHash computed over its
// canonical `info` dictionary. It does not validate the delivery metadata; use VerifyTorrent for
// that.
func InfoHashFromTorrent(torrentBytes []byte) (string, error) {
	v, err := decodeBencodeValue(torrentBytes)
	if err != nil {
		return "", fmt.Errorf("decode torrent: %w", err)
	}
	top, ok := v.(map[string]any)
	if !ok {
		return "", fmt.Errorf("torrent top level is not a dictionary")
	}
	info, ok := top["info"].(map[string]any)
	if !ok {
		return "", fmt.Errorf("torrent has no info dictionary")
	}
	infoBytes, err := EncodeBencode(info)
	if err != nil {
		return "", fmt.Errorf("re-encode info: %w", err)
	}
	sum := sha256.Sum256(infoBytes)
	return hex.EncodeToString(sum[:]), nil
}

// VerifyTorrent implements the `--verify` check from DETERMINISTIC_PACKAGING.md: it decodes the
// torrent strictly, rebuilds the canonical `info` bytes, recomputes the InfoHash, and checks that
// `piece layers` covers every file larger than the piece length with exactly one 32-byte hash per
// piece. It cannot re-hash the original file content because a `.torrent` file does not contain it.
func VerifyTorrent(torrentBytes []byte) (*VerifiedTorrent, error) {
	infoHash, err := InfoHashFromTorrent(torrentBytes)
	if err != nil {
		return nil, err
	}
	v, err := decodeBencodeValue(torrentBytes)
	if err != nil {
		return nil, fmt.Errorf("decode torrent: %w", err)
	}
	top := v.(map[string]any)
	info := top["info"].(map[string]any)

	if meta, ok := info["meta version"].(int64); !ok || meta != 2 {
		return nil, fmt.Errorf("info[meta version] must be integer 2")
	}
	name, ok := info["name"].(string)
	if !ok || name == "" {
		return nil, fmt.Errorf("info[name] must be a non-empty string")
	}
	pieceLength64, ok := info["piece length"].(int64)
	if !ok || pieceLength64 < BlockSize || pieceLength64&(pieceLength64-1) != 0 {
		return nil, fmt.Errorf("info[piece length] must be a power of two >= %d", BlockSize)
	}
	pieceLength := int(pieceLength64)

	tree, ok := info["file tree"].(map[string]any)
	if !ok || len(tree) == 0 {
		return nil, fmt.Errorf("info[file tree] must be a non-empty dictionary")
	}
	pieceLayersVal, present := top["piece layers"]
	if !present {
		return nil, fmt.Errorf("torrent has no piece layers dictionary")
	}
	pieceLayers, ok := pieceLayersVal.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("piece layers is not a dictionary")
	}

	required := make(map[string][]string) // pieces root -> path(s) needing layers
	fileCount := 0
	var walkTree func(node map[string]any, path []string) error
	walkTree = func(node map[string]any, path []string) error {
		if leaf, isLeaf := node[""]; isLeaf {
			if len(node) != 1 {
				return fmt.Errorf("file node %v mixes a file leaf with child entries", path)
			}
			meta, ok := leaf.(map[string]any)
			if !ok {
				return fmt.Errorf("file node %v has a non-dictionary leaf", path)
			}
			length, ok := meta["length"].(int64)
			if !ok || length < 0 {
				return fmt.Errorf("file %v has an invalid length", path)
			}
			fileCount++
			if length == 0 {
				if _, hasRoot := meta["pieces root"]; hasRoot {
					return fmt.Errorf("empty file %v must not carry a pieces root", path)
				}
				return nil
			}
			root, ok := meta["pieces root"].(string)
			if !ok || len(root) != 32 {
				return fmt.Errorf("file %v must carry a 32-byte pieces root", path)
			}
			if length > int64(pieceLength) {
				required[root] = path
			}
			return nil
		}
		for key, child := range node {
			if key == "" {
				return fmt.Errorf("directory %v contains an empty key", path)
			}
			childMap, ok := child.(map[string]any)
			if !ok {
				return fmt.Errorf("directory %v entry %q is not a dictionary", path, key)
			}
			if err := walkTree(childMap, append(path, key)); err != nil {
				return err
			}
		}
		return nil
	}
	if err := walkTree(tree, nil); err != nil {
		return nil, err
	}

	// Every file larger than one piece must have a piece layer, with exactly ceil(length/piece)
	// hashes. Entries for files that do not need layers are at best dead weight and at worst a
	// sign that the dictionary was copied from another torrent, so reject them.
	for root, path := range required {
		if _, ok := pieceLayers[root]; !ok {
			return nil, fmt.Errorf("file %v is larger than the piece length but has no piece layers entry", path)
		}
	}
	for root := range pieceLayers {
		if _, ok := required[root]; !ok {
			return nil, fmt.Errorf("piece layers contains an entry for an unknown or single-piece file (root %x)", []byte(root))
		}
	}
	if err := validatePieceLayerMap(tree, pieceLength, pieceLayers); err != nil {
		return nil, err
	}

	return &VerifiedTorrent{
		InfoHashV2:    infoHash,
		Name:          name,
		FileCount:     fileCount,
		PieceLayerCnt: len(pieceLayers),
	}, nil
}

// validatePieceLayerMap checks each listed layer against the file it belongs to. The tree walk
// above ensured keys exist; this pass verifies the byte length and that the referenced file is
// actually larger than the piece length.
func validatePieceLayerMap(tree map[string]any, pieceLength int, layers map[string]any) error {
	var check func(node map[string]any, path []string) error
	check = func(node map[string]any, path []string) error {
		if leaf, isLeaf := node[""].(map[string]any); isLeaf {
			length, _ := leaf["length"].(int64)
			root, _ := leaf["pieces root"].(string)
			if length > int64(pieceLength) {
				raw, ok := layers[root].(string)
				if !ok {
					return fmt.Errorf("file %v piece layers entry is not a byte string", path)
				}
				if err := validatePieceLayers(path, length, pieceLength, []byte(raw)); err != nil {
					return err
				}
			}
			return nil
		}
		for key, child := range node {
			if childMap, ok := child.(map[string]any); ok {
				if err := check(childMap, append(path, key)); err != nil {
					return err
				}
			}
		}
		return nil
	}
	return check(tree, nil)
}

// decodeBencodeValue parses strict canonical Bencode into Go values: int64, string, []any and
// map[string]any. Dictionary keys must be strictly increasing by raw bytes, integers must be in
// shortest form, and trailing bytes are rejected.
func decodeBencodeValue(data []byte) (any, error) {
	p := &bencodeParser{data: data}
	v, err := p.value(0)
	if err != nil {
		return nil, err
	}
	if p.pos != len(data) {
		return nil, fmt.Errorf("trailing data at byte %d", p.pos)
	}
	return v, nil
}

type bencodeParser struct {
	data []byte
	pos  int
}

func (p *bencodeParser) value(depth int) (any, error) {
	if depth > maxBencodeDepth {
		return nil, fmt.Errorf("nesting depth exceeds %d", maxBencodeDepth)
	}
	if p.pos >= len(p.data) {
		return nil, fmt.Errorf("unexpected end of data")
	}
	switch c := p.data[p.pos]; {
	case c == 'i':
		return p.integer()
	case c == 'l':
		return p.list(depth)
	case c == 'd':
		return p.dict(depth)
	case c >= '0' && c <= '9':
		return p.str()
	default:
		return nil, fmt.Errorf("invalid token %q at byte %d", c, p.pos)
	}
}

func (p *bencodeParser) integer() (int64, error) {
	start := p.pos
	p.pos++ // 'i'
	end := -1
	for i := p.pos; i < len(p.data); i++ {
		if p.data[i] == 'e' {
			end = i
			break
		}
	}
	if end < 0 {
		return 0, fmt.Errorf("unterminated integer at byte %d", start)
	}
	raw := string(p.data[p.pos:end])
	if raw == "" || raw == "-" || raw == "-0" || (len(raw) > 1 && raw[0] == '0') || (len(raw) > 2 && raw[0] == '-' && raw[1] == '0') {
		return 0, fmt.Errorf("non-canonical integer %q at byte %d", raw, start)
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] == '-' && i == 0 {
			continue
		}
		if raw[i] < '0' || raw[i] > '9' {
			return 0, fmt.Errorf("non-canonical integer %q at byte %d", raw, start)
		}
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("integer %q out of range at byte %d", raw, start)
	}
	p.pos = end + 1
	return n, nil
}

func (p *bencodeParser) str() (string, error) {
	start := p.pos
	colon := -1
	for i := p.pos; i < len(p.data); i++ {
		if p.data[i] == ':' {
			colon = i
			break
		}
		if p.data[i] < '0' || p.data[i] > '9' {
			return "", fmt.Errorf("invalid string length at byte %d", start)
		}
	}
	if colon < 0 {
		return "", fmt.Errorf("unterminated string length at byte %d", start)
	}
	rawLen := string(p.data[p.pos:colon])
	if rawLen == "" || (len(rawLen) > 1 && rawLen[0] == '0') {
		return "", fmt.Errorf("non-canonical string length %q at byte %d", rawLen, start)
	}
	n, err := strconv.ParseUint(rawLen, 10, 63)
	if err != nil || n > uint64(len(p.data)-colon-1) {
		return "", fmt.Errorf("string length %q exceeds remaining data at byte %d", rawLen, start)
	}
	end := colon + 1 + int(n)
	s := string(p.data[colon+1 : end])
	p.pos = end
	return s, nil
}

func (p *bencodeParser) list(depth int) ([]any, error) {
	p.pos++ // 'l'
	var out []any
	for {
		if p.pos >= len(p.data) {
			return nil, fmt.Errorf("unterminated list")
		}
		if p.data[p.pos] == 'e' {
			p.pos++
			return out, nil
		}
		v, err := p.value(depth + 1)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
}

func (p *bencodeParser) dict(depth int) (map[string]any, error) {
	p.pos++ // 'd'
	out := make(map[string]any)
	prevKey := ""
	havePrev := false
	for {
		if p.pos >= len(p.data) {
			return nil, fmt.Errorf("unterminated dictionary")
		}
		if p.data[p.pos] == 'e' {
			p.pos++
			return out, nil
		}
		if p.data[p.pos] < '0' || p.data[p.pos] > '9' {
			return nil, fmt.Errorf("dictionary key at byte %d is not a string", p.pos)
		}
		key, err := p.str()
		if err != nil {
			return nil, err
		}
		if havePrev && key <= prevKey {
			return nil, fmt.Errorf("dictionary keys are not strictly sorted at byte %d (key %q after %q)", p.pos, key, prevKey)
		}
		prevKey, havePrev = key, true
		v, err := p.value(depth + 1)
		if err != nil {
			return nil, err
		}
		out[key] = v
	}
}
