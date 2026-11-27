package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/NodeStoneDev/magneticflux/internal/config"
	"github.com/NodeStoneDev/magneticflux/internal/service"
	"github.com/NodeStoneDev/magneticflux/internal/signer"
)

func main() {
	var (
		configPath   = flag.String("config", "./configs/config.json", "Path to configuration file (JSON)")
		once         = flag.Bool("once", false, "Run a single poll-pack-publish cycle and exit")
		forcePublish = flag.Bool("force-publish", false, "Force re-rendering and publishing NSCL even if no new Mojang version was added")
		keygenOut    = flag.String("keygen", "", "Generate a new Minisign keypair at the specified private key path and exit")
	)
	flag.Parse()

	if *keygenOut != "" {
		kp, err := signer.GenerateKeyPair()
		if err != nil {
			log.Fatalf("Failed to generate Minisign keypair: %v", err)
		}
		pubPath := *keygenOut + ".pub"
		if err := kp.SaveKeyFiles(*keygenOut, pubPath); err != nil {
			log.Fatalf("Failed to save Minisign key files: %v", err)
		}
		fmt.Printf("Generated Minisign private key: %s\n", *keygenOut)
		fmt.Printf("Generated Minisign public key:  %s\n", pubPath)
		fmt.Printf("Public Key String (for client provider.minisign_keys):\n%s\n", kp.PublicKeyString())
		return
	}

	var cfg *config.Config
	if _, err := os.Stat(*configPath); err == nil {
		loaded, loadErr := config.Load(*configPath)
		if loadErr != nil {
			log.Fatalf("Failed to load config %s: %v", *configPath, loadErr)
		}
		cfg = loaded
		log.Printf("[Main] Loaded configuration from %s", *configPath)
	} else {
		log.Printf("[Main] Config file %s not found, using default configuration", *configPath)
		cfg = config.DefaultConfig()
	}

	svc, err := service.NewProviderService(cfg)
	if err != nil {
		log.Fatalf("Failed to initialize ProviderService: %v", err)
	}
	log.Printf("[Main] Initialized NodeStone Compass Provider (worker=%s, namespace=%s, piece_length=%d, protocols=%v)",
		cfg.Server.WorkerID, cfg.Server.Namespace, cfg.Packer.PieceLength, cfg.Protocols.Enabled)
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

	// Start optional built-in HTTP server for direct output folder HTTP delivery
	var httpSrv *http.Server
	if strings.TrimSpace(cfg.Server.HTTPListen) != "" && strings.TrimSpace(cfg.Server.HTTPServeDir) != "" {
		if err := os.MkdirAll(cfg.Server.HTTPServeDir, 0o755); err != nil {
			log.Fatalf("Failed to create HTTP serve dir %s: %v", cfg.Server.HTTPServeDir, err)
		}
		mux := http.NewServeMux()
		mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"status":"ok"}`))
		})
		fs := http.FileServer(http.Dir(cfg.Server.HTTPServeDir))
		mux.Handle("/", withCORSAndMIME(fs))

		httpSrv = &http.Server{
			Addr:              cfg.Server.HTTPListen,
			Handler:           mux,
			ReadHeaderTimeout: 10 * time.Second,
		}
		go func() {
			log.Printf("[HTTP] Serving HTTP delivery directory %s on %s", cfg.Server.HTTPServeDir, cfg.Server.HTTPListen)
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

func withCORSAndMIME(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		if strings.HasSuffix(r.URL.Path, ".torrent") {
			w.Header().Set("Content-Type", "application/x-bittorrent")
		} else if strings.HasSuffix(r.URL.Path, ".json") {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
		} else if strings.HasSuffix(r.URL.Path, ".minisig") {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		}
		next.ServeHTTP(w, r)
	})
}
