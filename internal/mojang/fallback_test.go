package mojang

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/NodeStoneDev/magneticflux/internal/fetchmirror"
)

func newMojangFallbackServer(t *testing.T, handler http.HandlerFunc) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return srv
}

func mojangStatusHandler(status int, calls *atomic.Int32) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if calls != nil {
			calls.Add(1)
		}
		w.WriteHeader(status)
	}
}

func mojangBodyHandler(body []byte, calls *atomic.Int32) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if calls != nil {
			calls.Add(1)
		}
		_, _ = w.Write(body)
	}
}

func mojangDisconnectHandler(calls *atomic.Int32) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if calls != nil {
			calls.Add(1)
		}
		hijacker, ok := w.(http.Hijacker)
		if !ok {
			http.Error(w, "no hijacker", http.StatusInternalServerError)
			return
		}
		conn, _, err := hijacker.Hijack()
		if err == nil {
			_ = conn.Close()
		}
	}
}

func mojangHangHandler(calls *atomic.Int32) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if calls != nil {
			calls.Add(1)
		}
		<-r.Context().Done()
	}
}

func newMojangFallbackEngine(t *testing.T) *Engine {
	t.Helper()
	e := NewEngine(t.TempDir(), 2, 2*time.Second, 0)
	e.SetAllowPrivateEgress(true)
	e.SetRetryPolicy(1, time.Second)
	e.backoffBase = time.Millisecond
	return e
}

func mojangItem(t *testing.T, e *Engine, rawURL string, body []byte) *DownloadItem {
	t.Helper()
	sum := sha1.Sum(body)
	item, err := e.BuildDownloadItem(rawURL, hex.EncodeToString(sum[:]), int64(len(body)), false)
	if err != nil {
		t.Fatalf("BuildDownloadItem: %v", err)
	}
	return item
}

func mojangMirrorMounts(t *testing.T, officialURL string, mirrorBases ...string) map[string][]fetchmirror.Mount {
	t.Helper()
	u, err := url.Parse(officialURL)
	if err != nil {
		t.Fatalf("parse official URL: %v", err)
	}
	return map[string][]fetchmirror.Mount{
		u.Host: {{From: "", To: mirrorBases}},
	}
}

func mojangMirrorTable(t *testing.T, officialURL string, probeTimeout time.Duration, mirrorBases ...string) *fetchmirror.Table {
	t.Helper()
	return fetchmirror.NewTable(mojangMirrorMounts(t, officialURL, mirrorBases...), fetchmirror.Options{
		ProbeTimeout: probeTimeout,
		Cooldown:     time.Minute,
	})
}

func assertNoTempFiles(t *testing.T, cacheDir string) {
	t.Helper()
	err := filepath.WalkDir(cacheDir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() && strings.Contains(d.Name(), ".tmp.") {
			t.Errorf("leftover temporary file: %s", path)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk cache dir: %v", err)
	}
}

func TestDownloadFallsBackToMirror(t *testing.T) {
	good := []byte("fallback-good-payload")
	badSameLen := append([]byte(nil), good...)
	badSameLen[0] ^= 0xff
	truncated := good[:len(good)-3]
	cases := []struct {
		name     string
		official func(*atomic.Int32) http.HandlerFunc
	}{
		{"official 500", func(calls *atomic.Int32) http.HandlerFunc {
			return mojangStatusHandler(http.StatusInternalServerError, calls)
		}},
		{"official disconnect", mojangDisconnectHandler},
		{"official hang", mojangHangHandler},
		{"official sha1 mismatch", func(calls *atomic.Int32) http.HandlerFunc { return mojangBodyHandler(badSameLen, calls) }},
		{"official size mismatch", func(calls *atomic.Int32) http.HandlerFunc { return mojangBodyHandler(truncated, calls) }},
	}
	ctx := context.Background()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var officialCalls, mirrorCalls atomic.Int32
			official := newMojangFallbackServer(t, tc.official(&officialCalls))
			mirror := newMojangFallbackServer(t, mojangBodyHandler(good, &mirrorCalls))
			e := newMojangFallbackEngine(t)
			officialURL := official.URL + "/files/artifact.jar"
			item := mojangItem(t, e, officialURL, good)
			control := mojangItem(t, e, officialURL, good)
			e.SetFetchMirrors(mojangMirrorTable(t, officialURL, 40*time.Millisecond, mirror.URL))

			start := time.Now()
			if err := e.DownloadBatch(ctx, []*DownloadItem{item}); err != nil {
				t.Fatalf("DownloadBatch: %v", err)
			}
			if elapsed := time.Since(start); elapsed > 2*time.Second {
				t.Fatalf("download took %s, want prompt fallback", elapsed)
			}
			if officialCalls.Load() == 0 {
				t.Fatal("official URL was never tried")
			}
			if mirrorCalls.Load() == 0 {
				t.Fatal("mirror was never tried")
			}
			if item.LocalPath != control.LocalPath || item.RelKey != control.RelKey ||
				item.NormalizedURL != control.NormalizedURL || strings.Join(item.Segments, "/") != strings.Join(control.Segments, "/") {
				t.Fatalf("cache identity changed: got path=%q rel=%q url=%q segments=%v; want path=%q rel=%q url=%q segments=%v",
					item.LocalPath, item.RelKey, item.NormalizedURL, item.Segments,
					control.LocalPath, control.RelKey, control.NormalizedURL, control.Segments)
			}
			got, err := os.ReadFile(item.LocalPath)
			if err != nil {
				t.Fatalf("read cached artifact: %v", err)
			}
			if string(got) != string(good) {
				t.Fatalf("cached bytes = %q, want %q", got, good)
			}
			assertNoTempFiles(t, filepath.Dir(e.cacheFilesDir))
		})
	}
}

