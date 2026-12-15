package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/iMu3ic/cipd-meta-service/internal/gcs"
)

const gcsBucket = "chromium-webrtc-resources"

type gcsFixture struct {
	obj  gcs.Object
	old  gcs.Object
	data string
}

// newGCSEnv serves a manifest with one object that has two generations (the
// newer one is live), stored under the root directory.
func newGCSEnv(t *testing.T) (*env, gcsFixture) {
	t.Helper()
	e := newEnv(t)
	root := filepath.Dir(e.indexPath)

	mk := func(content, generation string) gcs.Object {
		sha, md5, crc := gcs.Hashes([]byte(content))
		file := filepath.Join(root, filepath.FromSlash(gcs.BlobPath(sha)))
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		return gcs.Object{
			Bucket: gcsBucket, Name: "dir/file one.bin", Generation: generation,
			Size: int64(len(content)), SHA256: sha, MD5Hash: md5, CRC32C: crc,
			ContentType: "application/x-test", File: gcs.BlobPath(sha),
			Metadata: map[string]string{"executable": "1"},
		}
	}
	f := gcsFixture{data: "0123456789abcdef"}
	f.old = mk("old content", "100")
	f.obj = mk(f.data, "200")

	m := &gcs.Manifest{}
	if err := m.Add(f.old, false); err != nil {
		t.Fatal(err)
	}
	if err := m.Add(f.obj, true); err != nil {
		t.Fatal(err)
	}
	other := mk("other", "7")
	other.Name = "dir/sub/two.bin"
	if err := m.Add(other, true); err != nil {
		t.Fatal(err)
	}
	e.srv.ApplyGCS(m)
	return e, f
}

