package mirror

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"path/filepath"
	"strings"
	"testing"

	"github.com/iMu3ic/cipd-meta-service/internal/index"
)

const (
	clientPkg     = "infra/tools/cipd/windows-amd64"
	clientVersion = "git_revision:abc"
)

// zipWith returns the bytes of a zip file with the given entries.
func zipWith(t *testing.T, entries map[string]string) string {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, content := range entries {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.String()
}

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func clientFixture(t *testing.T) *fixture {
	t.Helper()
	pkgFile := zipWith(t, map[string]string{
		".cipdpkg/manifest.json": "{}",
		"cipd.exe":               "BINARY",
	})
	return newFixture(t, map[string]string{clientPkg + "@" + clientVersion: pkgFile})
}

func clientRel(binary string) string {
	return "clients/windows-amd64/" + sha256Hex(binary) + "/cipd.exe"
}

func TestClientBinaryIsExtracted(t *testing.T) {
	f := clientFixture(t)
	res := f.mustRun(Request{Package: clientPkg, Version: clientVersion})
	if !res.ClientChanged || !res.NewInstance {
		t.Fatalf("unexpected result %+v", res)
	}
	inst, err := f.index().Resolve(clientPkg, clientVersion)
	if err != nil {
		t.Fatal(err)
	}
	c := inst.Client
	if c == nil {
		t.Fatal("the index has no client info")
	}
	if c.SHA256 != sha256Hex("BINARY") || c.Size != int64(len("BINARY")) || c.File != clientRel("BINARY") {
		t.Fatalf("unexpected client info %+v", c)
	}
	if len(c.SHA1) != 40 {
		t.Fatalf("sha1 %q", c.SHA1)
	}
	data, err := readStored(f, c.File)
	if err != nil || data != "BINARY" {
		t.Fatalf("stored client: %q, %v", data, err)
	}
}

func readStored(f *fixture, rel string) (string, error) {
	rc, err := f.m.Files.Get(context.Background(), rel)
	if err != nil {
		return "", err
	}
	defer rc.Close()
	var buf bytes.Buffer
	_, err = buf.ReadFrom(rc)
	return buf.String(), err
}

func TestClientDigestsAcceptTheRightBinary(t *testing.T) {
	f := clientFixture(t)
	f.m.ClientDigests = map[string]string{"windows-amd64": sha256Hex("BINARY")}
	f.mustRun(Request{Package: clientPkg, Version: clientVersion})
}

func TestClientDigestsRefuseAnotherBinary(t *testing.T) {
	f := clientFixture(t)
	f.m.ClientDigests = map[string]string{"windows-amd64": sha256Hex("SOMETHING ELSE")}
	_, err := f.run(Request{Package: clientPkg, Version: clientVersion})
	if err == nil || !strings.Contains(err.Error(), "refusing") {
		t.Fatalf("got %v, want a refusal", err)
	}
	if f.exists("clients") {
		t.Fatal("a refused client must not be stored")
	}
	if f.exists(index.FileName) {
		t.Fatal("the index must not be written")
	}
}

func TestClientDigestsRefuseUnlistedPlatform(t *testing.T) {
	f := clientFixture(t)
	f.m.ClientDigests = map[string]string{"linux-amd64": sha256Hex("BINARY")}
	if _, err := f.run(Request{Package: clientPkg, Version: clientVersion}); err == nil {
		t.Fatal("expected an error for a platform missing from the digests")
	}
}

func TestClientAddedToAnInstanceThatHasNone(t *testing.T) {
	f := clientFixture(t)
	f.mustRun(Request{Package: clientPkg, Version: clientVersion})

	// An index written before client support has no client info.
	idx := f.index()
	idx.Packages[clientPkg].Instances[0].Client = nil
	if err := idx.Save(filepath.Join(f.dir, index.FileName)); err != nil {
		t.Fatal(err)
	}

	res := f.mustRun(Request{Package: clientPkg, Version: clientVersion})
	if !res.ClientChanged || res.NewInstance || res.Uploaded {
		t.Fatalf("unexpected result %+v", res)
	}
	if f.up.fetches != 1 {
		t.Fatalf("the package must not be downloaded again (fetches = %d)", f.up.fetches)
	}
	inst, err := f.index().Resolve(clientPkg, clientVersion)
	if err != nil || inst.Client == nil || inst.Client.SHA256 != sha256Hex("BINARY") {
		t.Fatalf("client info not restored: %+v, %v", inst.Client, err)
	}

	// Now nothing is left to do.
	if res := f.mustRun(Request{Package: clientPkg, Version: clientVersion}); res.Changed() {
		t.Fatalf("unexpected result %+v", res)
	}
}

func TestClientPackageWithoutBinary(t *testing.T) {
	f := newFixture(t, map[string]string{
		clientPkg + "@" + clientVersion: zipWith(t, map[string]string{"readme.txt": "x"}),
	})
	_, err := f.run(Request{Package: clientPkg, Version: clientVersion})
	if err == nil || !strings.Contains(err.Error(), "no cipd") {
		t.Fatalf("got %v", err)
	}
	if f.exists(index.FileName) {
		t.Fatal("the index must not be written")
	}
}

func TestDryRunReportsClient(t *testing.T) {
	f := clientFixture(t)
	res := f.mustRun(Request{Package: clientPkg, Version: clientVersion, DryRun: true})
	if !res.ClientChanged {
		t.Fatalf("unexpected result %+v", res)
	}
	if f.up.fetches != 0 {
		t.Fatal("dry run must not download")
	}
}

func TestParseClientDigests(t *testing.T) {
	good := "# generated\n\nwindows-amd64  sha256  " + strings.Repeat("A", 64) + "\nlinux-amd64 sha256 " + strings.Repeat("b", 64) + "\nold-os md5 abcdef\n"
	d, err := ParseClientDigests(strings.NewReader(good))
	if err != nil {
		t.Fatal(err)
	}
	if d["windows-amd64"] != strings.Repeat("a", 64) || d["linux-amd64"] != strings.Repeat("b", 64) || len(d) != 2 {
		t.Fatalf("got %v", d)
	}
	for _, bad := range []string{"", "# only comments\n", "windows-amd64 sha256\n", "windows-amd64 sha256 short\n"} {
		if _, err := ParseClientDigests(strings.NewReader(bad)); err == nil {
			t.Errorf("ParseClientDigests(%q) succeeded", bad)
		}
	}
}