func TestDownloadFallbackRejectsBadMirrorContent(t *testing.T) {
	good := []byte("fallback-good-payload")
	bad := append([]byte(nil), good...)
	bad[0] ^= 0xff
	ctx := context.Background()

	t.Run("next mirror succeeds", func(t *testing.T) {
		var officialCalls, mirror1Calls, mirror2Calls atomic.Int32
		official := newMojangFallbackServer(t, mojangStatusHandler(http.StatusBadGateway, &officialCalls))
		mirror1 := newMojangFallbackServer(t, mojangBodyHandler(bad, &mirror1Calls))
		mirror2 := newMojangFallbackServer(t, mojangBodyHandler(good, &mirror2Calls))
		e := newMojangFallbackEngine(t)
		officialURL := official.URL + "/files/artifact.jar"
		item := mojangItem(t, e, officialURL, good)
		e.SetFetchMirrors(mojangMirrorTable(t, officialURL, 40*time.Millisecond, mirror1.URL, mirror2.URL))

		if err := e.DownloadBatch(ctx, []*DownloadItem{item}); err != nil {
			t.Fatalf("DownloadBatch: %v", err)
		}
		if officialCalls.Load() == 0 || mirror1Calls.Load() != 1 || mirror2Calls.Load() != 1 {
			t.Fatalf("requests official=%d mirror1=%d mirror2=%d, want official>0, 1, 1",
				officialCalls.Load(), mirror1Calls.Load(), mirror2Calls.Load())
		}
		got, err := os.ReadFile(item.LocalPath)
		if err != nil {
			t.Fatalf("read cached artifact: %v", err)
		}
		if string(got) != string(good) {
			t.Fatalf("cached bytes = %q, want %q", got, good)
		}
		assertNoTempFiles(t, filepath.Dir(e.cacheFilesDir))
	})

	t.Run("all mirrors bad reports error", func(t *testing.T) {
		var officialCalls, mirror1Calls, mirror2Calls atomic.Int32
		official := newMojangFallbackServer(t, mojangStatusHandler(http.StatusBadGateway, &officialCalls))
		mirror1 := newMojangFallbackServer(t, mojangBodyHandler(bad, &mirror1Calls))
		mirror2 := newMojangFallbackServer(t, mojangBodyHandler(bad, &mirror2Calls))
		e := newMojangFallbackEngine(t)
		officialURL := official.URL + "/files/artifact.jar"
		item := mojangItem(t, e, officialURL, good)
		e.SetFetchMirrors(mojangMirrorTable(t, officialURL, 40*time.Millisecond, mirror1.URL, mirror2.URL))

		err := e.DownloadBatch(ctx, []*DownloadItem{item})
		if err == nil {
			t.Fatal("DownloadBatch accepted bad mirror content")
		}
		if !strings.Contains(err.Error(), "failed on all candidates") || !strings.Contains(err.Error(), "sha1 mismatch") {
			t.Fatalf("error %q lacks candidate context or validation failure", err)
		}
		if mirror1Calls.Load() != 1 || mirror2Calls.Load() != 1 {
			t.Fatalf("mirror attempts = %d/%d, want 1/1", mirror1Calls.Load(), mirror2Calls.Load())
		}
		if _, statErr := os.Stat(item.LocalPath); statErr == nil {
			t.Fatalf("bad content left a cache file at %s", item.LocalPath)
		}
		assertNoTempFiles(t, filepath.Dir(e.cacheFilesDir))
	})
}

