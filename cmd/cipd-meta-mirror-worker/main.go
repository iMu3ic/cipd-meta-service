// Command cipd-meta-mirror-worker serves authenticated on-demand mirror jobs.
// Run in the sync zone; unlike cipd-meta-service it needs upstream network
// access and Nexus write credentials.
package main

import (
	"flag"
	"log"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/iMu3ic/cipd-meta-service/internal/gcsmirror"
	"github.com/iMu3ic/cipd-meta-service/internal/mirror"
	"github.com/iMu3ic/cipd-meta-service/internal/mirrorworker"
	"github.com/iMu3ic/cipd-meta-service/internal/nexus"
	"github.com/iMu3ic/cipd-meta-service/internal/storage"
	"github.com/iMu3ic/cipd-meta-service/internal/storage/localfs"
	upstreampkg "github.com/iMu3ic/cipd-meta-service/internal/upstream"
)

func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stderr, nil)))
	addr := flag.String("addr", "127.0.0.1:8100", "worker listen address; expose only to cipd-meta-service")
	cipd := flag.String("cipd", "cipd", "path to cipd client")
	upstream := flag.String("upstream-url", "", "upstream CIPD URL (default: cipd client default)")
	storeDir := flag.String("store-dir", "", "local store directory")
	nexusFiles := flag.String("nexus-files-url", "", "Nexus raw repository for package files")
	nexusIndex := flag.String("nexus-index-url", "", "Nexus raw repository for index.json")
	gcsAPI := flag.String("gcs-api-url", gcsmirror.DefaultAPIURL, "upstream GCS JSON API URL")
	gcsNexusBlobs := flag.String("gcs-nexus-blobs-url", "", "Nexus raw repository for GCS blobs (defaults to -nexus-files-url)")
	gcsNexusIndex := flag.String("gcs-nexus-index-url", "", "Nexus raw repository for gcs-manifest.json (defaults to -nexus-index-url)")
	token := flag.String("token", os.Getenv("CIPD_MIRROR_WORKER_TOKEN"), "bearer token (or CIPD_MIRROR_WORKER_TOKEN)")
	timeout := flag.Duration("job-timeout", 8*time.Minute, "maximum duration of one mirror job; it starts when the job gets a slot")
	maxParallel := flag.Int("max-parallel", mirrorworker.DefaultMaxParallel, "how many mirror jobs run at the same time (downloads are parallel, manifest writes are serialized)")
	clientDigests := flag.String("client-digests", "", "depot_tools cipd_client_version.digests used to pin mirrored CIPD clients")
	tlsCert := flag.String("tls-cert", "", "TLS certificate; requires -tls-key")
	tlsKey := flag.String("tls-key", "", "TLS private key; requires -tls-cert")
	isolate := flag.Bool("upstream-isolation", true, "reach the Google hosts through a built-in proxy that resolves names itself, ignoring /etc/hosts and the system DNS; needed when this machine's own view of those names leads to cipd-meta-service")
	upstreamDNS := flag.String("upstream-dns", "1.1.1.1:53,8.8.8.8:53", "comma-separated DNS servers (host:port) used by -upstream-isolation")
	upstreamHosts := flag.String("upstream-hosts", "", "extra host names allowed through the upstream proxy, comma-separated (hosts of -upstream-url and -gcs-api-url are added automatically)")
	upstreamPrivate := flag.Bool("upstream-allow-private", false, "let the upstream proxy connect to private (RFC 1918) addresses; loopback is never allowed")
	flag.Parse()
	if *token == "" {
		log.Fatal("set -token or CIPD_MIRROR_WORKER_TOKEN; unauthenticated mirror requests are forbidden")
	}
	var fstore, istore storage.Storage
	switch {
	case *storeDir != "" && *nexusFiles == "" && *nexusIndex == "":
		st := localfs.New(*storeDir)
		fstore, istore = st, st
	case *storeDir == "" && *nexusFiles != "" && *nexusIndex != "":
		user, pass := os.Getenv("NEXUS_USER"), os.Getenv("NEXUS_PASSWORD")
		fstore, istore = nexus.New(*nexusFiles, user, pass), nexus.New(*nexusIndex, user, pass)
	default:
		log.Fatal("set either -store-dir, or both -nexus-files-url and -nexus-index-url")
	}
	var digests map[string]string
	if *clientDigests != "" {
		f, err := os.Open(*clientDigests)
		if err != nil {
			log.Fatal(err)
		}
		digests, err = mirror.ParseClientDigests(f)
		_ = f.Close()
		if err != nil {
			log.Fatal(err)
		}
	}
	cli := &mirror.CLI{Binary: *cipd, ServiceURL: *upstream}
	gcsSource := &gcsmirror.HTTPSource{BaseURL: *gcsAPI}
	if *isolate {
		hosts := append([]string(nil), upstreampkg.DefaultHosts...)
		for _, raw := range []string{*upstream, *gcsAPI} {
			if u, err := url.Parse(raw); err == nil && u.Hostname() != "" {
				hosts = append(hosts, u.Hostname())
			}
		}
		for _, h := range strings.Split(*upstreamHosts, ",") {
			if h = strings.TrimSpace(h); h != "" {
				hosts = append(hosts, h)
			}
		}
		seen := map[string]bool{}
		uniq := hosts[:0]
		for _, h := range hosts {
			if h = strings.ToLower(h); !seen[h] {
				seen[h] = true
				uniq = append(uniq, h)
			}
		}
		hosts = uniq
		var servers []string
		for _, s := range strings.Split(*upstreamDNS, ",") {
			if s = strings.TrimSpace(s); s != "" {
				servers = append(servers, s)
			}
		}
		proxy := &upstreampkg.Proxy{Allowed: hosts, Resolver: &upstreampkg.DNSResolver{Servers: servers}, AllowPrivate: *upstreamPrivate}
		proxyURL, err := proxy.Start("127.0.0.1:0")
		if err != nil {
			log.Fatal(err)
		}
		client, err := proxy.Client(proxyURL)
		if err != nil {
			log.Fatal(err)
		}
		cli.Env = upstreampkg.Env(proxyURL)
		gcsSource.Client = client
		slog.Info("upstream_isolation_enabled", "proxy", proxyURL, "dns", servers, "hosts", hosts)
	}
	m := &mirror.Mirror{Upstream: cli, Files: fstore, Indexes: istore, ClientDigests: digests}
	var gcsBlobs, gcsIndexes storage.Storage
	switch {
	case *storeDir != "" && *gcsNexusBlobs == "" && *gcsNexusIndex == "":
		st := localfs.New(*storeDir)
		gcsBlobs, gcsIndexes = st, st
	case *storeDir == "" && *nexusFiles != "" && *nexusIndex != "":
		blobsURL, indexURL := *gcsNexusBlobs, *gcsNexusIndex
		if blobsURL == "" {
			blobsURL = *nexusFiles
		}
		if indexURL == "" {
			indexURL = *nexusIndex
		}
		user, pass := os.Getenv("NEXUS_USER"), os.Getenv("NEXUS_PASSWORD")
		gcsBlobs, gcsIndexes = nexus.New(blobsURL, user, pass), nexus.New(indexURL, user, pass)
	default:
		log.Fatal("GCS storage: use -store-dir, or configure CIPD Nexus storage and optional -gcs-nexus-blobs-url/-gcs-nexus-index-url")
	}
	gcsMirror := &gcsmirror.Mirror{Source: gcsSource, Blobs: gcsBlobs, Indexes: gcsIndexes}
	h := &mirrorworker.Handler{Mirror: m, GCS: gcsMirror, Token: *token, Timeout: *timeout, MaxParallel: *maxParallel}
	if (*tlsCert == "") != (*tlsKey == "") {
		log.Fatal("-tls-cert and -tls-key must be set together")
	}
	httpSrv := &http.Server{Addr: *addr, Handler: h, ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 30 * time.Second, IdleTimeout: 2 * time.Minute, WriteTimeout: *timeout + 30*time.Second}
	slog.Info("mirror_worker_listening", "addr", *addr, "auth_enabled", true, "tls_enabled", *tlsCert != "", "client_digest_pinning", *clientDigests != "", "gcs_enabled", true, "upstream_isolation", *isolate)
	if *tlsCert != "" {
		log.Fatal(httpSrv.ListenAndServeTLS(*tlsCert, *tlsKey))
	}
	log.Fatal(httpSrv.ListenAndServe())
}
