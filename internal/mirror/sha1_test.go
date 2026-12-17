package mirror

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func sha1IDFor(content string) string {
	sum := sha1.Sum([]byte(content))
	return hex.EncodeToString(sum[:])
}

// legacyUpstream serves packages whose instance IDs are SHA-1, like
// infra/python/wheels/*.
type legacyUpstream struct {
	versions map[string]string // "package@version" -> content
	corrupt  bool
	fetches  int
}

func (u *legacyUpstream) Resolve(_ context.Context, p, version string) (string, error) {
	if content, ok := u.versions[p+"@"+version]; ok {
		return sha1IDFor(content), nil
	}
	for _, content := range u.versions {
		if sha1IDFor(content) == version {
			return version, nil
		}
	}
	return "", fmt.Errorf("upstream: %s@%s not found", p, version)
}

func (u *legacyUpstream) Fetch(_ context.Context, _, id, dst string) error {
	u.fetches++
	for _, content := range u.versions {
		if sha1IDFor(content) == id {
			if u.corrupt {
				content = "tampered"
			}
			return os.WriteFile(dst, []byte(content), 0o644)
		}
	}
	return fmt.Errorf("upstream: instance %s not found", id)
}

func TestSHA1Package(t *testing.T) {
	const wheel = "test/wheels/six-py2_py3"
	f := newFixture(t, nil)
	up := &legacyUpstream{versions: map[string]string{wheel + "@version:1.10.0": "wheel-bytes"}}
	f.m.Upstream = up

	res := f.mustRun(Request{Package: wheel, Version: "version:1.10.0"})
	id := sha1IDFor("wheel-bytes")
	if !res.NewInstance || !res.Uploaded || res.HexDigest != id || res.InstanceID != id {
		t.Fatalf("unexpected result %+v", res)
	}
	inst, err := f.index().Resolve(wheel, "version:1.10.0")
	if err != nil {
		t.Fatal(err)
	}
	if inst.HashAlgo != "sha1" || inst.HexDigest != id || inst.Size != int64(len("wheel-bytes")) {
		t.Fatalf("instance: %+v", inst)
	}
	if want := InstancePath(wheel, id); inst.File != want {
		t.Fatalf("file = %q, want %q", inst.File, want)
	}
	data, err := os.ReadFile(filepath.Join(f.dir, filepath.FromSlash(inst.File)))
	if err != nil || string(data) != "wheel-bytes" {
		t.Fatalf("stored file: %q, %v", data, err)
	}

	// Mirroring again, by tag or by the instance ID itself, changes nothing.
	for _, version := range []string{"version:1.10.0", id} {
		if again := f.mustRun(Request{Package: wheel, Version: version}); again.Changed() || again.Uploaded {
			t.Fatalf("rerun with %q: %+v", version, again)
		}
	}
	if up.fetches != 1 {
		t.Fatalf("fetched %d times, want 1", up.fetches)
	}
}

func TestSHA1ByInstanceIDBindsNothing(t *testing.T) {
	const wheel = "test/wheels/six-py2_py3"
	f := newFixture(t, nil)
	f.m.Upstream = &legacyUpstream{versions: map[string]string{wheel + "@version:1.10.0": "wheel-bytes"}}
	id := sha1IDFor("wheel-bytes")

	res := f.mustRun(Request{Package: wheel, Version: id})
	if res.Binding != "" || !res.NewInstance {
		t.Fatalf("unexpected result %+v", res)
	}
	p := f.index().Packages[wheel]
	if len(p.Tags) != 0 || len(p.Refs) != 0 {
		t.Fatalf("an instance ID must not create a tag or ref: %+v", p)
	}
}

func TestSHA1CorruptDownloadIsRefused(t *testing.T) {
	const wheel = "test/wheels/six-py2_py3"
	f := newFixture(t, nil)
	f.m.Upstream = &legacyUpstream{
		versions: map[string]string{wheel + "@version:1.10.0": "wheel-bytes"},
		corrupt:  true,
	}
	if _, err := f.run(Request{Package: wheel, Version: "version:1.10.0"}); err == nil {
		t.Fatal("a download that does not match its SHA-1 instance ID must be refused")
	}
	if f.exists(InstancePath(wheel, sha1IDFor("wheel-bytes"))) || f.exists("index.json") {
		t.Fatal("nothing may be written for a refused download")
	}
}

func TestParseResolveSHA1(t *testing.T) {
	id := sha1IDFor("x")
	got, err := parseResolve([]byte("test/pkg:" + id + "\n"))
	if err != nil || got != id {
		t.Fatalf("got %q, %v; want %q", got, err, id)
	}
}
