package gcsmirror

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/iMu3ic/cipd-meta-service/internal/gcs"
	"github.com/iMu3ic/cipd-meta-service/internal/storage/localfs"
)

const (
	bucket = "bucket-a"
	name   = "dir/file one.bin"
)

type fakeGeneration struct {
	generation string
	content    string
}

// fakeSource serves "bucket/name" with generations in order; the last one is
// the live one.
type fakeSource struct {
	objects   map[string][]fakeGeneration
	downloads int
	// corrupt makes downloads return other bytes than the metadata describes.
	corrupt bool
	// answerGeneration, if set, is what Metadata reports whatever is asked.
	answerGeneration string
	metageneration   string
	contentType      string
	metadata         map[string]string
}

func (f *fakeSource) find(bucket, name, generation string) (fakeGeneration, bool) {
	gens := f.objects[bucket+"/"+name]
	if len(gens) == 0 {
		return fakeGeneration{}, false
	}
	if generation == "" {
		return gens[len(gens)-1], true
	}
	for _, g := range gens {
		if g.generation == generation {
			return g, true
		}
	}
	return fakeGeneration{}, false
}

func (f *fakeSource) Metadata(_ context.Context, bucket, name, generation string) (*Meta, error) {
	g, ok := f.find(bucket, name, generation)
	if !ok {
		return nil, ErrSourceNotFound
	}
	_, md5, crc := gcs.Hashes([]byte(g.content))
	meta := &Meta{
		Bucket:         bucket,
		Name:           name,
		Generation:     g.generation,
		Metageneration: f.metageneration,
		Size:           int64(len(g.content)),
		MD5Hash:        md5,
		CRC32C:         crc,
		ContentType:    "application/x-test",
		Metadata:       map[string]string{"executable": "1"},
	}
	if meta.Metageneration == "" {
		meta.Metageneration = "1"
	}
	if f.contentType != "" {
		meta.ContentType = f.contentType
	}
	if f.metadata != nil {
		meta.Metadata = cloneMetadata(f.metadata)
	}
	if f.answerGeneration != "" {
		meta.Generation = f.answerGeneration
	}
	return meta, nil
}

func (f *fakeSource) Download(_ context.Context, bucket, name, generation string, w io.Writer) error {
	g, ok := f.find(bucket, name, generation)
	if !ok {
		return ErrSourceNotFound
	}
	f.downloads++
	content := g.content
	if f.corrupt {
		content = strings.ToUpper(content)
	}
	_, err := io.WriteString(w, content)
	return err
}

type fixture struct {
	t   *testing.T
	dir string
	src *fakeSource
	m   *Mirror
}

func newFixture(t *testing.T, objects map[string][]fakeGeneration) *fixture {
	t.Helper()
	dir := t.TempDir()
	st := localfs.New(dir)
	src := &fakeSource{objects: objects}
	tick := 0
	base := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	return &fixture{t: t, dir: dir, src: src, m: &Mirror{
		Source:  src,
		Blobs:   st,
		Indexes: st,
		Now: func() time.Time {
			tick++
			return base.Add(time.Duration(tick) * time.Second)
		},
	}}
}

func oneObject(gens ...fakeGeneration) map[string][]fakeGeneration {
	return map[string][]fakeGeneration{bucket + "/" + name: gens}
}

func (f *fixture) run(req Request) (*Result, error) {
	f.t.Helper()
	if req.Bucket == "" {
		req.Bucket = bucket
	}
	if req.Name == "" {
		req.Name = name
	}
	return f.m.Run(context.Background(), req)
}

func (f *fixture) mustRun(req Request) *Result {
	f.t.Helper()
	res, err := f.run(req)
	if err != nil {
		f.t.Fatalf("Run(%+v): %v", req, err)
	}
	return res
}

