package publisher

import (
	"context"
	"errors"
	"testing"
)

// flakyStorage fails the first n writes, then succeeds. existsAnswer is what Exists reports.
type flakyStorage struct {
	failures  int
	calls     int
	exists    bool
	putCalled int
}

func (f *flakyStorage) Name() string { return "flaky" }

func (f *flakyStorage) PutObject(_ context.Context, _ string, _ []byte, _ string) error {
	f.calls++
	f.putCalled++
	if f.calls <= f.failures {
		return errors.New("temporary storage failure")
	}
	return nil
}

func (f *flakyStorage) Exists(_ context.Context, _ string) (bool, error) { return f.exists, nil }

func (f *flakyStorage) GetObject(_ context.Context, _ string) ([]byte, error) { return nil, nil }

func (f *flakyStorage) DeleteObject(_ context.Context, _ string) error { return nil }

func (f *flakyStorage) ListObjects(_ context.Context, _ string) ([]string, error) { return nil, nil }

// TestPutWithRetryAbsorbsTransientFailures: a manifest published without its signature is a
// permanent break for every client, so a transient write failure must not end the cycle.
func TestPutWithRetryAbsorbsTransientFailures(t *testing.T) {
	fs := &flakyStorage{failures: 2, exists: true}
	if err := putWithRetry(context.Background(), fs, "v010/minecraft/latest.json.minisig", []byte("sig"), "text/plain"); err != nil {
		t.Fatalf("two transient failures should be retried, got: %v", err)
	}
	if fs.calls != 3 {
		t.Fatalf("put attempts = %d, want 3", fs.calls)
	}
}

// TestPutWithRetryGivesUpAfterRetries keeps the cycle bounded when the bucket is genuinely down.
func TestPutWithRetryGivesUpAfterRetries(t *testing.T) {
	fs := &flakyStorage{failures: 99}
	if err := putWithRetry(context.Background(), fs, "v010/minecraft/latest.json.minisig", []byte("sig"), "text/plain"); err == nil {
		t.Fatalf("a permanently failing bucket must surface an error")
	}
	if fs.calls != 4 {
		t.Fatalf("put attempts = %d, want 4 (one initial try plus three retries)", fs.calls)
	}
}

// TestPutWithRetryStopsOnCancelledContext: shutdown must not wait out the backoff schedule.
func TestPutWithRetryStopsOnCancelledContext(t *testing.T) {
	fs := &flakyStorage{failures: 99}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := putWithRetry(ctx, fs, "k", []byte("v"), ""); err == nil {
		t.Fatalf("a cancelled context must stop the retries")
	}
}
