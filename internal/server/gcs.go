package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/iMu3ic/cipd-meta-service/internal/gcs"
)

// The service answers the part of the Google Cloud Storage JSON API that gsutil
// uses to read public objects, and the plain HTTP form (GET /<bucket>/<object>)
// that scripts such as clang's update.py use. The answers come from the
// manifest of mirrored objects; the bytes come from a blob store.

var gcsBucketNameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{1,220}[a-z0-9]$`)

const (
	gcsJSONPrefix     = "/storage/v1/b/"
	gcsDownloadPrefix = "/download/storage/v1/b/"
)

// blobSource says where the blobs of mirrored objects are read from. An empty
// base means the local root directory.
type blobSource struct {
	base     string
	user     string
	password string
}

// ApplyGCS starts answering GCS requests from a manifest. A nil manifest turns
// the GCS API off.
func (s *Server) ApplyGCS(m *gcs.Manifest) { s.gcs.Store(m) }

// SetGCSBlobBase makes the service read blobs from a Nexus raw repository
// instead of the local root directory. user may be empty for anonymous reads.
func (s *Server) SetGCSBlobBase(base, user, password string) {
	s.gcsBlobs.Store(&blobSource{base: strings.TrimRight(base, "/"), user: user, password: password})
}

// writeGCSError writes an error in the format of the GCS JSON API.
func writeGCSError(w http.ResponseWriter, status int, reason, message string) {
	body := map[string]any{"error": map[string]any{
		"code":    status,
		"message": message,
		"errors": []any{map[string]any{
			"message": message, "domain": "global", "reason": reason,
		}},
	}}
	w.Header().Set("Content-Type", "application/json; charset=UTF-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

// requestBase is the scheme and host the client used, for links in answers.
func requestBase(r *http.Request) string {
	scheme := "http"
	if r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https" {
		scheme = "https"
	}
	return scheme + "://" + r.Host
}

// splitPath cuts the escaped request path after prefix into the bucket and
// the rest, for example "b/o/dir%2Ffile" into "b" and "o/dir%2Ffile".
func splitPath(r *http.Request, prefix string) (bucket, rest string) {
	p := strings.TrimPrefix(r.URL.EscapedPath(), prefix)
	bucket, rest, _ = strings.Cut(p, "/")
	return bucket, rest
}

// gcsJSON serves GET and HEAD /storage/v1/b/...
func (s *Server) gcsJSON(w http.ResponseWriter, r *http.Request) {
	m := s.gcs.Load()
	bucket, rest := splitPath(r, gcsJSONPrefix)
	switch {
	case rest == "":
		if m == nil {
			writeGCSError(w, http.StatusNotFound, "notFound", "no GCS mirror is configured")
			return
		}
		s.gcsBucket(w, r, m, bucket)
	case rest == "o":
		if m == nil {
			writeGCSError(w, http.StatusNotFound, "notFound", "no GCS mirror is configured")
			return
		}
		s.gcsList(w, r, m, bucket)
	case strings.HasPrefix(rest, "o/"):
		name, err := url.PathUnescape(rest[len("o/"):])
		if err != nil || name == "" {
			writeGCSError(w, http.StatusBadRequest, "invalid", "malformed object name")
			return
		}
		s.gcsObject(w, r, m, bucket, name)
	default:
		log.Printf("unhandled: %s %s", r.Method, r.URL.Path)
		writeGCSError(w, http.StatusNotImplemented, "notImplemented", "not implemented")
	}
}

// gcsDownload serves GET /download/storage/v1/b/<bucket>/o/<object>.
func (s *Server) gcsDownload(w http.ResponseWriter, r *http.Request) {
	m := s.gcs.Load()
	bucket, rest := splitPath(r, gcsDownloadPrefix)
	escaped, ok := strings.CutPrefix(rest, "o/")
	name, err := url.PathUnescape(escaped)
	if !ok || err != nil || name == "" {
		writeGCSError(w, http.StatusBadRequest, "invalid", "malformed object name")
		return
	}
	obj, found := s.findObject(w, r, m, bucket, name, r.URL.Query().Get("generation"))
	if !found {
		return
	}
	s.serveMedia(w, r, obj)
}

// findObject looks an object up, and answers a miss itself.
func (s *Server) findObject(w http.ResponseWriter, r *http.Request, m *gcs.Manifest, bucket, name, generation string) (*gcs.Object, bool) {
	if m == nil {
		m = &gcs.Manifest{}
	}
	obj, err := m.Find(bucket, name, generation)
	if err == nil {
		return obj, true
	}
	if errors.Is(err, gcs.ErrNotFound) {
		if s.mirrorMissingGCS(r, bucket, name, generation) {
			if refreshed := s.gcs.Load(); refreshed != nil {
				if obj, retryErr := refreshed.Find(bucket, name, generation); retryErr == nil {
					return obj, true
				}
			}
		}
		slog.Warn("gcs_object_missing", "bucket", bucket, "object", name, "generation", generation, "reason", "object_not_in_manifest")
		if !strings.ContainsAny(bucket+name+generation, " \t\r\n") {
			// One line per miss, in the format of gcs-mirror -list:
			// grep MISSING-GCS service.log | sed 's/.*MISSING-GCS //' | sort -u
			if generation == "" {
				log.Printf("MISSING-GCS %s/%s", bucket, name)
			} else {
				log.Printf("MISSING-GCS %s/%s#%s", bucket, name, generation)
			}
		}
		writeGCSError(w, http.StatusNotFound, "notFound", fmt.Sprintf("No such object: %s/%s", bucket, name))
		return nil, false
	}
	slog.Error("gcs_manifest_lookup_failed", "bucket", bucket, "object", name, "generation", generation, "error", err)
	writeGCSError(w, http.StatusInternalServerError, "internalError", "internal error")
	return nil, false
}

func (s *Server) gcsObject(w http.ResponseWriter, r *http.Request, m *gcs.Manifest, bucket, name string) {
	q := r.URL.Query()
	switch alt := q.Get("alt"); alt {
	case "", "json":
	case "media":
		obj, found := s.findObject(w, r, m, bucket, name, q.Get("generation"))
		if found {
			s.serveMedia(w, r, obj)
		}
		return
	default:
		writeGCSError(w, http.StatusBadRequest, "invalid", "unsupported alt value "+alt)
		return
	}
	obj, found := s.findObject(w, r, m, bucket, name, q.Get("generation"))
	if !found {
		return
	}
	log.Printf("GCS metadata %s/%s generation %s", bucket, name, obj.Generation)
	s.writeJSON(w, r, objectResource(requestBase(r), obj), q.Get("fields"))
}

func (s *Server) gcsBucket(w http.ResponseWriter, r *http.Request, m *gcs.Manifest, bucket string) {
	if !m.HasBucket(bucket) {
		writeGCSError(w, http.StatusNotFound, "notFound", "No such bucket: "+bucket)
		return
	}
	s.writeJSON(w, r, map[string]any{
		"kind": "storage#bucket",
		"id":   bucket,
		"name": bucket,
	}, r.URL.Query().Get("fields"))
}

// gcsList answers objects.list: live objects under a prefix, with the
// delimiter folding that "gsutil ls" relies on. There is no paging.
func (s *Server) gcsList(w http.ResponseWriter, r *http.Request, m *gcs.Manifest, bucket string) {
	if !m.HasBucket(bucket) {
		writeGCSError(w, http.StatusNotFound, "notFound", "No such bucket: "+bucket)
		return
	}
	q := r.URL.Query()
	prefix, delimiter := q.Get("prefix"), q.Get("delimiter")
	base := requestBase(r)
	items := []any{}
	seen := map[string]bool{}
	var prefixes []string
	for _, obj := range m.List(bucket, prefix) {
		if delimiter != "" {
			if i := strings.Index(obj.Name[len(prefix):], delimiter); i >= 0 {
				folded := obj.Name[:len(prefix)+i+len(delimiter)]
				if !seen[folded] {
					seen[folded] = true
					prefixes = append(prefixes, folded)
				}
				continue
			}
		}
		items = append(items, objectResource(base, obj))
	}
	sort.Strings(prefixes)
	resource := map[string]any{"kind": "storage#objects", "items": items}
	if len(prefixes) > 0 {
		resource["prefixes"] = prefixes
	}
	s.writeJSON(w, r, resource, q.Get("fields"))
}

// writeJSON writes a resource, reduced to the "fields" mask if there is one.
func (s *Server) writeJSON(w http.ResponseWriter, r *http.Request, resource map[string]any, mask string) {
	resource, err := gcs.FilterFields(resource, mask)
	if err != nil {
		writeGCSError(w, http.StatusBadRequest, "invalid", err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=UTF-8")
	if r.Method == http.MethodHead {
		return
	}
	_ = json.NewEncoder(w).Encode(resource)
}

// objectResource is the "storage#object" JSON resource of an object. Numbers
// are strings, as in the GCS API.
func objectResource(base string, o *gcs.Object) map[string]any {
	escaped := url.PathEscape(o.Name)
	contentType := o.ContentType
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	metageneration := o.Metageneration
	if metageneration == "" {
		metageneration = "1"
	}
	res := map[string]any{
		"kind":           "storage#object",
		"id":             o.Bucket + "/" + o.Name + "/" + o.Generation,
		"selfLink":       base + gcsJSONPrefix + o.Bucket + "/o/" + escaped,
		"mediaLink":      base + gcsDownloadPrefix + o.Bucket + "/o/" + escaped + "?generation=" + o.Generation + "&alt=media",
		"name":           o.Name,
		"bucket":         o.Bucket,
		"generation":     o.Generation,
		"metageneration": metageneration,
		"contentType":    contentType,
		"size":           strconv.FormatInt(o.Size, 10),
		"md5Hash":        o.MD5Hash,
		"crc32c":         o.CRC32C,
		"etag":           o.ETag(),
		"storageClass":   "STANDARD",
	}
	if len(o.Metadata) > 0 {
		meta := make(map[string]any, len(o.Metadata))
		for k, v := range o.Metadata {
			meta[k] = v
		}
		res["metadata"] = meta
	}
	return res
}

// serveMedia sends the content of an object, honoring Range requests.
func (s *Server) serveMedia(w http.ResponseWriter, r *http.Request, o *gcs.Object) {
	h := w.Header()
	contentType := o.ContentType
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	h.Set("Content-Type", contentType)
	h.Set("Accept-Ranges", "bytes")
	h.Set("ETag", `"`+o.ETag()+`"`)
	h.Set("X-Goog-Generation", o.Generation)
	metageneration := o.Metageneration
	if metageneration == "" {
		metageneration = "1"
	}
	h.Set("X-Goog-Metageneration", metageneration)
	h.Set("X-Goog-Hash", "crc32c="+o.CRC32C+",md5="+o.MD5Hash)
	h.Set("X-Goog-Stored-Content-Length", strconv.FormatInt(o.Size, 10))
	h.Set("X-Goog-Stored-Content-Encoding", "identity")
	for k, v := range o.Metadata {
		h.Set("X-Goog-Meta-"+k, v)
	}
	log.Printf("GCS media %s/%s generation %s range %q", o.Bucket, o.Name, o.Generation, r.Header.Get("Range"))

	if r.Method == http.MethodHead {
		h.Set("Content-Length", strconv.FormatInt(o.Size, 10))
		return
	}
	src := s.gcsBlobs.Load()
	if src != nil && src.base != "" {
		s.proxyBlob(w, r, src, o)
		return
	}
	f, err := os.Open(filepath.Join(s.root, filepath.FromSlash(o.File)))
	if err != nil {
		log.Printf("blob of %s/%s is not readable: %v", o.Bucket, o.Name, err)
		writeGCSError(w, http.StatusInternalServerError, "internalError", "the object's content is not available")
		return
	}
	defer f.Close()
	// ServeContent handles Range and If-Range; the zero time sends no
	// Last-Modified.
	http.ServeContent(w, r, "", time.Time{}, f)
}

// proxyBlob streams a blob from the blob store, passing a Range header on.
func (s *Server) proxyBlob(w http.ResponseWriter, r *http.Request, src *blobSource, o *gcs.Object) {
	u := url.URL{Path: "/" + o.File}
	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, src.base+u.EscapedPath(), nil)
	if err != nil {
		writeGCSError(w, http.StatusInternalServerError, "internalError", "internal error")
		return
	}
	if rng := r.Header.Get("Range"); rng != "" {
		req.Header.Set("Range", rng)
	}
	if src.user != "" {
		req.SetBasicAuth(src.user, src.password)
	}
	resp, err := blobClient.Do(req)
	if err != nil {
		log.Printf("blob store request for %s/%s failed: %v", o.Bucket, o.Name, err)
		writeGCSError(w, http.StatusBadGateway, "backendError", "the blob store is not reachable")
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		log.Printf("blob store answered %s for %s/%s", resp.Status, o.Bucket, o.Name)
		writeGCSError(w, http.StatusBadGateway, "backendError", "the blob store has no such content")
		return
	}
	for _, name := range []string{"Content-Length", "Content-Range"} {
		if v := resp.Header.Get(name); v != "" {
			w.Header().Set(name, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	if _, err := io.Copy(w, resp.Body); err != nil {
		log.Printf("copying %s/%s: %v", o.Bucket, o.Name, err)
	}
}

// blobClient has no overall timeout: blobs can be large, and the request is
// bound to the client's own connection.
var blobClient = &http.Client{}

// serveXML answers the plain form GET or HEAD /<bucket>/<object>. It reports
// whether the request was for a mirrored bucket.
func (s *Server) serveXML(w http.ResponseWriter, r *http.Request) bool {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false
	}
	m := s.gcs.Load()
	bucket, escaped, ok := strings.Cut(strings.TrimPrefix(r.URL.EscapedPath(), "/"), "/")
	if !ok || escaped == "" || (!gcsBucketNameRE.MatchString(bucket)) {
		return false
	}
	if (m == nil || !m.HasBucket(bucket)) && s.autoGCSMirror.Load() == nil {
		return false
	}
	name, err := url.PathUnescape(escaped)
	if err != nil {
		return false
	}
	obj, found := s.findObject(w, r, m, bucket, name, r.URL.Query().Get("generation"))
	if !found {
		return true
	}
	s.serveMedia(w, r, obj)
	return true
}
