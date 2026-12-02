package v010

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/NodeStoneDev/magneticflux/internal/protocol"
)

func testContext() *protocol.BuildContext {
	return &protocol.BuildContext{
		Namespace:    "minecraft",
		Revision:     7,
		GeneratedBy:  "magneticflux-worker-01",
		GenerateDate: time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC),
		RawFiles: []protocol.RawFileArtifact{
			{
				NormalizedURL: "https://piston-meta.mojang.com/mc/game/version_manifest_v2.json",
				SHA256Hex:     strings.Repeat("ab", 32),
				Content:       []byte(`{"latest":{"release":"1.21.4"}}`),
			},
		},
		MajorTorrents: []protocol.TorrentArtifact{
			{
				Major:        "1.21",
				Name:         "minecraft-1.21-full",
				InfoHashV2:   strings.Repeat("cd", 32),
				TorrentBytes: []byte("d4:infod4:name1:xe"),
				EntryURLs:    []string{"https://piston-meta.mojang.com/v1/packages/x/1.21.4.json"},
			},
		},
	}
}

func buildDoc(t *testing.T, opts protocol.BucketDeliveryOptions) NSCLDocument {
	t.Helper()
	raw, err := (&Builder{}).BuildNSCL(testContext(), opts)
	if err != nil {
		t.Fatalf("build nscl: %v", err)
	}
	var doc NSCLDocument
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("decode nscl: %v", err)
	}
	return doc
}

// The object key inside the bucket carries the configured prefix. If delivery.url omits it every
// client asks for a key that does not exist, gets a 404, and silently falls back to direct HTTPS —
// P2P delivery then looks enabled while never being used.
//
// The key itself is shared (`assets/torrents/...`): it names bytes, not a namespace or a protocol
// version, so v0.10 and v0.11 announce the very same object.
func TestDeliveryURLIncludesBucketPrefix(t *testing.T) {
	doc := buildDoc(t, protocol.BucketDeliveryOptions{
		BucketName:    "r2",
		PublicBaseURL: "https://cdn.example.com",
		ObjectPrefix:  "mirror/v010",
		Trackers:      []string{"https://tracker.example.com/announce"},
	})
	hash := strings.Repeat("cd", 32)
	urls := doc.Assets.Torrents[hash].Delivery.URL
	if len(urls) != 1 {
		t.Fatalf("delivery.url = %v, want exactly one entry", urls)
	}
	want := "https://cdn.example.com/mirror/v010/assets/torrents/" + hash + ".torrent"
	if urls[0] != want {
		t.Fatalf("delivery.url = %q, want %q", urls[0], want)
	}
}

func TestDeliveryURLWithoutPrefixIsUnchanged(t *testing.T) {
	doc := buildDoc(t, protocol.BucketDeliveryOptions{
		BucketName:    "local",
		PublicBaseURL: "https://cdn.example.com/",
		Trackers:      []string{"https://tracker.example.com/announce"},
	})
	hash := strings.Repeat("cd", 32)
	want := "https://cdn.example.com/assets/torrents/" + hash + ".torrent"
	if got := doc.Assets.Torrents[hash].Delivery.URL[0]; got != want {
		t.Fatalf("delivery.url = %q, want %q", got, want)
	}
}

// json.MarshalIndent escapes & as \u0026. That is equivalent JSON but no longer byte-comparable with
// the examples in the specification, so the encoder must be used with HTML escaping off.
func TestManifestKeepsAmpersandsLiteral(t *testing.T) {
	raw, err := (&Builder{}).BuildNSCL(testContext(), protocol.BucketDeliveryOptions{
		BucketName:    "local",
		PublicBaseURL: "https://cdn.example.com",
		Trackers:      []string{"https://tracker.example.com/announce"},
	})
	if err != nil {
		t.Fatalf("build nscl: %v", err)
	}
	if strings.Contains(string(raw), `\u0026`) {
		t.Fatalf("manifest still HTML-escapes ampersands:\n%s", raw)
	}
	if !strings.Contains(string(raw), "&tr=") {
		t.Fatalf("magnet link has no literal &tr=:\n%s", raw)
	}
}

// NCP requires at least one &tr= per magnet link. A tracker list of one URL must therefore produce
// exactly one, and the display name must not carry a "+" for spaces. The helper is shared with
// v011, so this test pins the behaviour for both protocol versions.
func TestMagnetCarriesTrackerAndPercentEncodesSpaces(t *testing.T) {
	uri := protocol.BuildMagnetURI(strings.Repeat("cd", 32), "minecraft 1.21 full", []string{"https://tracker.example.com/announce"})
	if !strings.Contains(uri, "&dn=minecraft%201.21%20full") {
		t.Fatalf("display name not percent encoded: %s", uri)
	}
	if strings.Contains(uri, "+") {
		t.Fatalf("magnet link contains a form-encoded space: %s", uri)
	}
	if !strings.Contains(uri, "&tr=https%3A%2F%2Ftracker.example.com%2Fannounce") {
		t.Fatalf("magnet link missing tracker: %s", uri)
	}
	if !strings.HasPrefix(uri, "magnet:?xt=urn:btmh:1220"+strings.Repeat("cd", 32)) {
		t.Fatalf("magnet link has wrong infohash prefix: %s", uri)
	}
}

func TestJoinObjectPath(t *testing.T) {
	cases := []struct{ prefix, rel, want string }{
		{"", "v010/x", "v010/x"},
		{"/", "v010/x", "v010/x"},
		{"mirror", "v010/x", "mirror/v010/x"},
		{"mirror/", "/v010/x", "mirror/v010/x"},
	}
	for _, c := range cases {
		if got := protocol.JoinObjectPath(c.prefix, c.rel); got != c.want {
			t.Fatalf("JoinObjectPath(%q, %q) = %q, want %q", c.prefix, c.rel, got, c.want)
		}
	}
}
