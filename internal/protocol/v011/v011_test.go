package v011

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/NodeStoneDev/magneticflux/internal/norm"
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

func testBuckets() protocol.BucketDeliveryOptions {
	return protocol.BucketDeliveryOptions{
		BucketName:    "r2",
		PublicBaseURL: "https://cdn.example.com",
		ObjectPrefix:  "mirror",
		Trackers:      []string{"https://tracker.example.com/announce"},
	}
}

func buildDoc(t *testing.T, ctx *protocol.BuildContext, opts protocol.BucketDeliveryOptions) (NSCLDocument, []byte) {
	t.Helper()
	raw, err := (&Builder{}).BuildNSCL(ctx, opts)
	if err != nil {
		t.Fatalf("build nscl: %v", err)
	}
	var doc NSCLDocument
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("decode nscl: %v", err)
	}
	return doc, raw
}

// The whole point of v0.11: `nsci` is a pointer, the map lives in a separate object whose name is
// the SHA-256 of its own bytes, and that object is itself announced as a direct_file entry.
func TestNSCIIsAPointerToAnAddressableDocument(t *testing.T) {
	ctx := testContext()
	opts := testBuckets()
	doc, _ := buildDoc(t, ctx, opts)

	if !strings.HasPrefix(doc.NSCI, "sha256:") {
		t.Fatalf("nsci = %q, want a sha256: pointer", doc.NSCI)
	}
	pointerHash := strings.TrimPrefix(doc.NSCI, "sha256:")
	if len(pointerHash) != 64 || pointerHash != strings.ToLower(pointerHash) {
		t.Fatalf("nsci pointer %q is not a 64-char lowercase hex digest", pointerHash)
	}

	sideObjects, err := (&Builder{}).SideObjects(ctx)
	if err != nil {
		t.Fatalf("side objects: %v", err)
	}
	var so protocol.SideObject
	foundIndex := false
	for _, candidate := range sideObjects {
		if candidate.SHA256Hex == pointerHash {
			so = candidate
			foundIndex = true
		}
	}
	if !foundIndex {
		t.Fatalf("no side object matches the nsci pointer %s: %+v", pointerHash, sideObjects)
	}
	if so.SHA256Hex != pointerHash {
		t.Fatalf("side object hash %s != nsci pointer %s", so.SHA256Hex, pointerHash)
	}
	sum := sha256.Sum256(so.Content)
	if got := hex.EncodeToString(sum[:]); got != pointerHash {
		t.Fatalf("object name is not the hash of its own bytes: name=%s bytes=%s", pointerHash, got)
	}
	wantPath := "assets/nsci/" + pointerHash + ".json"
	if so.RelativePath != wantPath {
		t.Fatalf("side object path = %q, want %q", so.RelativePath, wantPath)
	}

	// The pointer must be resolvable inside direct_file, and its delivery.url must address the
	// very object that was published.
	rec, ok := doc.Assets.DirectFile[pointerHash]
	if !ok {
		t.Fatalf("nsci pointer %s has no assets.direct_file entry", pointerHash)
	}
	if len(rec.Delivery.URL) != 1 {
		t.Fatalf("nsci entry delivery.url = %v, want one URL", rec.Delivery.URL)
	}
	if want := "https://cdn.example.com/mirror/" + wantPath; rec.Delivery.URL[0] != want {
		t.Fatalf("nsci delivery.url = %q, want %q", rec.Delivery.URL[0], want)
	}
	if rec.Delivery.Magnetic != "" {
		t.Fatalf("assets.direct_file must not carry delivery.magnetic, got %q", rec.Delivery.Magnetic)
	}
}

// A client resolves an entry by mapping `url:` NSFID -> hash over direct_file / torrents, so every
// entry that used to be inline in raw_kv must still be reachable from the pointer's document.
func TestEntryIndexDocumentCarriesEveryEntryURL(t *testing.T) {
	ctx := testContext()
	sideObjects, err := (&Builder{}).SideObjects(ctx)
	if err != nil {
		t.Fatalf("side objects: %v", err)
	}
	rawKV, err := RawKVFromDocument(sideObjects[0].Content)
	if err != nil {
		t.Fatalf("decode entry index: %v", err)
	}

	manifestNSFID, err := norm.URLToNSFID(ctx.RawFiles[0].NormalizedURL)
	if err != nil {
		t.Fatal(err)
	}
	if got := rawKV[manifestNSFID]; got != strings.Repeat("ab", 32) {
		t.Fatalf("raw_kv[manifest] = %q, want the file's whole SHA-256", got)
	}

	entryNSFID, err := norm.URLToNSFID(ctx.MajorTorrents[0].EntryURLs[0])
	if err != nil {
		t.Fatal(err)
	}
	if got := rawKV[entryNSFID]; got != strings.Repeat("cd", 32) {
		t.Fatalf("raw_kv[<version>.json] = %q, want the torrent infohash", got)
	}

	// Every hash the index points at must be resolvable from the manifest.
	doc, _ := buildDoc(t, ctx, testBuckets())
	for nsfid, hash := range rawKV {
		_, inTorrents := doc.Assets.Torrents[hash]
		_, inDirect := doc.Assets.DirectFile[hash]
		if inTorrents == inDirect {
			t.Fatalf("nsfid %s -> hash %s is in %d containers, want exactly one", nsfid, hash, boolCount(inTorrents)+boolCount(inDirect))
		}
	}
}

