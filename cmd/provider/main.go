package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/NodeStoneDev/magneticflux/internal/config"
	"github.com/NodeStoneDev/magneticflux/internal/controlplane"
	"github.com/NodeStoneDev/magneticflux/internal/preflight"
	"github.com/NodeStoneDev/magneticflux/internal/protocol"
	"github.com/NodeStoneDev/magneticflux/internal/service"
	"github.com/NodeStoneDev/magneticflux/internal/signer"
	"github.com/NodeStoneDev/magneticflux/internal/state"
)

// version is injected at link time:
//
//	go build -ldflags "-X main.version=1.2.3" ./cmd/provider
//
// "dev" means the binary was built without release metadata.
var version = "dev"

func main() {
	var (
		configPath   = flag.String("config", "./configs/config.json", "Path to configuration file (JSON)")
		showVersion  = flag.Bool("version", false, "Print the build version and exit")
		once         = flag.Bool("once", false, "Run a single poll-pack-publish cycle and exit")
		forcePublish = flag.Bool("force-publish", false, "Force re-rendering and publishing NSCL even if no new Mojang version was added")
		keygenOut    = flag.String("keygen", "", "Generate a new Minisign keypair at the specified private key path and exit")
		keygenForce  = flag.Bool("keygen-force", false, "Allow -keygen to overwrite an existing keypair (destroys the old private key)")
		keyCheck     = flag.Bool("keycheck", false, "Print the signing key fingerprint and verify it matches the key pinned in the state file, then exit")
		managed      = flag.Bool("managed", false, "Force token-only managed mode: fetch full config and S3 credentials from the control plane (requires MAGNETICFLUX_TOKEN)")
	)
	flag.Parse()

	if *showVersion {
		fmt.Printf("magneticflux %s\n", version)
		return
	}

	if *keygenOut != "" {
		pubPath := *keygenOut + ".pub"
		if !*keygenForce {
			for _, p := range []string{*keygenOut, pubPath} {
				if _, err := os.Stat(p); err == nil {
					log.Fatalf("[Keygen] %s already exists: refusing to overwrite an existing signing key. Move it out of the way, or pass -keygen-force if you really mean to destroy it (every client will reject signatures made by the new key until it is redistributed).", p)
				}
			}
		}
		kp, err := signer.GenerateKeyPair()
		if err != nil {
			log.Fatalf("Failed to generate Minisign keypair: %v", err)
		}
		if err := kp.SaveKeyFiles(*keygenOut, pubPath); err != nil {
			log.Fatalf("Failed to save Minisign key files: %v", err)
		}
		fmt.Printf("Generated Minisign private key: %s\n", *keygenOut)
		fmt.Printf("Generated Minisign public key:  %s\n", pubPath)
		fmt.Printf("Key ID:                         %s\n", kp.KeyIDString())
		fmt.Printf("Fingerprint:                    %s\n", kp.Fingerprint())
		fmt.Printf("Public Key String (for client provider.minisign_keys):\n%s\n", kp.PublicKeyString())
		return
	}

	configExplicit := false
	flag.Visit(func(f *flag.Flag) {
		if f.Name == "config" {
			configExplicit = true
		}
	})
	useManaged := *managed || os.Getenv("MAGNETICFLUX_MANAGED") == "1"
	if !useManaged && !configExplicit {
		// Token-only deployments intentionally have no config file. Auto-enter managed mode
		// only for the default config path with a token present, so an explicitly typed wrong
		// -config path (or a missing token) still produces the legacy hard error.
		if _, statErr := os.Stat(*configPath); errors.Is(statErr, os.ErrNotExist) && os.Getenv("MAGNETICFLUX_TOKEN") != "" {
			useManaged = true
		}
	}
	if useManaged {
		if err := runManaged(*once, *forcePublish, *keyCheck); err != nil {
			log.Fatalf("[Managed] %v", err)
		}
		return
	}

	var cfg *config.Config
	if _, err := os.Stat(*configPath); err != nil {
		// Falling through to the defaults here is how a container with an unmounted config
		// volume ends up downloading the entire Mojang catalogue into ./data while reporting
		// success, so a missing config is now a hard error.
		log.Fatalf("[Main] Config file %s is not readable (%v): refusing to start with built-in defaults. Pass -config, or copy configs/config.example.json to that path.", *configPath, err)
	}
	loaded, loadErr := config.Load(*configPath)
	if loadErr != nil {
		log.Fatalf("Failed to load config %s: %v", *configPath, loadErr)
	}
	cfg = loaded
	log.Printf("[Main] Loaded configuration from %s", *configPath)

	if *keyCheck {
		if cfg.ControlPlaneEnabled() {
			pub, err := signer.ParsePublicKey(cfg.ControlPlane.PublicKey)
			if err != nil {
				log.Fatalf("[Keycheck] Failed to parse public key from config: %v", err)
			}
			fmt.Printf("key source:  config control_plane.public_key (control-plane mode; private key is held by the Worker)\n")
			fmt.Printf("key id:      %s\n", pub.KeyIDString())
			fmt.Printf("fingerprint: %s\n", pub.Fingerprint())
			fmt.Printf("public key:  %s\n", pub.PublicKeyString())

			store, err := state.LoadStore(cfg.Storage.StateFile)
			if err != nil {
				log.Fatalf("[Keycheck] Failed to load state %s: %v", cfg.Storage.StateFile, err)
			}
			pinned := store.PinnedSigningKey()
			if pinned == "" {
				fmt.Printf("state:       no key pinned yet (%s); the first successful publish pins this key\n", cfg.Storage.StateFile)
				return
			}
			if pinned != pub.PublicKeyString() {
				fmt.Printf("state:       MISMATCH — state pinned %s\n", pinned)
				os.Exit(1)
			}
			fmt.Printf("state:       matches the pinned key\n")
			return
		}
		kp, err := signer.LoadPrivateKey(cfg.Minisign.PrivateKeyPath, false)
		if err != nil {
			log.Fatalf("[Keycheck] Failed to load private key %s: %v", cfg.Minisign.PrivateKeyPath, err)
		}
		fmt.Printf("key file:    %s\n", cfg.Minisign.PrivateKeyPath)
		fmt.Printf("key id:      %s\n", kp.KeyIDString())
		fmt.Printf("fingerprint: %s\n", kp.Fingerprint())
		fmt.Printf("public key:  %s\n", kp.PublicKeyString())

		store, err := state.LoadStore(cfg.Storage.StateFile)
		if err != nil {
			log.Fatalf("[Keycheck] Failed to load state %s: %v", cfg.Storage.StateFile, err)
		}
		pinned := store.PinnedSigningKey()
		if pinned == "" {
			fmt.Printf("state:       no key pinned yet (%s); the first successful publish pins this key\n", cfg.Storage.StateFile)
			return
		}
		if pinned != kp.PublicKeyString() {
			fmt.Printf("state:       MISMATCH — state pinned %s\n", pinned)
			os.Exit(1)
		}
		fmt.Printf("state:       matches the pinned key\n")
		return
	}

	// Prove every directory the provider must write into is writable before anything tries to
	// create a subdirectory of its own: a bind mount whose owner differs from the container
	// user otherwise fails as "mkdir data/output: permission denied" from an unrelated place.
	if err := preflight.Verify(requiredWritablePaths(cfg)); err != nil {
		log.Fatalf("[Main] insufficient filesystem permissions:\n%v", err)
	}

	svc, err := service.NewProviderService(cfg)
	if err != nil {
		log.Fatalf("Failed to initialize ProviderService: %v", err)
	}
	log.Printf("[Main] Initialized MagneticFlux %s (worker=%s, namespace=%s, piece_length=%d, protocols=%v)",
		version, cfg.Server.WorkerID, cfg.Server.Namespace, cfg.Packer.PieceLength, cfg.Protocols.Enabled)
	log.Printf("[Main] Minisign Public Key: %s", svc.PublicKeyString())

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if *once {
		_, rev, err := svc.SyncOnce(ctx, *forcePublish)
		if err != nil {
			log.Fatalf("[Main] SyncOnce failed: %v", err)
		}
		log.Printf("[Main] Single sync cycle complete (revision=%d).", rev)
		return
	}

	// Start the optional built-in HTTP server. Legacy deployments serve a local delivery folder
	// from it; control-plane deployments may keep it for /healthz only (http_serve_dir empty).
	var httpSrv *http.Server
	if strings.TrimSpace(cfg.Server.HTTPListen) != "" {
		mux := http.NewServeMux()
		mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
			snap := svc.Health()
			status := http.StatusOK
			statusText := "ok"
			if snap.PublishPending || snap.LastPublishError != "" {
				// A provider that is running but has stopped publishing is exactly the failure the
				// old unconditional 200 hid from every monitoring system.
				status = http.StatusServiceUnavailable
				statusText = "degraded"
			}
			payload := struct {
				Status             string `json:"status"`
				Revision           int64  `json:"revision"`
				PublishedRevision  int64  `json:"published_revision"`
				PublishPending     bool   `json:"publish_pending"`
				LastPublishAttempt string `json:"last_publish_attempt,omitempty"`
				LastPublishError   string `json:"last_publish_error,omitempty"`
			}{
				Status:             statusText,
				Revision:           snap.Revision,
				PublishedRevision:  snap.PublishedRevision,
				PublishPending:     snap.PublishPending,
				LastPublishAttempt: snap.LastPublishAttempt,
				LastPublishError:   snap.LastPublishError,
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_ = json.NewEncoder(w).Encode(payload)
		})
		serveDir := strings.TrimSpace(cfg.Server.HTTPServeDir)
		if serveDir != "" {
			if err := os.MkdirAll(serveDir, 0o755); err != nil {
				log.Fatalf("Failed to create HTTP serve dir %s: %v", serveDir, err)
			}
			fs := http.FileServer(http.Dir(serveDir))
			mux.Handle("/", withCORSAndMIME(fs))
		}

		httpSrv = &http.Server{
			Addr:              cfg.Server.HTTPListen,
			Handler:           mux,
			ReadHeaderTimeout: 10 * time.Second,
		}
		go func() {
			if serveDir != "" {
				log.Printf("[HTTP] Serving HTTP delivery directory %s on %s", serveDir, cfg.Server.HTTPListen)
			} else {
				log.Printf("[HTTP] Serving /healthz only on %s (http_serve_dir is empty)", cfg.Server.HTTPListen)
			}
			if err := httpSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
				log.Printf("[HTTP] Server error: %v", err)
			}
		}()
	}

	// Perform initial sync immediately on startup
	if _, _, err := svc.SyncOnce(ctx, *forcePublish); err != nil {
		log.Printf("[Main] Initial sync error: %v", err)
	}

	pollInterval := cfg.Server.ParsedPollInterval()
	log.Printf("[Main] Starting polling loop with interval %s ...", pollInterval)
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			log.Printf("[Main] Shutting down...")
			if httpSrv != nil {
				shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				_ = httpSrv.Shutdown(shutdownCtx)
			}
			return
		case <-ticker.C:
			if _, _, err := svc.SyncOnce(ctx, false); err != nil {
				log.Printf("[Main] Periodic sync error: %v", err)
			}
		}
	}
}

