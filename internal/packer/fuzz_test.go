package packer

import (
	"bytes"
	"fmt"
	"strconv"
	"testing"
)

// FuzzEncodeBencodeRoundTrip checks the two properties the torrent format depends on:
//
//  1. the encoder never panics, whatever it is handed;
//  2. its output is canonical — decoding it and encoding the result again yields the same bytes.
//
// The second property is what makes an infohash reproducible: two providers that describe the same
// file tree must produce byte-identical `info` dictionaries.
func FuzzEncodeBencodeRoundTrip(f *testing.F) {
	f.Add([]byte(""))
	f.Add([]byte("\x00"))
	f.Add([]byte("a"))
	f.Add([]byte("seeds"))
	f.Add(bytes.Repeat([]byte{0xff}, 32))
	f.Add([]byte("../../etc/passwd"))

	f.Fuzz(func(t *testing.T, raw []byte) {
		value := buildValue(raw, 0)
		encoded, err := EncodeBencode(value)
		if err != nil {
			// Depth and type errors are legitimate outcomes; the point is that they are errors and
			// not a stack overflow.
			return
		}
		decoded, rest, err := decodeBencode(encoded, 0)
		if err != nil {
			t.Fatalf("encoder produced output its own strict decoder rejects: %v\ninput=%q\nencoded=%q", err, raw, encoded)
		}
		if len(rest) != 0 {
			t.Fatalf("decoder left %d trailing bytes: %q", len(rest), rest)
		}
		reencoded, err := EncodeBencode(decoded)
		if err != nil {
			t.Fatalf("re-encoding the decoded value failed: %v", err)
		}
		if !bytes.Equal(encoded, reencoded) {
			t.Fatalf("encoding is not canonical:\nfirst=%q\nsecond=%q\ninput=%q", encoded, reencoded, raw)
		}
	})
}

// buildValue turns fuzz bytes into a nested structure the encoder supports. It is deterministic and
// depth bounded so the fuzz corpus cannot itself be the thing that overflows the stack.
func buildValue(raw []byte, depth int) any {
	if depth > 3 || len(raw) == 0 {
		return string(raw)
	}
	// fanout bounds how many children a level may look at. Without it the harness itself is
	// exponential: a run of identical bytes made every dict key collide, so the "at most two
	// entries" guard never fired and each of the n-1 suffixes was expanded in full. Fuzzing then
	// reports "process hung" — a bug in this file, not in the encoder.
	const fanout = 4

	switch raw[0] % 4 {
	case 0:
		return string(raw[1:])
	case 1:
		return int64(raw[0])<<16 | int64(raw[len(raw)-1])
	case 2:
		items := make([]any, 0, 3)
		for i := 1; i < len(raw) && len(items) < 3 && i <= fanout; i += 2 {
			end := i + 2
			if end > len(raw) {
				end = len(raw)
			}
			items = append(items, buildValue(raw[i:end], depth+1))
		}
		return items
	default:
		dict := make(map[string]any, 2)
		for i := 1; i < len(raw) && len(dict) < 2 && i <= fanout; i++ {
			// Derive the key from the position, not from the byte: identical bytes must still
			// produce two distinct keys so the loop bound actually terminates.
			dict[strconv.Itoa(i)] = buildValue(raw[i:], depth+1)
		}
		return dict
	}
}

// decodeBencode is a deliberately strict BEP-3 decoder used only by this test. Production code only
// ever writes bencode, so there is no decoder to reuse — but "we can read back what we wrote" is the
// cheapest possible check on the writer.
func decodeBencode(data []byte, depth int) (any, []byte, error) {
	if depth > maxBencodeDepth {
		return nil, nil, fmt.Errorf("decode: nesting too deep")
	}
	if len(data) == 0 {
		return nil, nil, fmt.Errorf("decode: unexpected end of input")
	}
	switch {
	case data[0] == 'i':
		end := bytes.IndexByte(data, 'e')
		if end < 0 {
			return nil, nil, fmt.Errorf("decode: unterminated integer")
		}
		n, err := strconv.ParseInt(string(data[1:end]), 10, 64)
		if err != nil {
			return nil, nil, fmt.Errorf("decode: bad integer: %w", err)
		}
		return n, data[end+1:], nil
	case data[0] == 'l':
		rest := data[1:]
		items := []any{}
		for {
			if len(rest) == 0 {
				return nil, nil, fmt.Errorf("decode: unterminated list")
			}
			if rest[0] == 'e' {
				return items, rest[1:], nil
			}
			item, remaining, err := decodeBencode(rest, depth+1)
			if err != nil {
				return nil, nil, err
			}
			items = append(items, item)
			rest = remaining
		}
	case data[0] == 'd':
		rest := data[1:]
		dict := map[string]any{}
		var lastKey string
		for {
			if len(rest) == 0 {
				return nil, nil, fmt.Errorf("decode: unterminated dict")
			}
			if rest[0] == 'e' {
				return dict, rest[1:], nil
			}
			keyValue, remaining, err := decodeBencode(rest, depth+1)
			if err != nil {
				return nil, nil, err
			}
			key, ok := keyValue.(string)
			if !ok {
				return nil, nil, fmt.Errorf("decode: dict key is %T, want string", keyValue)
			}
			if _, duplicate := dict[key]; duplicate {
				return nil, nil, fmt.Errorf("decode: duplicate dict key %q", key)
			}
			if lastKey != "" && key < lastKey {
				return nil, nil, fmt.Errorf("decode: dict keys out of order: %q after %q", key, lastKey)
			}
			lastKey = key
			value, remaining2, err := decodeBencode(remaining, depth+1)
			if err != nil {
				return nil, nil, err
			}
			dict[key] = value
			rest = remaining2
		}
	case data[0] >= '0' && data[0] <= '9':
		colon := bytes.IndexByte(data, ':')
		if colon < 0 {
			return nil, nil, fmt.Errorf("decode: unterminated string length")
		}
		length, err := strconv.Atoi(string(data[:colon]))
		if err != nil {
			return nil, nil, fmt.Errorf("decode: bad string length: %w", err)
		}
		body := data[colon+1:]
		if len(body) < length {
			return nil, nil, fmt.Errorf("decode: string of %d bytes truncated to %d", length, len(body))
		}
		return string(body[:length]), body[length:], nil
	default:
		return nil, nil, fmt.Errorf("decode: unexpected byte %q", data[0])
	}
}