func TestDownloadWithoutMirrorsKeepsLegacyBehavior(t *testing.T) {
	good := []byte("fallback-good-payload")
	ctx := context.Background()

	t.Run("no table error and zero mirror requests", func(t *testing.T) {
		var officialCalls, mirrorCalls atomic.Int32
		official := newMojangFallbackServer(t, mojangStatusHandler(http.StatusInternalServerError, &officialCalls))
		mirror := newMojangFallbackServer(t, mojangBodyHandler(good, &mirrorCalls))
		_ = mirror
		e := newMojangFallbackEngine(t)
		officialURL := official.URL + "/files/artifact.jar"
		item := mojangItem(t, e, officialURL, good)
		err := e.DownloadBatch(ctx, []*DownloadItem{item})
		if err == nil {
			t.Fatal("DownloadBatch succeeded against an official 500 without mirrors")
		}
		if !strings.Contains(err.Error(), "failed after 1 attempts") || !strings.Contains(err.Error(), "HTTP 500 from") {
			t.Fatalf("error %q does not match the legacy retry/status message", err)
		}
		if officialCalls.Load() != 1 || mirrorCalls.Load() != 0 {
			t.Fatalf("calls official=%d mirror=%d, want 1/0", officialCalls.Load(), mirrorCalls.Load())
		}
	})

	t.Run("healthy official ignores configured mirrors", func(t *testing.T) {
		var officialCalls, mirrorCalls atomic.Int32
		official := newMojangFallbackServer(t, mojangBodyHandler(good, &officialCalls))
		mirror := newMojangFallbackServer(t, mojangBodyHandler(good, &mirrorCalls))
		e := newMojangFallbackEngine(t)
		officialURL := official.URL + "/files/artifact.jar"
		item := mojangItem(t, e, officialURL, good)
		control := mojangItem(t, e, officialURL, good)
		e.SetFetchMirrors(mojangMirrorTable(t, officialURL, 40*time.Millisecond, mirror.URL))

		if err := e.DownloadBatch(ctx, []*DownloadItem{item}); err != nil {
			t.Fatalf("DownloadBatch: %v", err)
		}
		if mirrorCalls.Load() != 0 {
			t.Fatalf("healthy official download made %d mirror requests", mirrorCalls.Load())
		}
		if item.LocalPath != control.LocalPath {
			t.Fatalf("LocalPath = %q, want %q", item.LocalPath, control.LocalPath)
		}
	})
}

