package fetchmirror

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/NodeStoneDev/magneticflux/internal/norm"
)

func normalize(t *testing.T, rawURL string) (string, []string) {
	t.Helper()
	normalized, segments, err := norm.NormalizeURL(rawURL)
	if err != nil {
		t.Fatalf("NormalizeURL(%q): %v", rawURL, err)
	}
	return normalized, segments
}

func TestCandidatesLongestFromAndOrder(t *testing.T) {
	table := NewTable(map[string][]Mount{
		"a.example": {
			{From: "", To: []string{"https://root.example/r"}},
			{From: "x/", To: []string{"https://prefix.example/m"}},
			{From: "x/y", To: []string{"https://exact.example/m"}},
			{From: "x/y/", To: []string{"https://slash.example/m"}},
			{From: "/bad", To: []string{"https://bad.example/m"}},
			{From: "bad//", To: []string{"https://bad.example/m"}},
			{From: "bad/../z", To: []string{"https://bad.example/m"}},
		},
	}, Options{})

	cases := []struct {
		name   string
		rawURL string
		want   []string
	}{
		{
			name:   "prefix mount wins over root and exact-only shorter mount",
			rawURL: "https://a.example/x/y/z.jar",
			want:   []string{"https://slash.example/m/z.jar"},
		},
		{
			name:   "exact mount wins when subpath equals it",
			rawURL: "https://a.example/x/y",
			want:   []string{"https://exact.example/m"},
		},
		{
			name:   "segment boundary is respected",
			rawURL: "https://a.example/x/yz/f.jar",
			want:   []string{"https://prefix.example/m/yz/f.jar"},
		},
		{
			name:   "package-looking prefix does not match inside a segment",
			rawURL: "https://a.example/xyz/f.jar",
			want:   []string{"https://root.example/r/xyz/f.jar"},
		},
		{
			name:   "empty from is root mount",
			rawURL: "https://a.example/other/z.jar",
			want:   []string{"https://root.example/r/other/z.jar"},
		},
		{
			name:   "invalid mounts never match",
			rawURL: "https://a.example/bad/z.jar",
			want:   []string{"https://root.example/r/bad/z.jar"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			normalized, segments := normalize(t, tc.rawURL)
			got := table.Candidates(normalized, segments)
			if len(got) != len(tc.want) {
				t.Fatalf("Candidates(%q) = %q, want %q", tc.rawURL, got, tc.want)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Fatalf("Candidates(%q)[%d] = %q, want %q", tc.rawURL, i, got[i], tc.want[i])
				}
			}
		})
	}
}

func TestCandidatesEncodingAndTemplates(t *testing.T) {
	table := NewTable(map[string][]Mount{
		"b.example": {
			{From: "x/", To: []string{
				"https://mirror.example/base",
				"https://mirror.example/base",
				"https://mirror.example/base2",
				"https://mirror.example/${NAMESPACE}",
				"https://mirror.example/lit$$eral",
				"https://b.example/x", // official URL after tail expansion: deduped
				"https://mirror.example/$${NAMESPACE}",
				"https://mirror.example/${PROVIDER_URL}/x",
				"https://mirror.example/bad?query",
				"https://mirror.example/trailing/",
				"ftp://mirror.example/file",
				"https://user@mirror.example/base",
			}},
		},
		"tpl.example": {
			{From: "", To: []string{"${PROVIDER_URL}/m", "https://ok.example/m/${REVISION}", "https://ok.example/$$"}},
		},
	}, Options{})

	normalized, segments := normalize(t, "https://b.example/x/a%20b/c%25d.jar")
	got := table.Candidates(normalized, segments)
	want := []string{
		"https://mirror.example/base/a%20b/c%25d.jar",
		"https://mirror.example/base2/a%20b/c%25d.jar",
		"https://mirror.example/lit$eral/a%20b/c%25d.jar",
	}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("Candidates with templates = %q, want %q", got, want)
	}

	normalized, segments = normalize(t, "https://tpl.example/p/file.jar")
	got = table.Candidates(normalized, segments)
	want = []string{"https://ok.example/$/p/file.jar"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("template-only candidates = %q, want %q", got, want)
	}
}

func TestCandidatesDedupesOfficialURL(t *testing.T) {
	table := NewTable(map[string][]Mount{
		"b.example": {{From: "x/", To: []string{"https://b.example/x", "https://b.example/x"}}},
	}, Options{})
	normalized, segments := normalize(t, "https://b.example/x/f.jar")
	if got := table.Candidates(normalized, segments); len(got) != 0 {
		t.Fatalf("Candidates included the official URL: %q", got)
	}
}

