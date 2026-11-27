package packer

import (
	"strings"
	"testing"
)

// TestEncodeBencodeRejectsExcessiveDepth is the regression guard for an unbounded recursion: the
// torrent `file tree` depth follows the number of URL path segments, so a hostile document could
// previously drive the encoder into a stack overflow that the Go runtime cannot recover from.
func TestEncodeBencodeRejectsExcessiveDepth(t *testing.T) {
	nested := func(depth int) any {
		var v any = "leaf"
		for i := 0; i < depth; i++ {
			v = []any{v}
		}
		return v
	}

	if _, err := EncodeBencode(nested(10)); err != nil {
		t.Fatalf("shallow nesting must still encode: %v", err)
	}
	if _, err := EncodeBencode(nested(maxBencodeDepth - 1)); err != nil {
		t.Fatalf("nesting at the limit must still encode: %v", err)
	}

	for _, depth := range []int{maxBencodeDepth + 2, 1000, 100000} {
		if _, err := EncodeBencode(nested(depth)); err == nil {
			t.Errorf("depth %d: expected a depth-limit error, got nil", depth)
		} else if !strings.Contains(err.Error(), "nesting depth") {
			t.Errorf("depth %d: error %q does not mention the depth limit", depth, err)
		}
	}
}

// TestEncodeBencodeRejectsDeepMapChain covers the dictionary branch, which recurses through keys as
// well as values.
func TestEncodeBencodeRejectsDeepMapChain(t *testing.T) {
	var v any = "leaf"
	for i := 0; i < 1000; i++ {
		v = map[string]any{"k": v}
	}
	if _, err := EncodeBencode(v); err == nil {
		t.Fatal("expected a depth-limit error for a deep dictionary chain")
	}
}
