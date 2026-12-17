// Package server implements a read-only subset of cipd.Repository.
package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net/http"
	"net/url"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"go.chromium.org/luci/cipd/api/cipd/v1/caspb"
	"go.chromium.org/luci/cipd/api/cipd/v1/repopb"

	"github.com/iMu3ic/cipd-meta-service/internal/gcs"
	"github.com/iMu3ic/cipd-meta-service/internal/index"
	"github.com/iMu3ic/cipd-meta-service/internal/mirrorapi"
	"github.com/iMu3ic/cipd-meta-service/internal/prpc"
)

// platformRe matches CIPD platform names such as "windows-amd64".
var platformRe = regexp.MustCompile(`^[a-z0-9]+-[a-z0-9]+$`)

type snapshot struct {
	idx   *index.Index
	files map[string]bool // relative paths that are allowed to be served
}

type requestIDKey struct{}

var requestSequence atomic.Uint64

type Server struct {
	root    string
	baseURL string
	snap    atomic.Pointer[snapshot]

	// fileBase, when set, is the base URL of the storage that holds the
	// package files (a Nexus repository). Clients then download from it
	// directly and this server does not serve files itself.
	fileBase atomic.Pointer[string]

	// gcs is the manifest of mirrored GCS objects (nil: the GCS API is off),
	// and gcsBlobs says where their bytes are read from.
	gcs      atomic.Pointer[gcs.Manifest]
	gcsBlobs atomic.Pointer[blobSource]

	autoMirror    atomic.Pointer[autoMirrorConfig]
	autoGCSMirror atomic.Pointer[autoMirrorConfig]
}

type autoMirrorConfig struct {
	endpoint string
	token    string
	reload   func() error
	client   *http.Client
}

func New(root, publicURL string) *Server {
	return &Server{root: root, baseURL: strings.TrimRight(publicURL, "/")}
}

// SetAutoMirror enables on-demand mirroring through a separately deployed
// worker. The service itself remains read-only and does not need upstream
// network access or Nexus write credentials.
func (s *Server) SetAutoMirror(endpoint, token string, reload func() error) {
	if endpoint == "" || reload == nil {
		return
	}
	s.autoMirror.Store(&autoMirrorConfig{endpoint: strings.TrimRight(endpoint, "/"), token: token, reload: reload, client: &http.Client{Timeout: 10 * time.Minute}})
}

func (s *Server) autoMirrorEnabled() bool { return s.autoMirror.Load() != nil }

func (s *Server) SetAutoGCSMirror(endpoint, token string, reload func() error) {
	if endpoint == "" || reload == nil {
		return
	}
	s.autoGCSMirror.Store(&autoMirrorConfig{endpoint: strings.TrimRight(endpoint, "/"), token: token, reload: reload, client: &http.Client{Timeout: 10 * time.Minute}})
}

func (s *Server) mirrorMissingGCS(r *http.Request, bucket, name, generation string) bool {
	cfg := s.autoGCSMirror.Load()
	if cfg == nil {
		return false
	}
	started := time.Now()
	slog.Info("gcs_mirror_requested", "request_id", requestID(r), "bucket", bucket, "object", name, "generation", generation)
	body, _ := json.Marshal(mirrorapi.GCSRequest{Bucket: bucket, Name: name, Generation: generation})
	req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, cfg.endpoint+"/mirror/gcs", bytes.NewReader(body))
	if err != nil {
		slog.Error("gcs_mirror_request_failed", "request_id", requestID(r), "error", err)
		return false
	}
	req.Header.Set("Content-Type", "application/json")
	if cfg.token != "" {
		req.Header.Set("Authorization", "Bearer "+cfg.token)
	}
	resp, err := cfg.client.Do(req)
	if err != nil {
		slog.Error("gcs_mirror_failed", "request_id", requestID(r), "bucket", bucket, "object", name, "generation", generation, "error", err)
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		var payload struct {
			Error string `json:"error"`
		}
		_ = json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&payload)
		slog.Error("gcs_mirror_failed", "request_id", requestID(r), "bucket", bucket, "object", name, "generation", generation, "status", resp.StatusCode, "error", payload.Error)
		return false
	}
	var result mirrorapi.GCSResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&result); err != nil {
		slog.Error("gcs_mirror_response_invalid", "error", err)
		return false
	}
	if err := cfg.reload(); err != nil {
		slog.Error("gcs_manifest_reload_failed", "request_id", requestID(r), "error", err)
		return false
	}
	slog.Info("gcs_mirror_completed", "request_id", requestID(r), "bucket", bucket, "object", name, "generation", result.Generation, "duration_ms", time.Since(started).Milliseconds())
	return true
}

