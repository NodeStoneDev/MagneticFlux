package mojang

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/NodeStoneDev/magneticflux/internal/fetchmirror"
	"github.com/NodeStoneDev/magneticflux/internal/norm"
)

// DefaultUserAgent identifies this provider honestly; it used to impersonate Googlebot.
const DefaultUserAgent = "MagneticFlux (+https://github.com/NodeStoneDev/magneticflux)"

// Upper bounds on untrusted upstream payloads. Everything the provider reads comes from a
// remote JSON document, so an unbounded io.ReadAll is a memory-exhaustion vector.
const (
	// MaxRawResponseBytes caps in-memory documents such as version_manifest_v2.json.
	MaxRawResponseBytes = 32 << 20 // 32 MiB
	// MaxSingleFileBytes caps a single artifact written to the cache (client.jar and friends).
	MaxSingleFileBytes = 512 << 20 // 512 MiB
	// maxRedirects bounds redirect chains followed while fetching an artifact.
	maxRedirects = 3
)

// ErrEgressBlocked is returned when a download targets a non-public address.
var ErrEgressBlocked = errors.New("egress to a non-public address is blocked")

// DownloadItem represents a single official Mojang file to be cached locally and included in a major torrent.
type DownloadItem struct {
	NormalizedURL string   // RFC 3986 normalized official URL
	Segments      []string // Unescaped path segments: [host, seg1, seg2, ...]
	RelKey        string   // strings.Join(Segments, "/")
	LocalPath     string   // <cache_dir>/files/<host>/<seg1>/<seg2>...
	ExpectedSHA1  string   // Optional 40-char hex SHA-1 from Mojang metadata
	ExpectedSize  int64    // Optional expected byte size (>0 if known)
	IsEntryFile   bool     // True if this file is <version>.json or <asset_index>.json (included in nsci.raw_kv)
	// EntryURLs is populated in deterministic packaging mode and carries every entry-file URL
	// (for example a version JSON or asset index) that resolves to this item's content. Keeping
	// the URLs on the surviving content-addressed leaf lets nsci.raw_kv keep all entries even
	// when two entry files with identical bytes are folded into one file-tree leaf.
	EntryURLs []string
}

// VersionPackageJSON represents the fields of Mojang's `<version>.json` needed for full client packaging.
type VersionPackageJSON struct {
	ID         string `json:"id"`
	AssetIndex struct {
		ID        string `json:"id"`
		SHA1      string `json:"sha1"`
		Size      int64  `json:"size"`
		TotalSize int64  `json:"totalSize"`
		URL       string `json:"url"`
	} `json:"assetIndex"`
	Downloads struct {
		Client struct {
			SHA1 string `json:"sha1"`
			Size int64  `json:"size"`
			URL  string `json:"url"`
		} `json:"client"`
	} `json:"downloads"`
	Logging struct {
		Client struct {
			File struct {
				ID   string `json:"id"`
				SHA1 string `json:"sha1"`
				Size int64  `json:"size"`
				URL  string `json:"url"`
			} `json:"file"`
		} `json:"client"`
	} `json:"logging"`
	Libraries []struct {
		Name      string `json:"name"`
		Downloads struct {
			Artifact *struct {
				Path string `json:"path"`
				SHA1 string `json:"sha1"`
				Size int64  `json:"size"`
				URL  string `json:"url"`
			} `json:"artifact"`
			Classifiers map[string]struct {
				Path string `json:"path"`
				SHA1 string `json:"sha1"`
				Size int64  `json:"size"`
				URL  string `json:"url"`
			} `json:"classifiers"`
		} `json:"downloads"`
	} `json:"libraries"`
}

// AssetIndexJSON represents Mojang's `<asset_index>.json`.
type AssetIndexJSON struct {
	Objects map[string]struct {
		Hash string `json:"hash"` // 40-char SHA-1 hex
		Size int64  `json:"size"`
	} `json:"objects"`
}

// Retry and liveness defaults. They match mojang.DefaultMaxAttempts in package config; the service
// passes the configured values through SetRetryPolicy.
const (
	DefaultMaxAttempts  = 5
	DefaultStallTimeout = 60 * time.Second
	DefaultBackoffBase  = 500 * time.Millisecond
	maxBackoff          = 30 * time.Second
)

type Engine struct {
	client         *http.Client
	cacheFilesDir  string
	concurrency    int
	maxFilesPerVer int
	assetsBaseURL  string // Default "https://resources.download.minecraft.net"
	// documentTimeout bounds a whole request for the small JSON documents (manifest, version,
	// asset index). Artifact transfers are NOT bounded by it: a 60s total cap failed every attempt
	// to fetch a 30 MB client.jar, so those are bounded by progress instead (stallTimeout).
	documentTimeout time.Duration
	stallTimeout    time.Duration
	maxAttempts     int
	backoffBase     time.Duration
	// allowPrivateEgress disables the public-address check. It exists only so that tests can
	// reach loopback httptest servers; production code must never enable it.
	allowPrivateEgress atomic.Bool
	// deterministicClosure enables the ncp-pack-policy/1 input-closure rules. It is false for
	// legacy (v0.10/v0.11) packaging so that those torrents remain byte-identical.
	deterministicClosure bool
	// fetchMirrors is the shared provider-side mirror mount table. Nil preserves the
	// historical official-only HTTP behavior.
	fetchMirrors *fetchmirror.Table
}