const (
	managedTokenEnv        = "MAGNETICFLUX_TOKEN"
	managedControlPlaneEnv = "MAGNETICFLUX_CONTROL_PLANE_URL"
	defaultControlPlaneURL = "https://flux.nodest.one"
)

// runManaged implements token-only mode. The provider starts with no local config file and no
// S3 environment variables: it fetches the full config and credentials from the authenticated
// Worker bootstrap endpoint, keeps them only in memory, and refreshes them daily. If any
// bootstrap or refresh fails, the manager clears config/credentials and this function returns an
// error so the process stops; no stale config or credentials are used to keep packing.
func runManaged(once, forcePublish, keyCheck bool) error {
	token := os.Getenv(managedTokenEnv)
	if token == "" {
		return fmt.Errorf("%s is not set: token-only managed mode needs a machine bearer token (or use -config for legacy local config mode)", managedTokenEnv)
	}
	controlURL := strings.TrimSpace(os.Getenv(managedControlPlaneEnv))
	if controlURL == "" {
		controlURL = defaultControlPlaneURL
	}
	client, err := controlplane.NewClient(controlURL, token, config.DefaultControlPlaneRequestTimeout)
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if keyCheck {
		resp, err := client.Bootstrap(ctx)
		if err != nil {
			return fmt.Errorf("bootstrap for keycheck failed: %w", err)
		}
		cfg, err := service.BuildManagedConfig(resp, controlURL, managedTokenEnv)
		if err != nil {
			return err
		}
		pub, err := signer.ParsePublicKey(cfg.ControlPlane.PublicKey)
		if err != nil {
			return fmt.Errorf("parse public key from managed config: %w", err)
		}
		fmt.Printf("key source:  control plane %s (managed bootstrap; private key is held by the Worker)\n", controlURL)
		fmt.Printf("key id:      %s\n", pub.KeyIDString())
		fmt.Printf("fingerprint: %s\n", pub.Fingerprint())
		fmt.Printf("public key:  %s\n", pub.PublicKeyString())

		store, err := state.LoadStore(cfg.Storage.StateFile)
		if err != nil {
			return fmt.Errorf("load state %s: %w", cfg.Storage.StateFile, err)
		}
		pinned := store.PinnedSigningKey()
		if pinned == "" {
			fmt.Printf("state:       no key pinned yet (%s); the first successful publish pins this key\n", cfg.Storage.StateFile)
			return nil
		}
		if pinned != pub.PublicKeyString() {
			return fmt.Errorf("state pinned %s, but managed config now serves %s", pinned, pub.PublicKeyString())
		}
		fmt.Printf("state:       matches the pinned key\n")
		return nil
	}

	mgr := service.NewManagedManager(client, controlURL)
	if err := mgr.Bootstrap(ctx); err != nil {
		return err
	}
	cfg := mgr.Config()
	if cfg == nil {
		mgr.Clear()
		return errors.New("managed bootstrap produced no configuration")
	}
	if err := preflight.Verify(requiredWritablePaths(cfg)); err != nil {
		mgr.Clear()
		return fmt.Errorf("insufficient filesystem permissions:\n%v", err)
	}

	if once {
		svc := mgr.Service()
		if svc == nil {
			mgr.Clear()
			return errors.New("managed provider has no service")
		}
		_, rev, err := svc.SyncOnce(ctx, forcePublish)
		if err != nil {
			mgr.Clear()
			return fmt.Errorf("SyncOnce failed: %w", err)
		}
		log.Printf("[Main] Single sync cycle complete (revision=%d).", rev)
		mgr.Clear()
		return nil
	}

	log.Printf("[Main] Initialized MagneticFlux %s in managed mode (worker=%s, namespace=%s, piece_length=%d, protocols=%v)",
		version, cfg.Server.WorkerID, cfg.Server.Namespace, cfg.Packer.PieceLength, cfg.Protocols.Enabled)
	log.Printf("[Main] Minisign Public Key: %s", mgr.Service().PublicKeyString())

	httpSrv, err := startManagedHTTPServer(cfg.Server, mgr)
	if err != nil {
		mgr.Clear()
		return err
	}
	defer shutdownHTTPServer(httpSrv)
	// Do not keep an extra live reference to the credential-bearing config in main.
	cfg = nil

	handleSyncError := func(err error, force bool) error {
		if err == nil {
			return nil
		}
		if force {
			log.Printf("[Main] Initial sync error: %v", err)
		} else {
			log.Printf("[Main] Periodic sync error: %v", err)
		}
		if !service.NeedsCredentialRefresh(err) {
			return nil
		}
		log.Printf("[Main] Sync was rejected by the control plane or object storage; refreshing managed credentials")
		if _, rerr := mgr.Refresh(ctx); rerr != nil {
			mgr.Clear()
			return rerr
		}
		return nil
	}

	if svc := mgr.Service(); svc != nil {
		if _, _, err := svc.SyncOnce(ctx, forcePublish); err != nil {
			if rerr := handleSyncError(err, true); rerr != nil {
				return rerr
			}
		}
	}

	for {
		wait := mgr.PollInterval()
		if next := time.Until(mgr.NextRefresh()); next < wait {
			wait = next
		}
		if wait < 0 {
			wait = 0
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			log.Printf("[Main] Shutting down...")
			mgr.Clear()
			return nil
		case <-timer.C:
		}

		if !time.Now().Before(mgr.NextRefresh()) {
			if _, err := mgr.Refresh(ctx); err != nil {
				mgr.Clear()
				return err
			}
		}
		svc := mgr.Service()
		if svc == nil {
			mgr.Clear()
			return errors.New("managed provider lost its configuration")
		}
		if _, _, err := svc.SyncOnce(ctx, false); err != nil {
			if rerr := handleSyncError(err, false); rerr != nil {
				return rerr
			}
		}
	}
}

