package state

import (
	"path/filepath"
	"testing"
)

func newStore(t *testing.T) (*Store, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "state.json")
	s, err := LoadStore(path)
	if err != nil {
		t.Fatalf("load store: %v", err)
	}
	return s, path
}

// TestPublishPendingSurvivesReload is the core of the retry guarantee: the intent to publish has
// to be on disk before the first byte is uploaded, so a crash or a bucket failure is retried by
// the next process instead of being forgotten.
func TestPublishPendingSurvivesReload(t *testing.T) {
	s, path := newStore(t)
	if s.PublishPending() {
		t.Fatalf("a fresh store must not be pending")
	}
	rev, err := s.NextRevision("deadbeef")
	if err != nil {
		t.Fatalf("next revision: %v", err)
	}
	if err := s.MarkPublishPending(); err != nil {
		t.Fatalf("mark pending: %v", err)
	}
	if err := s.RecordPublishFailure("bucket b is down"); err != nil {
		t.Fatalf("record failure: %v", err)
	}

	reloaded, err := LoadStore(path)
	if err != nil {
		t.Fatalf("reload store: %v", err)
	}
	if !reloaded.PublishPending() {
		t.Fatalf("pending flag was lost across a restart: the next cycle would skip the publish")
	}
	if got := reloaded.Revision(); got != rev {
		t.Fatalf("revision = %d, want %d", got, rev)
	}
	if got := reloaded.Health().LastPublishError; got != "bucket b is down" {
		t.Fatalf("last publish error = %q, want it recorded", got)
	}
	if got := reloaded.Health().PublishedRevision; got != 0 {
		t.Fatalf("published revision = %d, want 0 while the publish is still pending", got)
	}

	if err := reloaded.MarkPublished(rev); err != nil {
		t.Fatalf("mark published: %v", err)
	}
	again, err := LoadStore(path)
	if err != nil {
		t.Fatalf("reload store: %v", err)
	}
	if again.PublishPending() {
		t.Fatalf("a successful publish must clear the pending flag")
	}
	if got := again.Health().PublishedRevision; got != rev {
		t.Fatalf("published revision = %d, want %d", got, rev)
	}
	if got := again.Health().LastPublishError; got != "" {
		t.Fatalf("last publish error = %q, want it cleared", got)
	}
}

// TestAdoptRevisionOnlyMovesForward protects the revision against a lost or restored-old state
// file: adopting must raise the stored revision to what the buckets already serve, never lower it.
func TestAdoptRevisionOnlyMovesForward(t *testing.T) {
	s, path := newStore(t)
	if _, err := s.NextRevision("h1"); err != nil {
		t.Fatal(err)
	}
	if err := s.AdoptRevision(5); err != nil {
		t.Fatalf("adopt: %v", err)
	}
	if got := s.Revision(); got != 5 {
		t.Fatalf("revision = %d, want 5", got)
	}
	if !s.PublishPending() {
		t.Fatalf("adopting a revision must request a publish")
	}
	if err := s.AdoptRevision(3); err != nil {
		t.Fatalf("adopt backwards: %v", err)
	}
	if got := s.Revision(); got != 5 {
		t.Fatalf("adopting a lower revision moved it backwards to %d", got)
	}

	reloaded, err := LoadStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := reloaded.Revision(); got != 5 {
		t.Fatalf("adopted revision was not persisted: got %d", got)
	}
}

// TestPinSigningKeyRejectsSilentRotation: a swapped key makes every client reject the manifest,
// while the provider keeps reporting success, so it has to be a hard error.
func TestPinSigningKeyRejectsSilentRotation(t *testing.T) {
	s, path := newStore(t)
	if err := s.PinSigningKey("RWTmcTuHIoKko/Qw5N8jULNKOVpIaUHsxxRFnkMjxHBrKhu8FeCNcesd"); err != nil {
		t.Fatalf("pin first key: %v", err)
	}
	if err := s.PinSigningKey("RWTmcTuHIoKko/Qw5N8jULNKOVpIaUHsxxRFnkMjxHBrKhu8FeCNcesd"); err != nil {
		t.Fatalf("pinning the same key twice must be fine: %v", err)
	}
	if err := s.PinSigningKey("RWScxAVXZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZ"); err == nil {
		t.Fatalf("a changed signing key must be refused")
	}
	reloaded, err := LoadStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := reloaded.PinnedSigningKey(); got != "RWTmcTuHIoKko/Qw5N8jULNKOVpIaUHsxxRFnkMjxHBrKhu8FeCNcesd" {
		t.Fatalf("pinned key = %q, want the first one", got)
	}
}