func TestCandidatesNoEntriesAndEmptyTo(t *testing.T) {
	table := NewTable(map[string][]Mount{
		"empty.example": {{From: "", To: []string{}}},
		"bad.example":   {{From: "/leading", To: []string{"https://m.example"}}},
		"port.example:8443": {
			{From: "", To: []string{"https://port-mirror.example/m"}},
		},
	}, Options{})

	normalized, segments := normalize(t, "https://empty.example/a.jar")
	if got := table.Candidates(normalized, segments); len(got) != 0 {
		t.Fatalf("to: [] produced candidates %q", got)
	}
	normalized, segments = normalize(t, "https://unknown.example/a.jar")
	if got := table.Candidates(normalized, segments); len(got) != 0 {
		t.Fatalf("unknown host produced candidates %q", got)
	}
	normalized, segments = normalize(t, "https://bad.example/a.jar")
	if got := table.Candidates(normalized, segments); len(got) != 0 {
		t.Fatalf("invalid from produced candidates %q", got)
	}
	normalized, segments = normalize(t, "https://port.example:8443/a.jar")
	got := table.Candidates(normalized, segments)
	want := []string{"https://port-mirror.example/m/a.jar"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("host:port candidates = %q, want %q", got, want)
	}

	var nilTable *Table
	normalized, segments = normalize(t, "https://port.example:8443/a.jar")
	if got := nilTable.Candidates(normalized, segments); len(got) != 0 {
		t.Fatalf("nil table produced candidates %q", got)
	}
	if !nilTable.Empty() || nilTable.MirrorFirst("x") {
		t.Fatal("nil table should behave as empty and never degraded")
	}
	if !NewTable(nil, Options{}).Empty() {
		t.Fatal("empty table should report Empty")
	}
	if !NewTable(map[string][]Mount{"h": {{From: "", To: []string{}}}}, Options{}).Empty() {
		t.Fatal("table with only to: [] entries should report Empty")
	}
}

func TestCandidatesSkipsUnsafeBases(t *testing.T) {
	table := NewTable(map[string][]Mount{
		"h.example": {{
			From: "",
			To: []string{
				"https://ok.example/m",
				"https://ok.example/bad?query",
				"https://ok.example/trailing/",
				"ftp://ok.example/file",
				"https://user@ok.example/base",
				"/relative/path",
				"https:///nohost",
				"https://ok.example/hash#frag",
				"https://ok.example/back\\slash",
			},
		}},
	}, Options{})
	normalized, segments := normalize(t, "https://h.example/x")
	got := table.Candidates(normalized, segments)
	if len(got) != 1 || got[0] != "https://ok.example/m/x" {
		t.Fatalf("Candidates = %q, want only https://ok.example/m/x", got)
	}
}

func TestHealthCooldownAndRecovery(t *testing.T) {
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	table := NewTable(map[string][]Mount{
		"h.example": {{From: "", To: []string{"https://m.example"}}},
	}, Options{
		Cooldown: 10 * time.Second,
		Now:      func() time.Time { return now },
	})
	if table.MirrorFirst("h.example") {
		t.Fatal("fresh host must be official-first")
	}
	table.RecordOfficialFailure("h.example")
	if !table.MirrorFirst("h.example") {
		t.Fatal("failed host must be mirror-first")
	}
	// Host keys are case-insensitive, matching NCP's lowercase authority segment.
	if !table.MirrorFirst("H.EXAMPLE") {
		t.Fatal("host lookup should be case-insensitive")
	}
	now = now.Add(9 * time.Second)
	if !table.MirrorFirst("h.example") {
		t.Fatal("host recovered before the cooldown expired")
	}
	now = now.Add(time.Second)
	if table.MirrorFirst("h.example") {
		t.Fatal("host must retry official after the cooldown")
	}
	// Expiry is cleared, so a second failure starts a fresh window.
	table.RecordOfficialFailure("h.example")
	now = now.Add(5 * time.Second)
	if !table.MirrorFirst("h.example") {
		t.Fatal("second failure did not start a fresh cooldown")
	}
	table.RecordOfficialSuccess("h.example")
	if table.MirrorFirst("h.example") {
		t.Fatal("official success must clear degradation")
	}
	// Repeated failures extend the cooldown from the latest failure.
	table.RecordOfficialFailure("h.example")
	now = now.Add(8 * time.Second)
	table.RecordOfficialFailure("h.example")
	now = now.Add(8 * time.Second)
	if !table.MirrorFirst("h.example") {
		t.Fatal("repeated failure should extend the cooldown")
	}
	now = now.Add(2 * time.Second)
	if table.MirrorFirst("h.example") {
		t.Fatal("extended cooldown did not expire")
	}
}