func startManagedHTTPServer(serverCfg config.ServerConfig, mgr *service.ManagedManager) (*http.Server, error) {
	addr := strings.TrimSpace(serverCfg.HTTPListen)
	if addr == "" {
		return nil, nil
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		svc := mgr.Service()
		w.Header().Set("Content-Type", "application/json")
		if svc == nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status":               "stopped",
				"publish_pending":      false,
				"last_publish_error":   "managed configuration cleared",
				"published_revision":   0,
				"revision":             0,
				"last_publish_attempt": "",
			})
			return
		}
		snap := svc.Health()
		status := http.StatusOK
		statusText := "ok"
		if snap.PublishPending || snap.LastPublishError != "" {
			status = http.StatusServiceUnavailable
			statusText = "degraded"
		}
		payload := struct {
			Status             string `json:"status"`
			Revision           int64  `json:"revision"`
			PublishedRevision  int64  `json:"published_revision"`
			PublishPending     bool   `json:"publish_pending"`
			LastPublishAttempt string `json:"last_publish_attempt,omitempty"`
			LastPublishError   string `json:"last_publish_error,omitempty"`
		}{
			Status:             statusText,
			Revision:           snap.Revision,
			PublishedRevision:  snap.PublishedRevision,
			PublishPending:     snap.PublishPending,
			LastPublishAttempt: snap.LastPublishAttempt,
			LastPublishError:   snap.LastPublishError,
		}
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(payload)
	})

	serveDir := strings.TrimSpace(serverCfg.HTTPServeDir)
	if serveDir != "" {
		if err := os.MkdirAll(serveDir, 0o755); err != nil {
			return nil, fmt.Errorf("create HTTP serve dir %s: %w", serveDir, err)
		}
		mux.Handle("/", withCORSAndMIME(http.FileServer(http.Dir(serveDir))))
	}
	srv := &http.Server{
		Addr:              addr,
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() {
		if serveDir != "" {
			log.Printf("[HTTP] Serving HTTP delivery directory %s on %s", serveDir, addr)
		} else {
			log.Printf("[HTTP] Serving /healthz only on %s (http_serve_dir is empty)", addr)
		}
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Printf("[HTTP] Server error: %v", err)
		}
	}()
	return srv, nil
}