func (e *env) request(t *testing.T, method, path string, header map[string]string) (*http.Response, string) {
	t.Helper()
	req, err := http.NewRequest(method, e.ts.URL+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range header {
		req.Header.Set(k, v)
	}
	resp, err := (&http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp, string(body)
}

func decodeObject(t *testing.T, body string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(body), &m); err != nil {
		t.Fatalf("not JSON: %v: %q", err, body)
	}
	return m
}

func objectPath(name string) string {
	return "/storage/v1/b/" + gcsBucket + "/o/" + url.PathEscape(name)
}

// This is the request gsutil 5.35 sends first, as captured from a real run.
const gsutilFields = "etag,generation,contentType,customerEncryption,size,mediaLink,name,crc32c,contentEncoding,md5Hash"

func TestGCSMetadataLikeGsutil(t *testing.T) {
	e, f := newGCSEnv(t)
	q := "?alt=json&fields=" + url.QueryEscape(gsutilFields) + "&key=whatever&projection=noAcl"
	resp, body := e.request(t, "GET", objectPath(f.obj.Name)+q, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("status %d: %s", resp.StatusCode, body)
	}
	got := decodeObject(t, body)
	want := map[string]any{
		"etag": f.obj.ETag(), "generation": "200", "contentType": "application/x-test",
		"size": "16", "name": f.obj.Name, "crc32c": f.obj.CRC32C, "md5Hash": f.obj.MD5Hash,
		"mediaLink": e.ts.URL + "/download/storage/v1/b/" + gcsBucket + "/o/" + url.PathEscape(f.obj.Name) + "?generation=200&alt=media",
	}
	if len(got) != len(want) {
		t.Fatalf("got %d fields %v, want %d: %v", len(got), got, len(want), want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("field %s = %v, want %v", k, got[k], v)
		}
	}
}

func TestGCSMetadataWithoutFieldsAndGeneration(t *testing.T) {
	e, f := newGCSEnv(t)

	_, body := e.request(t, "GET", objectPath(f.obj.Name), nil)
	got := decodeObject(t, body)
	if got["generation"] != "200" || got["kind"] != "storage#object" {
		t.Fatalf("unexpected resource %v", got)
	}
	meta, _ := got["metadata"].(map[string]any)
	if meta["executable"] != "1" {
		t.Fatalf("metadata %v", got["metadata"])
	}

	_, body = e.request(t, "GET", objectPath(f.obj.Name)+"?generation=100&fields=generation,size", nil)
	got = decodeObject(t, body)
	if got["generation"] != "100" || got["size"] != "11" || len(got) != 2 {
		t.Fatalf("unexpected resource %v", got)
	}
}

func TestGCSMetadataErrors(t *testing.T) {
	e, f := newGCSEnv(t)
	for _, c := range []struct {
		path string
		want int
	}{
		{objectPath("nope"), 404},
		{objectPath(f.obj.Name) + "?generation=999", 404},
		{objectPath(f.obj.Name) + "?alt=proto", 400},
		{objectPath(f.obj.Name) + "?fields=a(b", 400},
		{"/storage/v1/b/other-bucket/o/x", 404},
	} {
		resp, body := e.request(t, "GET", c.path, nil)
		if resp.StatusCode != c.want {
			t.Errorf("GET %s: status %d, want %d", c.path, resp.StatusCode, c.want)
		}
		if c.want == 404 && !strings.Contains(body, "notFound") {
			t.Errorf("GET %s: body %q is not a GCS error", c.path, body)
		}
	}
}

func TestGCSMediaWithRangeLikeGsutil(t *testing.T) {
	e, f := newGCSEnv(t)
	path := "/download/storage/v1/b/" + gcsBucket + "/o/" + url.PathEscape(f.obj.Name) + "?generation=200&alt=media&key=whatever"

	resp, body := e.request(t, "GET", path, map[string]string{"Range": "bytes=0-2687999", "Accept-Encoding": "identity"})
	if resp.StatusCode != http.StatusPartialContent && resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}
	if body != f.data {
		t.Fatalf("body %q", body)
	}
	if got := resp.Header.Get("X-Goog-Hash"); got != "crc32c="+f.obj.CRC32C+",md5="+f.obj.MD5Hash {
		t.Fatalf("X-Goog-Hash %q", got)
	}
	if resp.Header.Get("X-Goog-Generation") != "200" || resp.Header.Get("X-Goog-Meta-Executable") != "1" {
		t.Fatalf("headers %v", resp.Header)
	}

	resp, body = e.request(t, "GET", path, map[string]string{"Range": "bytes=2-5"})
	if resp.StatusCode != http.StatusPartialContent || body != "2345" || resp.Header.Get("Content-Range") != "bytes 2-5/16" {
		t.Fatalf("status %d, body %q, Content-Range %q", resp.StatusCode, body, resp.Header.Get("Content-Range"))
	}

	// The old generation has its own bytes.
	oldPath := "/download/storage/v1/b/" + gcsBucket + "/o/" + url.PathEscape(f.obj.Name) + "?generation=100&alt=media"
	if _, body := e.request(t, "GET", oldPath, nil); body != "old content" {
		t.Fatalf("old generation body %q", body)
	}
	// So does alt=media on the objects endpoint, which is the live one.
	if _, body := e.request(t, "GET", objectPath(f.obj.Name)+"?alt=media", nil); body != f.data {
		t.Fatalf("alt=media body %q", body)
	}
	if resp, _ := e.request(t, "GET", "/download/storage/v1/b/"+gcsBucket+"/o/missing?alt=media", nil); resp.StatusCode != 404 {
		t.Fatalf("status %d for a missing object", resp.StatusCode)
	}
}

