package modloader

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/NodeStoneDev/magneticflux/internal/fetchmirror"
)

type fallbackFailure int

const (
	fallbackHealthy fallbackFailure = iota
	fallbackTransport
	fallback503
	fallback404
	fallback410
	fallbackHang
)

// fallbackDoer is a local-only Doer for mod-loader fallback tests. Requests
// for official hosts are either failed/hung on purpose or rewritten to the
// local httptest server; mirror requests go straight to that server's /mirror
// path. No test ever reaches the network.
type fallbackDoer struct {
	srv        *httptest.Server
	localHost  string
	official   map[string]bool
	mu         sync.Mutex
	mode       fallbackFailure
	hostModes  map[string]fallbackFailure
	hostCounts map[string]int
	mirrors    int
}

func newFallbackDoer(srv *httptest.Server, officialHosts ...string) *fallbackDoer {
	d := &fallbackDoer{
		srv:        srv,
		localHost:  strings.TrimPrefix(srv.URL, "http://"),
		official:   make(map[string]bool, len(officialHosts)),
		hostModes:  make(map[string]fallbackFailure),
		hostCounts: make(map[string]int),
	}
	for _, host := range officialHosts {
		d.official[host] = true
	}
	return d
}

func (d *fallbackDoer) setMode(mode fallbackFailure) {
	d.mu.Lock()
	d.mode = mode
	d.mu.Unlock()
}

func (d *fallbackDoer) setHostMode(host string, mode fallbackFailure) {
	d.mu.Lock()
	d.hostModes[host] = mode
	d.mu.Unlock()
}

func (d *fallbackDoer) counts() (mirrorRequests int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.mirrors
}

func (d *fallbackDoer) hostCount(host string) int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.hostCounts[host]
}

func (d *fallbackDoer) Do(req *http.Request) (*http.Response, error) {
	host := req.URL.Host
	if host == d.localHost {
		if strings.HasPrefix(req.URL.Path, "/mirror") {
			d.mu.Lock()
			d.mirrors++
			d.mu.Unlock()
		}
		return d.srv.Client().Do(req)
	}
	if !d.official[host] {
		return nil, fmt.Errorf("fallbackDoer: unexpected host %q", host)
	}
	d.mu.Lock()
	d.hostCounts[host]++
	mode := d.mode
	if hostMode, ok := d.hostModes[host]; ok {
		mode = hostMode
	}
	d.mu.Unlock()
	switch mode {
	case fallbackTransport:
		return nil, fmt.Errorf("simulated transport failure for %s", req.URL.Redacted())
	case fallback503:
		return fallbackStatusResponse(req, http.StatusServiceUnavailable), nil
	case fallback404:
		return fallbackStatusResponse(req, http.StatusNotFound), nil
	case fallback410:
		return fallbackStatusResponse(req, http.StatusGone), nil
	case fallbackHang:
		<-req.Context().Done()
		return nil, req.Context().Err()
	default:
		clone := req.Clone(req.Context())
		clone.URL.Scheme = "http"
		clone.URL.Host = d.localHost
		clone.Host = ""
		return d.srv.Client().Do(clone)
	}
}

func fallbackStatusResponse(req *http.Request, status int) *http.Response {
	return &http.Response{
		StatusCode: status,
		Status:     fmt.Sprintf("%d %s", status, http.StatusText(status)),
		Header:     make(http.Header),
		Body:       io.NopCloser(strings.NewReader("simulated failure")),
		Request:    req,
	}
}

type probeDoer func(*http.Request) (*http.Response, error)

func (f probeDoer) Do(req *http.Request) (*http.Response, error) { return f(req) }

func newFallbackServer(t *testing.T, files map[string][]byte) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		if strings.HasPrefix(path, "/mirror") {
			path = strings.TrimPrefix(path, "/mirror")
		}
		data, ok := files[path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Range") != "" {
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(data[:1])
			return
		}
		_, _ = w.Write(data)
	}))
	t.Cleanup(srv.Close)
	return srv
}

type fallbackFixture struct {
	srv           *httptest.Server
	opts          Options
	mounts        map[string][]fetchmirror.Mount
	officialHosts []string
	fetch         func(context.Context, *Client) (SeedDescriptor, error)
}