func (s *Server) mirrorMissing(r *http.Request, pkg, version string) bool {
	cfg := s.autoMirror.Load()
	if cfg == nil {
		return false
	}
	started := time.Now()
	slog.Info("mirror_requested", "request_id", requestID(r), "package", pkg, "version", version)
	body, _ := json.Marshal(mirrorapi.Request{Package: pkg, Version: version})
	req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, cfg.endpoint+"/mirror", bytes.NewReader(body))
	if err != nil {
		slog.Error("mirror_request_failed", "request_id", requestID(r), "error", err)
		return false
	}
	req.Header.Set("Content-Type", "application/json")
	if cfg.token != "" {
		req.Header.Set("Authorization", "Bearer "+cfg.token)
	}
	resp, err := cfg.client.Do(req)
	if err != nil {
		slog.Error("mirror_failed", "request_id", requestID(r), "package", pkg, "version", version, "retryable", true, "error", err)
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		var payload struct {
			Error string `json:"error"`
		}
		_ = json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&payload)
		slog.Error("mirror_failed", "request_id", requestID(r), "package", pkg, "version", version, "status", resp.StatusCode, "error", payload.Error)
		return false
	}
	var result mirrorapi.Response
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&result); err != nil {
		slog.Error("mirror_response_invalid", "request_id", requestID(r), "error", err)
		return false
	}
	if err := cfg.reload(); err != nil {
		slog.Error("mirror_index_reload_failed", "request_id", requestID(r), "package", pkg, "version", version, "error", err)
		return false
	}
	slog.Info("mirror_completed", "request_id", requestID(r), "package", pkg, "version", version, "instance_id", result.InstanceID, "duration_ms", time.Since(started).Milliseconds())
	return true
}

// SetFileBase makes GetInstanceURL return URLs under base instead of this
// server's own /files/ endpoint, and turns that endpoint off.
func (s *Server) SetFileBase(base string) {
	base = strings.TrimRight(base, "/")
	s.fileBase.Store(&base)
}

// Reload re-reads the index from a local file. On error the previous index
// stays in use.
func (s *Server) Reload(indexPath string) error {
	idx, err := index.Load(indexPath)
	if err != nil {
		return fmt.Errorf("loading index: %w", err)
	}
	s.Apply(idx)
	return nil
}

// Apply starts serving a new, already validated index.
func (s *Server) Apply(idx *index.Index) {
	files := make(map[string]bool)
	for _, p := range idx.Packages {
		for _, inst := range p.Instances {
			files[inst.File] = true
			if inst.Client != nil {
				files[inst.Client.File] = true
			}
		}
	}
	s.snap.Store(&snapshot{idx: idx, files: files})
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /prpc/cipd.Repository/ResolveVersion", s.resolveVersion)
	mux.HandleFunc("POST /prpc/cipd.Repository/GetInstanceURL", s.getInstanceURL)
	mux.HandleFunc("POST /prpc/cipd.Repository/DescribeClient", s.describeClient)
	mux.HandleFunc("GET /client", s.clientBinary)
	mux.HandleFunc("GET /files/", s.serveFile)
	mux.HandleFunc("GET "+gcsJSONPrefix, s.gcsJSON)
	mux.HandleFunc("GET "+gcsDownloadPrefix, s.gcsDownload)
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if s.serveXML(w, r) {
			return
		}
		log.Printf("unhandled: %s %s", r.Method, r.URL.Path)
		prpc.WriteError(w, prpc.CodeUnimplemented, "not implemented")
	})
	return s.requestLogger(mux)
}