func NewEngine(cacheDir string, concurrency int, timeout time.Duration, maxFilesPerVer int) *Engine {
	if concurrency <= 0 {
		concurrency = 8
	}
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	e := &Engine{
		cacheFilesDir:   filepath.Join(cacheDir, "files"),
		concurrency:     concurrency,
		maxFilesPerVer:  maxFilesPerVer,
		assetsBaseURL:   "https://resources.download.minecraft.net",
		documentTimeout: timeout,
		stallTimeout:    DefaultStallTimeout,
		maxAttempts:     DefaultMaxAttempts,
		backoffBase:     DefaultBackoffBase,
	}
	e.client = &http.Client{
		// No Timeout: a single total budget cannot distinguish "slow link" from "dead socket".
		// FetchRaw applies documentTimeout with a context, downloadOnce watches for progress.
		Transport:     e.newTransport(timeout),
		CheckRedirect: e.checkRedirect,
	}
	return e
}

// SetRetryPolicy overrides the retry count and the stall window. Values that do not make sense are
// ignored so callers can pass configuration through without re-validating it here.
func (e *Engine) SetRetryPolicy(maxAttempts int, stallTimeout time.Duration) {
	if maxAttempts > 0 {
		e.maxAttempts = maxAttempts
	}
	if stallTimeout > 0 {
		e.stallTimeout = stallTimeout
	}
}

// newTransport builds an HTTP transport that refuses to connect to non-public addresses and
// keeps a useful idle-connection pool.
func (e *Engine) newTransport(headerTimeout time.Duration) *http.Transport {
	dialer := &net.Dialer{
		Timeout:   30 * time.Second,
		KeepAlive: 30 * time.Second,
		// Control runs after DNS resolution, right before connect(2), so it also defeats
		// DNS-rebinding tricks that resolve a public name to a private address.
		Control: func(network, address string, _ syscall.RawConn) error {
			if e.allowPrivateEgress.Load() {
				return nil
			}
			host, _, err := net.SplitHostPort(address)
			if err != nil {
				return fmt.Errorf("%w: %w", ErrEgressBlocked, err)
			}
			ip := net.ParseIP(host)
			if ip == nil {
				return fmt.Errorf("%w: unresolved address %q", ErrEgressBlocked, address)
			}
			if isNonPublicIP(ip) {
				return fmt.Errorf("%w: %s", ErrEgressBlocked, ip)
			}
			return nil
		},
	}
	return &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           dialer.DialContext,
		ResponseHeaderTimeout: headerTimeout,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          100,
		MaxIdleConnsPerHost:   16,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}
}

func (e *Engine) checkRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= maxRedirects {
		return fmt.Errorf("stopped after %d redirects", maxRedirects)
	}
	if req.URL.Scheme != "http" && req.URL.Scheme != "https" {
		return fmt.Errorf("%w: redirect to unsupported scheme %q", ErrEgressBlocked, req.URL.Scheme)
	}
	return nil
}

// isNonPublicIP reports whether an address must not be reachable from a provider worker.
func isNonPublicIP(ip net.IP) bool {
	return ip.IsLoopback() || ip.IsPrivate() || ip.IsUnspecified() ||
		ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsMulticast() || ip.IsInterfaceLocalMulticast()
}

// SetAllowPrivateEgress disables the public-address check. Tests only.
func (e *Engine) SetAllowPrivateEgress(allow bool) {
	e.allowPrivateEgress.Store(allow)
}

func (e *Engine) SetAssetsBaseURL(baseURL string) {
	e.assetsBaseURL = strings.TrimRight(baseURL, "/")
}

// SetDeterministicClosure enables the deterministic ncp-pack-policy/1 input closure and
// deduplication rules. Callers enable it only when the v0.12 protocol (and therefore the
// deterministic packaging policy) is active. The legacy v0.10/v0.11 path must leave it off.
//
// Deterministic closure rules:
//   - logging.client.file is part of the closure when its URL is present;
//   - entries with an empty/missing URL are outside the closure;
//   - the same normalized URL/path is included once;
//   - when two entries map to the same path with different SHA-1 values, the lexicographically
//     smallest SHA-1 wins;
//   - files whose actual content has the same SHA-1 are folded into one leaf, keeping the
//     lexicographically smallest RelKey as the survivor.
func (e *Engine) SetDeterministicClosure(enabled bool) {
	e.deterministicClosure = enabled
}

// HTTPClient exposes the engine's guarded HTTP client so other downloaders
// (notably mod-loader seed resolution) share the same egress policy and
// transport settings.
func (e *Engine) HTTPClient() *http.Client {
	return e.client
}

// SetFetchMirrors wires the provider-side mirror fallback table. The service
// passes the same Table instance it gives the mod-loader client so a host's
// degradation state is shared. Nil disables fallback completely.
func (e *Engine) SetFetchMirrors(table *fetchmirror.Table) {
	e.fetchMirrors = table
}

