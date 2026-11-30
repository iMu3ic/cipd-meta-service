package index

import (
	"bytes"
	"strings"
	"testing"
)

func TestClientPlatform(t *testing.T) {
	if p, ok := ClientPlatform("infra/tools/cipd/windows-amd64"); !ok || p != "windows-amd64" {
		t.Fatalf("got %q, %v", p, ok)
	}
	for _, name := range []string{
		"infra/tools/cipd/",
		"infra/tools/cipd/a/b",
		"infra/tools/other/linux-amd64",
		"chromium/infra/tools/cipd/linux-amd64",
	} {
		if p, ok := ClientPlatform(name); ok {
			t.Errorf("ClientPlatform(%q) = %q, true", name, p)
		}
	}
	if got := ClientPackage("linux-arm64"); got != "infra/tools/cipd/linux-arm64" {
		t.Fatalf("ClientPackage = %q", got)
	}
}

func clientIndex() *Index {
	bin := strings.Repeat("b", 64)
	idx := &Index{}
	p := idx.AddInstance(ClientPackage("windows-amd64"), Instance{
		HashAlgo:  HashSHA256,
		HexDigest: strings.Repeat("a", 64),
		Size:      10,
		File:      "pkgs/infra/tools/cipd/windows-amd64/a.cipd",
		Client: &Client{
			File:   "clients/windows-amd64/" + bin + "/cipd.exe",
			SHA256: bin,
			SHA1:   strings.Repeat("c", 40),
			Size:   5,
		},
	})
	p.Tags["git_revision:abc"] = strings.Repeat("a", 64)
	return idx
}

func TestClientRoundTrip(t *testing.T) {
	data, err := clientIndex().Marshal()
	if err != nil {
		t.Fatal(err)
	}
	idx, err := Parse(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	inst, err := idx.Resolve(ClientPackage("windows-amd64"), "git_revision:abc")
	if err != nil {
		t.Fatal(err)
	}
	if inst.Client == nil || inst.Client.SHA256 != strings.Repeat("b", 64) || inst.Client.Size != 5 {
		t.Fatalf("client info lost: %+v", inst.Client)
	}
}

func TestClientValidation(t *testing.T) {
	cases := map[string]func(*Index){
		"bad sha256": func(i *Index) { first(i).Client.SHA256 = "zz" },
		"bad sha1":   func(i *Index) { first(i).Client.SHA1 = "zz" },
		"zero size":  func(i *Index) { first(i).Client.Size = 0 },
		"dotdot":     func(i *Index) { first(i).Client.File = "../x" },
		"backslash":  func(i *Index) { first(i).Client.File = `a\b` },
		"absolute":   func(i *Index) { first(i).Client.File = "/etc/passwd" },
		"not a client package": func(i *Index) {
			i.Packages["test/pkg"] = i.Packages[ClientPackage("windows-amd64")]
			delete(i.Packages, ClientPackage("windows-amd64"))
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			idx := clientIndex()
			mutate(idx)
			if _, err := idx.Marshal(); err == nil {
				t.Fatal("expected a validation error")
			}
		})
	}
}

func first(idx *Index) *Instance {
	for _, p := range idx.Packages {
		return &p.Instances[0]
	}
	return nil
}