func boolCount(b bool) int {
	if b {
		return 1
	}
	return 0
}

// The document is hashed, so its encoding is part of the protocol: two byte-identical inputs must
// produce the same hash across processes, and a changed entry must change it.
func TestEntryIndexDocumentIsCompactAndStable(t *testing.T) {
	ctx := testContext()
	first, hash1, err := BuildEntryIndexDocument(ctx)
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	second, hash2, err := BuildEntryIndexDocument(ctx)
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	if hash1 != hash2 || string(first) != string(second) {
		t.Fatalf("entry index document is not deterministic")
	}
	for _, ws := range []string{"\n", "\t", "  "} {
		if strings.Contains(string(first), ws) {
			t.Fatalf("entry index document is not compact (contains %q): %s", ws, first)
		}
	}
	if strings.Contains(string(first), `\u0026`) {
		t.Fatalf("entry index document HTML-escapes its content: %s", first)
	}

	moved := testContext()
	moved.MajorTorrents[0].InfoHashV2 = strings.Repeat("ef", 32)
	_, hash3, err := BuildEntryIndexDocument(moved)
	if err != nil {
		t.Fatalf("build moved: %v", err)
	}
	if hash3 == hash1 {
		t.Fatalf("the index document did not change when an entry moved")
	}
}

// v0.11 dropped the `type` discriminator: the container decides what the payload is. Standalone
// files are externalised by hash rather than base64'd into the manifest, so nothing in the
// published manifest should carry an `integrated.type` any more.
func TestStandaloneFilesAreExternalisedNotInlined(t *testing.T) {
	ctx := testContext()
	opts := testBuckets()
	doc, raw := buildDoc(t, ctx, opts)

	if strings.Contains(string(raw), `"type"`) {
		t.Fatalf("manifest still carries a legacy integrated.type field:\n%s", raw)
	}

	manifestHash := strings.Repeat("ab", 32)
	rawFile, ok := doc.Assets.DirectFile[manifestHash]
	if !ok {
		t.Fatalf("version_manifest_v2.json is not announced in assets.direct_file")
	}
	if rawFile.Delivery.Integrated != nil {
		t.Fatalf("version_manifest_v2.json is still inlined into the manifest")
	}
	wantURL := "https://cdn.example.com/mirror/assets/files/" + manifestHash
	if len(rawFile.Delivery.URL) != 1 || rawFile.Delivery.URL[0] != wantURL {
		t.Fatalf("direct_file delivery.url = %v, want %q", rawFile.Delivery.URL, wantURL)
	}
	if rawFile.Delivery.Magnetic != "" {
		t.Fatalf("assets.direct_file must not carry delivery.magnetic, got %q", rawFile.Delivery.Magnetic)
	}

	// The body must actually be published as an object under that name.
	sideObjects, err := (&Builder{}).SideObjects(ctx)
	if err != nil {
		t.Fatalf("side objects: %v", err)
	}
	found := false
	for _, so := range sideObjects {
		if so.RelativePath == "assets/files/"+manifestHash {
			found = true
			if string(so.Content) != string(ctx.RawFiles[0].Content) {
				t.Fatalf("published object body does not match the source file")
			}
			if so.SHA256Hex != manifestHash {
				t.Fatalf("published object hash = %s, want %s", so.SHA256Hex, manifestHash)
			}
		}
	}
	if !found {
		t.Fatalf("the announced direct_file object was never published; side objects = %+v", sideObjects)
	}

	// The rest of the v0.11 compatibility surface: bucket prefix in delivery.url, magnet with a
	// literal &tr=, and a top-level shape a v0.11 client can decode.
	torrent := doc.Assets.Torrents[strings.Repeat("cd", 32)]
	if want := "https://cdn.example.com/mirror/assets/torrents/" + strings.Repeat("cd", 32) + ".torrent"; torrent.Delivery.URL[0] != want {
		t.Fatalf("delivery.url = %q, want %q", torrent.Delivery.URL[0], want)
	}
	if !strings.Contains(torrent.Delivery.Magnetic, "&tr=https%3A%2F%2Ftracker.example.com%2Fannounce") {
		t.Fatalf("magnet link missing tracker: %s", torrent.Delivery.Magnetic)
	}
	if doc.FileType != "nscl/v0.11" || doc.Revision != 7 || doc.Namespace != "minecraft" {
		t.Fatalf("unexpected header: %+v", doc)
	}
	if doc.GenerateDate != "2026-11-28T12:00:00Z" {
		t.Fatalf("generateDate = %q, want ISO 8601 UTC", doc.GenerateDate)
	}
}