// FetchRaw downloads a URL in memory (used for version_manifest_v2.json).
func (e *Engine) FetchRaw(ctx context.Context, rawURL string) ([]byte, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if e.documentTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, e.documentTimeout)
		defer cancel()
	}
	_, segments, mirrors := e.mirrorCandidates(rawURL)
	if len(mirrors) == 0 {
		body, _, err := e.fetchRawOnce(ctx, rawURL, 0)
		return body, err
	}
	return e.fetchRawWithFallback(ctx, rawURL, segments[0], mirrors)
}

// mirrorCandidates returns the normalized URL's mirror candidates. It avoids
// normalization entirely when no mirror table is configured.
func (e *Engine) mirrorCandidates(rawURL string) (string, []string, []string) {
	if e.fetchMirrors == nil || e.fetchMirrors.Empty() {
		return "", nil, nil
	}
	normalized, segments, err := norm.NormalizeURL(rawURL)
	if err != nil || len(segments) == 0 {
		return "", nil, nil
	}
	mirrors := e.fetchMirrors.Candidates(normalized, segments)
	if len(mirrors) == 0 {
		return normalized, segments, nil
	}
	return normalized, segments, mirrors
}

// fetchRawOnce performs one in-memory GET. fallbackEligible is true for
// transport/timeout errors, retryable HTTP statuses, and body errors that a
// different origin might avoid. A non-retryable status is authoritative.
func (e *Engine) fetchRawOnce(ctx context.Context, rawURL string, headerBudget time.Duration) ([]byte, bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, false, err
	}
	req.Header.Set("User-Agent", DefaultUserAgent)

	var resp *http.Response
	if headerBudget > 0 {
		resp, err = fetchmirror.DoWithBudget(ctx, e.client, req, headerBudget)
	} else {
		resp, err = e.client.Do(req)
	}
	if err != nil {
		if ctx.Err() != nil {
			return nil, false, err
		}
		return nil, true, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		err := fmt.Errorf("GET %s returned status %d", rawURL, resp.StatusCode)
		return nil, retryableHTTPStatus(resp.StatusCode), err
	}
	if resp.ContentLength > MaxRawResponseBytes {
		return nil, true, fmt.Errorf("GET %s refused: declared body size %d exceeds the %d byte limit",
			rawURL, resp.ContentLength, MaxRawResponseBytes)
	}
	// Never buffer an unbounded response: the upstream documents are untrusted input.
	limited := io.LimitReader(resp.Body, MaxRawResponseBytes+1)
	body, err := io.ReadAll(limited)
	if err != nil {
		if ctx.Err() != nil {
			return nil, false, err
		}
		return nil, true, err
	}
	if len(body) > MaxRawResponseBytes {
		return nil, true, fmt.Errorf("GET %s refused: body exceeds the %d byte limit", rawURL, MaxRawResponseBytes)
	}
	return body, false, nil
}

func retryableHTTPStatus(code int) bool {
	return code == http.StatusRequestTimeout || code == http.StatusTooManyRequests || code >= 500
}

// fetchRawWithFallback keeps the official URL first. Healthy official responses
// never touch a mirror. Official failures that another origin could fix fall
// back to mirrors in mount order; if every mirror fails, a final unbounded
// official attempt keeps a slow official host usable.
func (e *Engine) fetchRawWithFallback(ctx context.Context, rawURL, host string, mirrors []string) ([]byte, error) {
	table := e.fetchMirrors
	var failures []string
	addFailure := func(label string, err error) {
		failures = append(failures, label+": "+err.Error())
	}
	allFailed := func() error {
		return fmt.Errorf("GET %s failed on all candidates: %s", rawURL, strings.Join(failures, "; "))
	}
	tryOfficial := func(label string, headerBudget time.Duration) ([]byte, bool, error) {
		body, fallback, err := e.fetchRawOnce(ctx, rawURL, headerBudget)
		if err == nil {
			table.RecordOfficialSuccess(host)
			return body, true, nil
		}
		if ctx.Err() != nil {
			return nil, true, ctx.Err()
		}
		addFailure(label, err)
		if fallback {
			table.RecordOfficialFailure(host)
			return nil, false, nil
		}
		return nil, true, err
	}
	tryMirrors := func() ([]byte, bool, error) {
		for _, mirrorURL := range mirrors {
			body, _, err := e.fetchRawOnce(ctx, mirrorURL, 0)
			if err == nil {
				return body, true, nil
			}
			if ctx.Err() != nil {
				return nil, true, ctx.Err()
			}
			addFailure("mirror "+mirrorURL, err)
		}
		return nil, false, nil
	}
	if !table.MirrorFirst(host) {
		if body, done, err := tryOfficial("official", table.ProbeTimeout()); done {
			return body, err
		}
		if body, done, err := tryMirrors(); done {
			return body, err
		}
		if body, done, err := tryOfficial("official retry", 0); done {
			return body, err
		}
		return nil, allFailed()
	}
	if body, done, err := tryMirrors(); done {
		return body, err
	}
	if body, done, err := tryOfficial("official retry", 0); done {
		return body, err
	}
	return nil, allFailed()
}

