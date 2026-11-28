package norm

import (
	"net/url"
	"strings"
	"testing"
)

// FuzzNormalizeURLDoesNotPanic pins the invariants that the rest of the packer relies on when it
// turns an upstream document into a file tree:
//
//   - NormalizeURL never panics, whatever an untrusted URL looks like;
//   - when it succeeds, the returned URL is exactly the one its own segments reconstruct, so the
//     NSFID a client computes from the machine URL and the segments written into `file tree` can
//     never disagree;
//   - every returned segment is safe to use as a single path element.
func FuzzNormalizeURLDoesNotPanic(f *testing.F) {
	f.Add("https://piston-meta.mojang.com/mc/game/version_manifest_v2.json")
	f.Add("https://example.com/a/b.jar")
	f.Add("http://example.com:80/x/y.jar")
	f.Add("https://example.com/a/%2e%2e/b.jar")
	f.Add("https://example.com/a%2F..%2F..%2Fescape/x.txt")
	f.Add("https://user:pass@example.com/a/b")
	f.Add("https://[::1]:8080/a/b")
	f.Add("https://example.com/a/b.jar?x=1#frag")
	f.Add("A://::/0")
	f.Add("../x")
	f.Add("")
	f.Add("https://example.com/../../etc/passwd")

	f.Fuzz(func(t *testing.T, raw string) {
		normalized, segments, err := NormalizeURL(raw)
		if err != nil {
			return
		}

		parsed, parseErr := url.Parse(normalized)
		if parseErr != nil {
			t.Fatalf("NormalizeURL returned a URL it cannot parse: %q from %q", normalized, raw)
		}
		if parsed.Scheme != "http" && parsed.Scheme != "https" {
			t.Fatalf("NormalizeURL accepted a non-HTTP scheme %q from %q", parsed.Scheme, raw)
		}
		if parsed.RawQuery != "" || parsed.Fragment != "" || parsed.User != nil {
			t.Fatalf("NormalizeURL kept query/fragment/userinfo in %q from %q", normalized, raw)
		}
		if len(segments) == 0 || len(segments) > maxSegments {
			t.Fatalf("NormalizeURL returned %d segments from %q", len(segments), raw)
		}

		reconstructed, rebuildErr := SegmentsToOriginURL(parsed.Scheme, segments)
		if rebuildErr != nil {
			t.Fatalf("SegmentsToOriginURL rejected the segments NormalizeURL produced (%q): %v", raw, rebuildErr)
		}
		if reconstructed != normalized {
			t.Fatalf("normalized URL and its segments disagree: url=%q rebuilt=%q raw=%q segments=%q",
				normalized, reconstructed, raw, segments)
		}

		for i, seg := range segments {
			if seg == "" {
				t.Fatalf("segment %d is empty (raw=%q)", i, raw)
			}
			if i == 0 {
				// The first segment is the authority and legitimately contains a colon.
				continue
			}
			if strings.ContainsAny(seg, "/\\\x00") {
				t.Fatalf("segment %d of %q contains a path separator or NUL: %q", i, raw, seg)
			}
			if err := validateSegment(seg); err != nil {
				t.Fatalf("segment %d of %q is not a safe path element: %v", i, raw, err)
			}
		}
	})
}
