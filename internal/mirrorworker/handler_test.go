package mirrorworker

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/iMu3ic/cipd-meta-service/internal/gcs"
	"github.com/iMu3ic/cipd-meta-service/internal/gcsmirror"
	"github.com/iMu3ic/cipd-meta-service/internal/mirrorapi"
	"github.com/iMu3ic/cipd-meta-service/internal/storage/localfs"
)

func TestRejectsRequestsWithoutConfiguredToken(t *testing.T) {
	h := &Handler{}
	r := httptest.NewRequest(http.MethodPost, "/mirror", nil)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want %d", w.Code, http.StatusServiceUnavailable)
	}
}

func TestRejectsInvalidToken(t *testing.T) {
	h := &Handler{Token: "expected"}
	r := httptest.NewRequest(http.MethodPost, "/mirror", nil)
	r.Header.Set("Authorization", "Bearer wrong")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want %d", w.Code, http.StatusUnauthorized)
	}
}

type testGCSSource struct{ data []byte }

func (s testGCSSource) Metadata(_ context.Context, bucket, name, generation string) (*gcsmirror.Meta, error) {
	_, md5, crc := gcs.Hashes(s.data)
	if generation != "" && generation != "123" {
		return nil, gcsmirror.ErrSourceNotFound
	}
	return &gcsmirror.Meta{Bucket: bucket, Name: name, Generation: "123", Metageneration: "2", Size: int64(len(s.data)), MD5Hash: md5, CRC32C: crc, ContentType: "application/octet-stream", Metadata: map[string]string{"k": "v"}}, nil
}
func (s testGCSSource) Download(_ context.Context, _, _, generation string, w io.Writer) error {
	if generation != "123" {
		return gcsmirror.ErrSourceNotFound
	}
	_, err := w.Write(s.data)
	return err
}

func TestGCSMirrorEndpointWritesManifestAndMetadata(t *testing.T) {
	store := localfs.New(t.TempDir())
	gm := &gcsmirror.Mirror{Source: testGCSSource{data: []byte("gcs payload")}, Blobs: store, Indexes: store}
	h := &Handler{GCS: gm, Token: "secret", Timeout: time.Minute}
	r := httptest.NewRequest(http.MethodPost, "/mirror/gcs", strings.NewReader(`{"bucket":"bucket","name":"path/object","generation":"123"}`))
	r.Header.Set("Authorization", "Bearer secret")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	var response mirrorapi.GCSResponse
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if response.Generation != "123" {
		t.Fatalf("generation=%q", response.Generation)
	}
	rc, err := store.Get(context.Background(), gcs.ManifestFileName)
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()
	manifest, err := gcs.Parse(rc)
	if err != nil {
		t.Fatal(err)
	}
	obj, err := manifest.Find("bucket", "path/object", "123")
	if err != nil {
		t.Fatal(err)
	}
	if obj.ContentType != "application/octet-stream" || obj.Metageneration != "2" || obj.Metadata["k"] != "v" || obj.Size != int64(len("gcs payload")) {
		t.Fatalf("metadata not preserved: %#v", obj)
	}
}

// slowGCSSource takes delay to download each object, honouring cancellation.
type slowGCSSource struct {
	testGCSSource
	delay time.Duration
}

func (s slowGCSSource) Download(ctx context.Context, bucket, name, generation string, w io.Writer) error {
	select {
	case <-time.After(s.delay):
	case <-ctx.Done():
		return ctx.Err()
	}
	return s.testGCSSource.Download(ctx, bucket, name, generation, w)
}

// A job's time budget must start when it gets a slot. With one slot, two jobs
// of 200ms each fit a 300ms timeout one after the other; if the budget started
// while waiting for the slot, the second job would run out of time.
func TestQueuedJobKeepsItsOwnTimeBudget(t *testing.T) {
	store := localfs.New(t.TempDir())
	src := slowGCSSource{testGCSSource{data: []byte("payload")}, 200 * time.Millisecond}
	gm := &gcsmirror.Mirror{Source: src, Blobs: store, Indexes: store}
	h := &Handler{GCS: gm, Token: "secret", Timeout: 300 * time.Millisecond, MaxParallel: 1}
	codes := make(chan int, 2)
	for _, name := range []string{"first", "second"} {
		go func() {
			body := `{"bucket":"bucket","name":"` + name + `","generation":"123"}`
			r := httptest.NewRequest(http.MethodPost, "/mirror/gcs", strings.NewReader(body))
			r.Header.Set("Authorization", "Bearer secret")
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			codes <- w.Code
		}()
	}
	for range 2 {
		if code := <-codes; code != http.StatusOK {
			t.Fatalf("status = %d, want 200 for both queued jobs", code)
		}
	}
}

