package signer

import (
	"encoding/hex"
	"testing"
)

// Known-answer tests from RFC 7693 Appendix A and the BLAKE2 reference test vectors.
// These pin the hand-written BLAKE2b implementation: if any of them drift, the Minisign
// secret-key checksum ("chk") and prehashed signatures ("ED") become silently incompatible
// with the official CLI.
func TestBlake2b_KnownAnswers(t *testing.T) {
	tests := []struct {
		name   string
		outLen int
		input  string
		want   string
	}{
		{
			name:   "512/empty",
			outLen: 64,
			input:  "",
			want:   "786a02f742015903c6c6fd852552d272912f4740e15847618a86e217f71f5419d25e1031afee585313896444934eb04b903a685b1448b755d56f701afe9be2ce",
		},
		{
			name:   "512/abc",
			outLen: 64,
			input:  "abc",
			want:   "ba80a53f981c4d0d6a2797b69f12f6e94c212f14685ac4b74b12bb6fdbffa2d17d87c5392aab792dc252d5de4533cc9518d38aa8dbf1925ab92386edd4009923",
		},
		{
			name:   "256/empty",
			outLen: 32,
			input:  "",
			want:   "0e5751c026e543b2e8ab2eb06099daa1d1e5df47778f7787faab45cdf12fe3a8",
		},
		{
			name:   "256/abc",
			outLen: 32,
			input:  "abc",
			want:   "bddd813c634239723171ef3fee98579b94964e3bb1cb3e427262c8c068d52319",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h := newBlake2b(tc.outLen)
			if _, err := h.Write([]byte(tc.input)); err != nil {
				t.Fatalf("write: %v", err)
			}
			got := hex.EncodeToString(h.Sum())
			if got != tc.want {
				t.Fatalf("blake2b-%d(%q) = %s, want %s", tc.outLen*8, tc.input, got, tc.want)
			}
		})
	}
}

// TestBlake2b_StreamingMatchesOneShot verifies that chunked writes produce the same digest
// as a single Write, including inputs that straddle the 128-byte block boundary.
func TestBlake2b_StreamingMatchesOneShot(t *testing.T) {
	input := make([]byte, 1000)
	for i := range input {
		input[i] = byte(i * 7)
	}
	oneShot := newBlake2b(32)
	_, _ = oneShot.Write(input)
	want := hex.EncodeToString(oneShot.Sum())

	for _, chunk := range []int{1, 7, 64, 127, 128, 129, 256} {
		h := newBlake2b(32)
		for i := 0; i < len(input); i += chunk {
			end := i + chunk
			if end > len(input) {
				end = len(input)
			}
			_, _ = h.Write(input[i:end])
		}
		if got := hex.EncodeToString(h.Sum()); got != want {
			t.Fatalf("chunk=%d: got %s, want %s", chunk, got, want)
		}
	}
}