func newFallbackFixture(t *testing.T, loader Loader) fallbackFixture {
	t.Helper()
	mirrorBase := func(srv *httptest.Server) string { return srv.URL + "/mirror" }
	switch loader {
	case LoaderFabric:
		shared := []byte("fallback-shared")
		intermediary := []byte("fallback-intermediary")
		loaderJar := []byte("fallback-loader")
		sharedFacts := factsFromBytes(shared)
		profile, err := json.Marshal(map[string]any{
			"id":           "fabric-loader-0.16.14-1.21.4",
			"inheritsFrom": "1.21.4",
			"libraries": []map[string]any{
				{
					"name":   "org.ow2.asm:asm:9.10.1",
					"url":    "https://maven.fabricmc.net/",
					"sha1":   sharedFacts.SHA1,
					"sha256": sharedFacts.SHA256,
					"size":   len(shared),
				},
				{"name": "net.fabricmc:intermediary:1.21.4", "url": "https://maven.fabricmc.net/"},
				{"name": "net.fabricmc:fabric-loader:0.16.14", "url": "https://maven.fabricmc.net/"},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		files := map[string][]byte{
			"/v2/versions/game":                                             []byte(`[{"version":"1.21.4","stable":true}]`),
			"/v2/versions/loader/1.21.4":                                    []byte(`[{"loader":{"version":"0.16.14","stable":true}}]`),
			"/v2/versions/loader/1.21.4/0.16.14/profile/json":               profile,
			"/net/fabricmc/intermediary/1.21.4/intermediary-1.21.4.jar":     intermediary,
			"/net/fabricmc/fabric-loader/0.16.14/fabric-loader-0.16.14.jar": loaderJar,
		}
		srv := newFallbackServer(t, files)
		metaHost := "meta.fabricmc.net"
		mavenHost := "maven.fabricmc.net"
		return fallbackFixture{
			srv:  srv,
			opts: Options{FabricMetaBase: "https://meta.fabricmc.net", FabricMavenBase: "https://maven.fabricmc.net/"},
			mounts: map[string][]fetchmirror.Mount{
				metaHost:  {{From: "", To: []string{mirrorBase(srv)}}},
				mavenHost: {{From: "", To: []string{mirrorBase(srv)}}},
			},
			officialHosts: []string{metaHost, mavenHost},
			fetch: func(ctx context.Context, c *Client) (SeedDescriptor, error) {
				hots, err := c.FetchFabricHot(ctx)
				if err != nil {
					return SeedDescriptor{}, err
				}
				if len(hots) != 1 {
					return SeedDescriptor{}, fmt.Errorf("FetchFabricHot returned %d hots, want 1", len(hots))
				}
				return c.FetchFabricSeed(ctx, hots[0])
			},
		}
	case LoaderForge:
		installer := forgeTestInstaller(t, "1.21.4", "54.1.22")
		files := map[string][]byte{
			"/promos.json": []byte(`{"promos":{"1.21.4-recommended":"54.1.22","1.20.1-recommended":"47.4.0"}}`),
			"/net/minecraftforge/forge/maven-metadata.xml": []byte(`<metadata><versioning><versions>
				<version>1.21.4-54.1.22</version><version>1.20.1-47.4.0</version>
			</versions></versioning></metadata>`),
			"/net/minecraftforge/forge/1.21.4-54.1.22/forge-1.21.4-54.1.22-installer.jar": installer,
			"/lib.jar": []byte("forge-lib"),
		}
		srv := newFallbackServer(t, files)
		mavenHost := "maven.minecraftforge.net"
		libHost := "libs.example"
		return fallbackFixture{
			srv: srv,
			opts: Options{
				ForgePromotionsURL: srv.URL + "/promos.json",
				ForgeMavenBase:     "https://maven.minecraftforge.net/",
			},
			mounts: map[string][]fetchmirror.Mount{
				mavenHost: {{From: "", To: []string{mirrorBase(srv)}}},
				libHost:   {{From: "", To: []string{mirrorBase(srv)}}},
			},
			officialHosts: []string{mavenHost, libHost},
			fetch: func(ctx context.Context, c *Client) (SeedDescriptor, error) {
				hots, err := c.FetchForgeHot(ctx)
				if err != nil {
					return SeedDescriptor{}, err
				}
				if len(hots) != 1 {
					return SeedDescriptor{}, fmt.Errorf("FetchForgeHot returned %d hots, want 1", len(hots))
				}
				return c.FetchForgeSeed(ctx, hots[0])
			},
		}
	case LoaderNeoForge:
		installer := neoTestInstaller(t, "1.21.4", "21.4.161")
		files := map[string][]byte{
			"/releases/net/neoforged/neoforge/maven-metadata.xml": []byte(`<metadata><versioning><versions>
				<version>21.4.161</version>
				<version>21.4.120-beta</version>
				<version>21.5.1-beta</version>
				<version>0.25w14craftmine.3-beta</version>
			</versions></versioning></metadata>`),
			"/releases/net/neoforged/neoforge/21.4.161/neoforge-21.4.161-installer.jar": installer,
			"/neo.jar": []byte("neo-lib"),
		}
		srv := newFallbackServer(t, files)
		mavenHost := "maven.neoforged.net"
		libHost := "libs.example"
		return fallbackFixture{
			srv:  srv,
			opts: Options{NeoForgeMavenBase: "https://maven.neoforged.net/releases/"},
			mounts: map[string][]fetchmirror.Mount{
				mavenHost: {{From: "releases/", To: []string{srv.URL + "/mirror/releases"}}},
				libHost:   {{From: "", To: []string{mirrorBase(srv)}}},
			},
			officialHosts: []string{mavenHost, libHost},
			fetch: func(ctx context.Context, c *Client) (SeedDescriptor, error) {
				hots, err := c.FetchNeoForgeHot(ctx)
				if err != nil {
					return SeedDescriptor{}, err
				}
				if len(hots) != 1 {
					return SeedDescriptor{}, fmt.Errorf("FetchNeoForgeHot returned %d hots, want 1", len(hots))
				}
				return c.FetchNeoForgeSeed(ctx, hots[0])
			},
		}
	default:
		t.Fatalf("unsupported loader %q", loader)
		return fallbackFixture{}
	}
}

func TestFallbackFetchMatchesOfficialDescriptors(t *testing.T) {
	cases := []struct {
		name   string
		loader Loader
		mode   fallbackFailure
	}{
		{"fabric transport error", LoaderFabric, fallbackTransport},
		{"forge 503", LoaderForge, fallback503},
		{"neoforge 503", LoaderNeoForge, fallback503},
	}
	ctx := context.Background()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fx := newFallbackFixture(t, tc.loader)

			healthyDoer := newFallbackDoer(fx.srv, fx.officialHosts...)
			healthy := NewClient(healthyDoer, fx.opts)
			healthy.MaxAttempts = 1
			healthy.RetryBaseDelay = time.Millisecond
			want, err := fx.fetch(ctx, healthy)
			if err != nil {
				t.Fatalf("healthy fetch: %v", err)
			}
			if mirrors := healthyDoer.counts(); mirrors != 0 {
				t.Fatalf("healthy official fetch made %d mirror requests, want 0", mirrors)
			}

			failingDoer := newFallbackDoer(fx.srv, fx.officialHosts...)
			failingDoer.setMode(tc.mode)
			table := fetchmirror.NewTable(fx.mounts, fetchmirror.Options{
				ProbeTimeout: 100 * time.Millisecond,
				Cooldown:     time.Minute,
			})
			failing := NewClient(failingDoer, fx.opts)
			failing.MaxAttempts = 1
			failing.RetryBaseDelay = time.Millisecond
			failing.FetchMirrors = table
			got, err := fx.fetch(ctx, failing)
			if err != nil {
				t.Fatalf("fallback fetch: %v", err)
			}
			if mirrors := failingDoer.counts(); mirrors == 0 {
				t.Fatal("fallback fetch succeeded without any mirror request")
			}
			if !reflect.DeepEqual(want, got) {
				t.Fatalf("descriptor from fallback differs from official-only descriptor:\nwant=%+v\ngot=%+v", want, got)
			}
			for i := range got.Files {
				if got.Files[i].URL != want.Files[i].URL {
					t.Fatalf("file %d URL = %q, want official %q", i, got.Files[i].URL, want.Files[i].URL)
				}
			}
		})
	}
}

