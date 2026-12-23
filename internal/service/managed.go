package service

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/NodeStoneDev/magneticflux/internal/config"
	"github.com/NodeStoneDev/magneticflux/internal/controlplane"
)

// DefaultRefreshAfter is used when a Worker response omits refreshAfterSeconds. A managed
// provider re-fetches its complete configuration and S3 credentials at least once a day.
const DefaultRefreshAfter = 24 * time.Hour

// BootstrapClient is the subset of the Worker client needed by the managed lifecycle.
type BootstrapClient interface {
	Bootstrap(ctx context.Context) (*controlplane.BootstrapResponse, error)
}

// ManagedIdentity is the immutable identity a token is bound to. A refresh that changes any of
// these fields is rejected: rotating a machine's name/generatedBy/buckets must be an explicit
// operator action with a restart, not something that can happen silently between polls.
type ManagedIdentity struct {
	Name        string
	GeneratedBy string
	Namespace   string
	Buckets     []string
}

// ManagedManager owns the token-only lifecycle: initial bootstrap, the daily refresh, and the
// fail-closed clearing of managed configuration/credentials. It is deliberately the only
// component that holds a *ProviderService constructed from control-plane-delivered secrets.
type ManagedManager struct {
	mu      sync.RWMutex
	client  BootstrapClient
	baseURL string

	svc          *ProviderService
	cfg          *config.Config
	identity     ManagedIdentity
	configVer    int64
	stateVersion string
	refreshAfter time.Duration
	nextRefresh  time.Time

	httpListen   string
	httpServeDir string

	newService func(*config.Config) (*ProviderService, error)
	now        func() time.Time
	logf       func(string, ...any)
}

// NewManagedManager creates a manager for a token-only provider. baseURL is the control-plane
// origin; the bearer token lives only inside the bootstrap client.
func NewManagedManager(client BootstrapClient, baseURL string) *ManagedManager {
	return &ManagedManager{
		client:     client,
		baseURL:    strings.TrimRight(strings.TrimSpace(baseURL), "/"),
		newService: NewProviderService,
		now:        time.Now,
		logf:       log.Printf,
	}
}