// localSegment converts an unescaped URL path segment into a safe local filesystem name.
// Escaping only affects the on-disk cache path; Segments and RelKey keep the original form
// because they are used as the BT v2 `file tree` keys and as the file Merkle cache keys.
//
// Besides the ':' that separates host and port (illegal in a Windows path component), this
// neutralises the other Windows traps that would silently corrupt or lose files:
// trailing dots and spaces (stripped by the OS, collapsing distinct names) and reserved
// device names such as CON / NUL / COM1 (writes "succeed" but the data is discarded).
func localSegment(seg string) string {
	if seg == "" {
		return "_"
	}
	out := strings.ReplaceAll(seg, ":", "_")
	if trimmed := strings.TrimRight(out, ". "); trimmed != out {
		out = trimmed + "_"
	}
	if isWindowsReservedName(out) {
		out += "_"
	}
	return out
}

// windowsReservedNames are the DOS device names that cannot be used as a Windows file name.
var windowsReservedNames = map[string]bool{
	"CON": true, "PRN": true, "AUX": true, "NUL": true,
	"COM1": true, "COM2": true, "COM3": true, "COM4": true, "COM5": true,
	"COM6": true, "COM7": true, "COM8": true, "COM9": true,
	"LPT1": true, "LPT2": true, "LPT3": true, "LPT4": true, "LPT5": true,
	"LPT6": true, "LPT7": true, "LPT8": true, "LPT9": true,
}

func isWindowsReservedName(seg string) bool {
	base := seg
	if i := strings.IndexByte(base, '.'); i >= 0 {
		base = base[:i]
	}
	return windowsReservedNames[strings.ToUpper(base)]
}

// BuildDownloadItem normalizes rawURL and maps it to the local persistent file cache `<cache_dir>/files/<host>/<unescaped_path>`.
func (e *Engine) BuildDownloadItem(rawURL, expectedSHA1 string, expectedSize int64, isEntry bool) (*DownloadItem, error) {
	normURL, segs, err := norm.NormalizeURL(rawURL)
	if err != nil {
		return nil, err
	}
	relKey := strings.Join(segs, "/")
	localElem := make([]string, 0, len(segs)+1)
	localElem = append(localElem, e.cacheFilesDir)
	for _, seg := range segs {
		localElem = append(localElem, localSegment(seg))
	}
	localPath := filepath.Join(localElem...)

	// Belt and braces: normalization already rejects traversal segments, but the cache path is
	// security-critical, so refuse to hand back any path that resolves outside the cache root.
	rel, relErr := filepath.Rel(e.cacheFilesDir, localPath)
	if relErr != nil || rel == ".." || filepath.IsAbs(rel) ||
		strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return nil, fmt.Errorf("refusing to map %q outside the cache directory (resolved to %q)", rawURL, localPath)
	}

	return &DownloadItem{
		NormalizedURL: normURL,
		Segments:      segs,
		RelKey:        relKey,
		LocalPath:     localPath,
		ExpectedSHA1:  strings.ToLower(strings.TrimSpace(expectedSHA1)),
		ExpectedSize:  expectedSize,
		IsEntryFile:   isEntry,
	}, nil
}

// EnsureDownloaded downloads the item only if it is not already present and valid in the local cache directory.
// Downloaded files are permanently kept on disk for reuse across versions and incremental re-packs.
func (e *Engine) EnsureDownloaded(ctx context.Context, item *DownloadItem) error {
	if isLocalFileValid(item.LocalPath, item.ExpectedSHA1, item.ExpectedSize) {
		return nil
	}

	if err := os.MkdirAll(filepath.Dir(item.LocalPath), 0o755); err != nil {
		return fmt.Errorf("mkdir for %s: %w", item.LocalPath, err)
	}

	attempts := e.maxAttempts
	if attempts <= 0 {
		attempts = DefaultMaxAttempts
	}
	var lastErr error
	backoff := e.backoffBase
	if backoff <= 0 {
		backoff = DefaultBackoffBase
	}
	for attempt := 1; attempt <= attempts; attempt++ {
		err := e.downloadOnce(ctx, item)
		if err == nil {
			return nil
		}
		lastErr = err
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if isPermanentDownloadError(err) {
			return fmt.Errorf("download %s failed, not retrying: %w", item.NormalizedURL, err)
		}
		if attempt == attempts {
			break
		}
		// Jitter keeps a batch of concurrent workers from retrying in lockstep.
		half := backoff / 2
		//nolint:gosec // jitter only spreads retries across workers; nothing here is a security decision.
		wait := half + time.Duration(rand.Int63n(int64(half)+1))
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
		if backoff < maxBackoff {
			backoff *= 2
		}
	}
	return fmt.Errorf("download %s failed after %d attempts: %w", item.NormalizedURL, attempts, lastErr)
}

// permanentError marks a failure that retrying cannot fix, such as a 404 for an object that no
// longer exists on the CDN.
type permanentError struct{ err error }

