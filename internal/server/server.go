// Package server implements a read-only subset of cipd.Repository.
package server

import (
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"

	"go.chromium.org/luci/cipd/api/cipd/v1/caspb"
	"go.chromium.org/luci/cipd/api/cipd/v1/repopb"

	"github.com/iMu3ic/cipd-meta-service/internal/gcs"
	"github.com/iMu3ic/cipd-meta-service/internal/index"
	"github.com/iMu3ic/cipd-meta-service/internal/prpc"
)

// platformRe matches CIPD platform names such as "windows-amd64".
var platformRe = regexp.MustCompile(`^[a-z0-9]+-[a-z0-9]+$`)

type snapshot struct {
	idx   *index.Index
	files map[string]bool // relative paths that are allowed to be served
}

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
}

func New(root, publicURL string) *Server {
	return &Server{root: root, baseURL: strings.TrimRight(publicURL, "/")}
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
	return mux
}

func (s *Server) writeIndexError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, index.ErrNotFound):
		prpc.WriteError(w, prpc.CodeNotFound, err.Error())
	case errors.Is(err, index.ErrInvalid):
		prpc.WriteError(w, prpc.CodeInvalidArgument, err.Error())
	default:
		log.Printf("internal error: %v", err)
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
		if errors.Is(err, index.ErrNotFound) && index.ValidPackageName(req.GetPackage()) &&
			!strings.ContainsAny(req.GetVersion(), " \t\r\n") {
			// One line per miss, in the format of cipd-meta-mirror -list:
			// grep MISSING service.log | sed 's/.*MISSING //' | sort -u
			log.Printf("MISSING %s %s", req.GetPackage(), req.GetVersion())
		}
		s.writeIndexError(w, err)
		return
	}
	log.Printf("ResolveVersion %s@%s -> %s", req.GetPackage(), req.GetVersion(), inst.HexDigest)
	prpc.WriteMessage(w, &repopb.Instance{
		Package: req.GetPackage(),
		Instance: &caspb.ObjectRef{
			HashAlgo:  caspb.HashAlgo_SHA256,
			HexDigest: inst.HexDigest,
		},
	})
}

func (s *Server) getInstanceURL(w http.ResponseWriter, r *http.Request) {
	var req repopb.GetInstanceURLRequest
	if !prpc.Decode(w, r, &req) {
		return
	}
	ref := req.GetInstance()
	if ref == nil || ref.GetHashAlgo() != caspb.HashAlgo_SHA256 || !index.IsHexDigest(ref.GetHexDigest()) {
		prpc.WriteError(w, prpc.CodeInvalidArgument, "unsupported or malformed instance reference")
		return
	}
	inst, err := s.snap.Load().idx.Resolve(req.GetPackage(), ref.GetHexDigest())
	if err != nil {
		s.writeIndexError(w, err)
		return
	}
	log.Printf("GetInstanceURL %s@%s", req.GetPackage(), inst.HexDigest)
	prpc.WriteMessage(w, &caspb.ObjectURL{SignedUrl: s.fileURL(inst.File)})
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
	if err != nil {
		s.writeIndexError(w, err)
		return
	}
	if inst.Client == nil {
		prpc.WriteError(w, prpc.CodeNotFound, "no client binary for this instance")
		return
	}
	log.Printf("DescribeClient %s@%s -> %s", req.GetPackage(), inst.HexDigest, inst.Client.SHA256)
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
	if err != nil || inst.Client == nil {
		if errors.Is(err, index.ErrNotFound) && !strings.ContainsAny(version, " \t\r\n") {
			log.Printf("MISSING %s %s", pkg, version)
		}
		http.NotFound(w, r)
		return
	}
	log.Printf("client %s %s -> %s", platform, version, inst.Client.SHA256)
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
