package gcsmirror

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/iMu3ic/cipd-meta-service/internal/gcs"
)

// parSource is a Source that is safe for concurrent use. With a barrier,
// Download returns only once that many downloads are in flight at the same
// time, so a test fails if the downloads are serialized.
type parSource struct {
	mu        sync.Mutex
	data      map[string]string // "bucket/name" -> content
	downloads int
	arrived   int
	need      int
	gate      chan struct{}
}

func newParSource(data map[string]string, barrier int) *parSource {
	return &parSource{data: data, need: barrier, gate: make(chan struct{})}
}

func (s *parSource) Metadata(_ context.Context, bucket, name, _ string) (*Meta, error) {
	s.mu.Lock()
	c, ok := s.data[bucket+"/"+name]
	s.mu.Unlock()
	if !ok {
		return nil, ErrSourceNotFound
	}
	_, md5, crc := gcs.Hashes([]byte(c))
	return &Meta{Bucket: bucket, Name: name, Generation: "100", Metageneration: "1",
		Size: int64(len(c)), MD5Hash: md5, CRC32C: crc, ContentType: "application/x-test"}, nil
}

func (s *parSource) Download(_ context.Context, bucket, name, _ string, w io.Writer) error {
	s.mu.Lock()
	s.downloads++
	c, ok := s.data[bucket+"/"+name]
	var gate chan struct{}
	if s.need > 0 {
		s.arrived++
		if s.arrived == s.need {
			close(s.gate)
		}
		gate = s.gate
	}
	s.mu.Unlock()
	if !ok {
		return ErrSourceNotFound
	}
	if gate != nil {
		select {
		case <-gate:
		case <-time.After(10 * time.Second):
			return errors.New("the downloads did not overlap: they run one at a time")
		}
	}
	_, err := io.WriteString(w, c)
	return err
}

func runAll(t *testing.T, m *Mirror, names []string) {
	t.Helper()
	var wg sync.WaitGroup
	errs := make(chan error, len(names))
	for _, n := range names {
		wg.Add(1)
		go func(n string) {
			defer wg.Done()
			if _, err := m.Run(context.Background(), Request{Bucket: "par-bucket", Name: n}); err != nil {
				errs <- fmt.Errorf("%s: %w", n, err)
			}
		}(n)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
}

func TestParallelDownloadsDoNotLoseManifestUpdates(t *testing.T) {
	const n = 6
	data := map[string]string{}
	var names []string
	for i := 0; i < n; i++ {
		name := fmt.Sprintf("obj%d", i)
		names = append(names, name)
		data["par-bucket/"+name] = fmt.Sprintf("content-%d", i)
	}
	f := newFixture(t, nil)
	f.m.Source = newParSource(data, n)
	runAll(t, f.m, names)

	manifest := f.manifest()
	for _, name := range names {
		if _, err := manifest.Find("par-bucket", name, "100"); err != nil {
			t.Errorf("%s is missing from the manifest: %v", name, err)
		}
		if manifest.LiveGeneration("par-bucket", name) != "100" {
			t.Errorf("%s has no live generation", name)
		}
	}
}

func TestParallelObjectsWithOneContentShareABlob(t *testing.T) {
	names := []string{"a", "b", "c", "d"}
	data := map[string]string{}
	for _, n := range names {
		data["par-bucket/"+n] = "identical bytes"
	}
	f := newFixture(t, nil)
	f.m.Source = newParSource(data, 0)
	runAll(t, f.m, names)

	manifest := f.manifest()
	for _, name := range names {
		if _, err := manifest.Find("par-bucket", name, "100"); err != nil {
			t.Errorf("%s is missing from the manifest: %v", name, err)
		}
	}
	if got := f.blobCount(); got != 1 {
		t.Fatalf("%d blobs stored, want 1", got)
	}
}
