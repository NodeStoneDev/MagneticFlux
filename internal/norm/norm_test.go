package norm

import (
	"testing"
)

func TestURLToNSFID_OfficialVectors(t *testing.T) {
	tests := []struct {
		rawURL    string
		wantNSFID string
		wantSegs  []string
	}{
		{
			rawURL:    "https://piston-meta.mojang.com/mc/game/version_manifest_v2.json",
			wantNSFID: "url:aHR0cHM6Ly9waXN0b24tbWV0YS5tb2phbmcuY29tL21jL2dhbWUvdmVyc2lvbl9tYW5pZmVzdF92Mi5qc29u",
			wantSegs:  []string{"piston-meta.mojang.com", "mc", "game", "version_manifest_v2.json"},
		},
		{
			rawURL:    "HTTPS://Piston-Meta.Mojang.com:443/v1/packages/a3f1b2c4d5e6f70891b2c3d4e5f6a7b8c9d0e1f2/1.21.3.json",
			wantNSFID: "url:aHR0cHM6Ly9waXN0b24tbWV0YS5tb2phbmcuY29tL3YxL3BhY2thZ2VzL2EzZjFiMmM0ZDVlNmY3MDg5MWIyYzNkNGU1ZjZhN2I4YzlkMGUxZjIvMS4yMS4zLmpzb24=",
			wantSegs:  []string{"piston-meta.mojang.com", "v1", "packages", "a3f1b2c4d5e6f70891b2c3d4e5f6a7b8c9d0e1f2", "1.21.3.json"},
		},
		{
			rawURL:    "https://piston-meta.mojang.com/v1/packages/17c54eb33b5d4a8f9c04eb1234567890abcdef01/1.21.4.json",
			wantNSFID: "url:aHR0cHM6Ly9waXN0b24tbWV0YS5tb2phbmcuY29tL3YxL3BhY2thZ2VzLzE3YzU0ZWIzM2I1ZDRhOGY5YzA0ZWIxMjM0NTY3ODkwYWJjZGVmMDEvMS4yMS40Lmpzb24=",
			wantSegs:  []string{"piston-meta.mojang.com", "v1", "packages", "17c54eb33b5d4a8f9c04eb1234567890abcdef01", "1.21.4.json"},
		},
	}

	for _, tc := range tests {
		nsfid, err := URLToNSFID(tc.rawURL)
		if err != nil {
			t.Fatalf("URLToNSFID(%q) failed: %v", tc.rawURL, err)
		}
		if nsfid != tc.wantNSFID {
			t.Errorf("URLToNSFID(%q) = %q, want %q", tc.rawURL, nsfid, tc.wantNSFID)
		}

		normURL, segs, err := NormalizeURL(tc.rawURL)
		if err != nil {
			t.Fatalf("NormalizeURL(%q) failed: %v", tc.rawURL, err)
		}
		if len(segs) != len(tc.wantSegs) {
			t.Fatalf("segs len = %d, want %d", len(segs), len(tc.wantSegs))
		}
		for i := range segs {
			if segs[i] != tc.wantSegs[i] {
				t.Errorf("segs[%d] = %q, want %q", i, segs[i], tc.wantSegs[i])
			}
		}

		reconstructed, err := SegmentsToOriginURL("https://", segs)
		if err != nil {
			t.Fatalf("SegmentsToOriginURL failed: %v", err)
		}
		if reconstructed != normURL {
			t.Errorf("reconstructed = %q, want %q", reconstructed, normURL)
		}
	}
}

// NCP v0.11 rule 3 widened the re-encoding reserved set from `-._~` to
// `A-Za-z0-9 - _ . ~ ! * ( )`. Snapshot library paths are full of `!`, `*` and parentheses
// (`org/lwjgl/lwjgl/3.3.3+lwjgl-3.3.3(?!).jar` style names), and escaping them would produce a
// URL that no longer matches what the origin server serves.
func TestEncodeRFC3986SegmentWidenedReservedSet(t *testing.T) {
	unchanged := []string{
		"abcXYZ019", "-", ".", "_", "~", "!", "*", "(", ")",
		"lwjgl-3.3.3(!)", "1.21.4-pre*1",
	}
	for _, seg := range unchanged {
		if got := EncodeRFC3986Segment(seg); got != seg {
			t.Errorf("EncodeRFC3986Segment(%q) = %q, want it left literal", seg, got)
		}
	}

	escaped := map[string]string{
		" ":  "%20",
		"+":  "%2B",
		"/":  "%2F",
		"\\": "%5C",
		"#":  "%23",
		"?":  "%3F",
		"%":  "%25",
		"&":  "%26",
		"=":  "%3D",
		"@":  "%40",
		"'":  "%27",
		"$":  "%24",
		",":  "%2C",
		":":  "%3A",
		";":  "%3B",
	}
	for raw, want := range escaped {
		if got := EncodeRFC3986Segment(raw); got != want {
			t.Errorf("EncodeRFC3986Segment(%q) = %q, want %q", raw, got, want)
		}
	}

	// Hex digits are uppercase (§3.4 rule 3), never lowercase.
	if got := EncodeRFC3986Segment("\x00"); got != "%00" {
		t.Errorf("EncodeRFC3986Segment(NUL) = %q, want %q", got, "%00")
	}
	if got := EncodeRFC3986Segment("é"); got != "%C3%A9" {
		t.Errorf("EncodeRFC3986Segment(é) = %q, want %q", got, "%C3%A9")
	}
}

// Rule 9: a path made only of the pre-v0.11 reserved set must normalise identically under both
// rules, otherwise every existing torrent would need repacking just to upgrade the provider.
func TestRule9OldReservedSetPathsAreStable(t *testing.T) {
	for _, raw := range []string{
		"https://piston-meta.mojang.com/mc/game/version_manifest_v2.json",
		"https://libraries.minecraft.net/org/lwjgl/lwjgl/3.3.3/lwjgl-3.3.3.jar",
		"https://piston-meta.mojang.com/v1/packages/17c54eb33b5d4a8f9c04eb1234567890abcdef01/1.21.4.json",
	} {
		normURL, segs, err := NormalizeURL(raw)
		if err != nil {
			t.Fatalf("NormalizeURL(%q): %v", raw, err)
		}
		if normURL != raw {
			t.Errorf("NormalizeURL(%q) = %q, want the input unchanged", raw, normURL)
		}
		for _, seg := range segs {
			if got := EncodeRFC3986Segment(seg); got != seg {
				t.Errorf("segment %q was re-encoded to %q; paths in the old reserved set must be stable", seg, got)
			}
		}
	}
}