func (p *permanentError) Error() string { return p.err.Error() }
func (p *permanentError) Unwrap() error { return p.err }

func isPermanentDownloadError(err error) bool {
	var p *permanentError
	return errors.As(err, &p)
}

// permanentHTTPStatus reports whether an HTTP status will still be there on the next attempt.
func permanentHTTPStatus(code int) bool {
	switch code {
	case http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden,
		http.StatusNotFound, http.StatusMethodNotAllowed, http.StatusGone, 451:
		return true
	}
	return false
}

// errTransferStalled is returned when the peer stops sending bytes for longer than stallTimeout.
var errTransferStalled = errors.New("transfer stalled")

// progressReader feeds the stall timer: every successful read proves the connection is alive.
type progressReader struct {
	r     io.Reader
	touch func()
}

func (p *progressReader) Read(b []byte) (int, error) {
	n, err := p.r.Read(b)
	if n > 0 && p.touch != nil {
		p.touch()
	}
	return n, err
}

// itemMirrorCandidates returns the mirror URLs for a download item. Empty when
// no table is configured or the official URL has no mount entry.
func (e *Engine) itemMirrorCandidates(item *DownloadItem) (string, []string) {
	if e.fetchMirrors == nil || e.fetchMirrors.Empty() || item == nil || len(item.Segments) == 0 || item.NormalizedURL == "" {
		return "", nil
	}
	mirrors := e.fetchMirrors.Candidates(item.NormalizedURL, item.Segments)
	if len(mirrors) == 0 {
		return "", nil
	}
	return item.Segments[0], mirrors
}

func (e *Engine) downloadOnce(ctx context.Context, item *DownloadItem) error {
	host, mirrors := e.itemMirrorCandidates(item)
	if len(mirrors) == 0 {
		_, err := e.downloadCandidate(ctx, item, item.NormalizedURL, 0, "")
		return err
	}
	return e.downloadOnceWithFallback(ctx, item, host, mirrors)
}

// downloadOnceWithFallback keeps the official URL first and only falls back to
// mirrors for failures another origin could fix (transport, timeout, retryable
// status, body or integrity errors). The item's cache path and file-tree
// identity always remain those of the official URL; only the bytes come from a
// mirror, and every candidate's bytes pass the same signature checks.
func (e *Engine) downloadOnceWithFallback(ctx context.Context, item *DownloadItem, host string, mirrors []string) error {
	table := e.fetchMirrors
	var failures []string
	addFailure := func(label string, err error) {
		failures = append(failures, label+": "+err.Error())
	}
	allFailed := func() error {
		return fmt.Errorf("download %s failed on all candidates: %s", item.NormalizedURL, strings.Join(failures, "; "))
	}
	tryOfficial := func(label string, headerBudget time.Duration, tmpSuffix string) (bool, error) {
		fallback, err := e.downloadCandidate(ctx, item, item.NormalizedURL, headerBudget, tmpSuffix)
		if err == nil {
			table.RecordOfficialSuccess(host)
			return true, nil
		}
		if ctx.Err() != nil {
			return true, ctx.Err()
		}
		addFailure(label, err)
		if fallback {
			table.RecordOfficialFailure(host)
			return false, nil
		}
		return true, err
	}
	tryMirrors := func() (bool, error) {
		for i, mirrorURL := range mirrors {
			_, err := e.downloadCandidate(ctx, item, mirrorURL, 0, fmt.Sprintf("m%d", i))
			if err == nil {
				return true, nil
			}
			if ctx.Err() != nil {
				return true, ctx.Err()
			}
			addFailure("mirror "+mirrorURL, err)
		}
		return false, nil
	}
	if !table.MirrorFirst(host) {
		if done, err := tryOfficial("official", table.ProbeTimeout(), "o"); done {
			return err
		}
		if done, err := tryMirrors(); done {
			return err
		}
		if done, err := tryOfficial("official retry", 0, "od"); done {
			return err
		}
		return allFailed()
	}
	if done, err := tryMirrors(); done {
		return err
	}
	if done, err := tryOfficial("official retry", 0, "od"); done {
		return err
	}
	return allFailed()
}