// inline_torrent still embeds the .torrent body, and that payload must decode back to the exact
// torrent bytes with no `type` discriminator beside it.
func TestInlineTorrentPayloadStillWorks(t *testing.T) {
	ctx := testContext()
	opts := testBuckets()
	opts.InlineTorrent = true
	doc, raw := buildDoc(t, ctx, opts)

	if strings.Contains(string(raw), `"type"`) {
		t.Fatalf("inline torrent carried a legacy integrated.type field:\n%s", raw)
	}
	torrent := doc.Assets.Torrents[strings.Repeat("cd", 32)]
	if torrent.Delivery.Integrated == nil {
		t.Fatalf("inline_torrent requested but no integrated payload was emitted")
	}
	decoded, err := base64.StdEncoding.DecodeString(torrent.Delivery.Integrated.Payload)
	if err != nil {
		t.Fatalf("payload is not valid base64: %v", err)
	}
	if string(decoded) != string(ctx.MajorTorrents[0].TorrentBytes) {
		t.Fatalf("payload = %q, want the torrent bytes %q", decoded, ctx.MajorTorrents[0].TorrentBytes)
	}
}

// The same hash in both containers makes the manifest invalid for every client, so the builder
// must refuse to emit it rather than publish something every client drops.
func TestHashInBothContainersIsRefused(t *testing.T) {
	ctx := testContext()
	ctx.MajorTorrents[0].InfoHashV2 = ctx.RawFiles[0].SHA256Hex
	if _, err := (&Builder{}).BuildNSCL(ctx, testBuckets()); err == nil {
		t.Fatalf("a hash listed in both assets.torrents and assets.direct_file must be refused")
	}
}

// assets.direct_file is mandatory even when there is nothing but the index document, and the
// manifest must still be encodable without HTML escaping (magnet links carry literal '&').
func TestEmptyRawFilesStillProduceValidManifest(t *testing.T) {
	ctx := testContext()
	ctx.RawFiles = nil
	doc, raw := buildDoc(t, ctx, testBuckets())

	if doc.Assets.DirectFile == nil {
		t.Fatalf("assets.direct_file must be present (at minimum the nsci document)")
	}
	if _, ok := doc.Assets.DirectFile[strings.TrimPrefix(doc.NSCI, "sha256:")]; !ok {
		t.Fatalf("the nsci document is missing from assets.direct_file")
	}
	if strings.Contains(string(raw), `\u0026`) {
		t.Fatalf("manifest HTML-escapes ampersands:\n%s", raw)
	}
}

func TestPathsLiveUnderSharedAssets(t *testing.T) {
	b := &Builder{}
	hash := strings.Repeat("cd", 32)
	// Only latest.json and its signature are per-namespace; everything the manifest points at is
	// shared, so adding a namespace or a second protocol version does not duplicate torrents.
	if got, want := b.NSCLRelativePath("minecraft"), "v011/minecraft/latest.json"; got != want {
		t.Fatalf("NSCLRelativePath = %q, want %q", got, want)
	}
	if got, want := b.VersionDir(), "v011"; got != want {
		t.Fatalf("VersionDir = %q, want %q", got, want)
	}
	if got, want := protocol.TorrentObjectPath(strings.ToUpper(hash)), "assets/torrents/"+hash+".torrent"; got != want {
		t.Fatalf("TorrentObjectPath = %q, want %q", got, want)
	}
	if got, want := protocol.TorrentObjectDir(), "assets/torrents/"; got != want {
		t.Fatalf("TorrentObjectDir = %q, want %q", got, want)
	}
	if got, want := protocol.NsciObjectPath(hash), "assets/nsci/"+hash+".json"; got != want {
		t.Fatalf("NsciObjectPath = %q, want %q", got, want)
	}
	if got, want := protocol.DirectFileObjectPath(hash), "assets/files/"+hash; got != want {
		t.Fatalf("DirectFileObjectPath = %q, want %q", got, want)
	}
}

// The same torrent bytes serve every namespace and protocol version, so their keys must not
// contain either. This is what lets two namespaces (or v010 + v011) publish the same
// `minecraft-1.21-full` as a single object.
func TestSharedObjectKeysCarryNoNamespaceOrVersion(t *testing.T) {
	hash := strings.Repeat("ab", 32)
	for _, key := range []string{
		protocol.TorrentObjectPath(hash),
		protocol.NsciObjectPath(hash),
		protocol.DirectFileObjectPath(hash),
	} {
		if !strings.HasPrefix(key, "assets/") {
			t.Fatalf("shared object key %q does not live under assets/", key)
		}
		for _, forbidden := range []string{"v010", "v011", "minecraft"} {
			if strings.Contains(key, forbidden) {
				t.Fatalf("shared object key %q mentions %q; it must be reachable from every namespace and version", key, forbidden)
			}
		}
	}
}
