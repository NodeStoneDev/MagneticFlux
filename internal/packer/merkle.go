package packer

import (
	"crypto/sha256"
	"fmt"
	"io"
	"os"
)

// BlockSize is the fixed 16 KiB leaf block size defined in BEP-52 (BitTorrent v2).
const BlockSize = 16384

// FileMerkleResult stores the computed BEP-52 Merkle tree root and optional piece layer
// for a single file.
type FileMerkleResult struct {
	Length      int64  `json:"length"`
	PiecesRoot  []byte `json:"pieces_root"`  // 32-byte Merkle root (empty if Length == 0)
	PieceLayers []byte `json:"piece_layers"` // Concatenated 32-byte piece hashes (non-empty only if Length > pieceLength)
}

// ComputeFileMerkle computes the BEP-52 `pieces root` and `piece layers` for an io.Reader
// given a configured pieceLength (must be a power of 2 and >= 16384).
func ComputeFileMerkle(r io.Reader, pieceLength int) (*FileMerkleResult, error) {
	return computeFileMerkle(r, pieceLength, true)
}

// ComputeFileMerkleForPolicy computes the Merkle hashes according to a packaging policy.
// The deterministic policy (PolicyNCPPackV1) follows BEP-52 and the Compass fixture's
// zero-padded final leaf block; an empty policy keeps the historical unpadded form so
// v0.10/v0.11-only deployments keep producing the same torrent bytes.
func ComputeFileMerkleForPolicy(r io.Reader, pieceLength int, policy string) (*FileMerkleResult, error) {
	switch policy {
	case "":
		return computeFileMerkle(r, pieceLength, false)
	case PolicyNCPPackV1:
		return computeFileMerkle(r, pieceLength, true)
	default:
		return nil, fmt.Errorf("unsupported pack policy %q", policy)
	}
}

func computeFileMerkle(r io.Reader, pieceLength int, padLastBlock bool) (*FileMerkleResult, error) {
	if pieceLength < BlockSize || (pieceLength&(pieceLength-1)) != 0 {
		return nil, fmt.Errorf("pieceLength must be a power of 2 and >= %d, got %d", BlockSize, pieceLength)
	}

	blocksPerPiece := pieceLength / BlockSize

	var leafHashes [][32]byte
	var totalLength int64
	buf := make([]byte, BlockSize)

	for {
		n, err := io.ReadFull(r, buf)
		if n > 0 {
			totalLength += int64(n)
			if padLastBlock && n < BlockSize {
				// DETERMINISTIC_PACKAGING.md defines the final short block as zero-padded
				// before hashing. Clear leftovers from the previous full read first.
				for i := n; i < BlockSize; i++ {
					buf[i] = 0
				}
				n = BlockSize
			}
			h := sha256.Sum256(buf[:n])
			leafHashes = append(leafHashes, h)
		}
		if err == io.EOF || err == io.ErrUnexpectedEOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("read file for merkle: %w", err)
		}
	}

	if totalLength == 0 {
		return &FileMerkleResult{
			Length:      0,
			PiecesRoot:  nil,
			PieceLayers: nil,
		}, nil
	}

	// Calculate each piece's root hash at the piece layer level.
	// In BEP-52:
	// - If the file fits in a single piece (totalLength <= pieceLength), the tree is only
	//   padded with 32-byte zero hashes up to the smallest power of 2 >= len(leafHashes).
	// - If the file spans multiple pieces (totalLength > pieceLength), each piece consists of
	//   `blocksPerPiece` leaves (with the last piece padded with 32-byte zero leaf hashes up to `blocksPerPiece`).
	//   The concatenated piece root hashes form the entry in top-level `piece layers`,
	//   and to compute `pieces root`, the list of piece root hashes is padded with zero hashes
	//   at the piece-layer level (i.e. subtree root of `blocksPerPiece` zero leaves) up to a power of 2.
	if totalLength <= int64(pieceLength) {
		root := merkleRootFromLeaves(leafHashes, [32]byte{})
		return &FileMerkleResult{
			Length:      totalLength,
			PiecesRoot:  root[:],
			PieceLayers: nil,
		}, nil
	}

	numPieces := (len(leafHashes) + blocksPerPiece - 1) / blocksPerPiece
	pieceHashes := make([][32]byte, 0, numPieces)
	pieceLayersBytes := make([]byte, 0, numPieces*32)

	for p := 0; p < numPieces; p++ {
		start := p * blocksPerPiece
		end := start + blocksPerPiece
		var slice [][32]byte
		if end <= len(leafHashes) {
			slice = leafHashes[start:end]
		} else {
			slice = make([][32]byte, blocksPerPiece)
			copy(slice, leafHashes[start:])
			// remaining elements in slice are zero [32]byte{}
		}
		pHash := merkleRootExactPowerOfTwo(slice)
		pieceHashes = append(pieceHashes, pHash)
		pieceLayersBytes = append(pieceLayersBytes, pHash[:]...)
	}

	// Compute the pad hash at the piece layer level (root of a subtree of `blocksPerPiece` zero leaves)
	zeroPadPieceHash := zeroSubtreeHash(blocksPerPiece)
	root := merkleRootFromLeaves(pieceHashes, zeroPadPieceHash)

	return &FileMerkleResult{
		Length:      totalLength,
		PiecesRoot:  root[:],
		PieceLayers: pieceLayersBytes,
	}, nil
}

// ComputeFileMerkleFromPath opens a local file and computes its BEP-52 Merkle hashes.
func ComputeFileMerkleFromPath(path string, pieceLength int) (*FileMerkleResult, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return ComputeFileMerkle(f, pieceLength)
}

// ComputeFileMerkleFromPathForPolicy opens a local file and computes Merkle hashes according to
// the given packaging policy (see ComputeFileMerkleForPolicy).
func ComputeFileMerkleFromPathForPolicy(path string, pieceLength int, policy string) (*FileMerkleResult, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return ComputeFileMerkleForPolicy(f, pieceLength, policy)
}

func merkleRootFromLeaves(nodes [][32]byte, padHash [32]byte) [32]byte {
	target := 1
	for target < len(nodes) {
		target <<= 1
	}
	work := make([][32]byte, target)
	copy(work, nodes)
	for i := len(nodes); i < target; i++ {
		work[i] = padHash
	}
	return merkleRootExactPowerOfTwo(work)
}

func merkleRootExactPowerOfTwo(nodes [][32]byte) [32]byte {
	cur := nodes
	var pair [64]byte
	for len(cur) > 1 {
		next := make([][32]byte, len(cur)/2)
		for i := 0; i < len(cur); i += 2 {
			copy(pair[0:32], cur[i][:])
			copy(pair[32:64], cur[i+1][:])
			next[i/2] = sha256.Sum256(pair[:])
		}
		cur = next
	}
	return cur[0]
}

func zeroSubtreeHash(leaves int) [32]byte {
	var h [32]byte // starts as 32 zero bytes for leaf level
	var pair [64]byte
	for n := leaves; n > 1; n >>= 1 {
		copy(pair[0:32], h[:])
		copy(pair[32:64], h[:])
		h = sha256.Sum256(pair[:])
	}
	return h
}
