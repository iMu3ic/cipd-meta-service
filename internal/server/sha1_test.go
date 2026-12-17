package server

import (
	"crypto/sha1"
	"encoding/hex"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	"go.chromium.org/luci/cipd/api/cipd/v1/caspb"
	"go.chromium.org/luci/cipd/api/cipd/v1/repopb"

	"github.com/iMu3ic/cipd-meta-service/internal/index"
)

// newSHA1Env serves one legacy package whose instance ID is a SHA-1, like
// infra/python/wheels/six-py2_py3.
func newSHA1Env(t *testing.T) *env {
	t.Helper()
	dir := t.TempDir()
	root := filepath.Join(dir, "root")
	if err := os.Mkdir(root, 0o755); err != nil {
		t.Fatal(err)
	}
	payload := []byte("legacy wheel")
	if err := os.WriteFile(filepath.Join(root, "legacy.cipd"), payload, 0o644); err != nil {
		t.Fatal(err)
	}
	sum := sha1.Sum(payload)
	digest := hex.EncodeToString(sum[:])

	idx := &index.Index{}
	p := idx.AddInstance(testPkg, index.Instance{
		HashAlgo: index.HashSHA1, HexDigest: digest, Size: int64(len(payload)), File: "legacy.cipd",
	})
	p.Tags["version:1.10.0"] = digest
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

func TestResolveVersionSHA1(t *testing.T) {
	e := newSHA1Env(t)
	for _, version := range []string{"version:1.10.0", e.digest} {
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
			ref := inst.GetInstance()
			// The client verifies the downloaded file with this algorithm.
			if ref.GetHashAlgo() != caspb.HashAlgo_SHA1 || ref.GetHexDigest() != e.digest {
				t.Fatalf("got %v %q, want SHA1 %q", ref.GetHashAlgo(), ref.GetHexDigest(), e.digest)
			}
		})
	}
}

func TestGetInstanceURLSHA1(t *testing.T) {
	e := newSHA1Env(t)
	resp, body := e.call(t, "GetInstanceURL", prpcBinary, &repopb.GetInstanceURLRequest{
		Package:  testPkg,
		Instance: &caspb.ObjectRef{HashAlgo: caspb.HashAlgo_SHA1, HexDigest: e.digest},
	})
	if resp.StatusCode != 200 || grpcCode(resp) != "0" {
		t.Fatalf("status %d, grpc code %q", resp.StatusCode, grpcCode(resp))
	}
	var u caspb.ObjectURL
	if err := proto.Unmarshal(body, &u); err != nil {
		t.Fatal(err)
	}
	if want := publicBase + "/files/legacy.cipd"; u.GetSignedUrl() != want {
		t.Fatalf("got URL %q, want %q", u.GetSignedUrl(), want)
	}

	// An unknown SHA-1 instance is "not found" (5), not "invalid" (3).
	resp, _ = e.call(t, "GetInstanceURL", prpcBinary, &repopb.GetInstanceURLRequest{
		Package:  testPkg,
		Instance: &caspb.ObjectRef{HashAlgo: caspb.HashAlgo_SHA1, HexDigest: strings.Repeat("f", 40)},
	})
	if grpcCode(resp) != "5" {
		t.Errorf("unknown sha1 instance: grpc code %q, want 5", grpcCode(resp))
	}
}