func shutdownHTTPServer(srv *http.Server) {
	if srv == nil {
		return
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutdownCtx)
}

// requiredWritablePaths lists every directory the provider creates or writes during a run.
// Reporting them together means one restart surfaces all of the broken mounts, instead of one
// per directory: a single bind mount of ./data covers the cache, the state file, the signing
// key and the local delivery folder at once.
func requiredWritablePaths(cfg *config.Config) []preflight.Check {
	checks := []preflight.Check{
		{Purpose: "asset cache", Path: cfg.Storage.CacheDir},
		{Purpose: "state file directory", Path: filepath.Dir(cfg.Storage.StateFile)},
	}
	// A signing key that already exists only needs to be readable, and a production deployment
	// mounts it read-only so a compromised provider cannot rewrite its own identity. Probing that
	// directory for writability would refuse to start for exactly the setup we recommend, so the
	// probe is only added when auto_generate means the provider may have to create the key.
	if !cfg.ControlPlaneEnabled() && cfg.Minisign.AutoGenerate {
		checks = append(checks, preflight.Check{
			Purpose: "signing key directory",
			Path:    filepath.Dir(cfg.Minisign.PrivateKeyPath),
		})
	}
	if strings.TrimSpace(cfg.Server.HTTPListen) != "" && strings.TrimSpace(cfg.Server.HTTPServeDir) != "" {
		checks = append(checks, preflight.Check{Purpose: "HTTP delivery directory", Path: cfg.Server.HTTPServeDir})
	}
	for _, b := range cfg.Buckets {
		if !b.Enabled || b.Type != "local" {
			continue
		}
		checks = append(checks, preflight.Check{
			Purpose: fmt.Sprintf("local bucket %q output", b.Name),
			Path:    b.LocalDir,
		})
	}
	return checks
}

func withCORSAndMIME(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		if strings.HasSuffix(r.URL.Path, ".torrent") {
			w.Header().Set("Content-Type", "application/x-bittorrent")
		} else if strings.HasSuffix(r.URL.Path, ".json") {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
		} else if strings.HasSuffix(r.URL.Path, ".minisig") {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		} else if strings.Contains(r.URL.Path, "/"+protocol.SharedAssetsPrefix+"/files/") {
			// Standalone files are stored under their content hash and therefore have no
			// extension to sniff. They are arbitrary whole files (a JSON manifest, a jar, a
			// zip), so the honest answer is "some bytes": octet-stream never tempts a browser
			// into rendering them, and it stops net/http from sniffing a content type out of
			// the payload.
			w.Header().Set("Content-Type", "application/octet-stream")
		}
		next.ServeHTTP(w, r)
	})
}