func (f *fixture) manifest() *gcs.Manifest {
	f.t.Helper()
	m, err := gcs.Load(filepath.Join(f.dir, gcs.ManifestFileName))
	if err != nil {
		f.t.Fatal(err)
	}
	return m
}

func (f *fixture) exists(rel string) bool {
	_, err := os.Stat(filepath.Join(f.dir, filepath.FromSlash(rel)))
	return err == nil
}

func (f *fixture) blobCount() int {
	n := 0
	_ = filepath.WalkDir(filepath.Join(f.dir, "cas"), func(_ string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			n++
		}
		return nil
	})
	return n
}

func sha(content string) string {
	s, _, _ := gcs.Hashes([]byte(content))
	return s
}

func TestNewPinnedObject(t *testing.T) {
	f := newFixture(t, oneObject(fakeGeneration{"100", "v1"}))
	res := f.mustRun(Request{Generation: "100"})
	if !res.NewObject || !res.Uploaded || res.LiveChanged || res.Generation != "100" {
		t.Fatalf("unexpected result %+v", res)
	}
	obj, err := f.manifest().Find(bucket, name, "100")
	if err != nil {
		t.Fatal(err)
	}
	if obj.SHA256 != sha("v1") || obj.Size != 2 || obj.ContentType != "application/x-test" || obj.Metadata["executable"] != "1" {
		t.Fatalf("unexpected object %+v", obj)
	}
	data, err := os.ReadFile(filepath.Join(f.dir, filepath.FromSlash(gcs.BlobPath(sha("v1")))))
	if err != nil || string(data) != "v1" {
		t.Fatalf("blob: %q, %v", data, err)
	}
	// The first object of a name is served when no generation is asked for.
	if live, err := f.manifest().Find(bucket, name, ""); err != nil || live.Generation != "100" {
		t.Fatalf("live: %+v, %v", live, err)
	}
}

func TestRerunIsANoOp(t *testing.T) {
	f := newFixture(t, oneObject(fakeGeneration{"100", "v1"}))
	f.mustRun(Request{Generation: "100"})
	res := f.mustRun(Request{Generation: "100"})
	if res.Changed() || res.Uploaded {
		t.Fatalf("unexpected result %+v", res)
	}
	if f.src.downloads != 1 {
		t.Fatalf("downloaded %d times, want 1", f.src.downloads)
	}
	if f.exists(snapshotDir) {
		t.Fatal("a no-op run must not write a snapshot")
	}
}

func TestLiveRequestMovesTheLiveGeneration(t *testing.T) {
	f := newFixture(t, oneObject(fakeGeneration{"100", "v1"}, fakeGeneration{"200", "v2 longer"}))
	f.mustRun(Request{Generation: "100"})
	res := f.mustRun(Request{})
	if !res.NewObject || !res.LiveChanged || res.Generation != "200" {
		t.Fatalf("unexpected result %+v", res)
	}
	m := f.manifest()
	if live, _ := m.Find(bucket, name, ""); live == nil || live.Generation != "200" {
		t.Fatalf("live %+v", live)
	}
	if _, err := m.Find(bucket, name, "100"); err != nil {
		t.Fatalf("the old generation must stay: %v", err)
	}
	if !f.exists(snapshotDir) {
		t.Fatal("a changing run must keep a snapshot of the previous manifest")
	}
}

func TestPinnedOldGenerationKeepsTheLiveOne(t *testing.T) {
	f := newFixture(t, oneObject(fakeGeneration{"100", "v1"}, fakeGeneration{"200", "v2 longer"}))
	f.mustRun(Request{})
	res := f.mustRun(Request{Generation: "100"})
	if !res.NewObject || res.LiveChanged {
		t.Fatalf("unexpected result %+v", res)
	}
	if live, _ := f.manifest().Find(bucket, name, ""); live.Generation != "200" {
		t.Fatalf("live generation moved to %s", live.Generation)
	}
}