// downloadCandidate attempts one URL into item.LocalPath. It returns
// fallbackEligible=true for failures another origin might avoid; a permanent
// HTTP status is returned wrapped in permanentError and is not fallback-eligible.
// The header budget only bounds the wait for response headers when a mirror
// exists, so a legitimate slow body is never cut by the probe timer.
func (e *Engine) downloadCandidate(ctx context.Context, item *DownloadItem, rawURL string, headerBudget time.Duration, tmpSuffix string) (bool, error) {
	stall := e.stallTimeout
	if stall <= 0 {
		stall = DefaultStallTimeout
	}
	// The attempt is cancelled when the peer goes quiet, so a blocked Read cannot hang forever;
	// there is deliberately no total deadline, so a slow but progressing transfer can finish.
	attemptCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	var stalled atomic.Bool
	watchdog := time.AfterFunc(stall, func() {
		stalled.Store(true)
		cancel()
	})
	defer watchdog.Stop()

	req, err := http.NewRequestWithContext(attemptCtx, http.MethodGet, rawURL, nil)
	if err != nil {
		return false, err
	}
	req.Header.Set("User-Agent", DefaultUserAgent)

	var resp *http.Response
	if headerBudget > 0 {
		resp, err = fetchmirror.DoWithBudget(attemptCtx, e.client, req, headerBudget)
	} else {
		resp, err = e.client.Do(req)
	}
	if err != nil {
		if stalled.Load() {
			return true, fmt.Errorf("%w: %s sent nothing for %s", errTransferStalled, rawURL, stall)
		}
		return ctx.Err() == nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		err := fmt.Errorf("HTTP %d from %s", resp.StatusCode, rawURL)
		if permanentHTTPStatus(resp.StatusCode) {
			return false, &permanentError{err}
		}
		return ctx.Err() == nil, err
	}

	tmpPath := fmt.Sprintf("%s.tmp.%d", item.LocalPath, time.Now().UnixNano())
	if tmpSuffix != "" {
		tmpPath += "." + tmpSuffix
	}
	f, err := os.Create(tmpPath)
	if err != nil {
		return false, err
	}

	h := sha1.New()
	w := io.MultiWriter(f, h)
	// Bound the transfer: the size comes from an untrusted document, and an absent size would
	// otherwise stream an unbounded response onto disk.
	limit := int64(MaxSingleFileBytes)
	if item.ExpectedSize > 0 {
		limit = item.ExpectedSize
	}
	body := &progressReader{r: resp.Body, touch: func() { watchdog.Reset(stall) }}
	written, copyErr := io.Copy(w, io.LimitReader(body, limit+1))
	closeErr := f.Close()
	if copyErr != nil {
		_ = os.Remove(tmpPath)
		if stalled.Load() {
			return true, fmt.Errorf("%w: %s sent nothing for %s after %d bytes", errTransferStalled, rawURL, stall, written)
		}
		return ctx.Err() == nil, copyErr
	}
	if closeErr != nil {
		_ = os.Remove(tmpPath)
		return false, closeErr
	}
	if written > limit {
		_ = os.Remove(tmpPath)
		return true, fmt.Errorf("response for %s exceeded the %d byte limit", rawURL, limit)
	}

	if item.ExpectedSize > 0 && written != item.ExpectedSize {
		_ = os.Remove(tmpPath)
		return true, fmt.Errorf("size mismatch for %s: got %d, want %d", rawURL, written, item.ExpectedSize)
	}
	if item.ExpectedSHA1 != "" {
		gotSHA1 := hex.EncodeToString(h.Sum(nil))
		if !strings.EqualFold(gotSHA1, item.ExpectedSHA1) {
			_ = os.Remove(tmpPath)
			return true, fmt.Errorf("sha1 mismatch for %s: got %s, want %s", rawURL, gotSHA1, item.ExpectedSHA1)
		}
	}

	if err := os.Rename(tmpPath, item.LocalPath); err != nil {
		_ = os.Remove(tmpPath)
		return false, err
	}
	return false, nil
}

func isLocalFileValid(localPath, expectedSHA1 string, expectedSize int64) bool {
	st, err := os.Stat(localPath)
	if err != nil || st.IsDir() {
		return false
	}
	if expectedSize > 0 && st.Size() != expectedSize {
		return false
	}
	if expectedSHA1 == "" {
		// Without a digest there is nothing to verify against, so an existing file must not be
		// trusted: reusing it let any unrelated non-empty file in the cache path be packed and
		// published as if it were the requested artifact.
		return false
	}
	f, err := os.Open(localPath)
	if err != nil {
		return false
	}
	defer f.Close()

	h := sha1.New()
	if _, err := io.Copy(h, f); err != nil {
		return false
	}
	return strings.EqualFold(hex.EncodeToString(h.Sum(nil)), expectedSHA1)
}

