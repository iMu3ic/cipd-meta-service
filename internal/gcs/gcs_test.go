package gcs

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func testObject(content, generation string) Object {
	sha, md5, crc := Hashes([]byte(content))
	return Object{
		Bucket:      "chromium-webrtc-resources",
		Name:        "dir/" + sha[:8],
		Generation:  generation,
		Size:        int64(len(content)),
		SHA256:      sha,
		MD5Hash:     md5,
		CRC32C:      crc,
		ContentType: "application/octet-stream",
		File:        BlobPath(sha),
	}
}

func TestHashesMatchKnownValues(t *testing.T) {
	// Well-known test vectors: MD5("hello world") and CRC-32C("123456789").
	_, md5, _ := Hashes([]byte("hello world"))
	if md5 != "XrY7u+Ae7tCTyyK7j1rNww==" {
		t.Fatalf("md5 %q", md5)
	}
	_, _, crc := Hashes([]byte("123456789"))
	if crc != "4waSgw==" { // 0xE3069283, big-endian
		t.Fatalf("crc32c %q", crc)
	}
}

func TestManifestRoundTrip(t *testing.T) {
	m := &Manifest{}
	o1, o2 := testObject("one", "100"), testObject("two", "200")
	o2.Name, o2.Metadata = o1.Name, map[string]string{"executable": "1"}
	if err := m.Add(o1, false); err != nil {
		t.Fatal(err)
	}
	if err := m.Add(o2, true); err != nil {
		t.Fatal(err)
	}
	data, err := m.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	got, err := Parse(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	live, err := got.Find(o1.Bucket, o1.Name, "")
	if err != nil || live.Generation != "200" || live.Metadata["executable"] != "1" {
		t.Fatalf("live object: %+v, %v", live, err)
	}
	old, err := got.Find(o1.Bucket, o1.Name, "100")
	if err != nil || old.SHA256 != o1.SHA256 {
		t.Fatalf("old generation: %+v, %v", old, err)
	}
	if _, err := got.Find(o1.Bucket, o1.Name, "300"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("got %v, want ErrNotFound", err)
	}
	if _, err := got.Find(o1.Bucket, "nope", ""); !errors.Is(err, ErrNotFound) {
		t.Fatalf("got %v, want ErrNotFound", err)
	}
}

func TestFirstAddedObjectBecomesLive(t *testing.T) {
	m := &Manifest{}
	a, b := testObject("one", "100"), testObject("two", "200")
	b.Name = a.Name
	if err := m.Add(a, false); err != nil {
		t.Fatal(err)
	}
	if err := m.Add(b, false); err != nil {
		t.Fatal(err)
	}
	if o, _ := m.Find(a.Bucket, a.Name, ""); o == nil || o.Generation != "100" {
		t.Fatalf("live object %+v, want generation 100", o)
	}
}

func TestAddIsIdempotentAndRejectsChangedGenerations(t *testing.T) {
	m := &Manifest{}
	a := testObject("one", "100")
	for i := 0; i < 2; i++ {
		if err := m.Add(a, true); err != nil {
			t.Fatal(err)
		}
	}
	if len(m.Objects) != 1 {
		t.Fatalf("%d objects", len(m.Objects))
	}
	changed := testObject("other content", "100")
	changed.Name = a.Name
	if err := m.Add(changed, true); !errors.Is(err, ErrConflict) {
		t.Fatalf("got %v, want ErrConflict", err)
	}
}

func TestListAndHasBucket(t *testing.T) {
	m := &Manifest{}
	for _, n := range []string{"a/1", "a/2", "b/1"} {
		o := testObject(n, "1")
		o.Name = n
		if err := m.Add(o, true); err != nil {
			t.Fatal(err)
		}
	}
	old := testObject("old", "0")
	old.Name = "a/1"
	if err := m.Add(old, false); err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, o := range m.List("chromium-webrtc-resources", "a/") {
		names = append(names, o.Name+"@"+o.Generation)
	}
	if want := []string{"a/1@1", "a/2@1"}; !reflect.DeepEqual(names, want) {
		t.Fatalf("got %v, want %v (only live generations)", names, want)
	}
	if !m.HasBucket("chromium-webrtc-resources") || m.HasBucket("other-bucket") {
		t.Fatal("HasBucket is wrong")
	}
}

func TestValidation(t *testing.T) {
	cases := map[string]func(*Object){
		"bucket":      func(o *Object) { o.Bucket = "A" },
		"empty name":  func(o *Object) { o.Name = "" },
		"control":     func(o *Object) { o.Name = "a\nb" },
		"generation":  func(o *Object) { o.Generation = "12x" },
		"size":        func(o *Object) { o.Size = -1 },
		"sha256":      func(o *Object) { o.SHA256 = "zz" },
		"md5":         func(o *Object) { o.MD5Hash = "AAAA" },
		"crc32c":      func(o *Object) { o.CRC32C = "AAAA" },
		"blob path":   func(o *Object) { o.File = "../etc/passwd" },
		"not in cas":  func(o *Object) { o.File = "pkgs/x" },
		"metadata":    func(o *Object) { o.Metadata = map[string]string{"a b": "c"} },
		"content-typ": func(o *Object) { o.ContentType = "a\nb" },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			o := testObject("x", "1")
			mutate(&o)
			if err := (&Manifest{}).Add(o, true); !errors.Is(err, ErrInvalid) {
				t.Fatalf("got %v, want ErrInvalid", err)
			}
		})
	}
}