func TestFetchRawFallsBackToMirror(t *testing.T) {
	doc := []byte(`{"versions":[]}`)
	other := []byte(`{"versions":["mirror"]}`)
	ctx := context.Background()

	t.Run("official 500", func(t *testing.T) {
		var officialCalls, mirrorCalls atomic.Int32
		official := newMojangFallbackServer(t, mojangStatusHandler(http.StatusInternalServerError, &officialCalls))
		mirror := newMojangFallbackServer(t, mojangBodyHandler(doc, &mirrorCalls))
		e := newMojangFallbackEngine(t)
		rawURL := official.URL + "/docs/manifest.json"
		e.SetFetchMirrors(mojangMirrorTable(t, rawURL, 40*time.Millisecond, mirror.URL))

		got, err := e.FetchRaw(ctx, rawURL)
		if err != nil {
			t.Fatalf("FetchRaw: %v", err)
		}
		if string(got) != string(doc) {
			t.Fatalf("FetchRaw = %q, want %q", got, doc)
		}
		if officialCalls.Load() == 0 || mirrorCalls.Load() == 0 {
			t.Fatalf("calls official=%d mirror=%d, want both > 0", officialCalls.Load(), mirrorCalls.Load())
		}
	})

	t.Run("official hang is bounded", func(t *testing.T) {
		var officialCalls, mirrorCalls atomic.Int32
		official := newMojangFallbackServer(t, mojangHangHandler(&officialCalls))
		mirror := newMojangFallbackServer(t, mojangBodyHandler(doc, &mirrorCalls))
		e := newMojangFallbackEngine(t)
		rawURL := official.URL + "/docs/manifest.json"
		e.SetFetchMirrors(mojangMirrorTable(t, rawURL, 40*time.Millisecond, mirror.URL))

		start := time.Now()
		got, err := e.FetchRaw(ctx, rawURL)
		if err != nil {
			t.Fatalf("FetchRaw: %v", err)
		}
		if time.Since(start) > 2*time.Second {
			t.Fatalf("hung FetchRaw took %s, want prompt fallback", time.Since(start))
		}
		if string(got) != string(doc) {
			t.Fatalf("FetchRaw = %q, want %q", got, doc)
		}
		if officialCalls.Load() != 1 || mirrorCalls.Load() != 1 {
			t.Fatalf("calls official=%d mirror=%d, want 1/1", officialCalls.Load(), mirrorCalls.Load())
		}
	})

	t.Run("healthy official ignores mirror", func(t *testing.T) {
		var mirrorCalls atomic.Int32
		official := newMojangFallbackServer(t, mojangBodyHandler(doc, nil))
		mirror := newMojangFallbackServer(t, mojangBodyHandler(other, &mirrorCalls))
		e := newMojangFallbackEngine(t)
		rawURL := official.URL + "/docs/manifest.json"
		e.SetFetchMirrors(mojangMirrorTable(t, rawURL, 40*time.Millisecond, mirror.URL))

		got, err := e.FetchRaw(ctx, rawURL)
		if err != nil {
			t.Fatalf("FetchRaw: %v", err)
		}
		if string(got) != string(doc) {
			t.Fatalf("FetchRaw = %q, want official %q", got, doc)
		}
		if mirrorCalls.Load() != 0 {
			t.Fatalf("healthy FetchRaw made %d mirror requests", mirrorCalls.Load())
		}
	})

	t.Run("official 404 is authoritative", func(t *testing.T) {
		var mirrorCalls atomic.Int32
		official := newMojangFallbackServer(t, mojangStatusHandler(http.StatusNotFound, nil))
		mirror := newMojangFallbackServer(t, mojangBodyHandler(doc, &mirrorCalls))
		e := newMojangFallbackEngine(t)
		rawURL := official.URL + "/docs/manifest.json"
		e.SetFetchMirrors(mojangMirrorTable(t, rawURL, 40*time.Millisecond, mirror.URL))

		_, err := e.FetchRaw(ctx, rawURL)
		if err == nil || !strings.Contains(err.Error(), "returned status 404") {
			t.Fatalf("FetchRaw error = %v, want 404", err)
		}
		if mirrorCalls.Load() != 0 {
			t.Fatalf("official 404 contacted mirror %d times", mirrorCalls.Load())
		}
	})

	t.Run("no table keeps old error", func(t *testing.T) {
		var mirrorCalls atomic.Int32
		official := newMojangFallbackServer(t, mojangStatusHandler(http.StatusInternalServerError, nil))
		mirror := newMojangFallbackServer(t, mojangBodyHandler(doc, &mirrorCalls))
		_ = mirror
		e := newMojangFallbackEngine(t)
		_, err := e.FetchRaw(ctx, official.URL+"/docs/manifest.json")
		if err == nil || !strings.Contains(err.Error(), "returned status 500") {
			t.Fatalf("FetchRaw error = %v, want legacy status error", err)
		}
		if mirrorCalls.Load() != 0 {
			t.Fatalf("FetchRaw without mirrors made %d mirror requests", mirrorCalls.Load())
		}
	})
}

func TestFetchRawSharesHostDegradationState(t *testing.T) {
	doc := []byte(`{"ok":true}`)
	var officialCalls, mirrorCalls atomic.Int32
	official := newMojangFallbackServer(t, mojangHangHandler(&officialCalls))
	mirror := newMojangFallbackServer(t, mojangBodyHandler(doc, &mirrorCalls))
	e := newMojangFallbackEngine(t)
	rawURL := official.URL + "/docs/manifest.json"
	e.SetFetchMirrors(mojangMirrorTable(t, rawURL, 40*time.Millisecond, mirror.URL))
	ctx := context.Background()

	start := time.Now()
	for i := 0; i < 2; i++ {
		got, err := e.FetchRaw(ctx, rawURL)
		if err != nil {
			t.Fatalf("FetchRaw %d: %v", i, err)
		}
		if string(got) != string(doc) {
			t.Fatalf("FetchRaw %d = %q, want %q", i, got, doc)
		}
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("two requests took %s, want one short probe timeout", elapsed)
	}
	if officialCalls.Load() != 1 {
		t.Fatalf("official calls = %d, want 1 after host degradation", officialCalls.Load())
	}
	if mirrorCalls.Load() != 2 {
		t.Fatalf("mirror calls = %d, want 2", mirrorCalls.Load())
	}
}
