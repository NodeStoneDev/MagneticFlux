package mojang

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// newRetryEngine is newIntegrityEngine with a fast retry policy so the suite does not sleep for the
// production backoff.
func newRetryEngine(t *testing.T, handler http.HandlerFunc) (*Engine, *httptest.Server) {
	t.Helper()
	e, srv := newIntegrityEngine(t, handler)
	e.backoffBase = time.Millisecond
	return e, srv
}

func mustItem(t *testing.T, e *Engine, rawURL string, body []byte) *DownloadItem {
	t.Helper()
	sum := sha1.Sum(body)
	item, err := e.BuildDownloadItem(rawURL, hex.EncodeToString(sum[:]), int64(len(body)), false)
	if err != nil {
		t.Fatalf("BuildDownloadItem: %v", err)
	}
	return item
}

// TestPermanentStatusIsNotRetried pins the classification that keeps a dead CDN object from being
// requested five times every cycle: a 404 will still be a 404 on the next attempt.
func TestPermanentStatusIsNotRetried(t *testing.T) {
	var calls atomic.Int32
	e, srv := newRetryEngine(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		http.NotFound(w, r)
	})

	item := mustItem(t, e, srv.URL+"/missing.jar", []byte("never served"))
	err := e.EnsureDownloaded(context.Background(), item)
	if err == nil {
		t.Fatal("EnsureDownloaded accepted a 404")
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("server saw %d requests, want 1: a 404 was retried", got)
	}
	if !strings.Contains(err.Error(), "not retrying") {
		t.Fatalf("error %q does not say the failure is permanent", err)
	}
}

// TestTransientFailureIsRetriedUntilSuccess covers the case that actually matters in production: a
// connection reset mid-download must not fail the whole cycle.
func TestTransientFailureIsRetriedUntilSuccess(t *testing.T) {
	body := []byte("a library jar that is fine on the third try")
	var calls atomic.Int32
	e, srv := newRetryEngine(t, func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) < 3 {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		_, _ = w.Write(body)
	})

	item := mustItem(t, e, srv.URL+"/lib.jar", body)
	if err := e.EnsureDownloaded(context.Background(), item); err != nil {
		t.Fatalf("EnsureDownloaded: %v", err)
	}
	if got := calls.Load(); got != 3 {
		t.Fatalf("server saw %d requests, want 3", got)
	}
}

// TestAttemptsAreBounded makes sure the retry loop terminates and reports the configured budget
// rather than an arbitrary hard-coded one.
func TestAttemptsAreBounded(t *testing.T) {
	var calls atomic.Int32
	e, srv := newRetryEngine(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	})
	e.SetRetryPolicy(4, 0)

	item := mustItem(t, e, srv.URL+"/lib.jar", []byte("whatever"))
	err := e.EnsureDownloaded(context.Background(), item)
	if err == nil {
		t.Fatal("EnsureDownloaded succeeded against a server that only returns 500")
	}
	if got := calls.Load(); got != 4 {
		t.Fatalf("server saw %d requests, want 4", got)
	}
	if !strings.Contains(err.Error(), "failed after 4 attempts") {
		t.Fatalf("error %q does not report the attempt budget", err)
	}
}

// TestStalledTransferIsAborted is the regression test for the production failure that started this:
// a 60s total request timeout killed a 30 MB client.jar on every attempt. Transfers are now bounded
// by progress, so a peer that sends headers and then goes quiet must be abandoned quickly instead of
// hanging forever — and a slow-but-alive transfer must not be.
func TestStalledTransferIsAborted(t *testing.T) {
	e, srv := newRetryEngine(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "10485760")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("partial"))
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		<-r.Context().Done()
	})
	e.SetRetryPolicy(1, 150*time.Millisecond)

	item := mustItem(t, e, srv.URL+"/big.jar", make([]byte, 10485760))
	start := time.Now()
	err := e.EnsureDownloaded(context.Background(), item)
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("EnsureDownloaded accepted a truncated body")
	}
	if !strings.Contains(err.Error(), "stalled") {
		t.Fatalf("error %q does not mention the stall", err)
	}
	if elapsed > 10*time.Second {
		t.Fatalf("stalled transfer took %s to abort", elapsed)
	}
}
