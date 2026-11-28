package signer

import (
	"encoding/binary"
	"math/bits"
)

// Minimal BLAKE2b (RFC 7693) implementation, unkeyed, with selectable digest length.
//
// It exists because the Minisign secret-key format requires a BLAKE2b-256 checksum
// (`chk_alg` = "B2") and the prehashed signature algorithm ("ED") requires
// BLAKE2b-512. The project deliberately has zero third-party dependencies, so the
// hash is implemented here and pinned by known-answer tests against RFC 7693.

const blake2bBlockSize = 128

var blake2bIV = [8]uint64{
	0x6a09e667f3bcc908, 0xbb67ae8584caa73b, 0x3c6ef372fe94f82b, 0xa54ff53a5f1d36f1,
	0x510e527fade682d1, 0x9b05688c2b3e6c1f, 0x1f83d9abfb41bd6b, 0x5be0cd19137e2179,
}

var blake2bSigma = [10][16]byte{
	{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15},
	{14, 10, 4, 8, 9, 15, 13, 6, 1, 12, 0, 2, 11, 7, 5, 3},
	{11, 8, 12, 0, 5, 2, 15, 13, 10, 14, 3, 6, 7, 1, 9, 4},
	{7, 9, 3, 1, 13, 12, 11, 14, 2, 6, 5, 10, 4, 0, 15, 8},
	{9, 0, 5, 7, 2, 4, 10, 15, 14, 1, 11, 12, 6, 8, 3, 13},
	{2, 12, 6, 10, 0, 11, 8, 3, 4, 13, 7, 5, 15, 14, 1, 9},
	{12, 5, 1, 15, 14, 13, 4, 10, 0, 7, 6, 3, 9, 2, 8, 11},
	{13, 11, 7, 14, 12, 1, 3, 9, 5, 0, 15, 4, 8, 6, 2, 10},
	{6, 15, 14, 9, 11, 3, 0, 8, 12, 2, 13, 7, 1, 4, 10, 5},
	{10, 2, 8, 4, 7, 6, 1, 5, 15, 11, 9, 14, 3, 12, 13, 0},
}

type blake2b struct {
	h      [8]uint64
	buf    [blake2bBlockSize]byte
	n      int
	t      uint64
	outLen int
}

func newBlake2b(outLen int) *blake2b {
	if outLen != 32 && outLen != 64 {
		panic("blake2b: unsupported digest length")
	}
	b := &blake2b{outLen: outLen}
	b.Reset()
	return b
}

func (b *blake2b) Reset() {
	b.h = blake2bIV
	// Parameter block: digest_length | key_length<<8 | fanout=1 | depth=1
	b.h[0] ^= 0x01010000 ^ uint64(b.outLen) //nolint:gosec // outLen is 32 or 64, enforced by newBlake2b
	b.n = 0
	b.t = 0
	b.buf = [blake2bBlockSize]byte{}
}

func (b *blake2b) Size() int { return b.outLen }

func (b *blake2b) Write(p []byte) (int, error) {
	written := len(p)
	for len(p) > 0 {
		if b.n == blake2bBlockSize {
			b.t += blake2bBlockSize
			b.compress(&b.buf, false)
			b.n = 0
		}
		k := blake2bBlockSize - b.n
		if k > len(p) {
			k = len(p)
		}
		copy(b.buf[b.n:], p[:k])
		b.n += k
		p = p[k:]
	}
	return written, nil
}

func (b *blake2b) Sum() []byte {
	// The final block is always processed with the "last block" flag, padded with zeros.
	b.t += uint64(b.n) //nolint:gosec // b.n counts buffered bytes, never negative
	for i := b.n; i < blake2bBlockSize; i++ {
		b.buf[i] = 0
	}
	b.compress(&b.buf, true)

	out := make([]byte, b.outLen)
	var tmp [64]byte
	for i := 0; i < 8; i++ {
		binary.LittleEndian.PutUint64(tmp[i*8:], b.h[i])
	}
	copy(out, tmp[:b.outLen])
	return out
}

func (b *blake2b) compress(block *[blake2bBlockSize]byte, last bool) {
	var m [16]uint64
	for i := 0; i < 16; i++ {
		m[i] = binary.LittleEndian.Uint64(block[i*8 : i*8+8])
	}

	var v [16]uint64
	copy(v[:8], b.h[:])
	copy(v[8:], blake2bIV[:])
	v[12] ^= b.t
	v[13] ^= 0
	if last {
		v[14] = ^v[14]
	}

	g := func(a, bb, c, d int, x, y uint64) {
		v[a] = v[a] + v[bb] + x
		v[d] = bits.RotateLeft64(v[d]^v[a], -32)
		v[c] = v[c] + v[d]
		v[bb] = bits.RotateLeft64(v[bb]^v[c], -24)
		v[a] = v[a] + v[bb] + y
		v[d] = bits.RotateLeft64(v[d]^v[a], -16)
		v[c] = v[c] + v[d]
		v[bb] = bits.RotateLeft64(v[bb]^v[c], -63)
	}

	for r := 0; r < 12; r++ {
		s := &blake2bSigma[r%10]
		g(0, 4, 8, 12, m[s[0]], m[s[1]])
		g(1, 5, 9, 13, m[s[2]], m[s[3]])
		g(2, 6, 10, 14, m[s[4]], m[s[5]])
		g(3, 7, 11, 15, m[s[6]], m[s[7]])
		g(0, 5, 10, 15, m[s[8]], m[s[9]])
		g(1, 6, 11, 12, m[s[10]], m[s[11]])
		g(2, 7, 8, 13, m[s[12]], m[s[13]])
		g(3, 4, 9, 14, m[s[14]], m[s[15]])
	}

	for i := 0; i < 8; i++ {
		b.h[i] ^= v[i] ^ v[i+8]
	}
}

// blake2b256 returns the BLAKE2b-256 digest of data.
func blake2b256(data []byte) []byte {
	h := newBlake2b(32)
	_, _ = h.Write(data)
	return h.Sum()
}

// blake2b512 returns the BLAKE2b-512 digest of data.
func blake2b512(data []byte) []byte {
	h := newBlake2b(64)
	_, _ = h.Write(data)
	return h.Sum()
}
