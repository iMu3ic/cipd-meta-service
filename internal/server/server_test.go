package server

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	"go.chromium.org/luci/cipd/api/cipd/v1/caspb"
	"go.chromium.org/luci/cipd/api/cipd/v1/repopb"

	"github.com/iMu3ic/cipd-meta-service/internal/index"
)

const (
	testPkg    = "test/pkg"
	publicBase = "http://example.test"
	prpcBinary = "application/prpc; encoding=binary"
)

type env struct {
	srv       *Server
	ts        *httptest.Server
	indexPath string
	digest    string
}

func newEnv(t *testing.T) *env {
	t.Helper()
	dir := t.TempDir()
	root := filepath.Join(dir, "root")
	if err := os.Mkdir(root, 0o755); err != nil {
		t.Fatal(err)
	}
	payload := []byte("payload")
	write := func(path string, data []byte) {
		if err := os.WriteFile(path, data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(root, "a.cipd"), payload)
	write(filepath.Join(root, "unlisted.txt"), []byte("unlisted-content-do-not-serve"))
	write(filepath.Join(dir, "secret.txt"), []byte("secret-content-do-not-serve"))

	sum := sha256.Sum256(payload)
	digest := hex.EncodeToString(sum[:])

	idx := &index.Index{}
	p := idx.AddInstance(testPkg, index.Instance{
		HashAlgo: index.HashSHA256, HexDigest: digest, Size: int64(len(payload)), File: "a.cipd",
	})
	p.Refs["latest"] = digest
	p.Tags["version:1.0"] = digest
	indexPath := filepath.Join(root, "index.json")
	if err := idx.Save(indexPath); err != nil {
		t.Fatal(err)
	}

	srv := New(root, publicBase)
	if err := srv.Reload(indexPath); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return &env{srv: srv, ts: ts, indexPath: indexPath, digest: digest}
}

func (e *env) call(t *testing.T, method, contentType string, req proto.Message) (*http.Response, []byte) {
	t.Helper()
	body, err := proto.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.Post(e.ts.URL+"/prpc/cipd.Repository/"+method, contentType, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	return resp, data
}

// get does not follow redirects, so the server's actual response is visible.
func (e *env) get(t *testing.T, path string) (int, string) {
	t.Helper()
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	resp, err := client.Get(e.ts.URL + path)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(data)
}

func instanceID(t *testing.T, hexDigest string) string {
	t.Helper()
	raw, err := hex.DecodeString(hexDigest)
	if err != nil {
		t.Fatal(err)
	}
	return base64.URLEncoding.EncodeToString(append(raw, 2))
}

func grpcCode(resp *http.Response) string { return resp.Header.Get("X-Prpc-Grpc-Code") }

func TestResolveVersionOK(t *testing.T) {
	e := newEnv(t)
	for _, version := range []string{"latest", "version:1.0", e.digest, instanceID(t, e.digest)} {
		t.Run(version, func(t *testing.T) {
			resp, body := e.call(t, "ResolveVersion", prpcBinary,
				&repopb.ResolveVersionRequest{Package: testPkg, Version: version})
			if resp.StatusCode != 200 || grpcCode(resp) != "0" {
				t.Fatalf("status %d, grpc code %q", resp.StatusCode, grpcCode(resp))
			}
			var inst repopb.Instance
			if err := proto.Unmarshal(body, &inst); err != nil {
				t.Fatal(err)
			}
			if inst.GetInstance().GetHexDigest() != e.digest {
				t.Fatalf("got digest %q, want %q", inst.GetInstance().GetHexDigest(), e.digest)
			}
		})
	}
}

func TestResolveVersionNotFound(t *testing.T) {
	e := newEnv(t)
	for _, req := range []*repopb.ResolveVersionRequest{
		{Package: testPkg, Version: "stable"},
		{Package: testPkg, Version: "version:9.9"},
		{Package: "no/such/pkg", Version: "latest"},
	} {
		resp, _ := e.call(t, "ResolveVersion", prpcBinary, req)
		if resp.StatusCode != 404 || grpcCode(resp) != "5" {
			t.Errorf("%v: status %d, grpc code %q", req, resp.StatusCode, grpcCode(resp))
		}
	}
}

func TestResolveVersionBadRequests(t *testing.T) {
	e := newEnv(t)
	req := &repopb.ResolveVersionRequest{Package: testPkg, Version: "latest"}

	resp, _ := e.call(t, "ResolveVersion", "application/json", req)
	if grpcCode(resp) != "3" {
		t.Errorf("wrong content type: grpc code %q, want 3", grpcCode(resp))
	}
	resp, _ = e.call(t, "ResolveVersion", prpcBinary, &repopb.ResolveVersionRequest{Package: testPkg})
	if grpcCode(resp) != "3" {
		t.Errorf("empty version: grpc code %q, want 3", grpcCode(resp))
	}
}

func TestGetInstanceURL(t *testing.T) {
	e := newEnv(t)
	resp, body := e.call(t, "GetInstanceURL", prpcBinary, &repopb.GetInstanceURLRequest{
		Package:  testPkg,
		Instance: &caspb.ObjectRef{HashAlgo: caspb.HashAlgo_SHA256, HexDigest: e.digest},
	})
	if resp.StatusCode != 200 || grpcCode(resp) != "0" {
		t.Fatalf("status %d, grpc code %q", resp.StatusCode, grpcCode(resp))
	}
	var u caspb.ObjectURL
	if err := proto.Unmarshal(body, &u); err != nil {
		t.Fatal(err)
	}
	if want := publicBase + "/files/a.cipd"; u.GetSignedUrl() != want {
		t.Fatalf("got URL %q, want %q", u.GetSignedUrl(), want)
	}
}

func TestGetInstanceURLRejects(t *testing.T) {
	e := newEnv(t)
	// The algorithm must agree with the length of the digest.
	resp, _ := e.call(t, "GetInstanceURL", prpcBinary, &repopb.GetInstanceURLRequest{
		Package:  testPkg,
		Instance: &caspb.ObjectRef{HashAlgo: caspb.HashAlgo_SHA1, HexDigest: strings.Repeat("a", 64)},
	})
	if grpcCode(resp) != "3" {
		t.Errorf("sha1 algo with a sha256 digest: grpc code %q, want 3", grpcCode(resp))
	}
	resp, _ = e.call(t, "GetInstanceURL", prpcBinary, &repopb.GetInstanceURLRequest{
		Package:  testPkg,
		Instance: &caspb.ObjectRef{HashAlgo: caspb.HashAlgo_SHA256, HexDigest: strings.Repeat("a", 40)},
	})
	if grpcCode(resp) != "3" {
		t.Errorf("sha256 algo with a sha1 digest: grpc code %q, want 3", grpcCode(resp))
	}
	resp, _ = e.call(t, "GetInstanceURL", prpcBinary, &repopb.GetInstanceURLRequest{
		Package:  testPkg,
		Instance: &caspb.ObjectRef{HashAlgo: caspb.HashAlgo_SHA256, HexDigest: strings.Repeat("c", 64)},
	})
	if grpcCode(resp) != "5" {
		t.Errorf("unknown instance: grpc code %q, want 5", grpcCode(resp))
	}
}

func TestUnimplementedMethod(t *testing.T) {
	e := newEnv(t)
	resp, _ := e.call(t, "RegisterInstance", prpcBinary, &repopb.ResolveVersionRequest{})
	if resp.StatusCode != 501 || grpcCode(resp) != "12" {
		t.Fatalf("status %d, grpc code %q", resp.StatusCode, grpcCode(resp))
	}
}

func TestServeFile(t *testing.T) {
	e := newEnv(t)
	if code, body := e.get(t, "/files/a.cipd"); code != 200 || body != "payload" {
		t.Fatalf("listed file: status %d, body %q", code, body)
	}
	for _, path := range []string{
		"/files/index.json",
		"/files/unlisted.txt",
		"/files/../secret.txt",
		"/files/%2e%2e/secret.txt",
		"/files/..%2fsecret.txt",
		"/files/",
	} {
		// Without following redirects: what the server answers to the request itself.
		code, body := e.get(t, path)
		if code == 200 || strings.Contains(body, "-content-do-not-serve") {
			t.Errorf("%s: status %d, body %q (must not be served)", path, code, body)
		}

		// With redirects: what an ordinary client ends up receiving.
		resp, err := http.Get(e.ts.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		data, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if strings.Contains(string(data), "-content-do-not-serve") {
			t.Errorf("%s: content leaked after following redirects", path)
		}
	}
}

func TestReloadKeepsPreviousIndexOnError(t *testing.T) {
	e := newEnv(t)
	if err := os.WriteFile(e.indexPath, []byte("not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := e.srv.Reload(e.indexPath); err == nil {
		t.Fatal("expected reload error")
	}
	resp, _ := e.call(t, "ResolveVersion", prpcBinary,
		&repopb.ResolveVersionRequest{Package: testPkg, Version: "latest"})
	if grpcCode(resp) != "0" {
		t.Fatalf("old index lost after failed reload: grpc code %q", grpcCode(resp))
	}
}

func TestGetInstanceURLWithFileBase(t *testing.T) {
	e := newEnv(t)
	e.srv.SetFileBase("http://nexus.test/repository/pkgs/")
	resp, body := e.call(t, "GetInstanceURL", prpcBinary, &repopb.GetInstanceURLRequest{
		Package:  testPkg,
		Instance: &caspb.ObjectRef{HashAlgo: caspb.HashAlgo_SHA256, HexDigest: e.digest},
	})
	if resp.StatusCode != 200 || grpcCode(resp) != "0" {
		t.Fatalf("status %d, grpc code %q", resp.StatusCode, grpcCode(resp))
	}
	var u caspb.ObjectURL
	if err := proto.Unmarshal(body, &u); err != nil {
		t.Fatal(err)
	}
	if want := "http://nexus.test/repository/pkgs/a.cipd"; u.GetSignedUrl() != want {
		t.Fatalf("got URL %q, want %q", u.GetSignedUrl(), want)
	}
	if code, _ := e.get(t, "/files/a.cipd"); code != 404 {
		t.Fatalf("own file endpoint must be off when a file base is set, got status %d", code)
	}
}

func TestApplyReplacesIndex(t *testing.T) {
	e := newEnv(t)
	e.srv.Apply(&index.Index{})
	resp, _ := e.call(t, "ResolveVersion", prpcBinary,
		&repopb.ResolveVersionRequest{Package: testPkg, Version: "latest"})
	if grpcCode(resp) != "5" {
		t.Fatalf("grpc code %q, want 5 after applying an empty index", grpcCode(resp))
	}
}

func TestMissingVersionIsLogged(t *testing.T) {
	var buf bytes.Buffer
	log.SetOutput(&buf)
	defer log.SetOutput(os.Stderr)

	e := newEnv(t)
	e.call(t, "ResolveVersion", prpcBinary,
		&repopb.ResolveVersionRequest{Package: testPkg, Version: "version:9.9"})
	if want := "MISSING test/pkg version:9.9"; !strings.Contains(buf.String(), want) {
		t.Fatalf("log %q does not contain %q", buf.String(), want)
	}
}

type clientFixture struct {
	pkg       string
	pkgDigest string
	binDigest string
	rel       string
	bin       []byte
}

// newClientEnv serves an index with one CIPD client package whose binary is
// stored in the root directory.
func newClientEnv(t *testing.T) (*env, clientFixture) {
	t.Helper()
	e := newEnv(t)
	bin := []byte("cipd-client-binary")
	sum := sha256.Sum256(bin)
	f := clientFixture{
		pkg:       index.ClientPackage("windows-amd64"),
		pkgDigest: strings.Repeat("a", 64),
		binDigest: hex.EncodeToString(sum[:]),
		bin:       bin,
	}
	f.rel = "clients/windows-amd64/" + f.binDigest + "/cipd.exe"

	file := filepath.Join(filepath.Dir(e.indexPath), filepath.FromSlash(f.rel))
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, bin, 0o644); err != nil {
		t.Fatal(err)
	}

	idx := &index.Index{}
	p := idx.AddInstance(f.pkg, index.Instance{
		HashAlgo:  index.HashSHA256,
		HexDigest: f.pkgDigest,
		Size:      1,
		File:      "pkgs/c.cipd",
		Client: &index.Client{
			File:   f.rel,
			SHA256: f.binDigest,
			SHA1:   strings.Repeat("c", 40),
			Size:   int64(len(bin)),
		},
	})
	p.Tags["git_revision:abc"] = f.pkgDigest
	e.srv.Apply(idx)
	return e, f
}

// getRaw does not follow redirects.
func (e *env) getRaw(t *testing.T, path string) *http.Response {
	t.Helper()
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	resp, err := client.Get(e.ts.URL + path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

func TestDescribeClient(t *testing.T) {
	e, f := newClientEnv(t)
	resp, body := e.call(t, "DescribeClient", prpcBinary, &repopb.DescribeClientRequest{
		Package:  f.pkg,
		Instance: &caspb.ObjectRef{HashAlgo: caspb.HashAlgo_SHA256, HexDigest: f.pkgDigest},
	})
	if resp.StatusCode != 200 || grpcCode(resp) != "0" {
		t.Fatalf("status %d, grpc code %q", resp.StatusCode, grpcCode(resp))
	}
	var got repopb.DescribeClientResponse
	if err := proto.Unmarshal(body, &got); err != nil {
		t.Fatal(err)
	}
	if got.GetInstance().GetPackage() != f.pkg || got.GetInstance().GetInstance().GetHexDigest() != f.pkgDigest {
		t.Fatalf("wrong instance: %v", got.GetInstance())
	}
	if want := publicBase + "/files/" + f.rel; got.GetClientBinary().GetSignedUrl() != want {
		t.Fatalf("got URL %q, want %q", got.GetClientBinary().GetSignedUrl(), want)
	}
	if got.GetClientSize() != int64(len(f.bin)) {
		t.Fatalf("size %d", got.GetClientSize())
	}
	aliases := got.GetClientRefAliases()
	if len(aliases) != 1 || aliases[0].GetHashAlgo() != caspb.HashAlgo_SHA256 || aliases[0].GetHexDigest() != f.binDigest {
		t.Fatalf("wrong digest aliases: %v", aliases)
	}
	if got.GetLegacySha1() != strings.Repeat("c", 40) {
		t.Fatalf("legacy sha1 %q", got.GetLegacySha1())
	}
}

func TestDescribeClientErrors(t *testing.T) {
	e, f := newClientEnv(t)
	sha256Ref := func(digest string) *caspb.ObjectRef {
		return &caspb.ObjectRef{HashAlgo: caspb.HashAlgo_SHA256, HexDigest: digest}
	}
	cases := []struct {
		name string
		req  *repopb.DescribeClientRequest
		code string
	}{
		{"unknown package", &repopb.DescribeClientRequest{Package: "nope/pkg", Instance: sha256Ref(f.pkgDigest)}, "5"},
		{"unknown instance", &repopb.DescribeClientRequest{Package: f.pkg, Instance: sha256Ref(strings.Repeat("d", 64))}, "5"},
		{"no instance", &repopb.DescribeClientRequest{Package: f.pkg}, "3"},
		{"malformed digest", &repopb.DescribeClientRequest{Package: f.pkg, Instance: sha256Ref("zz")}, "3"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			resp, _ := e.call(t, "DescribeClient", prpcBinary, c.req)
			if got := grpcCode(resp); got != c.code {
				t.Fatalf("grpc code %q, want %q", got, c.code)
			}
		})
	}
}

func TestDescribeClientForInstanceWithoutClient(t *testing.T) {
	e := newEnv(t)
	resp, _ := e.call(t, "DescribeClient", prpcBinary, &repopb.DescribeClientRequest{
		Package:  testPkg,
		Instance: &caspb.ObjectRef{HashAlgo: caspb.HashAlgo_SHA256, HexDigest: e.digest},
	})
	if grpcCode(resp) != "5" {
		t.Fatalf("grpc code %q, want 5", grpcCode(resp))
	}
}

func TestClientEndpointRedirects(t *testing.T) {
	e, f := newClientEnv(t)
	want := publicBase + "/files/" + f.rel
	for _, version := range []string{
		"git_revision:abc",
		f.pkgDigest,
		instanceID(t, f.pkgDigest),
	} {
		resp := e.getRaw(t, "/client?platform=windows-amd64&version="+url.QueryEscape(version))
		if resp.StatusCode != http.StatusFound || resp.Header.Get("Location") != want {
			t.Errorf("version %q: status %d, Location %q, want %q", version, resp.StatusCode, resp.Header.Get("Location"), want)
		}
	}

	code, body := e.get(t, "/files/"+f.rel)
	if code != 200 || body != string(f.bin) {
		t.Fatalf("client file: status %d, body %q", code, body)
	}
}

func TestClientEndpointErrors(t *testing.T) {
	e, _ := newClientEnv(t)
	cases := map[string]int{
		"/client?platform=windows-amd64&version=git_revision:nope": http.StatusNotFound,
		"/client?platform=linux-amd64&version=git_revision:abc":    http.StatusNotFound,
		"/client?platform=windows-amd64":                           http.StatusBadRequest,
		"/client?version=git_revision:abc":                         http.StatusBadRequest,
		"/client?platform=..%2Fx&version=git_revision:abc":         http.StatusBadRequest,
	}
	for path, want := range cases {
		if got := e.getRaw(t, path).StatusCode; got != want {
			t.Errorf("GET %s: status %d, want %d", path, got, want)
		}
	}
}

func TestClientEndpointWithFileBase(t *testing.T) {
	e, f := newClientEnv(t)
	e.srv.SetFileBase("http://nexus.test/repository/pkgs/")
	resp := e.getRaw(t, "/client?platform=windows-amd64&version=git_revision:abc")
	want := "http://nexus.test/repository/pkgs/" + f.rel
	if resp.StatusCode != http.StatusFound || resp.Header.Get("Location") != want {
		t.Fatalf("status %d, Location %q, want %q", resp.StatusCode, resp.Header.Get("Location"), want)
	}
}

func TestRequestIDIsReturned(t *testing.T) {
	e := newEnv(t)
	body, err := proto.Marshal(&repopb.ResolveVersionRequest{Package: testPkg, Version: "latest"})
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPost, e.ts.URL+"/prpc/cipd.Repository/ResolveVersion", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", prpcBinary)
	req.Header.Set("X-Request-ID", "build-123")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if got := resp.Header.Get("X-Request-ID"); got != "build-123" {
		t.Fatalf("request id = %q, want build-123", got)
	}
}

func TestMirrorMissingCallsWorkerAndReloads(t *testing.T) {
	worker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/mirror" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer test-secret" {
			t.Errorf("authorization = %q", got)
		}
		var req struct {
			Package string `json:"package"`
			Version string `json:"version"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
		}
		if req.Package != "test/pkg" || req.Version != "latest" {
			t.Errorf("request = %+v", req)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"instance_id":"test-instance"}`)
	}))
	defer worker.Close()
	reloaded := false
	s := New(t.TempDir(), publicBase)
	s.SetAutoMirror(worker.URL, "test-secret", func() error { reloaded = true; return nil })
	if !s.mirrorMissing(httptest.NewRequest(http.MethodPost, "/", nil), "test/pkg", "latest") {
		t.Fatal("mirrorMissing returned false")
	}
	if !reloaded {
		t.Fatal("index reload callback was not called")
	}
}
