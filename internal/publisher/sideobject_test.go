package publisher

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/NodeStoneDev/magneticflux/internal/config"
	"github.com/NodeStoneDev/magneticflux/internal/protocol"
	"github.com/NodeStoneDev/magneticflux/internal/protocol/v010"
	"github.com/NodeStoneDev/magneticflux/internal/protocol/v011"
	"github.com/NodeStoneDev/magneticflux/internal/signer"
)

// recordingStorage records the order in which keys were written and can pretend a key is already
// present in the bucket.
type recordingStorage struct {
	puts   []string
	exists map[string]bool
}

func (r *recordingStorage) Name() string { return "recording" }

func (r *recordingStorage) PutObject(_ context.Context, relPath string, data []byte, _ string) error {
	if len(data) == 0 {
		panic("published an empty object: " + relPath)
	}
	r.puts = append(r.puts, relPath)
	if r.exists != nil {
		r.exists[relPath] = true
	}
	return nil
}

func (r *recordingStorage) Exists(_ context.Context, relPath string) (bool, error) {
	return r.exists[relPath], nil
}

func (r *recordingStorage) GetObject(_ context.Context, _ string) ([]byte, error) { return nil, nil }

func (r *recordingStorage) DeleteObject(_ context.Context, _ string) error { return nil }

func (r *recordingStorage) ListObjects(_ context.Context, _ string) ([]string, error) {
	return nil, nil
}

func sideObjectBuildContext() *protocol.BuildContext {
	return &protocol.BuildContext{
		Namespace:    "minecraft",
		Revision:     3,
		GeneratedBy:  "test-worker",
		GenerateDate: time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC),
		RawFiles: []protocol.RawFileArtifact{{
			NormalizedURL: "https://piston-meta.mojang.com/mc/game/version_manifest_v2.json",
			SHA256Hex:     strings.Repeat("ab", 32),
			Content:       []byte(`{"latest":{"release":"1.21.4"}}`),
		}},
		MajorTorrents: []protocol.TorrentArtifact{{
			Major:        "1.21",
			Name:         "minecraft-1.21-full",
			InfoHashV2:   strings.Repeat("cd", 32),
			TorrentBytes: []byte("d4:infod4:name1:xe"),
			EntryURLs:    []string{"https://piston-meta.mojang.com/v1/packages/x/1.21.4.json"},
		}},
	}
}

// A client resolves `latest.nsci` immediately after reading the manifest. If the index object is
// uploaded after the manifest (or not at all), the pointer resolves to a 404 and every entry in it
// silently falls back to direct HTTPS — the single most likely way to break a v0.11 rollout.
func TestSideObjectsArePublishedBeforeTheManifest(t *testing.T) {
	storage := &recordingStorage{exists: map[string]bool{}}
	keyPair, err := signer.GenerateKeyPair()
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	bp := &BucketPublisher{
		Config: config.BucketConfig{
			Name:          "local-hk",
			PublicBaseURL: "https://hk-mirror.nodestone.io",
			Prefix:        "mirror",
		},
		Storage: storage,
	}

	if err := publishBucket(
		context.Background(),
		sideObjectBuildContext(),
		[]protocol.VersionBuilder{&v011.Builder{}},
		bp,
		[]string{"https://tracker.example.com/announce"},
		keyPair,
	); err != nil {
		t.Fatalf("publishBucket: %v", err)
	}

	index := -1
	manifest := -1
	for i, p := range storage.puts {
		switch {
		case strings.HasPrefix(p, "assets/nsci/") && strings.HasSuffix(p, ".json"):
			if index < 0 {
				index = i
			}
		case p == "v011/minecraft/latest.json":
			manifest = i
		}
	}
	if index < 0 {
		t.Fatalf("no nsci side object was uploaded; puts = %v", storage.puts)
	}
	if manifest < 0 {
		t.Fatalf("no latest.json was uploaded; puts = %v", storage.puts)
	}
	if index > manifest {
		t.Fatalf("side object uploaded at %d but the manifest at %d; the manifest must come last: %v", index, manifest, storage.puts)
	}
	if !strings.HasSuffix(storage.puts[len(storage.puts)-1], ".minisig") {
		t.Fatalf("the signature must be the last write, puts = %v", storage.puts)
	}

	// The uploaded object's name must be the hash of its own bytes: that is what makes the
	// "already present, skip" path safe.
	nsciName := strings.TrimSuffix(strings.TrimPrefix(storage.puts[index], "assets/nsci/"), ".json")
	hashOf := func(b []byte) string {
		sum := sha256.Sum256(b)
		return hex.EncodeToString(sum[:])
	}
	if hashOf(mustSideObject(t, sideObjectBuildContext(), storage.puts[index])) != nsciName {
		t.Fatalf("uploaded nsci object %q is not named after its own hash", nsciName)
	}
}

// mustSideObject returns the content the builder would publish at relPath.
func mustSideObject(t *testing.T, ctx *protocol.BuildContext, relPath string) []byte {
	t.Helper()
	sideObjects, err := (&v011.Builder{}).SideObjects(ctx)
	if err != nil {
		t.Fatalf("side objects: %v", err)
	}
	for _, so := range sideObjects {
		if so.RelativePath == relPath {
			return so.Content
		}
	}
	t.Fatalf("builder does not produce %s; it produces %+v", relPath, sideObjects)
	return nil
}