func TestLiveRequestForAKnownGenerationDownloadsNothing(t *testing.T) {
	f := newFixture(t, oneObject(fakeGeneration{"100", "v1"}, fakeGeneration{"200", "v2 longer"}))
	f.mustRun(Request{Generation: "100"})
	f.mustRun(Request{Generation: "200"})
	res := f.mustRun(Request{})
	if res.NewObject || !res.LiveChanged || res.Uploaded {
		t.Fatalf("unexpected result %+v", res)
	}
	if f.src.downloads != 2 {
		t.Fatalf("downloaded %d times, want 2", f.src.downloads)
	}
	if live, _ := f.manifest().Find(bucket, name, ""); live.Generation != "200" {
		t.Fatalf("live generation %s", live.Generation)
	}
}

func TestCorruptDownloadWritesNothing(t *testing.T) {
	f := newFixture(t, oneObject(fakeGeneration{"100", "abc"}))
	f.src.corrupt = true
	_, err := f.run(Request{Generation: "100"})
	if err == nil || !strings.Contains(err.Error(), "MD5") {
		t.Fatalf("got %v, want an MD5 mismatch", err)
	}
	if f.exists(gcs.ManifestFileName) || f.exists("cas") {
		t.Fatal("nothing may be written after a failed download")
	}
}

func TestExpectations(t *testing.T) {
	f := newFixture(t, oneObject(fakeGeneration{"100", "v1"}))
	if _, err := f.run(Request{Generation: "100", ExpectSHA256: strings.Repeat("0", 64)}); err == nil || !strings.Contains(err.Error(), "SHA-256") {
		t.Fatalf("got %v, want a SHA-256 error", err)
	}
	if _, err := f.run(Request{Generation: "100", ExpectSize: 99}); err == nil || !strings.Contains(err.Error(), "size") {
		t.Fatalf("got %v, want a size error", err)
	}
	if f.exists(gcs.ManifestFileName) {
		t.Fatal("a failed expectation must not write the manifest")
	}
	f.mustRun(Request{Generation: "100", ExpectSHA256: strings.ToUpper(sha("v1")), ExpectSize: 2})
}

func TestAChangedGenerationIsAConflict(t *testing.T) {
	f := newFixture(t, oneObject(fakeGeneration{"100", "v1"}))
	f.mustRun(Request{Generation: "100"})
	f.src.objects[bucket+"/"+name][0].content = "v1 but changed"
	_, err := f.run(Request{Generation: "100"})
	if !errors.Is(err, gcs.ErrConflict) {
		t.Fatalf("got %v, want ErrConflict", err)
	}
	if f.src.downloads != 1 {
		t.Fatalf("downloaded %d times, want 1", f.src.downloads)
	}
}

func TestIdenticalContentSharesOneBlob(t *testing.T) {
	f := newFixture(t, map[string][]fakeGeneration{
		bucket + "/a": {{"1", "same"}},
		bucket + "/b": {{"2", "same"}},
	})
	first := f.mustRun(Request{Name: "a", Generation: "1"})
	second := f.mustRun(Request{Name: "b", Generation: "2"})
	if !first.Uploaded || second.Uploaded {
		t.Fatalf("uploaded: first %v, second %v", first.Uploaded, second.Uploaded)
	}
	if n := f.blobCount(); n != 1 {
		t.Fatalf("%d blobs, want 1", n)
	}
	if _, err := f.manifest().Find(bucket, "b", "2"); err != nil {
		t.Fatal(err)
	}
}

func TestMissingAtTheSource(t *testing.T) {
	f := newFixture(t, oneObject(fakeGeneration{"100", "v1"}))
	if _, err := f.run(Request{Name: "nope"}); !errors.Is(err, ErrSourceNotFound) {
		t.Fatalf("got %v, want ErrSourceNotFound", err)
	}
	if _, err := f.run(Request{Generation: "999"}); !errors.Is(err, ErrSourceNotFound) {
		t.Fatalf("got %v, want ErrSourceNotFound for an unknown generation", err)
	}
}