// ResolveAndDownloadMajorGroup resolves all files (<version>.json, <asset_index>.json, client.jar, libraries, assets/objects)
// for every minor version in a MajorVersionGroup, downloads any missing files to the local cache pool,
// and returns the deduplicated list of DownloadItems sorted by RelKey.
func (e *Engine) ResolveAndDownloadMajorGroup(ctx context.Context, group MajorVersionGroup) ([]*DownloadItem, error) {
	itemsByRelKey := make(map[string]*DownloadItem)
	deterministic := e.deterministicClosure
	// maxFilesPerVer is a testing safety cap for legacy resolution. Deterministic packaging
	// requires the complete §2 closure, so it never truncates libraries or asset objects.
	maxFiles := e.maxFilesPerVer
	if deterministic {
		maxFiles = 0
	}

	addItem := func(item *DownloadItem) {
		if deterministic {
			if item.IsEntryFile {
				item.EntryURLs = mergeURLs(item.EntryURLs, []string{item.NormalizedURL})
			}
			existing, ok := itemsByRelKey[item.RelKey]
			if !ok {
				itemsByRelKey[item.RelKey] = item
				return
			}
			// Same file-tree path: the deterministic policy picks the lexicographically smallest
			// SHA-1 hex. A known digest is preferred over a missing one; if both are missing,
			// the lexicographically smaller normalized URL provides the tie-break.
			winner := existing
			if deterministicItemPreferred(item, existing) {
				winner = item
			}
			winner.IsEntryFile = existing.IsEntryFile || item.IsEntryFile
			winner.EntryURLs = mergeURLs(existing.EntryURLs, item.EntryURLs)
			itemsByRelKey[item.RelKey] = winner
			return
		}
		if existing, ok := itemsByRelKey[item.RelKey]; ok {
			if item.IsEntryFile {
				existing.IsEntryFile = true
			}
			return
		}
		itemsByRelKey[item.RelKey] = item
	}

	for _, verEntry := range group.Versions {
		// 1. Download and parse `<version>.json` (Entry File)
		verItem, err := e.BuildDownloadItem(verEntry.URL, verEntry.SHA1, 0, true)
		if err != nil {
			return nil, fmt.Errorf("build version item %s: %w", verEntry.ID, err)
		}
		if err := e.EnsureDownloaded(ctx, verItem); err != nil {
			return nil, fmt.Errorf("download version json %s: %w", verEntry.ID, err)
		}
		addItem(verItem)

		verBytes, err := os.ReadFile(verItem.LocalPath)
		if err != nil {
			return nil, err
		}
		var verPkg VersionPackageJSON
		if err := json.Unmarshal(verBytes, &verPkg); err != nil {
			return nil, fmt.Errorf("parse version json %s: %w", verEntry.ID, err)
		}

		// 2. Download and parse `<asset_index>.json` (Entry File)
		if verPkg.AssetIndex.URL != "" {
			assetIdxItem, err := e.BuildDownloadItem(verPkg.AssetIndex.URL, verPkg.AssetIndex.SHA1, verPkg.AssetIndex.Size, true)
			if err != nil {
				return nil, fmt.Errorf("build asset index item for %s: %w", verEntry.ID, err)
			}
			if err := e.EnsureDownloaded(ctx, assetIdxItem); err != nil {
				return nil, fmt.Errorf("download asset index for %s: %w", verEntry.ID, err)
			}
			addItem(assetIdxItem)

			assetIdxBytes, err := os.ReadFile(assetIdxItem.LocalPath)
			if err != nil {
				return nil, err
			}
			var assetIdx AssetIndexJSON
			if err := json.Unmarshal(assetIdxBytes, &assetIdx); err != nil {
				return nil, fmt.Errorf("parse asset index for %s: %w", verEntry.ID, err)
			}

			// Sort object keys for deterministic ordering
			objKeys := make([]string, 0, len(assetIdx.Objects))
			for k := range assetIdx.Objects {
				objKeys = append(objKeys, k)
			}
			sort.Strings(objKeys)

			fileCount := 0
			for _, k := range objKeys {
				obj := assetIdx.Objects[k]
				if len(obj.Hash) < 2 {
					continue
				}
				if maxFiles > 0 && fileCount >= maxFiles {
					break
				}
				objURL := fmt.Sprintf("%s/%s/%s", e.assetsBaseURL, obj.Hash[:2], obj.Hash)
				objItem, err := e.BuildDownloadItem(objURL, obj.Hash, obj.Size, false)
				if err != nil {
					return nil, err
				}
				addItem(objItem)
				fileCount++
			}
		}

		// 3. Add `client.jar`
		if verPkg.Downloads.Client.URL != "" {
			clientItem, err := e.BuildDownloadItem(
				verPkg.Downloads.Client.URL,
				verPkg.Downloads.Client.SHA1,
				verPkg.Downloads.Client.Size,
				false,
			)
			if err != nil {
				return nil, err
			}
			addItem(clientItem)
		}

		// 3b. Add `logging.client.file`. The server jar is intentionally not part of the closure;
		// the deterministic packaging policy includes only the client logging configuration when
		// the version JSON provides a URL.
		if deterministic && verPkg.Logging.Client.File.URL != "" {
			loggingItem, err := e.BuildDownloadItem(
				verPkg.Logging.Client.File.URL,
				verPkg.Logging.Client.File.SHA1,
				verPkg.Logging.Client.File.Size,
				false,
			)
			if err != nil {
				return nil, fmt.Errorf("build logging file item for %s: %w", verEntry.ID, err)
			}
			addItem(loggingItem)
		}

		// 4. Add `libraries` (artifacts and classifiers)
		libCount := 0
		for _, lib := range verPkg.Libraries {
			if maxFiles > 0 && libCount >= maxFiles {
				break
			}
			if art := lib.Downloads.Artifact; art != nil && art.URL != "" {
				libItem, err := e.BuildDownloadItem(art.URL, art.SHA1, art.Size, false)
				if err != nil {
					return nil, err
				}
				addItem(libItem)
				libCount++
			}
			if len(lib.Downloads.Classifiers) > 0 {
				clsKeys := make([]string, 0, len(lib.Downloads.Classifiers))
				for ck := range lib.Downloads.Classifiers {
					clsKeys = append(clsKeys, ck)
				}
				sort.Strings(clsKeys)
				for _, ck := range clsKeys {
					cls := lib.Downloads.Classifiers[ck]
					if cls.URL == "" {
						continue
					}
					if maxFiles > 0 && libCount >= maxFiles {
						break
					}
					clsItem, err := e.BuildDownloadItem(cls.URL, cls.SHA1, cls.Size, false)
					if err != nil {
						return nil, err
					}
					addItem(clsItem)
					libCount++
				}
			}
		}
	}

	// Sort all items deterministically by RelKey
	allItems := make([]*DownloadItem, 0, len(itemsByRelKey))
	for _, it := range itemsByRelKey {
		allItems = append(allItems, it)
	}
	sort.Slice(allItems, func(i, j int) bool {
		return allItems[i].RelKey < allItems[j].RelKey
	})

	// Download all items concurrently via worker pool
	if err := e.downloadBatch(ctx, allItems); err != nil {
		return nil, err
	}

	if deterministic {
		deduped, err := dedupeItemsByContentSHA1(allItems)
		if err != nil {
			return nil, err
		}
		allItems = deduped
	}

	return allItems, nil
}