func TestTableConcurrentAccess(t *testing.T) {
	table := NewTable(map[string][]Mount{
		"h.example": {
			{From: "", To: []string{"https://m1.example", "https://m2.example"}},
			{From: "p/", To: []string{"https://m3.example"}},
		},
	}, Options{Cooldown: time.Millisecond})
	normalized, segments := normalize(t, "https://h.example/p/f.jar")
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				switch (i + j) % 5 {
				case 0:
					table.RecordOfficialFailure("h.example")
				case 1:
					table.RecordOfficialSuccess("h.example")
				case 2:
					_ = table.MirrorFirst("h.example")
				case 3:
					if got := table.Candidates(normalized, segments); len(got) != 1 || got[0] != "https://m3.example/f.jar" {
						t.Errorf("concurrent Candidates = %q", got)
					}
				case 4:
					_ = table.ProbeTimeout()
				}
				time.Sleep(time.Microsecond)
			}
		}(i)
	}
	wg.Wait()
}

type doerFunc func(*http.Request) (*http.Response, error)

func (f doerFunc) Do(req *http.Request) (*http.Response, error) { return f(req) }

func TestDoWithBudgetHeaderTimeoutDoesNotCutBody(t *testing.T) {
	pr, pw := io.Pipe()
	req, _ := http.NewRequest(http.MethodGet, "https://official.example/file.jar", nil)
	doer := doerFunc(func(r *http.Request) (*http.Response, error) {
		go func() {
			time.Sleep(60 * time.Millisecond)
			_, _ = pw.Write([]byte("slow body"))
			_ = pw.Close()
		}()
		return &http.Response{StatusCode: http.StatusOK, Body: pr}, nil
	})
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	resp, err := DoWithBudget(ctx, doer, req, 20*time.Millisecond)
	if err != nil {
		t.Fatalf("DoWithBudget cut the request while waiting for headers: %v", err)
	}
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatalf("reading body after header budget elapsed: %v", err)
	}
	if string(body) != "slow body" {
		t.Fatalf("body = %q, want %q", body, "slow body")
	}
}

func TestDoWithBudgetTimeoutAndLateResponseCleanup(t *testing.T) {
	release := make(chan struct{})
	closed := make(chan struct{})
	req, _ := http.NewRequest(http.MethodGet, "https://official.example/file.jar", nil)
	doer := doerFunc(func(r *http.Request) (*http.Response, error) {
		<-release
		return &http.Response{StatusCode: http.StatusOK, Body: &closeRecorder{closed: closed}}, nil
	})
	start := time.Now()
	_, err := DoWithBudget(context.Background(), doer, req, 20*time.Millisecond)
	elapsed := time.Since(start)
	if !errors.Is(err, ErrProbeTimeout) {
		t.Fatalf("err = %v, want ErrProbeTimeout", err)
	}
	if elapsed > 500*time.Millisecond {
		t.Fatalf("DoWithBudget waited %s despite the header budget", elapsed)
	}
	close(release)
	select {
	case <-closed:
	case <-time.After(time.Second):
		t.Fatal("late response body was not closed")
	}
}

func TestDoWithBudgetRespectsParentCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequest(http.MethodGet, "https://official.example/file.jar", nil)
	started := make(chan struct{})
	doer := doerFunc(func(r *http.Request) (*http.Response, error) {
		close(started)
		<-r.Context().Done()
		return nil, r.Context().Err()
	})
	go func() {
		<-started
		cancel()
	}()
	_, err := DoWithBudget(ctx, doer, req, time.Second)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if errors.Is(err, ErrProbeTimeout) {
		t.Fatalf("parent cancellation was misreported as probe timeout: %v", err)
	}
}

func TestDoWithBudgetZeroBudgetAndErrors(t *testing.T) {
	req, _ := http.NewRequest(http.MethodGet, "https://official.example/file.jar", nil)
	doer := doerFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("ok"))}, nil
	})
	resp, err := DoWithBudget(context.Background(), doer, req, 0)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("zero-budget DoWithBudget = (%v, %v)", resp, err)
	}
	_ = resp.Body.Close()

	if _, err := DoWithBudget(context.Background(), nil, req, time.Second); err == nil {
		t.Fatal("nil doer should fail")
	}
	if _, err := DoWithBudget(context.Background(), doer, nil, time.Second); err == nil {
		t.Fatal("nil request should fail")
	}
}

type closeRecorder struct {
	closed chan struct{}
	once   sync.Once
}

func (c *closeRecorder) Read([]byte) (int, error) { return 0, io.EOF }
func (c *closeRecorder) Close() error {
	c.once.Do(func() { close(c.closed) })
	return nil
}