// An unchanged index keeps its hash, so its object is byte-identical to what is already in the
// bucket. Re-uploading it every revision would upload a several-hundred-KB object on every poll.
func TestExistingSideObjectIsNotReuploaded(t *testing.T) {
	ctx := sideObjectBuildContext()
	sideObjects, err := (&v011.Builder{}).SideObjects(ctx)
	if err != nil {
		t.Fatalf("side objects: %v", err)
	}

	storage := &recordingStorage{exists: map[string]bool{sideObjects[0].RelativePath: true}}
	keyPair, err := signer.GenerateKeyPair()
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	bp := &BucketPublisher{
		Config:  config.BucketConfig{Name: "local-hk", PublicBaseURL: "https://hk-mirror.nodestone.io"},
		Storage: storage,
	}
	if err := publishBucket(context.Background(), ctx, []protocol.VersionBuilder{&v011.Builder{}}, bp, nil, keyPair); err != nil {
		t.Fatalf("publishBucket: %v", err)
	}
	for _, p := range storage.puts {
		if strings.HasPrefix(p, "assets/nsci/") {
			t.Fatalf("an already-present side object was re-uploaded: %v", storage.puts)
		}
	}
	if len(storage.puts) == 0 {
		t.Fatalf("nothing was published")
	}
}

// The published manifest must point at the object that was actually published, under the bucket's
// own public base URL and prefix.
func TestPublishedManifestPointsAtTheSideObject(t *testing.T) {
	storage := &recordingStorage{exists: map[string]bool{}}
	keyPair, err := signer.GenerateKeyPair()
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	var manifestBytes []byte
	capturing := &captureStorage{recordingStorage: storage, onPut: func(p string, data []byte) {
		if p == "v011/minecraft/latest.json" {
			manifestBytes = append([]byte(nil), data...)
		}
	}}
	bp := &BucketPublisher{
		Config: config.BucketConfig{
			Name:          "local-hk",
			PublicBaseURL: "https://hk-mirror.nodestone.io",
			Prefix:        "mirror",
		},
		Storage: capturing,
	}
	if err := publishBucket(context.Background(), sideObjectBuildContext(), []protocol.VersionBuilder{&v011.Builder{}}, bp, nil, keyPair); err != nil {
		t.Fatalf("publishBucket: %v", err)
	}
	if manifestBytes == nil {
		t.Fatalf("latest.json was not captured")
	}

	var doc struct {
		NSCI   string `json:"nsci"`
		Assets struct {
			DirectFile map[string]struct {
				Delivery struct {
					URL []string `json:"url"`
				} `json:"delivery"`
			} `json:"direct_file"`
		} `json:"assets"`
	}
	if err := json.Unmarshal(manifestBytes, &doc); err != nil {
		t.Fatalf("unmarshal manifest: %v", err)
	}
	hash := strings.TrimPrefix(doc.NSCI, "sha256:")
	if len(hash) != 64 {
		t.Fatalf("nsci = %q, want a sha256 pointer", doc.NSCI)
	}
	rec, ok := doc.Assets.DirectFile[hash]
	if !ok {
		t.Fatalf("nsci hash %s missing from assets.direct_file", hash)
	}
	want := "https://hk-mirror.nodestone.io/mirror/assets/nsci/" + hash + ".json"
	if len(rec.Delivery.URL) != 1 || rec.Delivery.URL[0] != want {
		t.Fatalf("nsci delivery.url = %v, want %q", rec.Delivery.URL, want)
	}
	found := false
	for _, p := range storage.puts {
		if p == "assets/nsci/"+hash+".json" {
			found = true
		}
	}
	if !found {
		t.Fatalf("the manifest points at an object that was never published: %v", storage.puts)
	}
}

type captureStorage struct {
	*recordingStorage
	onPut func(relPath string, data []byte)
}

func (c *captureStorage) PutObject(ctx context.Context, relPath string, data []byte, contentType string) error {
	if c.onPut != nil {
		c.onPut(relPath, data)
	}
	return c.recordingStorage.PutObject(ctx, relPath, data, contentType)
}

// Everything except latest.json is shared: enabling a second protocol version must not upload the
// torrent a second time, and both manifests must point at the one shared object. Duplicating the
// torrent per version would double the bucket for no benefit, since the infohash already names the
// exact bytes both manifests describe.
func TestTorrentsAreSharedAcrossProtocolVersions(t *testing.T) {
	storage := &recordingStorage{exists: map[string]bool{}}
	keyPair, err := signer.GenerateKeyPair()
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	manifests := map[string][]byte{}
	capturing := &captureStorage{recordingStorage: storage, onPut: func(p string, data []byte) {
		if strings.HasSuffix(p, "/latest.json") {
			manifests[p] = append([]byte(nil), data...)
		}
	}}
	bp := &BucketPublisher{
		Config:  config.BucketConfig{Name: "local-hk", PublicBaseURL: "https://hk-mirror.nodestone.io"},
		Storage: capturing,
	}
	if err := publishBucket(
		context.Background(),
		sideObjectBuildContext(),
		[]protocol.VersionBuilder{&v010.Builder{}, &v011.Builder{}},
		bp,
		[]string{"https://tracker.example.com/announce"},
		keyPair,
	); err != nil {
		t.Fatalf("publishBucket: %v", err)
	}

	torrentPuts := 0
	for _, p := range storage.puts {
		if strings.HasPrefix(p, "assets/torrents/") {
			torrentPuts++
		}
	}
	if torrentPuts != 1 {
		t.Fatalf("the shared torrent was uploaded %d times for two protocol versions: %v", torrentPuts, storage.puts)
	}
	if len(manifests) != 2 {
		t.Fatalf("expected a manifest per protocol version, got %v", manifests)
	}

	// Both manifests must resolve the entry to the same shared object.
	hash := strings.Repeat("cd", 32)
	for path, raw := range manifests {
		if !bytes.Contains(raw, []byte("https://hk-mirror.nodestone.io/assets/torrents/"+hash+".torrent")) {
			t.Fatalf("%s does not point at the shared torrent object:\n%s", path, raw)
		}
	}
}