// BuildManagedConfig merges a bootstrap payload into a complete, validated provider config.
// Identity fields come from the token's machine record; S3 keys come only from the separate
// credentials map and are never required in the stored config. Any mismatch between the
// machine bucket list, enabled buckets, and returned credentials is fatal.
func BuildManagedConfig(resp *controlplane.BootstrapResponse, baseURL, tokenEnv string) (*config.Config, error) {
	if resp == nil {
		return nil, errors.New("bootstrap response is empty")
	}
	if strings.TrimSpace(resp.Name) == "" {
		return nil, errors.New("bootstrap response has empty machine name")
	}
	if strings.TrimSpace(resp.GeneratedBy) == "" {
		return nil, errors.New("bootstrap response has empty generatedBy")
	}
	if strings.TrimSpace(resp.Namespace) == "" {
		return nil, errors.New("bootstrap response has empty namespace")
	}
	if len(resp.Config) == 0 {
		return nil, errors.New("bootstrap response has no config")
	}
	if strings.TrimSpace(resp.StateVersion) == "" {
		return nil, errors.New("bootstrap response has no stateVersion")
	}
	if len(resp.Buckets) == 0 {
		return nil, errors.New("bootstrap response has no buckets")
	}
	if len(resp.Credentials) == 0 {
		return nil, errors.New("bootstrap response has no credentials")
	}

	cfg, err := config.DecodeJSON(resp.Config, "worker bootstrap config")
	if err != nil {
		return nil, err
	}

	// The token authenticates the machine; identity must follow the machine record, never the
	// mutable stored config. The Worker already writes these fields, but enforcing them here
	// makes a malicious or stale bootstrap impossible to turn into a different publisher.
	cfg.Server.WorkerID = strings.TrimSpace(resp.GeneratedBy)
	cfg.Server.Namespace = strings.TrimSpace(resp.Namespace)
	if cfg.ControlPlane == nil {
		cfg.ControlPlane = &config.ControlPlaneConfig{}
	}
	cfg.ControlPlane.Enabled = true
	cfg.ControlPlane.URL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	cfg.ControlPlane.TokenEnv = tokenEnv

	machineBuckets := make(map[string]bool, len(resp.Buckets))
	for _, name := range resp.Buckets {
		name = strings.TrimSpace(name)
		if name == "" {
			return nil, errors.New("bootstrap buckets contains an empty name")
		}
		if machineBuckets[name] {
			return nil, fmt.Errorf("bootstrap buckets contains duplicate %q", name)
		}
		machineBuckets[name] = true
	}
	for name := range resp.Credentials {
		if !machineBuckets[strings.TrimSpace(name)] {
			return nil, fmt.Errorf("bootstrap returned credentials for bucket %q that is not assigned to this machine", name)
		}
	}
	for name := range machineBuckets {
		if _, ok := resp.Credentials[name]; !ok {
			return nil, fmt.Errorf("bootstrap is missing credentials for machine bucket %q", name)
		}
	}

	enabled := make(map[string]bool, len(resp.Buckets))
	for i := range cfg.Buckets {
		b := &cfg.Buckets[i]
		b.Name = strings.TrimSpace(b.Name)
		if !b.Enabled {
			continue
		}
		b.Type = strings.ToLower(strings.TrimSpace(b.Type))
		if b.Type == "" {
			b.Type = "s3"
		}
		if b.Type != "s3" {
			return nil, fmt.Errorf("bucket %q is type %q, but managed control-plane mode supports only s3 buckets", b.Name, b.Type)
		}
		cred, ok := resp.Credentials[b.Name]
		if !ok {
			return nil, fmt.Errorf("bootstrap config enables bucket %q but the machine did not receive credentials for it", b.Name)
		}
		if cred.AccessKey == "" || cred.SecretKey == "" {
			return nil, fmt.Errorf("bootstrap credentials for bucket %q are incomplete", b.Name)
		}
		b.Endpoint = cred.Endpoint
		b.Region = cred.Region
		b.Bucket = cred.Bucket
		b.Prefix = cred.Prefix
		b.ForcePathStyle = cred.ForcePathStyle
		b.AccessKey = cred.AccessKey
		b.SecretKey = cred.SecretKey
		// The environment variables are local-mode transport. Clearing them prevents an
		// unrelated shell variable from overriding a control-plane credential.
		b.AccessKeyEnv = ""
		b.SecretKeyEnv = ""
		enabled[b.Name] = true
	}
	for name := range machineBuckets {
		if !enabled[name] {
			return nil, fmt.Errorf("machine bucket %q is not enabled in the stored provider config", name)
		}
	}
	for name := range enabled {
		if !machineBuckets[name] {
			return nil, fmt.Errorf("stored provider config enables bucket %q, which is not assigned to this machine", name)
		}
	}

	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("worker bootstrap config: %w", err)
	}
	return cfg, nil
}

// Bootstrap performs the initial fetch. On failure no configuration or credentials are kept.
func (m *ManagedManager) Bootstrap(ctx context.Context) error {
	_, err := m.refresh(ctx, true)
	return err
}

// Refresh re-fetches the token's bootstrap payload. Any failure clears the managed config,
// credentials, and service pointer before returning; callers must stop the provider rather than
// continue with stale secrets. A successful refresh with a new stateVersion swaps in a newly
// constructed ProviderService at the current sync boundary.
func (m *ManagedManager) Refresh(ctx context.Context) (bool, error) {
	return m.refresh(ctx, false)
}