// peakGCSSource lets the test see how many downloads run at once.
type peakGCSSource struct {
	data    []byte
	mu      sync.Mutex
	running int
	peak    int
}

func (s *peakGCSSource) Metadata(_ context.Context, bucket, name, _ string) (*gcsmirror.Meta, error) {
	_, md5, crc := gcs.Hashes(s.data)
	return &gcsmirror.Meta{Bucket: bucket, Name: name, Generation: "123", Metageneration: "1", Size: int64(len(s.data)), MD5Hash: md5, CRC32C: crc, ContentType: "application/octet-stream"}, nil
}

func (s *peakGCSSource) Download(_ context.Context, _, _, _ string, w io.Writer) error {
	s.mu.Lock()
	s.running++
	if s.running > s.peak {
		s.peak = s.running
	}
	s.mu.Unlock()
	time.Sleep(150 * time.Millisecond)
	s.mu.Lock()
	s.running--
	s.mu.Unlock()
	_, err := w.Write(s.data)
	return err
}

func TestWorkerRunsJobsInParallelUpToTheLimit(t *testing.T) {
	store := localfs.New(t.TempDir())
	src := &peakGCSSource{data: []byte("payload")}
	gm := &gcsmirror.Mirror{Source: src, Blobs: store, Indexes: store}
	h := &Handler{GCS: gm, Token: "secret", Timeout: time.Minute, MaxParallel: 3}

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			body := fmt.Sprintf(`{"bucket":"bucket","name":"obj%d"}`, i)
			r := httptest.NewRequest(http.MethodPost, "/mirror/gcs", strings.NewReader(body))
			r.Header.Set("Authorization", "Bearer secret")
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != http.StatusOK {
				t.Errorf("obj%d: status %d: %s", i, w.Code, w.Body.String())
			}
		}(i)
	}
	wg.Wait()

	src.mu.Lock()
	peak := src.peak
	src.mu.Unlock()
	if peak < 2 {
		t.Errorf("at most %d jobs ran at once, jobs must overlap", peak)
	}
	if peak > 3 {
		t.Errorf("%d jobs ran at once, the limit is 3", peak)
	}
}

func postWorker(h *Handler, path, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer secret")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestGCSPinsAndDryRun(t *testing.T) {
	store := localfs.New(t.TempDir())
	data := []byte("payload")
	gm := &gcsmirror.Mirror{Source: testGCSSource{data: data}, Blobs: store, Indexes: store}
	h := &Handler{GCS: gm, Token: "secret", Timeout: time.Minute}
	sum, _, _ := gcs.Hashes(data)
	const object = `"bucket":"bucket","name":"path/object","generation":"123"`

	// A pin that does not match the content is refused, and nothing is stored.
	w := postWorker(h, "/mirror/gcs", `{`+object+`,"expect_sha256":"`+strings.Repeat("0", 64)+`"}`)
	if w.Code != http.StatusBadGateway {
		t.Fatalf("wrong pin: status %d: %s", w.Code, w.Body.String())
	}
	if ok, _ := store.Exists(context.Background(), gcs.ManifestFileName); ok {
		t.Fatal("a refused object must not reach the manifest")
	}

	// A dry run reports the change and writes nothing.
	w = postWorker(h, "/mirror/gcs", `{`+object+`,"dry_run":true}`)
	var resp mirrorapi.GCSResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil || w.Code != http.StatusOK || !resp.Changed || resp.Generation != "123" {
		t.Fatalf("dry run: status %d, body %s, err %v", w.Code, w.Body.String(), err)
	}
	if ok, _ := store.Exists(context.Background(), gcs.ManifestFileName); ok {
		t.Fatal("a dry run must not write the manifest")
	}

	// The right pin mirrors the object; asking again changes nothing.
	body := `{` + object + `,"expect_sha256":"` + sum + `","expect_size":7}`
	for i, wantChanged := range []bool{true, false} {
		w = postWorker(h, "/mirror/gcs", body)
		resp = mirrorapi.GCSResponse{}
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil || w.Code != http.StatusOK {
			t.Fatalf("request %d: status %d, body %s, err %v", i, w.Code, w.Body.String(), err)
		}
		if resp.Changed != wantChanged {
			t.Errorf("request %d: changed=%v, want %v", i, resp.Changed, wantChanged)
		}
	}
}