// deterministicItemPreferred reports whether candidate should replace existing for the same
// file-tree path under ncp-pack-policy/1. The smallest SHA-1 hex wins; a missing SHA-1 loses to
// a known one, and two missing digests are ordered by normalized URL so the result does not
// depend on manifest iteration order.
func deterministicItemPreferred(candidate, existing *DownloadItem) bool {
	cSHA, eSHA := candidate.ExpectedSHA1, existing.ExpectedSHA1
	switch {
	case cSHA == eSHA:
		return candidate.NormalizedURL < existing.NormalizedURL
	case cSHA == "":
		return false
	case eSHA == "":
		return true
	default:
		return cSHA < eSHA
	}
}

// dedupeItemsByContentSHA1 folds files with identical content into one file-tree leaf. The
// survivor is chosen by the lexicographically smallest RelKey; entry-file URLs from every folded
// item are retained so nsci.raw_kv still maps each version/asset-index URL to the torrent.
func dedupeItemsByContentSHA1(items []*DownloadItem) ([]*DownloadItem, error) {
	bySHA1 := make(map[string]*DownloadItem, len(items))
	for _, item := range items {
		sum := item.ExpectedSHA1
		if sum == "" {
			computed, err := fileSHA1(item.LocalPath)
			if err != nil {
				return nil, fmt.Errorf("compute sha1 for %s: %w", item.LocalPath, err)
			}
			sum = computed
		}
		existing, ok := bySHA1[sum]
		if !ok {
			bySHA1[sum] = item
			continue
		}
		winner, loser := existing, item
		if item.RelKey < existing.RelKey {
			winner, loser = item, existing
		}
		winner.IsEntryFile = winner.IsEntryFile || loser.IsEntryFile
		winner.EntryURLs = mergeURLs(winner.EntryURLs, loser.EntryURLs)
		if winner.ExpectedSHA1 == "" {
			winner.ExpectedSHA1 = sum
		}
		bySHA1[sum] = winner
	}

	out := make([]*DownloadItem, 0, len(bySHA1))
	for _, item := range bySHA1 {
		out = append(out, item)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].RelKey < out[j].RelKey
	})
	return out, nil
}

func fileSHA1(localPath string) (string, error) {
	f, err := os.Open(localPath)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha1.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// mergeURLs returns the union of URL slices in sorted order without duplicates.
func mergeURLs(a, b []string) []string {
	if len(a) == 0 && len(b) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(a)+len(b))
	out := make([]string, 0, len(a)+len(b))
	for _, urls := range [][]string{a, b} {
		for _, u := range urls {
			if u == "" {
				continue
			}
			if _, ok := seen[u]; ok {
				continue
			}
			seen[u] = struct{}{}
			out = append(out, u)
		}
	}
	sort.Strings(out)
	return out
}

func (e *Engine) downloadBatch(ctx context.Context, items []*DownloadItem) error {
	if len(items) == 0 {
		return nil
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	ch := make(chan *DownloadItem, len(items))
	for _, it := range items {
		ch <- it
	}
	close(ch)

	workers := e.concurrency
	if workers > len(items) {
		workers = len(items)
	}

	var wg sync.WaitGroup
	var firstErr error
	var errOnce sync.Once

	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for it := range ch {
				if err := ctx.Err(); err != nil {
					// Report the cancellation instead of returning silently: callers used to
					// treat the partially-filled set as complete and pack it.
					errOnce.Do(func() {
						firstErr = err
						cancel()
					})
					return
				}
				if err := e.EnsureDownloaded(ctx, it); err != nil {
					errOnce.Do(func() {
						firstErr = err
						cancel()
					})
					return
				}
			}
		}()
	}
	wg.Wait()
	return firstErr
}

// DownloadBatch downloads every item with the engine's bounded worker pool and
// per-file retry/validation policy.
func (e *Engine) DownloadBatch(ctx context.Context, items []*DownloadItem) error {
	return e.downloadBatch(ctx, items)
}
