package mirror

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"
)

// parUpstream is a fake upstream that is safe for concurrent use. With a
// barrier, Fetch returns only once that many downloads are in flight at the
// same time, so a test fails if the downloads are serialized.
type parUpstream struct {
	mu      sync.Mutex
	content map[string]string // package -> file content, whatever the version
	fetches int
	arrived int
	need    int
	gate    chan struct{}
}

func newParUpstream(content map[string]string, barrier int) *parUpstream {
	return &parUpstream{content: content, need: barrier, gate: make(chan struct{})}
}

func (u *parUpstream) Resolve(_ context.Context, p, _ string) (string, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	c, ok := u.content[p]
	if !ok {
		return "", fmt.Errorf("upstream: %s not found", p)
	}
	return idFor(c), nil
}

func (u *parUpstream) Fetch(_ context.Context, p, id, dst string) error {
	u.mu.Lock()
	u.fetches++
	c, ok := u.content[p]
	var gate chan struct{}
	if u.need > 0 {
		u.arrived++
		if u.arrived == u.need {
			close(u.gate)
		}
		gate = u.gate
	}
	u.mu.Unlock()
	if !ok || idFor(c) != id {
		return fmt.Errorf("upstream: instance %s of %s not found", id, p)
	}
	if gate != nil {
		select {
		case <-gate:
		case <-time.After(10 * time.Second):
			return errors.New("the downloads did not overlap: they run one at a time")
		}
	}
	return os.WriteFile(dst, []byte(c), 0o644)
}

func (u *parUpstream) fetchCount() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.fetches
}

func TestParallelDownloadsDoNotLoseIndexUpdates(t *testing.T) {
	const n = 6
	content := map[string]string{}
	for i := 0; i < n; i++ {
		content[fmt.Sprintf("test/par/p%d", i)] = fmt.Sprintf("content-%d", i)
	}
	f := newFixture(t, nil)
	f.m.Upstream = newParUpstream(content, n)

	var wg sync.WaitGroup
	errs := make(chan error, n)
	for p := range content {
		wg.Add(1)
		go func(p string) {
			defer wg.Done()
			if _, err := f.m.Run(context.Background(), Request{Package: p, Version: "version:1"}); err != nil {
				errs <- fmt.Errorf("%s: %w", p, err)
			}
		}(p)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}

	idx := f.index()
	for p, c := range content {
		pk := idx.Packages[p]
		if pk == nil || pk.Tags["version:1"] != hexFor(t, c) {
			t.Errorf("%s is missing from the index or points elsewhere: %+v", p, pk)
		}
	}
}

func TestParallelBindingsOfOneInstance(t *testing.T) {
	f := newFixture(t, nil)
	up := newParUpstream(map[string]string{pkg: "same content"}, 0)
	f.m.Upstream = up

	versions := []string{"version:1", "version:2", "latest", "stable"}
	var wg sync.WaitGroup
	errs := make(chan error, len(versions))
	for _, v := range versions {
		wg.Add(1)
		go func(v string) {
			defer wg.Done()
			if _, err := f.m.Run(context.Background(), Request{Package: pkg, Version: v}); err != nil {
				errs <- fmt.Errorf("%s: %w", v, err)
			}
		}(v)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}

	digest := hexFor(t, "same content")
	p := f.index().Packages[pkg]
	if p == nil || len(p.Instances) != 1 {
		t.Fatalf("want exactly one instance, got %+v", p)
	}
	if p.Tags["version:1"] != digest || p.Tags["version:2"] != digest || p.Refs["latest"] != digest || p.Refs["stable"] != digest {
		t.Fatalf("a binding was lost: tags %v, refs %v", p.Tags, p.Refs)
	}
	if got := up.fetchCount(); got != 1 {
		t.Fatalf("the file was downloaded %d times, want 1", got)
	}
}