// requestLogger adds a stable request ID and emits one structured access log
// for every request, including requests rejected by individual handlers.
func (s *Server) requestLogger(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		started := time.Now()
		id := r.Header.Get("X-Request-ID")
		if id == "" || len(id) > 128 {
			id = strconv.FormatUint(requestSequence.Add(1), 10)
		}
		w.Header().Set("X-Request-ID", id)
		r = r.WithContext(context.WithValue(r.Context(), requestIDKey{}, id))
		sw := &statusWriter{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(sw, r)
		slog.Info("http_request", "request_id", id, "method", r.Method,
			"path", r.URL.Path, "status", sw.status, "duration_ms", time.Since(started).Milliseconds(),
			"remote_addr", r.RemoteAddr)
	})
}

type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(code int) { w.status = code; w.ResponseWriter.WriteHeader(code) }

func requestID(r *http.Request) string {
	id, _ := r.Context().Value(requestIDKey{}).(string)
	return id
}

func (s *Server) writeIndexError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, index.ErrNotFound):
		prpc.WriteError(w, prpc.CodeNotFound, err.Error())
	case errors.Is(err, index.ErrInvalid):
		prpc.WriteError(w, prpc.CodeInvalidArgument, err.Error())
	default:
		slog.Error("index_lookup_failed", "error", err)
		prpc.WriteError(w, prpc.CodeInternal, "internal error")
	}
}

func (s *Server) resolveVersion(w http.ResponseWriter, r *http.Request) {
	var req repopb.ResolveVersionRequest
	if !prpc.Decode(w, r, &req) {
		return
	}
	version := req.GetVersion()
	if hexDigest, ok := index.HexFromInstanceID(version); ok {
		version = hexDigest
	}
	inst, err := s.snap.Load().idx.Resolve(req.GetPackage(), version)
	if err != nil {
		if errors.Is(err, index.ErrNotFound) && index.ValidPackageName(req.GetPackage()) && !strings.ContainsAny(req.GetVersion(), " \t\r\n") && s.mirrorMissing(r, req.GetPackage(), req.GetVersion()) {
			inst, err = s.snap.Load().idx.Resolve(req.GetPackage(), version)
		}
		if err != nil && errors.Is(err, index.ErrNotFound) && index.ValidPackageName(req.GetPackage()) &&
			!strings.ContainsAny(req.GetVersion(), " \t\r\n") {
			// One line per miss, in the format of cipd-meta-mirror -list:
			// grep MISSING service.log | sed 's/.*MISSING //' | sort -u
			slog.Warn("package_missing", "request_id", requestID(r), "method", "ResolveVersion", "package", req.GetPackage(), "version", req.GetVersion(), "reason", "version_not_in_index", "auto_mirror_configured", s.autoMirrorEnabled())
			log.Printf("MISSING %s %s", req.GetPackage(), req.GetVersion())
		}
		s.writeIndexError(w, err)
		return
	}
	slog.Info("package_resolved", "request_id", requestID(r), "method", "ResolveVersion", "package", req.GetPackage(), "version", req.GetVersion(), "instance_id", inst.HexDigest)
	prpc.WriteMessage(w, &repopb.Instance{
		Package:  req.GetPackage(),
		Instance: objectRef(inst),
	})
}

