package norm

import (
	"strings"
	"testing"
)

// TestNormalizeURL_RejectsTraversal locks in the fix for the download-cache traversal: the
// path used to be dot-segment-filtered *before* percent-decoding, so "%2e%2e", "..%2f" and
// "%5c" survived the filter and became real ".." / separator characters in the BT v2 file
// tree. Joining those segments onto the cache directory escaped it (and could overwrite
// arbitrary files).
func TestNormalizeURL_RejectsTraversal(t *testing.T) {
	bad := []string{
		"https://h.example.com/a/%2e%2e%2f%2e%2e%2f%2e%2e%2fevil.txt",
		"https://h.example.com/a/..%2f..%2f..%2fevil.txt",
		"https://h.example.com/a%2f..%2f..%2fescape/x.txt",
		"https://h.example.com/a%5c..%5c..%5c..%5cevil/x.txt",
		"https://h.example.com/a/%5C..%5C..%5Cx.txt",
		"https://h.example.com/%00/evil.txt",
		"https://user:pass@h.example.com/evil.txt",
		"https://h.example.com/evil.txt#frag",
		"ftp://h.example.com/evil.txt",
	}

	for _, raw := range bad {
		normalized, segs, err := NormalizeURL(raw)
		if err == nil {
			t.Errorf("NormalizeURL(%q) unexpectedly succeeded: url=%q segs=%q", raw, normalized, segs)
			continue
		}
		for _, seg := range segs {
			if seg == ".." || seg == "." || strings.ContainsAny(seg, "/\\\x00") {
				t.Errorf("NormalizeURL(%q) returned an unsafe segment %q", raw, seg)
			}
		}
	}
}

// TestNormalizeURL_DotSegmentsResolvedOnDecodedValues verifies that encoded dot segments are
// normalised the way any RFC 3986 client normalises them (decode, then remove dot segments),
// so the server-computed NSFID and the client-computed NSFID stay identical.
func TestNormalizeURL_DotSegmentsResolvedOnDecodedValues(t *testing.T) {
	cases := []struct {
		raw      string
		wantURL  string
		wantSegs []string
	}{
		{
			raw:      "https://h.example.com/a/%2E%2E/b/x.json",
			wantURL:  "https://h.example.com/b/x.json",
			wantSegs: []string{"h.example.com", "b", "x.json"},
		},
		{
			raw:      "https://h.example.com/a/%2e/b/x.json",
			wantURL:  "https://h.example.com/a/b/x.json",
			wantSegs: []string{"h.example.com", "a", "b", "x.json"},
		},
		{
			raw:      "https://h.example.com/a/../b/c.txt",
			wantURL:  "https://h.example.com/b/c.txt",
			wantSegs: []string{"h.example.com", "b", "c.txt"},
		},
		{
			// A double-encoded dot segment must stay a literal file name, never become "..".
			raw:      "https://h.example.com/a/%252e%252e/b.json",
			wantURL:  "https://h.example.com/a/%252e%252e/b.json",
			wantSegs: []string{"h.example.com", "a", "%2e%2e", "b.json"},
		},
	}

	for _, tc := range cases {
		gotURL, gotSegs, err := NormalizeURL(tc.raw)
		if err != nil {
			t.Fatalf("NormalizeURL(%q): %v", tc.raw, err)
		}
		if gotURL != tc.wantURL {
			t.Errorf("NormalizeURL(%q) url = %q, want %q", tc.raw, gotURL, tc.wantURL)
		}
		if strings.Join(gotSegs, "|") != strings.Join(tc.wantSegs, "|") {
			t.Errorf("NormalizeURL(%q) segs = %q, want %q", tc.raw, gotSegs, tc.wantSegs)
		}
		// The normalized URL must always be reconstructible from the segments alone.
		rebuilt, err := SegmentsToOriginURL("https://", gotSegs)
		if err != nil {
			t.Fatalf("SegmentsToOriginURL(%q): %v", gotSegs, err)
		}
		if rebuilt != gotURL {
			t.Errorf("segments %q rebuild %q, but normalized URL is %q", gotSegs, rebuilt, gotURL)
		}
	}
}

// TestNormalizeURL_IPv6Authority keeps IPv6 literals usable: url.Hostname() drops the
// brackets, so a naive host+":"+port would produce the unparseable "::1:8080".
func TestNormalizeURL_IPv6Authority(t *testing.T) {
	gotURL, segs, err := NormalizeURL("http://[::1]:8080/a/b.json")
	if err != nil {
		t.Fatalf("NormalizeURL: %v", err)
	}
	if want := "http://[::1]:8080/a/b.json"; gotURL != want {
		t.Errorf("url = %q, want %q", gotURL, want)
	}
	if want := "[::1]:8080"; segs[0] != want {
		t.Errorf("segments[0] = %q, want %q", segs[0], want)
	}
}

// TestNormalizeURL_CapsDepth bounds the file tree depth so that neither clients nor the
// bencode encoder can be driven into unbounded recursion by a hostile upstream URL.
func TestNormalizeURL_CapsDepth(t *testing.T) {
	deep := "https://h.example.com/" + strings.Repeat("a/", maxSegments+5) + "x.json"
	if _, _, err := NormalizeURL(deep); err == nil {
		t.Fatalf("expected an error for a URL deeper than %d segments", maxSegments)
	}
}

// TestNormalizeURLRejectsUnparseableAuthority covers a bug the fuzzer found: url.Parse accepts
// "http://::/0" and reports the host ":", which used to be folded into segments[0] and emitted as
// "http://[:]/0" -- a URL that neither we nor a client can parse again.
func TestNormalizeURLRejectsUnparseableAuthority(t *testing.T) {
	for _, raw := range []string{
		"http://::/0",
		"https://:/x",
		"https://exa mple.com/x",
		"https://example..com/x",
		"https://-example.com/x",
		"https://example.com:99999/x",
		"https://example.com:notaport/x",
	} {
		if normalized, segments, err := NormalizeURL(raw); err == nil {
			t.Fatalf("NormalizeURL(%q) = (%q, %q), want error", raw, normalized, segments)
		}
	}
}