func TestFallbackOfficialHangFallsBackFastAndSharesState(t *testing.T) {
	fx := newFallbackFixture(t, LoaderFabric)
	doer := newFallbackDoer(fx.srv, fx.officialHosts...)
	// Only the metadata host hangs; the maven host stays healthy so the test
	// isolates the shared cooldown for one host.
	doer.setHostMode("meta.fabricmc.net", fallbackHang)
	table := fetchmirror.NewTable(fx.mounts, fetchmirror.Options{
		ProbeTimeout: 40 * time.Millisecond,
		Cooldown:     time.Minute,
	})
	c := NewClient(doer, fx.opts)
	c.MaxAttempts = 1
	c.RetryBaseDelay = time.Millisecond
	c.FetchMirrors = table
	ctx := context.Background()

	start := time.Now()
	hots, err := c.FetchFabricHot(ctx)
	if err != nil {
		t.Fatalf("FetchFabricHot: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("hung official host took %s to fall back, want prompt probe timeout", elapsed)
	}
	if len(hots) != 1 {
		t.Fatalf("hots = %+v, want 1", hots)
	}
	if _, err := c.FetchFabricSeed(ctx, hots[0]); err != nil {
		t.Fatalf("FetchFabricSeed: %v", err)
	}
	if got := doer.hostCount("meta.fabricmc.net"); got != 1 {
		t.Fatalf("metadata host official requests = %d, want 1 (subsequent requests must use shared degraded state)", got)
	}
	if got := doer.hostCount("maven.fabricmc.net"); got == 0 {
		t.Fatal("healthy maven host was never tried officially")
	}
	if !table.MirrorFirst("meta.fabricmc.net") {
		t.Fatal("metadata host is not marked degraded")
	}
	if table.MirrorFirst("maven.fabricmc.net") {
		t.Fatal("healthy maven host was marked degraded")
	}
}

func TestInstallerExistsFallbackSemantics(t *testing.T) {
	ctx := context.Background()
	mounts := map[string][]fetchmirror.Mount{
		"official.test": {{From: "", To: []string{"https://mirror.test/m"}}},
	}
	newClient := func(doer Doer) *Client {
		c := NewClient(doer, Options{})
		c.MaxAttempts = 1
		c.RetryBaseDelay = time.Millisecond
		c.FetchMirrors = fetchmirror.NewTable(mounts, fetchmirror.Options{ProbeTimeout: time.Second})
		return c
	}

	for _, status := range []int{http.StatusNotFound, http.StatusGone} {
		t.Run(fmt.Sprintf("official %d is authoritative", status), func(t *testing.T) {
			var mirrorCalls atomic.Int32
			doer := probeDoer(func(req *http.Request) (*http.Response, error) {
				if req.URL.Host == "official.test" {
					return fallbackStatusResponse(req, status), nil
				}
				mirrorCalls.Add(1)
				return fallbackStatusResponse(req, http.StatusOK), nil
			})
			ok, err := newClient(doer).InstallerExists(ctx, "https://official.test/installer.jar")
			if err != nil || ok {
				t.Fatalf("InstallerExists = (%v, %v), want (false, nil)", ok, err)
			}
			if got := mirrorCalls.Load(); got != 0 {
				t.Fatalf("official %d still contacted the mirror %d times", status, got)
			}
		})
	}

	for _, tc := range []struct {
		status int
		want   bool
	}{
		{http.StatusOK, true},
		{http.StatusPartialContent, true},
		{http.StatusRequestedRangeNotSatisfiable, true},
		{http.StatusNotFound, false},
		{http.StatusGone, false},
	} {
		t.Run(fmt.Sprintf("mirror %d", tc.status), func(t *testing.T) {
			var officialCalls, mirrorCalls atomic.Int32
			doer := probeDoer(func(req *http.Request) (*http.Response, error) {
				if req.URL.Host == "official.test" {
					officialCalls.Add(1)
					return nil, errors.New("simulated official transport failure")
				}
				mirrorCalls.Add(1)
				return fallbackStatusResponse(req, tc.status), nil
			})
			ok, err := newClient(doer).InstallerExists(ctx, "https://official.test/installer.jar")
			if err != nil || ok != tc.want {
				t.Fatalf("InstallerExists = (%v, %v), want (%v, nil)", ok, err, tc.want)
			}
			if officialCalls.Load() != 1 {
				t.Fatalf("official attempts = %d, want 1", officialCalls.Load())
			}
			if mirrorCalls.Load() != 1 {
				t.Fatalf("mirror attempts = %d, want 1", mirrorCalls.Load())
			}
		})
	}

	t.Run("official 503 falls back to mirror", func(t *testing.T) {
		var officialCalls, mirrorCalls atomic.Int32
		doer := probeDoer(func(req *http.Request) (*http.Response, error) {
			if req.URL.Host == "official.test" {
				officialCalls.Add(1)
				return fallbackStatusResponse(req, http.StatusServiceUnavailable), nil
			}
			mirrorCalls.Add(1)
			return fallbackStatusResponse(req, http.StatusOK), nil
		})
		ok, err := newClient(doer).InstallerExists(ctx, "https://official.test/installer.jar")
		if err != nil || !ok {
			t.Fatalf("InstallerExists = (%v, %v), want (true, nil)", ok, err)
		}
		if officialCalls.Load() != 1 || mirrorCalls.Load() != 1 {
			t.Fatalf("calls official=%d mirror=%d, want 1/1", officialCalls.Load(), mirrorCalls.Load())
		}
	})

	t.Run("mirror order and fallthrough", func(t *testing.T) {
		var mirror1, mirror2 atomic.Int32
		doer := probeDoer(func(req *http.Request) (*http.Response, error) {
			switch req.URL.Host {
			case "official.test":
				return nil, errors.New("official down")
			case "mirror1.test":
				mirror1.Add(1)
				return fallbackStatusResponse(req, http.StatusNotFound), nil
			case "mirror2.test":
				mirror2.Add(1)
				return fallbackStatusResponse(req, http.StatusOK), nil
			default:
				return nil, fmt.Errorf("unexpected host %s", req.URL.Host)
			}
		})
		c := NewClient(doer, Options{})
		c.MaxAttempts = 1
		c.FetchMirrors = fetchmirror.NewTable(map[string][]fetchmirror.Mount{
			"official.test": {{From: "", To: []string{"https://mirror1.test/m", "https://mirror2.test/m"}}},
		}, fetchmirror.Options{ProbeTimeout: time.Second})
		ok, err := c.InstallerExists(ctx, "https://official.test/installer.jar")
		if err != nil || !ok {
			t.Fatalf("InstallerExists = (%v, %v), want (true, nil)", ok, err)
		}
		if mirror1.Load() != 1 || mirror2.Load() != 1 {
			t.Fatalf("mirror calls = %d/%d, want 1/1", mirror1.Load(), mirror2.Load())
		}
	})

	t.Run("all candidates fail returns contextual error", func(t *testing.T) {
		var officialCalls, mirrorCalls atomic.Int32
		doer := probeDoer(func(req *http.Request) (*http.Response, error) {
			if req.URL.Host == "mirror.test" {
				mirrorCalls.Add(1)
				return nil, errors.New("mirror transport failure")
			}
			officialCalls.Add(1)
			return nil, errors.New("official transport failure")
		})
		ok, err := newClient(doer).InstallerExists(ctx, "https://official.test/installer.jar")
		if err == nil || ok {
			t.Fatalf("InstallerExists = (%v, %v), want error", ok, err)
		}
		if !strings.Contains(err.Error(), "failed on all candidates") ||
			!strings.Contains(err.Error(), "official") || !strings.Contains(err.Error(), "mirror") {
			t.Fatalf("error %q lacks candidate context", err)
		}
		if officialCalls.Load() != 2 {
			t.Fatalf("official attempts = %d, want 2 (bounded official plus final retry)", officialCalls.Load())
		}
		if mirrorCalls.Load() != 1 {
			t.Fatalf("mirror attempts = %d, want 1", mirrorCalls.Load())
		}
	})
}

func TestInstallerExistsOfficialHangFastAndSharedDegradation(t *testing.T) {
	var officialCalls, mirrorCalls atomic.Int32
	doer := probeDoer(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host == "official.test" {
			officialCalls.Add(1)
			<-req.Context().Done()
			return nil, req.Context().Err()
		}
		mirrorCalls.Add(1)
		return fallbackStatusResponse(req, http.StatusOK), nil
	})
	table := fetchmirror.NewTable(map[string][]fetchmirror.Mount{
		"official.test": {{From: "", To: []string{"https://mirror.test/m"}}},
	}, fetchmirror.Options{ProbeTimeout: 30 * time.Millisecond, Cooldown: time.Minute})
	c := NewClient(doer, Options{})
	c.MaxAttempts = 1
	c.RetryBaseDelay = time.Millisecond
	c.FetchMirrors = table
	ctx := context.Background()

	start := time.Now()
	for i := 0; i < 2; i++ {
		ok, err := c.InstallerExists(ctx, "https://official.test/installer.jar")
		if err != nil || !ok {
			t.Fatalf("probe %d = (%v, %v), want (true, nil)", i, ok, err)
		}
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("hung official probes took %s, want one short probe timeout", elapsed)
	}
	if officialCalls.Load() != 1 {
		t.Fatalf("official probes = %d, want 1 (shared degradation state)", officialCalls.Load())
	}
	if mirrorCalls.Load() != 2 {
		t.Fatalf("mirror probes = %d, want 2", mirrorCalls.Load())
	}
}

