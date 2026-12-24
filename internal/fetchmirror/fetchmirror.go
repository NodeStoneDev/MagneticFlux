// Package fetchmirror applies the NCP web-seed mirror mount table to provider-side
// fetches. The same table that the provider publishes in NSCL is also a fallback
// list for its own upstream reads: the official URL stays first, and mirrors are
// only tried when the official source fails.
//
// This package is deliberately downstream of internal/config: it takes a plain
// mount table so modloader and mojang code can use it without an import cycle.
package fetchmirror

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/NodeStoneDev/magneticflux/internal/norm"
)

const (
	// DefaultProbeTimeout bounds how long the first official attempt may wait for
	// response headers when a mirror fallback exists. Production alias hosts such as
	// maven.neoforged.net can hang the full transport timeout (30s) on dial/TLS, and a
	// batch of modloader artifacts would serialize that stall. Once headers arrive the
	// timer is stopped, so a legitimate slow download body is never cut by this budget.
	DefaultProbeTimeout = 3 * time.Second
	// DefaultCooldown keeps a host that just failed in mirror-first mode for a short
	// while. It bounds the number of requests that pay the probe timeout, while still
	// retrying the official source periodically so a recovered upstream regains priority.
	DefaultCooldown = 5 * time.Minute
)

// ErrProbeTimeout reports that an official attempt did not deliver response headers
// within the bounded probe budget. Callers treat it as a retryable transport failure.
var ErrProbeTimeout = errors.New("official upstream response header timeout")

// Doer is the subset of *http.Client used here. It keeps the package easy to test
// with fake transports.
type Doer interface {
	Do(*http.Request) (*http.Response, error)
}

// Mount is one NCP web-seed mirror mount entry. From is a subpath prefix (""
// matches every subpath); To is the ordered list of base URLs, which may contain
// template variables.
type Mount struct {
	From string
	To   []string
}

// Options configures a Table. Zero values select the production defaults.
type Options struct {
	ProbeTimeout time.Duration
	Cooldown     time.Duration
	// Now is the clock used for cooldown arithmetic. Nil means time.Now.
	Now func() time.Time
}

// Table is an immutable mount table plus a small mutable host health ledger. It is
// safe for concurrent use. A nil *Table is valid and behaves like an empty table.
type Table struct {
	hosts        map[string][]Mount
	probeTimeout time.Duration
	cooldown     time.Duration
	now          func() time.Time

	mu            sync.Mutex
	degradedUntil map[string]time.Time
}

// NewTable builds a Table from host -> mounts. Host keys are matched lowercase; the
// caller normally passes already validated config values.
func NewTable(hosts map[string][]Mount, opts Options) *Table {
	t := &Table{
		hosts:         make(map[string][]Mount, len(hosts)),
		probeTimeout:  opts.ProbeTimeout,
		cooldown:      opts.Cooldown,
		now:           opts.Now,
		degradedUntil: make(map[string]time.Time),
	}
	if t.probeTimeout <= 0 {
		t.probeTimeout = DefaultProbeTimeout
	}
	if t.cooldown <= 0 {
		t.cooldown = DefaultCooldown
	}
	if t.now == nil {
		t.now = time.Now
	}
	for host, mounts := range hosts {
		key := strings.ToLower(host)
		copied := make([]Mount, len(mounts))
		for i, m := range mounts {
			copied[i] = Mount{From: m.From, To: append([]string(nil), m.To...)}
		}
		t.hosts[key] = append(t.hosts[key], copied...)
	}
	return t
}

// Empty reports whether the table has no host that could ever yield a mirror
// candidate. Callers use it to skip normalization and keep the no-config path
// byte-for-byte unchanged.
func (t *Table) Empty() bool {
	if t == nil {
		return true
	}
	for _, mounts := range t.hosts {
		for _, m := range mounts {
			if len(m.To) > 0 {
				return false
			}
		}
	}
	return true
}

// ProbeTimeout is the response-header budget for a bounded official attempt.
func (t *Table) ProbeTimeout() time.Duration {
	if t == nil {
		return DefaultProbeTimeout
	}
	return t.probeTimeout
}