func (s *Server) getInstanceURL(w http.ResponseWriter, r *http.Request) {
	var req repopb.GetInstanceURLRequest
	if !prpc.Decode(w, r, &req) {
		return
	}
	ref := req.GetInstance()
	if !validObjectRef(ref) {
		prpc.WriteError(w, prpc.CodeInvalidArgument, "unsupported or malformed instance reference")
		return
	}
	inst, err := s.snap.Load().idx.Resolve(req.GetPackage(), ref.GetHexDigest())
	if err != nil && errors.Is(err, index.ErrNotFound) && index.ValidPackageName(req.GetPackage()) && s.mirrorMissing(r, req.GetPackage(), ref.GetHexDigest()) {
		inst, err = s.snap.Load().idx.Resolve(req.GetPackage(), ref.GetHexDigest())
	}
	if err != nil {
		if errors.Is(err, index.ErrNotFound) {
			slog.Warn("package_instance_missing", "request_id", requestID(r), "method", "GetInstanceURL", "package", req.GetPackage(), "instance_id", ref.GetHexDigest(), "reason", "instance_not_in_index")
			log.Printf("MISSING %s %s", req.GetPackage(), ref.GetHexDigest())
		}
		s.writeIndexError(w, err)
		return
	}
	slog.Info("instance_url_resolved", "request_id", requestID(r), "package", req.GetPackage(), "instance_id", inst.HexDigest, "source", "mirror")
	prpc.WriteMessage(w, &caspb.ObjectURL{SignedUrl: s.fileURL(inst.File)})
}

// objectRef describes an instance the way the cipd client expects it: with the
// hash algorithm of the instance, which is SHA-1 for legacy packages.
func objectRef(inst index.Instance) *caspb.ObjectRef {
	algo := caspb.HashAlgo_SHA256
	if inst.HashAlgo == index.HashSHA1 {
		algo = caspb.HashAlgo_SHA1
	}
	return &caspb.ObjectRef{HashAlgo: algo, HexDigest: inst.HexDigest}
}

// validObjectRef reports whether ref names an instance by a SHA-256 or SHA-1
// digest, and whether the digest has the length of the algorithm it claims.
func validObjectRef(ref *caspb.ObjectRef) bool {
	if ref == nil {
		return false
	}
	algo, ok := index.AlgoOfHex(ref.GetHexDigest())
	if !ok {
		return false
	}
	switch ref.GetHashAlgo() {
	case caspb.HashAlgo_SHA256:
		return algo == index.HashSHA256
	case caspb.HashAlgo_SHA1:
		return algo == index.HashSHA1
	}
	return false
}

// fileURL is the URL a client downloads the stored file rel from: this
// server's own /files/ endpoint, or the file base (Nexus) if one is set.
func (s *Server) fileURL(rel string) string {
	if base := s.fileBase.Load(); base != nil && *base != "" {
		u := url.URL{Path: "/" + rel}
		return *base + u.EscapedPath()
	}
	u := url.URL{Path: "/files/" + rel}
	return s.baseURL + u.EscapedPath()
}

// describeClient answers "cipd selfupdate": where to download the client binary
// of a package instance of infra/tools/cipd/<platform>, and its digest.
func (s *Server) describeClient(w http.ResponseWriter, r *http.Request) {
	var req repopb.DescribeClientRequest
	if !prpc.Decode(w, r, &req) {
		return
	}
	ref := req.GetInstance()
	if ref == nil || ref.GetHashAlgo() != caspb.HashAlgo_SHA256 || !index.IsHexDigest(ref.GetHexDigest()) {
		prpc.WriteError(w, prpc.CodeInvalidArgument, "unsupported or malformed instance reference")
		return
	}
	inst, err := s.snap.Load().idx.Resolve(req.GetPackage(), ref.GetHexDigest())
	if err != nil && errors.Is(err, index.ErrNotFound) && index.ValidPackageName(req.GetPackage()) && s.mirrorMissing(r, req.GetPackage(), ref.GetHexDigest()) {
		inst, err = s.snap.Load().idx.Resolve(req.GetPackage(), ref.GetHexDigest())
	}
	if err != nil {
		if errors.Is(err, index.ErrNotFound) {
			slog.Warn("package_instance_missing", "request_id", requestID(r), "method", "DescribeClient", "package", req.GetPackage(), "instance_id", ref.GetHexDigest())
			log.Printf("MISSING %s %s", req.GetPackage(), ref.GetHexDigest())
		}
		s.writeIndexError(w, err)
		return
	}
	if inst.Client == nil && s.mirrorMissing(r, req.GetPackage(), ref.GetHexDigest()) {
		inst, err = s.snap.Load().idx.Resolve(req.GetPackage(), ref.GetHexDigest())
	}
	if err != nil {
		s.writeIndexError(w, err)
		return
	}
	if inst.Client == nil {
		slog.Warn("client_binary_missing", "request_id", requestID(r), "package", req.GetPackage(), "instance_id", inst.HexDigest, "reason", "client_metadata_absent")
		log.Printf("MISSING %s %s", req.GetPackage(), ref.GetHexDigest())
		prpc.WriteError(w, prpc.CodeNotFound, "no client binary for this instance")
		return
	}
	slog.Info("client_described", "request_id", requestID(r), "package", req.GetPackage(), "instance_id", inst.HexDigest, "client_sha256", inst.Client.SHA256)
	resp := &repopb.DescribeClientResponse{
		Instance: &repopb.Instance{
			Package: req.GetPackage(),
			Instance: &caspb.ObjectRef{
				HashAlgo:  caspb.HashAlgo_SHA256,
				HexDigest: inst.HexDigest,
			},
		},
		ClientBinary: &caspb.ObjectURL{SignedUrl: s.fileURL(inst.Client.File)},
		ClientSize:   inst.Client.Size,
		ClientRefAliases: []*caspb.ObjectRef{
			{HashAlgo: caspb.HashAlgo_SHA256, HexDigest: inst.Client.SHA256},
		},
		LegacySha1: inst.Client.SHA1,
	}
	prpc.WriteMessage(w, resp)
}