func TestFallbackDisabledKeepsOldErrorsAndZeroMirrorRequests(t *testing.T) {
	var officialCalls, mirrorCalls atomic.Int32
	doer := probeDoer(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host == "official.test" {
			officialCalls.Add(1)
			return fallbackStatusResponse(req, http.StatusServiceUnavailable), nil
		}
		mirrorCalls.Add(1)
		return fallbackStatusResponse(req, http.StatusOK), nil
	})
	ctx := context.Background()

	c := NewClient(doer, Options{})
	c.MaxAttempts = 1
	c.RetryBaseDelay = time.Millisecond
	if _, err := c.fetchBytes(ctx, "https://official.test/doc", 1024); err == nil || !strings.Contains(err.Error(), "503") {
		t.Fatalf("fetchBytes without mirrors error = %v, want 503", err)
	}
	if officialCalls.Load() != 1 || mirrorCalls.Load() != 0 {
		t.Fatalf("calls without mirrors official=%d mirror=%d, want 1/0", officialCalls.Load(), mirrorCalls.Load())
	}

	// A non-empty table that has no mount for this host must behave exactly like
	// no fallback at all.
	c.FetchMirrors = fetchmirror.NewTable(map[string][]fetchmirror.Mount{
		"other.test": {{From: "", To: []string{"https://mirror.test/m"}}},
	}, fetchmirror.Options{})
	beforeOfficial, beforeMirror := officialCalls.Load(), mirrorCalls.Load()
	if _, err := c.fetchBytes(ctx, "https://official.test/doc", 1024); err == nil || !strings.Contains(err.Error(), "503") {
		t.Fatalf("fetchBytes with unmatched mount error = %v, want 503", err)
	}
	if officialCalls.Load()-beforeOfficial != 1 || mirrorCalls.Load() != beforeMirror {
		t.Fatalf("unmatched mount made extra calls official=%d mirror=%d", officialCalls.Load()-beforeOfficial, mirrorCalls.Load()-beforeMirror)
	}
	if _, err := c.InstallerExists(ctx, "https://official.test/installer.jar"); err == nil || !strings.Contains(err.Error(), "503") {
		t.Fatalf("InstallerExists without candidates error = %v, want 503", err)
	}
	if mirrorCalls.Load() != beforeMirror {
		t.Fatalf("InstallerExists without candidates contacted mirror %d times", mirrorCalls.Load()-beforeMirror)
	}
}