func TestSourceAnsweringAnotherGeneration(t *testing.T) {
	f := newFixture(t, oneObject(fakeGeneration{"100", "v1"}))
	f.src.answerGeneration = "999"
	if _, err := f.run(Request{Generation: "100"}); err == nil {
		t.Fatal("expected an error")
	}
}

func TestDryRunWritesNothing(t *testing.T) {
	f := newFixture(t, oneObject(fakeGeneration{"100", "v1"}))
	res := f.mustRun(Request{Generation: "100", DryRun: true})
	if !res.NewObject || res.Uploaded {
		t.Fatalf("unexpected result %+v", res)
	}
	if f.src.downloads != 0 {
		t.Fatal("dry run must not download")
	}
	if entries, _ := os.ReadDir(f.dir); len(entries) != 0 {
		t.Fatalf("dry run wrote %v", entries)
	}
}

func TestStoredBlobIsCheckedNotTrusted(t *testing.T) {
	f := newFixture(t, oneObject(fakeGeneration{"100", "v1"}))
	rel := gcs.BlobPath(sha("v1"))
	if err := f.m.Blobs.Put(context.Background(), rel, strings.NewReader("zz"), 2); err != nil {
		t.Fatal(err)
	}
	if _, err := f.run(Request{Generation: "100"}); err == nil || !strings.Contains(err.Error(), "remove it manually") {
		t.Fatalf("got %v, want a corrupt blob error", err)
	}
	if f.exists(gcs.ManifestFileName) {
		t.Fatal("the manifest must not be written")
	}

	// A valid blob left by an interrupted run is reused.
	if err := os.Remove(filepath.Join(f.dir, filepath.FromSlash(rel))); err != nil {
		t.Fatal(err)
	}
	if err := f.m.Blobs.Put(context.Background(), rel, strings.NewReader("v1"), 2); err != nil {
		t.Fatal(err)
	}
	res := f.mustRun(Request{Generation: "100"})
	if res.Uploaded || !res.NewObject {
		t.Fatalf("unexpected result %+v", res)
	}
}

func TestInvalidRequests(t *testing.T) {
	f := newFixture(t, oneObject(fakeGeneration{"100", "v1"}))
	for _, req := range []Request{
		{},
		{Bucket: bucket},
		{Name: name},
		{Bucket: bucket, Name: name, Generation: "12x"},
	} {
		if _, err := f.m.Run(context.Background(), req); err == nil {
			t.Errorf("Run(%+v) succeeded", req)
		}
	}
}

func TestParseTarget(t *testing.T) {
	for _, c := range []struct {
		in, bucket, name, generation string
		ok                           bool
	}{
		{"b/obj", "b", "obj", "", true},
		{"b/dir/obj#123", "b", "dir/obj", "123", true},
		{"b/obj#notanumber", "b", "obj#notanumber", "", true},
		{"b/a#b#7", "b", "a#b", "7", true},
		{"b/", "", "", "", false},
		{"b", "", "", "", false},
		{"/obj", "", "", "", false},
		{"b/#5", "", "", "", false},
	} {
		bucket, name, generation, err := ParseTarget(c.in)
		if (err == nil) != c.ok || bucket != c.bucket || name != c.name || generation != c.generation {
			t.Errorf("ParseTarget(%q) = %q, %q, %q, %v", c.in, bucket, name, generation, err)
		}
	}
}

