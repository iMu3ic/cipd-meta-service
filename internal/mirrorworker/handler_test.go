package mirrorworker

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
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

// A job's time budget must start when it gets the write lock. Two jobs of
// 200ms each fit a 300ms timeout one after the other; if the budget started
// while waiting for the lock, the second job would run out of time.
func TestQueuedJobKeepsItsOwnTimeBudget(t *testing.T) {
	store := localfs.New(t.TempDir())
	src := slowGCSSource{testGCSSource{data: []byte("payload")}, 200 * time.Millisecond}
	gm := &gcsmirror.Mirror{Source: src, Blobs: store, Indexes: store}
	h := &Handler{GCS: gm, Token: "secret", Timeout: 300 * time.Millisecond}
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