func (m *ManagedManager) refresh(ctx context.Context, initial bool) (bool, error) {
	resp, err := m.client.Bootstrap(ctx)
	if err != nil {
		m.Clear()
		if controlplane.IsAuthError(err) {
			return false, fmt.Errorf("managed bootstrap rejected the machine token (credentials cleared): %w", err)
		}
		return false, fmt.Errorf("managed bootstrap failed (configuration and credentials cleared): %w", err)
	}

	cfg, err := BuildManagedConfig(resp, m.baseURL, "MAGNETICFLUX_TOKEN")
	if err != nil {
		m.Clear()
		return false, fmt.Errorf("managed bootstrap config rejected (configuration and credentials cleared): %w", err)
	}

	identity := ManagedIdentity{
		Name:        strings.TrimSpace(resp.Name),
		GeneratedBy: strings.TrimSpace(resp.GeneratedBy),
		Namespace:   strings.TrimSpace(resp.Namespace),
		Buckets:     sortedStrings(resp.Buckets),
	}
	refreshAfter := DefaultRefreshAfter
	if resp.RefreshAfterSeconds > 0 {
		refreshAfter = time.Duration(resp.RefreshAfterSeconds) * time.Second
	}

	m.mu.RLock()
	hadService := m.svc != nil
	prevState := m.stateVersion
	prevConfigVer := m.configVer
	prevIdentity := m.identity
	prevListen := m.httpListen
	prevServeDir := m.httpServeDir
	m.mu.RUnlock()

	if !initial && hadService {
		if prevIdentity.Name != identity.Name || prevIdentity.GeneratedBy != identity.GeneratedBy ||
			prevIdentity.Namespace != identity.Namespace || !sameStrings(prevIdentity.Buckets, identity.Buckets) {
			m.Clear()
			return false, errors.New("control plane changed the machine identity on refresh; configuration and credentials cleared, restart required")
		}
		if prevListen != cfg.Server.HTTPListen || prevServeDir != cfg.Server.HTTPServeDir {
			m.Clear()
			return false, errors.New("control plane changed server.http_listen/http_serve_dir on refresh; configuration and credentials cleared, restart required")
		}
	}

	if !initial && hadService && prevState == resp.StateVersion && prevConfigVer == resp.ConfigVersion {
		m.mu.Lock()
		m.nextRefresh = m.now().Add(refreshAfter)
		m.refreshAfter = refreshAfter
		m.mu.Unlock()
		return false, nil
	}

	svc, err := m.newService(cfg)
	if err != nil {
		m.Clear()
		return false, fmt.Errorf("managed bootstrap service initialization failed (configuration and credentials cleared): %w", err)
	}

	m.mu.Lock()
	m.svc = svc
	m.cfg = cfg
	m.identity = identity
	m.configVer = resp.ConfigVersion
	m.stateVersion = resp.StateVersion
	m.refreshAfter = refreshAfter
	m.nextRefresh = m.now().Add(refreshAfter)
	if initial {
		m.httpListen = cfg.Server.HTTPListen
		m.httpServeDir = cfg.Server.HTTPServeDir
	}
	m.mu.Unlock()
	m.logf("[Managed] Loaded config version %d for %s (%s), refresh in %s (state=%s)",
		resp.ConfigVersion, identity.Name, identity.GeneratedBy, refreshAfter, shortHash(resp.StateVersion))
	return true, nil
}

// Clear drops every reference to managed credentials and configuration. It is called on any
// tenure failure and on shutdown. The failure path in main exits immediately after this, so no
// stale secret remains usable by a running provider; production sync work is single-threaded,
// meaning no sync can be mid-flight when Clear runs.
func (m *ManagedManager) Clear() {
	m.mu.Lock()
	m.svc = nil
	m.cfg = nil
	m.stateVersion = ""
	m.configVer = 0
	m.refreshAfter = 0
	m.nextRefresh = time.Time{}
	m.mu.Unlock()
}

// Service returns the current provider service, or nil when the provider has been cleared.
func (m *ManagedManager) Service() *ProviderService {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.svc
}

// Config returns the current validated configuration for preflight and HTTP setup. Callers must
// not log or persist it: it contains in-memory S3 credentials.
func (m *ManagedManager) Config() *config.Config {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.cfg
}

// PollInterval returns the current poll interval (or the default when cleared).
func (m *ManagedManager) PollInterval() time.Duration {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.cfg == nil {
		return 10 * time.Minute
	}
	return m.cfg.Server.ParsedPollInterval()
}

// NextRefresh reports when the daily bootstrap refresh is due.
func (m *ManagedManager) NextRefresh() time.Time {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.nextRefresh
}

// RefreshAfter reports the interval from the last successful bootstrap.
func (m *ManagedManager) RefreshAfter() time.Duration {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.refreshAfter
}

// NeedsCredentialRefresh reports whether a sync error suggests the Worker token or an S3
// credential was rejected. The caller then performs one bootstrap refresh; if it fails, the
// manager clears secrets and main stops. String matching covers S3's "status 401/403" errors;
// Worker API errors are checked structurally.
func NeedsCredentialRefresh(err error) bool {
	if err == nil {
		return false
	}
	if controlplane.IsAuthError(err) {
		return true
	}
	msg := err.Error()
	return strings.Contains(msg, " status 401") || strings.Contains(msg, " status 403")
}

func sortedStrings(in []string) []string {
	out := make([]string, 0, len(in))
	for _, s := range in {
		out = append(out, strings.TrimSpace(s))
	}
	sort.Strings(out)
	return out
}

func sameStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