func TestHTTPSource(t *testing.T) {
	var mu sync.Mutex
	var metaQuery, downloadQuery, acceptEncoding string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		acceptEncoding = r.Header.Get("Accept-Encoding")
		switch r.URL.EscapedPath() {
		case "/storage/v1/b/bucket-a/o/dir%2Fa%20b.bin":
			metaQuery = r.URL.RawQuery
			_, _ = io.WriteString(w, `{"name":"dir/a b.bin","bucket":"bucket-a","generation":"5","metageneration":"9","size":"3","md5Hash":"x","crc32c":"y","contentType":"x/y","metadata":{"executable":"1"}}`)
		case "/download/storage/v1/b/bucket-a/o/dir%2Fa%20b.bin":
			downloadQuery = r.URL.RawQuery
			_, _ = io.WriteString(w, "abc")
		case "/storage/v1/b/bucket-a/o/broken":
			http.Error(w, "boom", http.StatusInternalServerError)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	src := &HTTPSource{BaseURL: srv.URL + "/"}
	ctx := context.Background()

	meta, err := src.Metadata(ctx, "bucket-a", "dir/a b.bin", "5")
	if err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	gotMetaQuery, gotAcceptEncoding := metaQuery, acceptEncoding
	mu.Unlock()
	if meta.Generation != "5" || meta.Metageneration != "9" || meta.Size != 3 || meta.MD5Hash != "x" || meta.CRC32C != "y" || meta.ContentType != "x/y" || meta.Metadata["executable"] != "1" {
		t.Fatalf("unexpected metadata %+v", meta)
	}
	for _, want := range []string{"generation=5", "alt=json", "metageneration", "md5Hash", "crc32c"} {
		if !strings.Contains(gotMetaQuery, want) {
			t.Errorf("metadata query %q lacks %q", gotMetaQuery, want)
		}
	}
	if gotAcceptEncoding != "identity" {
		t.Errorf("Accept-Encoding %q, want identity", gotAcceptEncoding)
	}

	var sb strings.Builder
	if err := src.Download(ctx, "bucket-a", "dir/a b.bin", "5", &sb); err != nil || sb.String() != "abc" {
		t.Fatalf("download: %q, %v", sb.String(), err)
	}
	mu.Lock()
	gotDownloadQuery := downloadQuery
	mu.Unlock()
	if !strings.Contains(gotDownloadQuery, "alt=media") || !strings.Contains(gotDownloadQuery, "generation=5") {
		t.Errorf("download query %q", gotDownloadQuery)
	}

	if _, err := src.Metadata(ctx, "bucket-a", "missing", ""); !errors.Is(err, ErrSourceNotFound) {
		t.Fatalf("got %v, want ErrSourceNotFound", err)
	}
	if err := src.Download(ctx, "bucket-a", "missing", "1", io.Discard); !errors.Is(err, ErrSourceNotFound) {
		t.Fatalf("got %v, want ErrSourceNotFound", err)
	}
	if _, err := src.Metadata(ctx, "bucket-a", "broken", ""); err == nil || !strings.Contains(err.Error(), "500") {
		t.Fatalf("got %v, want a 500 error", err)
	}
}

func TestMetagenerationRefreshUpdatesManifestWithoutDownloadingAgain(t *testing.T) {
	f := newFixture(t, oneObject(fakeGeneration{"100", "v1"}))
	f.mustRun(Request{Generation: "100"})
	if f.src.downloads != 1 {
		t.Fatalf("downloads=%d, want 1", f.src.downloads)
	}
	f.src.metageneration = "2"
	f.src.contentType = "application/x-updated"
	f.src.metadata = map[string]string{"executable": "0", "revision": "2"}
	res := f.mustRun(Request{Generation: "100"})
	if !res.MetadataChanged || res.NewObject || res.Uploaded {
		t.Fatalf("unexpected result: %+v", res)
	}
	if f.src.downloads != 1 {
		t.Fatalf("metadata refresh downloaded bytes again: downloads=%d", f.src.downloads)
	}
	obj, err := f.manifest().Find(bucket, name, "100")
	if err != nil {
		t.Fatal(err)
	}
	if obj.Metageneration != "2" || obj.ContentType != "application/x-updated" || obj.Metadata["revision"] != "2" || obj.Metadata["executable"] != "0" {
		t.Fatalf("metadata not refreshed: %+v", obj)
	}
}
