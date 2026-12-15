package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"log"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/iMu3ic/cipd-meta-service/internal/gcs"
	"github.com/iMu3ic/cipd-meta-service/internal/index"
	"github.com/iMu3ic/cipd-meta-service/internal/nexus"
	"github.com/iMu3ic/cipd-meta-service/internal/server"
	"github.com/iMu3ic/cipd-meta-service/internal/storage"
	"github.com/iMu3ic/cipd-meta-service/internal/tlsutil"
)

func main() {
	// JSON logs are machine-readable and preserve compatibility with the
	// existing MISSING / MISSING-GCS lines consumed by mirror scripts.
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo})))
	addr := flag.String("addr", "127.0.0.1:8099", "address to listen on")
	root := flag.String("root", ".", "store root directory with .cipd files (local mode)")
	indexPath := flag.String("index", "", "path to index.json (local mode; default: <root>/index.json)")
	publicURL := flag.String("public-url", "", "base URL clients use to download files in local mode (default: http(s)://<addr>)")
	tlsCert := flag.String("tls-cert", "", "PEM certificate (chain) to serve HTTPS with; needs -tls-key")
	tlsKey := flag.String("tls-key", "", "PEM private key for -tls-cert")
	nexusIndexURL := flag.String("nexus-index-url", "", "Nexus raw repository with index.json (enables Nexus mode)")
	nexusFilesURL := flag.String("nexus-files-url", "", "Nexus raw repository with package files (Nexus mode)")
	nexusGCSBlobsURL := flag.String("nexus-gcs-blobs-url", "", "Nexus raw repository with the content of mirrored GCS objects (default: read it from -root)")
	every := flag.Duration("reload-interval", 30*time.Second, "how often to re-read the index (0 disables)")
	mirrorWorkerURL := flag.String("mirror-worker-url", "", "on-demand mirror worker URL (disabled when empty)")
	mirrorWorkerToken := flag.String("mirror-worker-token", os.Getenv("CIPD_MIRROR_WORKER_TOKEN"), "bearer token for mirror worker (or CIPD_MIRROR_WORKER_TOKEN)")
	flag.Parse()

	if *indexPath == "" {
		*indexPath = filepath.Join(*root, index.FileName)
	}

	var certs *tlsutil.Reloader
	scheme := "http"
	if *tlsCert != "" || *tlsKey != "" {
		if *tlsCert == "" || *tlsKey == "" {
			log.Fatal("-tls-cert and -tls-key must be set together")
		}
		var err error
		if certs, err = tlsutil.NewReloader(*tlsCert, *tlsKey); err != nil {
			log.Fatalf("TLS certificate: %v", err)
		}
		scheme = "https"
		logCertificate(certs.NotAfter())
	} else if !isLoopbackAddr(*addr) {
		log.Printf("warning: serving plain HTTP on %s; use -tls-cert and -tls-key, or put a TLS proxy in front", *addr)
	}
	if *publicURL == "" {
		*publicURL = scheme + "://" + *addr
	}

	srv := server.New(*root, *publicURL)
	loadIndex := func(context.Context) (*index.Index, error) {
		return index.Load(*indexPath)
	}
	mode := "local, index " + *indexPath
	var indexStore *nexus.Client
	if *nexusIndexURL != "" || *nexusFilesURL != "" {
		if *nexusIndexURL == "" || *nexusFilesURL == "" {
			log.Fatal("-nexus-index-url and -nexus-files-url must be set together")
		}
		// Read-only credentials; the service never writes to Nexus.
		indexStore = nexus.New(*nexusIndexURL, os.Getenv("NEXUS_USER"), os.Getenv("NEXUS_PASSWORD"))
		srv.SetFileBase(*nexusFilesURL)
		loadIndex = func(ctx context.Context) (*index.Index, error) {
			rc, err := indexStore.Get(ctx, index.FileName)
			if err != nil {
				return nil, err
			}
			defer rc.Close()
			return index.Parse(rc)
		}
		mode = "nexus, index " + *nexusIndexURL + ", files " + *nexusFilesURL
	}

	reload := func() error {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		idx, err := loadIndex(ctx)
		if err != nil {
			return fmt.Errorf("loading index: %w", err)
		}
		srv.Apply(idx)
		slog.Info("index_reloaded", "packages", len(idx.Packages))
		return nil
	}
	if *mirrorWorkerURL != "" {
		if *mirrorWorkerToken == "" {
			log.Fatal("-mirror-worker-token or CIPD_MIRROR_WORKER_TOKEN is required when auto-mirroring is enabled")
		}
		srv.SetAutoMirror(*mirrorWorkerURL, *mirrorWorkerToken, reload)
		slog.Info("auto_mirroring_enabled", "worker_url", *mirrorWorkerURL)
	} else {
		slog.Info("auto_mirroring_disabled")
	}
	if err := reload(); err != nil {
		slog.Error("initial_index_load_failed", "error", err)
		log.Fatal(err)
	}

	// The GCS part is optional. If auto-mirroring is enabled, a missing or
	// absent manifest can be populated on demand by the separate worker.
	if *nexusGCSBlobsURL != "" {
		srv.SetGCSBlobBase(*nexusGCSBlobsURL, os.Getenv("NEXUS_USER"), os.Getenv("NEXUS_PASSWORD"))
	}
	loadManifest := func(context.Context) (*gcs.Manifest, error) {
		return gcs.Load(filepath.Join(*root, gcs.ManifestFileName))
	}
	if indexStore != nil {
		loadManifest = func(ctx context.Context) (*gcs.Manifest, error) {
			rc, err := indexStore.Get(ctx, gcs.ManifestFileName)
			if err != nil {
				return nil, err
			}
			defer rc.Close()
			return gcs.Parse(rc)
		}
	}
	reloadGCS := func() error {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		m, err := loadManifest(ctx)
		switch {
		case err == nil:
			srv.ApplyGCS(m)
		case errors.Is(err, fs.ErrNotExist) || errors.Is(err, storage.ErrNotFound):
			srv.ApplyGCS(nil)
		default:
			return fmt.Errorf("loading the GCS manifest: %w", err)
		}
		return nil
	}
	if *mirrorWorkerURL != "" {
		srv.SetAutoGCSMirror(*mirrorWorkerURL, *mirrorWorkerToken, reloadGCS)
		slog.Info("auto_gcs_mirroring_enabled", "worker_url", *mirrorWorkerURL)
	} else {
		slog.Info("auto_gcs_mirroring_disabled")
	}
	if err := reloadGCS(); err != nil {
		log.Fatal(err)
	}

	hup := make(chan os.Signal, 1)
	signal.Notify(hup, syscall.SIGHUP)
	var tick <-chan time.Time
	if *every > 0 {
		t := time.NewTicker(*every)
		defer t.Stop()
		tick = t.C
	}
	go func() {
		for {
			select {
			case <-hup:
			case <-tick:
			}
			if err := reload(); err != nil {
				log.Printf("index reload failed, keeping the previous one: %v", err)
			}
			if err := reloadGCS(); err != nil {
				slog.Error("gcs_manifest_reload_failed", "keeping_previous", true, "error", err)
			}
			if certs == nil {
				continue
			}
			switch changed, err := certs.Reload(); {
			case err != nil:
				log.Printf("TLS certificate reload failed, keeping the previous one: %v", err)
			case changed:
				log.Print("TLS certificate reloaded")
				logCertificate(certs.NotAfter())
			}
		}
	}()

	httpSrv := &http.Server{
		Addr:              *addr,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		IdleTimeout:       2 * time.Minute,
	}
	if certs != nil {
		httpSrv.TLSConfig = certs.Config()
		log.Printf("listening on %s (https), mode: %s", *addr, mode)
		// The certificate comes from TLSConfig, so no file names here.
		log.Fatal(httpSrv.ListenAndServeTLS("", ""))
	}
	log.Printf("listening on %s, mode: %s", *addr, mode)
	log.Fatal(httpSrv.ListenAndServe())
}

// logCertificate reports when the served certificate expires and warns when
// that is soon.
func logCertificate(notAfter time.Time) {
	if notAfter.IsZero() {
		return
	}
	left := time.Until(notAfter)
	switch {
	case left <= 0:
		log.Printf("warning: the TLS certificate expired on %s", notAfter.Format(time.RFC3339))
	case left < 14*24*time.Hour:
		log.Printf("warning: the TLS certificate expires on %s", notAfter.Format(time.RFC3339))
	default:
		log.Printf("TLS certificate valid until %s", notAfter.Format(time.RFC3339))
	}
}

// isLoopbackAddr reports whether a listen address only accepts connections from
// the same machine. An empty host means all interfaces.
func isLoopbackAddr(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
