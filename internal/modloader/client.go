package modloader

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/NodeStoneDev/magneticflux/internal/norm"
)

const (
	// DefaultUserAgent is sent when Client.UserAgent is empty.
	DefaultUserAgent = "MagneticFlux (+https://github.com/NodeStoneDev/magneticflux)"
	// DefaultMaxDocumentBytes bounds JSON/XML documents fetched by Client.
	DefaultMaxDocumentBytes int64 = 32 << 20
	// DefaultMaxInstallerBytes bounds installer jars fetched by Client.
	DefaultMaxInstallerBytes int64 = 256 << 20
	// DefaultMaxFileBytes bounds library jars fetched by Client.
	DefaultMaxFileBytes int64 = 512 << 20
)

const (
	defaultFetchWorkers = 8
	factFetchWorkers    = 4
)

// Doer is the subset of *http.Client used by Client.
type Doer interface {
	Do(*http.Request) (*http.Response, error)
}

// Client fetches upstream metadata and artifacts for the mod-loader seed
// builders. It never writes to disk. HTTP may be replaced in tests or by a
// caller that needs custom transport or egress policy.
type Client struct {
	HTTP              Doer
	Options           Options
	UserAgent         string
	MaxDocumentBytes  int64
	MaxInstallerBytes int64
	MaxFileBytes      int64
	// MaxAttempts is the total number of attempts per request. A zero value
	// uses three attempts; set it to one to disable retries.
	MaxAttempts    int
	RetryBaseDelay time.Duration
}

// NewClient returns a Client with the supplied HTTP doer and defaults. A nil
// doer uses http.DefaultClient.
func NewClient(httpClient Doer, opts Options) *Client {
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	return &Client{
		HTTP:              httpClient,
		Options:           opts.withDefaults(),
		UserAgent:         DefaultUserAgent,
		MaxDocumentBytes:  DefaultMaxDocumentBytes,
		MaxInstallerBytes: DefaultMaxInstallerBytes,
		MaxFileBytes:      DefaultMaxFileBytes,
		MaxAttempts:       3,
		RetryBaseDelay:    250 * time.Millisecond,
	}
}

func (c *Client) doer() (Doer, error) {
	if c == nil {
		return nil, errors.New("modloader: nil client")
	}
	if c.HTTP == nil {
		return http.DefaultClient, nil
	}
	return c.HTTP, nil
}

func (c *Client) documentLimit() int64 {
	if c.MaxDocumentBytes <= 0 {
		return DefaultMaxDocumentBytes
	}
	return c.MaxDocumentBytes
}

func (c *Client) installerLimit() int64 {
	if c.MaxInstallerBytes <= 0 {
		return DefaultMaxInstallerBytes
	}
	return c.MaxInstallerBytes
}

func (c *Client) fileLimit() int64 {
	if c.MaxFileBytes <= 0 {
		return DefaultMaxFileBytes
	}
	return c.MaxFileBytes
}

func (c *Client) attempts() int {
	if c.MaxAttempts <= 0 {
		return 3
	}
	return c.MaxAttempts
}

func (c *Client) retryDelay(attempt int) time.Duration {
	base := c.RetryBaseDelay
	if base <= 0 {
		base = 250 * time.Millisecond
	}
	if attempt < 0 {
		attempt = 0
	}
	delay := base
	for i := 0; i < attempt; i++ {
		if delay > 5*time.Second/2 {
			return 5 * time.Second
		}
		delay *= 2
	}
	if delay > 5*time.Second {
		return 5 * time.Second
	}
	return delay
}

func sleepContext(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func retryableStatus(status int) bool {
	return status == http.StatusRequestTimeout || status == http.StatusTooManyRequests || status >= 500
}

func statusError(method, rawURL string, resp *http.Response) error {
	snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 256))
	text := strings.TrimSpace(string(snippet))
	if text != "" {
		return fmt.Errorf("%s %s: HTTP %d: %s", method, rawURL, resp.StatusCode, text)
	}
	return fmt.Errorf("%s %s: HTTP %d %s", method, rawURL, resp.StatusCode, http.StatusText(resp.StatusCode))
}