// Cooldown is how long a host stays in mirror-first mode after an official failure.
func (t *Table) Cooldown() time.Duration {
	if t == nil {
		return DefaultCooldown
	}
	return t.cooldown
}

// Candidates returns the mirror URLs for an official normalized URL and its file
// tree segments, in the exact order the mount table lists them. It implements the
// NCP §3.5 mount rules: the longest matching `from` wins, tail is the rest of the
// NCP-encoded subpath, only `$$` is expanded, and base templates that still need
// client-side variables are skipped.
func (t *Table) Candidates(normalizedURL string, segments []string) []string {
	if t == nil || len(segments) == 0 || segments[0] == "" {
		return nil
	}
	mounts := t.hosts[strings.ToLower(segments[0])]
	if len(mounts) == 0 {
		return nil
	}

	encoded := make([]string, len(segments)-1)
	for i, seg := range segments[1:] {
		encoded[i] = norm.EncodeRFC3986Segment(seg)
	}
	subpath := strings.Join(encoded, "/")

	var best *Mount
	bestLen := -1
	for i := range mounts {
		from := mounts[i].From
		if !validFrom(from) {
			continue
		}
		matches := false
		if from == "" {
			matches = true
		} else if subpath == from || (strings.HasSuffix(from, "/") && strings.HasPrefix(subpath, from)) {
			matches = true
		}
		if matches && len(from) > bestLen {
			bestLen = len(from)
			best = &mounts[i]
		}
	}
	if best == nil || len(best.To) == 0 {
		return nil
	}

	tail := subpath[len(best.From):]
	seen := make(map[string]bool, len(best.To)+1)
	if normalizedURL != "" {
		seen[normalizedURL] = true
	}
	out := make([]string, 0, len(best.To))
	for _, rawBase := range best.To {
		base, ok := expandLiteralDollars(rawBase)
		if !ok {
			// Template variables need client-side context (NAMESPACE, REVISION, ...)
			// that a provider-side fetch does not have. Never substitute naive values.
			continue
		}
		if !validBase(base) {
			continue
		}
		mirrorURL := base
		if tail != "" {
			mirrorURL = base + "/" + tail
		}
		if seen[mirrorURL] {
			continue
		}
		seen[mirrorURL] = true
		out = append(out, mirrorURL)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// MirrorFirst reports whether host is currently inside a failure cooldown and
// should be tried after mirrors instead of before them. An expired cooldown self
// heals here, restoring official-first priority.
func (t *Table) MirrorFirst(host string) bool {
	if t == nil {
		return false
	}
	key := strings.ToLower(host)
	now := t.now()
	t.mu.Lock()
	defer t.mu.Unlock()
	until, ok := t.degradedUntil[key]
	if !ok {
		return false
	}
	if !now.Before(until) {
		delete(t.degradedUntil, key)
		return false
	}
	return true
}

// RecordOfficialFailure marks host as degraded for one cooldown window.
func (t *Table) RecordOfficialFailure(host string) {
	if t == nil {
		return
	}
	key := strings.ToLower(host)
	until := t.now().Add(t.cooldown)
	t.mu.Lock()
	if t.degradedUntil == nil {
		t.degradedUntil = make(map[string]time.Time)
	}
	t.degradedUntil[key] = until
	t.mu.Unlock()
}

// RecordOfficialSuccess clears any degradation for host.
func (t *Table) RecordOfficialSuccess(host string) {
	if t == nil {
		return
	}
	key := strings.ToLower(host)
	t.mu.Lock()
	delete(t.degradedUntil, key)
	t.mu.Unlock()
}

// validFrom mirrors the config validator's mount-prefix rules: no leading slash,
// no empty/dot/dot-dot segments, no query/fragment/backslash/whitespace. Invalid
// entries never match.
func validFrom(from string) bool {
	if strings.HasPrefix(from, "/") {
		return false
	}
	if strings.ContainsAny(from, "?#\\") || strings.ContainsAny(from, " \t\r\n") {
		return false
	}
	if from == "" {
		return true
	}
	trimmed := strings.TrimSuffix(from, "/")
	if trimmed == "" {
		return false
	}
	for _, seg := range strings.Split(trimmed, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
	}
	return true
}

// expandLiteralDollars implements the only template operation a provider-side
// fetch can perform: `$$` becomes `$`. Any remaining `$` (a `${VAR}` variable or
// a lone dollar) makes the base unusable here, so the caller skips it.
func expandLiteralDollars(template string) (string, bool) {
	if template == "" {
		return "", false
	}
	var sb strings.Builder
	sb.Grow(len(template))
	for i := 0; i < len(template); i++ {
		if template[i] != '$' {
			sb.WriteByte(template[i])
			continue
		}
		if i+1 < len(template) && template[i+1] == '$' {
			sb.WriteByte('$')
			i++
			continue
		}
		return "", false
	}
	out := sb.String()
	if strings.Contains(out, "${") {
		// `$${NAME}` expanded to a literal `${NAME}` text, which is still a
		// template variable shape and has no safe provider-side value.
		return "", false
	}
	return out, true
}

// validBase defensively re-checks an expanded mirror base URL. Config validation
// already enforces these rules; keeping the check here prevents a hand-built Table
// from producing an unsafe request target.
func validBase(base string) bool {
	if base == "" || strings.ContainsAny(base, " \t\r\n?#\\") {
		return false
	}
	if strings.HasSuffix(base, "/") {
		return false
	}
	u, err := url.Parse(base)
	if err != nil {
		return false
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return false
	}
	if u.Host == "" || u.Opaque != "" {
		return false
	}
	if u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.RawFragment != "" {
		return false
	}
	return true
}

// DoWithBudget issues req and bounds only the wait for response headers by budget.
// Once headers arrive the timer is stopped and the response body stays readable for
// as long as the caller wants, subject to the request context. A budget <= 0 means
// a plain Do.
//
// The actual Do runs in a goroutine so a transport that ignores context
// cancellation cannot block the caller past the budget. The late response is
// drained and closed if it arrives after the timeout.
func DoWithBudget(ctx context.Context, doer Doer, req *http.Request, budget time.Duration) (*http.Response, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if req == nil {
		return nil, errors.New("fetchmirror: nil request")
	}
	if doer == nil {
		return nil, errors.New("fetchmirror: nil HTTP doer")
	}
	if budget <= 0 {
		return doer.Do(req.WithContext(ctx))
	}

	attemptCtx, cancel := context.WithCancel(ctx)
	ch := make(chan doOutcome, 1)
	go func() {
		resp, err := doer.Do(req.WithContext(attemptCtx))
		ch <- doOutcome{resp: resp, err: err}
	}()

	timer := time.NewTimer(budget)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		cancel()
		go drainResponse(ch)
		return nil, ctx.Err()
	case <-timer.C:
		cancel()
		go drainResponse(ch)
		return nil, fmt.Errorf("%w after %s: %s", ErrProbeTimeout, budget, requestLabel(req))
	case res := <-ch:
		if res.err != nil {
			cancel()
			if res.resp != nil && res.resp.Body != nil {
				_ = res.resp.Body.Close()
			}
			return nil, res.err
		}
		if res.resp == nil {
			cancel()
			return nil, errors.New("fetchmirror: HTTP doer returned a nil response")
		}
		if res.resp.Body == nil {
			cancel()
			return res.resp, nil
		}
		res.resp.Body = &cancelOnClose{ReadCloser: res.resp.Body, cancel: cancel}
		return res.resp, nil
	}
}

func requestLabel(req *http.Request) string {
	if req == nil || req.URL == nil {
		return "<nil>"
	}
	return req.URL.Redacted()
}

type doOutcome struct {
	resp *http.Response
	err  error
}

func drainResponse(ch <-chan doOutcome) {
	res := <-ch
	if res.resp != nil && res.resp.Body != nil {
		_ = res.resp.Body.Close()
	}
}

type cancelOnClose struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (c *cancelOnClose) Close() error {
	err := c.ReadCloser.Close()
	c.cancel()
	return err
}
