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