func (c *Client) fetchBytes(ctx context.Context, rawURL string, maxBytes int64) ([]byte, error) {
	doer, err := c.doer()
	if err != nil {
		return nil, err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if maxBytes <= 0 {
		return nil, fmt.Errorf("GET %s: invalid byte limit %d", rawURL, maxBytes)
	}
	attempts := c.attempts()
	for attempt := 0; attempt < attempts; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
		if err != nil {
			return nil, fmt.Errorf("GET %s: %w", rawURL, err)
		}
		if c.UserAgent != "" {
			req.Header.Set("User-Agent", c.UserAgent)
		}
		resp, err := doer.Do(req)
		if err != nil {
			if attempt+1 < attempts && ctx.Err() == nil {
				if werr := sleepContext(ctx, c.retryDelay(attempt)); werr == nil {
					continue
				}
			}
			return nil, fmt.Errorf("GET %s: %w", rawURL, err)
		}
		if resp.StatusCode != http.StatusOK {
			retryable := retryableStatus(resp.StatusCode)
			statusErr := statusError(http.MethodGet, rawURL, resp)
			resp.Body.Close()
			if retryable && attempt+1 < attempts && ctx.Err() == nil {
				if werr := sleepContext(ctx, c.retryDelay(attempt)); werr == nil {
					continue
				}
			}
			return nil, statusErr
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
		resp.Body.Close()
		if readErr != nil {
			if attempt+1 < attempts && ctx.Err() == nil {
				if werr := sleepContext(ctx, c.retryDelay(attempt)); werr == nil {
					continue
				}
			}
			return nil, fmt.Errorf("GET %s: read body: %w", rawURL, readErr)
		}
		if int64(len(body)) > maxBytes {
			return nil, fmt.Errorf("GET %s: body exceeds %d bytes", rawURL, maxBytes)
		}
		return body, nil
	}
	return nil, fmt.Errorf("GET %s: request failed after %d attempts", rawURL, attempts)
}

// InstallerExists probes an installer URL with a ranged GET. It returns false
// for HTTP 404/410 and an error for transport failures or any other status.
func (c *Client) InstallerExists(ctx context.Context, rawURL string) (bool, error) {
	doer, err := c.doer()
	if err != nil {
		return false, err
	}
	normalized, _, err := norm.NormalizeURL(rawURL)
	if err != nil {
		return false, err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	attempts := c.attempts()
	for attempt := 0; attempt < attempts; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, normalized, nil)
		if err != nil {
			return false, fmt.Errorf("probe %s: %w", normalized, err)
		}
		req.Header.Set("Range", "bytes=0-0")
		if c.UserAgent != "" {
			req.Header.Set("User-Agent", c.UserAgent)
		}
		resp, err := doer.Do(req)
		if err != nil {
			if attempt+1 < attempts && ctx.Err() == nil {
				if werr := sleepContext(ctx, c.retryDelay(attempt)); werr == nil {
					continue
				}
			}
			return false, fmt.Errorf("probe %s: %w", normalized, err)
		}
		switch resp.StatusCode {
		case http.StatusOK, http.StatusPartialContent, http.StatusRequestedRangeNotSatisfiable:
			resp.Body.Close()
			return true, nil
		case http.StatusNotFound, http.StatusGone:
			resp.Body.Close()
			return false, nil
		}
		retryable := retryableStatus(resp.StatusCode)
		statusErr := statusError(http.MethodGet, normalized, resp)
		resp.Body.Close()
		if retryable && attempt+1 < attempts && ctx.Err() == nil {
			if werr := sleepContext(ctx, c.retryDelay(attempt)); werr == nil {
				continue
			}
		}
		return false, statusErr
	}
	return false, fmt.Errorf("probe %s: request failed after %d attempts", normalized, attempts)
}