func TestGCSPlainHTTPForm(t *testing.T) {
	e, f := newGCSEnv(t)
	path := "/" + gcsBucket + "/" + url.PathEscape(f.obj.Name)

	resp, body := e.request(t, "GET", path, nil)
	if resp.StatusCode != 200 || body != f.data {
		t.Fatalf("status %d, body %q", resp.StatusCode, body)
	}
	resp, body = e.request(t, "HEAD", path+"?generation=100", nil)
	if resp.StatusCode != 200 || body != "" || resp.Header.Get("Content-Length") != "11" || resp.Header.Get("X-Goog-Generation") != "100" {
		t.Fatalf("HEAD: status %d, body %q, headers %v", resp.StatusCode, body, resp.Header)
	}
	if resp, _ := e.request(t, "GET", "/"+gcsBucket+"/nope", nil); resp.StatusCode != 404 {
		t.Fatalf("status %d for a missing object", resp.StatusCode)
	}
	// Other buckets are not ours: the fallback answers as before.
	if resp, _ := e.request(t, "GET", "/other-bucket/x", nil); resp.StatusCode == 200 {
		t.Fatal("an unknown bucket must not be served")
	}
}

func TestGCSList(t *testing.T) {
	e, _ := newGCSEnv(t)
	_, body := e.request(t, "GET", "/storage/v1/b/"+gcsBucket+"/o?prefix=dir/&delimiter=/&fields=items(name),prefixes", nil)
	got := decodeObject(t, body)
	items, _ := got["items"].([]any)
	if len(items) != 1 || items[0].(map[string]any)["name"] != "dir/file one.bin" {
		t.Fatalf("items %v", got["items"])
	}
	prefixes, _ := got["prefixes"].([]any)
	if len(prefixes) != 1 || prefixes[0] != "dir/sub/" {
		t.Fatalf("prefixes %v", got["prefixes"])
	}

	_, body = e.request(t, "GET", "/storage/v1/b/"+gcsBucket+"/o?prefix=dir/sub/two.bin&fields=items(name)", nil)
	got = decodeObject(t, body)
	if items, _ := got["items"].([]any); len(items) != 1 {
		t.Fatalf("items %v", got["items"])
	}
	if resp, _ := e.request(t, "GET", "/storage/v1/b/other-bucket/o", nil); resp.StatusCode != 404 {
		t.Fatalf("status %d for an unknown bucket", resp.StatusCode)
	}
}

func TestGCSBucket(t *testing.T) {
	e, _ := newGCSEnv(t)
	if resp, body := e.request(t, "GET", "/storage/v1/b/"+gcsBucket+"?fields=name", nil); resp.StatusCode != 200 || decodeObject(t, body)["name"] != gcsBucket {
		t.Fatalf("status %d, body %q", resp.StatusCode, body)
	}
	if resp, _ := e.request(t, "GET", "/storage/v1/b/other-bucket", nil); resp.StatusCode != 404 {
		t.Fatalf("status %d", resp.StatusCode)
	}
}

func TestGCSMediaFromBlobStore(t *testing.T) {
	e, f := newGCSEnv(t)

	// Move the blobs away from the service's root: the bytes must come from
	// the blob store.
	blobRoot := t.TempDir()
	if err := os.Rename(filepath.Join(filepath.Dir(e.indexPath), "cas"), filepath.Join(blobRoot, "cas")); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var gotRange, gotUser string
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotRange = r.Header.Get("Range")
		gotUser, _, _ = r.BasicAuth()
		mu.Unlock()
		name := strings.TrimPrefix(r.URL.Path, "/repository/gcs-blobs/")
		file, err := os.Open(filepath.Join(blobRoot, filepath.FromSlash(name)))
		if err != nil {
			http.NotFound(w, r)
			return
		}
		defer file.Close()
		http.ServeContent(w, r, "", time.Time{}, file)
	}))
	defer backend.Close()
	e.srv.SetGCSBlobBase(backend.URL+"/repository/gcs-blobs/", "reader", "secret")

	path := "/download/storage/v1/b/" + gcsBucket + "/o/" + url.PathEscape(f.obj.Name) + "?generation=200&alt=media"
	resp, body := e.request(t, "GET", path, map[string]string{"Range": "bytes=2-5"})
	if resp.StatusCode != http.StatusPartialContent || body != "2345" || resp.Header.Get("Content-Range") != "bytes 2-5/16" {
		t.Fatalf("status %d, body %q, Content-Range %q", resp.StatusCode, body, resp.Header.Get("Content-Range"))
	}
	mu.Lock()
	sawRange, sawUser := gotRange, gotUser
	mu.Unlock()
	if sawRange != "bytes=2-5" || sawUser != "reader" {
		t.Fatalf("the blob store saw Range %q and user %q", sawRange, sawUser)
	}
	if resp.Header.Get("X-Goog-Hash") == "" {
		t.Fatal("hash headers must come from the manifest")
	}

	// A blob store that does not have the blob is a bad gateway, not a 200.
	if err := os.RemoveAll(filepath.Join(blobRoot, "cas")); err != nil {
		t.Fatal(err)
	}
	if resp, _ := e.request(t, "GET", path, nil); resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("status %d, want 502", resp.StatusCode)
	}
}