// clientBinary answers GET /client?platform=P&version=V, which the depot_tools
// wrappers (cipd, cipd.bat, .cipd_impl.ps1) use to bootstrap the client. It
// redirects to the client binary of infra/tools/cipd/P at version V.
func (s *Server) clientBinary(w http.ResponseWriter, r *http.Request) {
	platform := r.URL.Query().Get("platform")
	version := r.URL.Query().Get("version")
	if !platformRe.MatchString(platform) || version == "" {
		http.Error(w, "bad request: platform and version are required", http.StatusBadRequest)
		return
	}
	if hexDigest, ok := index.HexFromInstanceID(version); ok {
		version = hexDigest
	}
	pkg := index.ClientPackage(platform)
	inst, err := s.snap.Load().idx.Resolve(pkg, version)
	if (errors.Is(err, index.ErrNotFound) || (err == nil && inst.Client == nil)) && s.mirrorMissing(r, pkg, version) {
		inst, err = s.snap.Load().idx.Resolve(pkg, version)
	}
	if err != nil || inst.Client == nil {
		if errors.Is(err, index.ErrNotFound) && !strings.ContainsAny(version, " \t\r\n") {
			slog.Warn("package_missing", "request_id", requestID(r), "method", "GET /client", "package", pkg, "version", version, "platform", platform, "reason", "version_not_in_index")
			log.Printf("MISSING %s %s", pkg, version)
		} else if err == nil && inst.Client == nil {
			slog.Warn("client_binary_missing", "request_id", requestID(r), "method", "GET /client", "package", pkg, "version", version, "reason", "client_metadata_absent")
			log.Printf("MISSING %s %s", pkg, version)
		} else if err != nil && !errors.Is(err, index.ErrNotFound) {
			slog.Error("client_lookup_failed", "request_id", requestID(r), "package", pkg, "version", version, "error", err)
		}
		http.NotFound(w, r)
		return
	}
	slog.Info("client_redirect", "request_id", requestID(r), "platform", platform, "version", version, "client_sha256", inst.Client.SHA256)
	http.Redirect(w, r, s.fileURL(inst.Client.File), http.StatusFound)
}

// serveFile serves only files listed in the index.
func (s *Server) serveFile(w http.ResponseWriter, r *http.Request) {
	if base := s.fileBase.Load(); base != nil && *base != "" {
		http.NotFound(w, r)
		return
	}
	rel := strings.TrimPrefix(r.URL.Path, "/files/")
	if !s.snap.Load().files[rel] {
		http.NotFound(w, r)
		return
	}
	http.ServeFile(w, r, filepath.Join(s.root, filepath.FromSlash(rel)))
}