func runBounded[T any](ctx context.Context, workers int, items []T, fn func(context.Context, T) error) error {
	if len(items) == 0 {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	if workers <= 0 {
		workers = 1
	}
	if workers > len(items) {
		workers = len(items)
	}
	var (
		wg       sync.WaitGroup
		errOnce  sync.Once
		firstErr error
	)
	jobs := make(chan T)
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func() {
			defer wg.Done()
			for item := range jobs {
				if err := fn(ctx, item); err != nil {
					errOnce.Do(func() {
						firstErr = err
						cancel()
					})
					return
				}
			}
		}()
	}
feed:
	for _, item := range items {
		select {
		case <-ctx.Done():
			break feed
		case jobs <- item:
		}
	}
	close(jobs)
	wg.Wait()
	if firstErr != nil {
		return firstErr
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return nil
}

// FetchFabricHot fetches the Fabric game list and per-version loader lists and
// returns every stable hot line.
func (c *Client) FetchFabricHot(ctx context.Context) ([]FabricHot, error) {
	opts := c.Options.withDefaults()
	gameURL, err := fabricGameVersionsURL(opts)
	if err != nil {
		return nil, err
	}
	gameData, err := c.fetchBytes(ctx, gameURL, c.documentLimit())
	if err != nil {
		return nil, fmt.Errorf("fetch Fabric game versions: %w", err)
	}
	games, err := parseFabricGameVersions(gameData)
	if err != nil {
		return nil, err
	}
	stable := make([]string, 0, len(games))
	for _, g := range games {
		if !g.Stable {
			continue
		}
		if err := safeSegment(g.Version); err != nil {
			return nil, fmt.Errorf("Fabric game version %q: %w", g.Version, err)
		}
		stable = append(stable, g.Version)
	}
	loaderData := make([][]byte, len(stable))
	indexes := make([]int, len(stable))
	for i := range indexes {
		indexes[i] = i
	}
	err = runBounded(ctx, defaultFetchWorkers, indexes, func(ctx context.Context, i int) error {
		url, err := fabricLoaderListURL(opts, stable[i])
		if err != nil {
			return err
		}
		data, err := c.fetchBytes(ctx, url, c.documentLimit())
		if err != nil {
			return fmt.Errorf("fetch Fabric loader list for %s: %w", stable[i], err)
		}
		loaderData[i] = data
		return nil
	})
	if err != nil {
		return nil, err
	}
	loaders := make(map[string][]byte, len(stable))
	for i, mc := range stable {
		loaders[mc] = loaderData[i]
	}
	hots, err := SelectFabricHot(FabricListings{GameVersions: gameData, Loaders: loaders}, opts)
	if err != nil {
		return nil, err
	}
	return hots, nil
}

// FetchFabricSeed fetches the profile JSON for hot and resolves any missing
// file facts by downloading the affected artifacts.
func (c *Client) FetchFabricSeed(ctx context.Context, hot FabricHot) (SeedDescriptor, error) {
	opts := c.Options.withDefaults()
	if err := safeSegment(hot.Minecraft); err != nil {
		return SeedDescriptor{}, fmt.Errorf("Fabric Minecraft version %q: %w", hot.Minecraft, err)
	}
	if err := safeSegment(hot.Version); err != nil {
		return SeedDescriptor{}, fmt.Errorf("Fabric loader version %q: %w", hot.Version, err)
	}
	if hot.ProfileURL == "" {
		u, err := fabricProfileURL(opts, hot.Minecraft, hot.Version)
		if err != nil {
			return SeedDescriptor{}, err
		}
		hot.ProfileURL = u
	}
	profileData, err := c.fetchBytes(ctx, hot.ProfileURL, c.documentLimit())
	if err != nil {
		return SeedDescriptor{}, fmt.Errorf("fetch Fabric profile for %s/%s: %w", hot.Minecraft, hot.Version, err)
	}
	descriptor, err := BuildFabricSeed(FabricSeedInput{Hot: hot, ProfileJSON: profileData}, opts)
	if err != nil {
		return SeedDescriptor{}, err
	}
	return c.resolveMissingFacts(ctx, descriptor, "Fabric")
}

// resolveMissingFacts downloads artifacts whose size, SHA-1 or SHA-256 is
// missing from installer/profile/library metadata, merges the computed facts
// and reapplies the canonical file closure. Files that already carry all three
// facts are left untouched and never downloaded; repeated URLs are fetched
// once.
func (c *Client) resolveMissingFacts(ctx context.Context, descriptor SeedDescriptor, loader string) (SeedDescriptor, error) {
	files := descriptor.Files
	missing := make(map[string][]int)
	order := make([]string, 0)
	for i := range files {
		f := &files[i]
		if f.SizeKnown && f.SHA1 != "" && f.SHA256 != "" {
			continue
		}
		if _, ok := missing[f.URL]; !ok {
			order = append(order, f.URL)
		}
		missing[f.URL] = append(missing[f.URL], i)
	}
	if len(order) == 0 {
		return descriptor, nil
	}
	err := runBounded(ctx, factFetchWorkers, order, func(ctx context.Context, rawURL string) error {
		data, err := c.fetchBytes(ctx, rawURL, c.fileLimit())
		if err != nil {
			return fmt.Errorf("fetch %s artifact %s: %w", loader, rawURL, err)
		}
		fetched := factsFromBytes(data)
		for _, i := range missing[rawURL] {
			file := &files[i]
			merged, err := mergeFacts(fileFacts(*file), fetched)
			if err != nil {
				return fmt.Errorf("verify %s artifact %s: %w", loader, rawURL, err)
			}
			applyFacts(file, merged)
		}
		return nil
	})
	if err != nil {
		return SeedDescriptor{}, err
	}
	files, err = canonicalFiles(files)
	if err != nil {
		return SeedDescriptor{}, fmt.Errorf("%s closure for %s/%s: %w", loader, descriptor.Minecraft, descriptor.Version, err)
	}
	descriptor.Files = files
	return descriptor, nil
}

func filterProbedInstallers[T any](ctx context.Context, c *Client, hots []T, installerURL func(T) string) ([]T, error) {
	exists := make([]bool, len(hots))
	indexes := make([]int, len(hots))
	for i := range indexes {
		indexes[i] = i
	}
	err := runBounded(ctx, defaultFetchWorkers, indexes, func(ctx context.Context, i int) error {
		ok, err := c.InstallerExists(ctx, installerURL(hots[i]))
		if err != nil {
			return err
		}
		exists[i] = ok
		return nil
	})
	if err != nil {
		return nil, err
	}
	filtered := make([]T, 0, len(hots))
	for i, ok := range exists {
		if ok {
			filtered = append(filtered, hots[i])
		}
	}
	if len(filtered) == 0 {
		return nil, fmt.Errorf("no installer was reachable")
	}
	return filtered, nil
}

// FetchForgeHot fetches Forge promotions/metadata and returns the hot lines
// whose installer is actually reachable.
func (c *Client) FetchForgeHot(ctx context.Context) ([]ForgeHot, error) {
	opts := c.Options.withDefaults()
	metadataURL, err := joinURL(opts.ForgeMavenBase, "net", "minecraftforge", "forge", "maven-metadata.xml")
	if err != nil {
		return nil, err
	}
	urls := []string{opts.ForgePromotionsURL, metadataURL}
	docs := make([][]byte, len(urls))
	indexes := []int{0, 1}
	err = runBounded(ctx, 2, indexes, func(ctx context.Context, i int) error {
		data, err := c.fetchBytes(ctx, urls[i], c.documentLimit())
		if err != nil {
			return fmt.Errorf("fetch %s: %w", urls[i], err)
		}
		docs[i] = data
		return nil
	})
	if err != nil {
		return nil, err
	}
	hots, err := SelectForgeHot(ForgeListings{Promotions: docs[0], MavenMetadata: docs[1]}, opts)
	if err != nil {
		return nil, err
	}
	return filterProbedInstallers(ctx, c, hots, func(h ForgeHot) string { return h.InstallerURL })
}

// FetchForgeSeed fetches the installer for hot and builds its descriptor.
func (c *Client) FetchForgeSeed(ctx context.Context, hot ForgeHot) (SeedDescriptor, error) {
	if hot.InstallerURL == "" {
		return SeedDescriptor{}, fmt.Errorf("Forge installer URL is empty")
	}
	installer, err := c.fetchBytes(ctx, hot.InstallerURL, c.installerLimit())
	if err != nil {
		return SeedDescriptor{}, fmt.Errorf("fetch Forge installer for %s/%s: %w", hot.Minecraft, hot.Version, err)
	}
	descriptor, err := BuildForgeSeed(ForgeSeedInput{Hot: hot, Installer: installer}, c.Options.withDefaults())
	if err != nil {
		return SeedDescriptor{}, err
	}
	return c.resolveMissingFacts(ctx, descriptor, "Forge")
}

// FetchNeoForgeHot fetches NeoForge maven metadata and returns the hot lines
// whose installer is actually reachable.
func (c *Client) FetchNeoForgeHot(ctx context.Context) ([]NeoForgeHot, error) {
	opts := c.Options.withDefaults()
	metadataURL, err := joinURL(opts.NeoForgeMavenBase, "net", "neoforged", "neoforge", "maven-metadata.xml")
	if err != nil {
		return nil, err
	}
	metadata, err := c.fetchBytes(ctx, metadataURL, c.documentLimit())
	if err != nil {
		return nil, fmt.Errorf("fetch NeoForge maven metadata: %w", err)
	}
	hots, err := SelectNeoForgeHot(metadata, opts)
	if err != nil {
		return nil, err
	}
	return filterProbedInstallers(ctx, c, hots, func(h NeoForgeHot) string { return h.InstallerURL })
}

// FetchNeoForgeSeed fetches the installer for hot and builds its descriptor.
func (c *Client) FetchNeoForgeSeed(ctx context.Context, hot NeoForgeHot) (SeedDescriptor, error) {
	opts := c.Options.withDefaults()
	if err := safeSegment(hot.Version); err != nil {
		return SeedDescriptor{}, fmt.Errorf("NeoForge version %q: %w", hot.Version, err)
	}
	installerURL := hot.InstallerURL
	if installerURL == "" {
		u, err := joinURL(opts.NeoForgeMavenBase, "net", "neoforged", "neoforge", hot.Version, "neoforge-"+hot.Version+"-installer.jar")
		if err != nil {
			return SeedDescriptor{}, err
		}
		installerURL = u
	}
	installer, err := c.fetchBytes(ctx, installerURL, c.installerLimit())
	if err != nil {
		return SeedDescriptor{}, fmt.Errorf("fetch NeoForge installer for %s/%s: %w", hot.Minecraft, hot.Version, err)
	}
	hot.InstallerURL = installerURL
	descriptor, err := BuildNeoForgeSeed(NeoForgeSeedInput{Hot: hot, Installer: installer}, opts)
	if err != nil {
		return SeedDescriptor{}, err
	}
	return c.resolveMissingFacts(ctx, descriptor, "NeoForge")
}