func TestGCSOffWithoutManifest(t *testing.T) {
	e := newEnv(t)
	if resp, _ := e.request(t, "GET", "/storage/v1/b/"+gcsBucket+"/o/x", nil); resp.StatusCode != 404 {
		t.Fatalf("status %d", resp.StatusCode)
	}
	if resp, _ := e.request(t, "GET", "/"+gcsBucket+"/x", nil); resp.StatusCode == 200 {
		t.Fatal("must not serve without a manifest")
	}
}

func TestAutoMirrorGCSMissReloadsManifestAndRetries(t *testing.T) {
	e := newEnv(t)
	const objectName = "autofetched/object.bin"
	payload := []byte("downloaded by the mirror worker")
	sha, md5, crc := gcs.Hashes(payload)
	obj := gcs.Object{Bucket: gcsBucket, Name: objectName, Generation: "321", Metageneration: "7", Size: int64(len(payload)), SHA256: sha, MD5Hash: md5, CRC32C: crc, ContentType: "application/x-autofetched", File: gcs.BlobPath(sha), Metadata: map[string]string{"source": "worker"}}
	worker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/mirror/gcs" {
			t.Errorf("unexpected worker request: %s %s", r.Method, r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer worker-secret" {
			t.Errorf("missing worker authorization")
		}
		var req struct {
			Bucket     string `json:"bucket"`
			Name       string `json:"name"`
			Generation string `json:"generation"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
		}
		if req.Bucket != gcsBucket || req.Name != objectName || req.Generation != "321" {
			t.Errorf("unexpected request: %+v", req)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"generation": "321"})
	}))
	defer worker.Close()
	e.srv.SetAutoGCSMirror(worker.URL, "worker-secret", func() error {
		blobPath := filepath.Join(filepath.Dir(e.indexPath), filepath.FromSlash(obj.File))
		if err := os.MkdirAll(filepath.Dir(blobPath), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(blobPath, payload, 0o644); err != nil {
			return err
		}
		m := &gcs.Manifest{}
		if err := m.Add(obj, true); err != nil {
			return err
		}
		e.srv.ApplyGCS(m)
		return nil
	})
	resp, body := e.request(t, http.MethodGet, "/"+gcsBucket+"/"+objectName+"?generation=321", nil)
	if resp.StatusCode != http.StatusOK || body != string(payload) {
		t.Fatalf("simple GCS download status=%d body=%q", resp.StatusCode, body)
	}
	if got := resp.Header.Get("X-Goog-Metageneration"); got != "7" {
		t.Fatalf("X-Goog-Metageneration=%q, want 7", got)
	}
	resp, body = e.request(t, http.MethodGet, objectPath(objectName)+"?generation=321", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("metadata status=%d body=%s", resp.StatusCode, body)
	}
	got := decodeObject(t, body)
	if got["generation"] != "321" || got["metageneration"] != "7" || got["contentType"] != "application/x-autofetched" {
		t.Fatalf("metadata not served after retry: %#v", got)
	}
	meta, _ := got["metadata"].(map[string]any)
	if meta["source"] != "worker" {
		t.Fatalf("custom metadata not preserved: %#v", got["metadata"])
	}
}