func TestParseRejectsBadManifests(t *testing.T) {
	for name, text := range map[string]string{
		"unknown field": `{"objects":[],"live":{},"extra":1}`,
		"trailing":      `{"objects":[],"live":{}} {}`,
		"dangling live": `{"objects":[],"live":{"b/x":"1"}}`,
		"not json":      `nope`,
	} {
		if _, err := Parse(strings.NewReader(text)); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: got %v, want ErrInvalid", name, err)
		}
	}
}

func TestLoadMissingFile(t *testing.T) {
	_, err := Load(filepath.Join(t.TempDir(), "nope.json"))
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("got %v, want a not-exist error", err)
	}
}

func TestFilterFields(t *testing.T) {
	resource := map[string]any{
		"name": "n", "size": "5", "generation": "7",
		"metadata": map[string]any{"executable": "1", "other": "x"},
		"items": []any{
			map[string]any{"name": "a", "size": "1"},
			map[string]any{"name": "b", "size": "2"},
		},
	}
	cases := []struct {
		mask string
		want map[string]any
	}{
		{"", resource},
		{"name,size", map[string]any{"name": "n", "size": "5"}},
		{"metadata/executable", map[string]any{"metadata": map[string]any{"executable": "1"}}},
		{"metadata(executable)", map[string]any{"metadata": map[string]any{"executable": "1"}}},
		{"metadata", map[string]any{"metadata": map[string]any{"executable": "1", "other": "x"}}},
		{"items(name)", map[string]any{"items": []any{map[string]any{"name": "a"}, map[string]any{"name": "b"}}}},
		{"name,metadata/executable,metadata/other", map[string]any{
			"name":     "n",
			"metadata": map[string]any{"executable": "1", "other": "x"},
		}},
		{"metadata/executable,metadata", map[string]any{"metadata": map[string]any{"executable": "1", "other": "x"}}},
		{"absent,name", map[string]any{"name": "n"}},
		{"name,*", map[string]any{"name": "n", "size": "5", "generation": "7", "metadata": resource["metadata"], "items": resource["items"]}},
	}
	for _, c := range cases {
		got, err := FilterFields(resource, c.mask)
		if err != nil {
			t.Errorf("mask %q: %v", c.mask, err)
			continue
		}
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("mask %q: got %v, want %v", c.mask, got, c.want)
		}
	}
	for _, bad := range []string{",", "a,", "a(b", "a/", "a(b))", "(a)"} {
		if _, err := FilterFields(resource, bad); err == nil {
			t.Errorf("mask %q: expected an error", bad)
		}
	}
}
