package warmup

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iMu3ic/cipd-meta-service/internal/mirrorapi"
)

func TestParseCIPDList(t *testing.T) {
	in := "# comment\n\ninfra/tools/a/linux-amd64 version:1\ninfra/tools/a/linux-amd64 version:1\ninfra/tools/b latest\n"
	items, err := ParseCIPDList(strings.NewReader(in), "list.txt")
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 2 || items[0].Label() != "infra/tools/a/linux-amd64@version:1" || items[1].CIPD.Version != "latest" {
		t.Fatalf("unexpected items: %+v", items)
	}
	if _, err := ParseCIPDList(strings.NewReader("only-one-field\n"), "list.txt"); err == nil || !strings.Contains(err.Error(), "list.txt:1") {
		t.Fatalf("want an error that names the line, got %v", err)
	}
}

func TestParseGCSList(t *testing.T) {
	sum := strings.Repeat("ab", 32)
	in := "chromium-nodejs/aaa111#1700000000000001 sha256=" + sum + " size=123\n" +
		"clang/Linux_x64/clang-1.tar.xz\n" +
		"bucket/dir/obj#notanumber\n"
	items, err := ParseGCSList(strings.NewReader(in), "gcs.txt")
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 3 {
		t.Fatalf("got %d items: %+v", len(items), items)
	}
	a := items[0].GCS
	if a.Bucket != "chromium-nodejs" || a.Name != "aaa111" || a.Generation != "1700000000000001" || a.ExpectSHA256 != sum || a.ExpectSize != 123 {
		t.Fatalf("first item: %+v", a)
	}
	if b := items[1].GCS; b.Bucket != "clang" || b.Name != "Linux_x64/clang-1.tar.xz" || b.Generation != "" {
		t.Fatalf("second item: %+v", b)
	}
	// A # that is not followed by a generation belongs to the object name.
	if c := items[2].GCS; c.Name != "dir/obj#notanumber" || c.Generation != "" {
		t.Fatalf("third item: %+v", c)
	}
	if got := items[0].Label(); got != "chromium-nodejs/aaa111#1700000000000001" {
		t.Fatalf("label %q", got)
	}

	for _, bad := range []string{
		"nobucket\n",
		"b/o sha256=zz\n",
		"b/o sha256=" + strings.Repeat("a", 63) + "\n",
		"b/o size=-1\n",
		"b/o color=red\n",
	} {
		if _, err := ParseGCSList(strings.NewReader(bad), "gcs.txt"); err == nil {
			t.Errorf("%q: expected an error", bad)
		}
	}
}

// fakeWorker answers like the real worker, and records what it was asked.
type fakeWorker struct {
	mu       sync.Mutex
	cipd     []mirrorapi.Request
	gcs      []mirrorapi.GCSRequest
	calls    atomic.Int32
	failures map[string]int // package/object -> status code to answer with
	failMsg  map[string]string
	flaky    atomic.Int32 // number of 503 answers still to give
	present  map[string]bool
}

func (f *fakeWorker) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.calls.Add(1)
	if r.Header.Get("Authorization") != "Bearer secret" {
		http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
		return
	}
	if f.flaky.Add(-1) >= 0 {
		http.Error(w, `{"error":"busy"}`, http.StatusServiceUnavailable)
		return
	}
	switch r.URL.Path {
	case "/mirror":
		var req mirrorapi.Request
		_ = json.NewDecoder(r.Body).Decode(&req)
		f.mu.Lock()
		f.cipd = append(f.cipd, req)
		code, fail := f.failures[req.Package]
		msg := f.failMsg[req.Package]
		present := f.present[req.Package]
		f.mu.Unlock()
		if fail {
			if msg == "" {
				msg = "mirror failed: not found upstream"
			}
			body, _ := json.Marshal(map[string]string{"error": msg})
			http.Error(w, string(body), code)
			return
		}
		_ = json.NewEncoder(w).Encode(mirrorapi.Response{InstanceID: "id-" + req.Package, Changed: !present})
	case "/mirror/gcs":
		var req mirrorapi.GCSRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		f.mu.Lock()
		f.gcs = append(f.gcs, req)
		present := f.present[req.Bucket+"/"+req.Name]
		f.mu.Unlock()
		_ = json.NewEncoder(w).Encode(mirrorapi.GCSResponse{Generation: "42", Changed: !present})
	default:
		http.NotFound(w, r)
	}
}

func newClient(t *testing.T, f *fakeWorker) *Client {
	t.Helper()
	ts := httptest.NewServer(f)
	t.Cleanup(ts.Close)
	return &Client{URL: ts.URL, Token: "secret", HTTP: ts.Client(), Retries: 2, Backoff: time.Millisecond}
}

func TestRunReportsEveryItem(t *testing.T) {
	f := &fakeWorker{
		failures: map[string]int{"broken/pkg": http.StatusBadGateway},
		present:  map[string]bool{"old/pkg": true, "bucket/old-obj": true},
	}
	c := newClient(t, f)
	sum := strings.Repeat("cd", 32)
	items := []Item{
		{Kind: KindCIPD, CIPD: mirrorapi.Request{Package: "new/pkg", Version: "version:1"}},
		{Kind: KindCIPD, CIPD: mirrorapi.Request{Package: "old/pkg", Version: "version:1"}},
		{Kind: KindCIPD, CIPD: mirrorapi.Request{Package: "broken/pkg", Version: "version:1"}},
		{Kind: KindGCS, GCS: mirrorapi.GCSRequest{Bucket: "bucket", Name: "new-obj", Generation: "7", ExpectSHA256: sum, ExpectSize: 5}},
		{Kind: KindGCS, GCS: mirrorapi.GCSRequest{Bucket: "bucket", Name: "old-obj"}},
	}
	var seen int
	results := Run(context.Background(), c, items, 3, func(Result) { seen++ })
	if seen != len(items) {
		t.Fatalf("progress was called %d times, want %d", seen, len(items))
	}
	want := []string{StatusMirrored, StatusPresent, StatusFailed, StatusMirrored, StatusPresent}
	for i, r := range results {
		if r.Status != want[i] {
			t.Errorf("%s: status %q, want %q (%s)", r.Item, r.Status, want[i], r.Error)
		}
	}
	if results[0].InstanceID != "id-new/pkg" || results[3].Generation != "42" {
		t.Errorf("answers were not carried into the results: %+v %+v", results[0], results[3])
	}
	if !strings.Contains(results[2].Error, "not found upstream") {
		t.Errorf("the error of the worker is lost: %q", results[2].Error)
	}
	if !Summarize(results).Failed() || Errors(results) == nil {
		t.Error("a failed item must make the run fail")
	}

	// The pins from the list reach the worker.
	f.mu.Lock()
	defer f.mu.Unlock()
	var pinned *mirrorapi.GCSRequest
	for i := range f.gcs {
		if f.gcs[i].Name == "new-obj" {
			pinned = &f.gcs[i]
		}
	}
	if pinned == nil || pinned.ExpectSHA256 != sum || pinned.ExpectSize != 5 || pinned.Generation != "7" {
		t.Fatalf("the worker got %+v", pinned)
	}
}

func TestDryRun(t *testing.T) {
	f := &fakeWorker{present: map[string]bool{"old/pkg": true}}
	c := newClient(t, f)
	c.DryRun = true
	results := Run(context.Background(), c, []Item{
		{Kind: KindCIPD, CIPD: mirrorapi.Request{Package: "new/pkg", Version: "v"}},
		{Kind: KindCIPD, CIPD: mirrorapi.Request{Package: "old/pkg", Version: "v"}},
	}, 2, nil)
	if results[0].Status != StatusWouldMirror || results[1].Status != StatusPresent {
		t.Fatalf("unexpected statuses: %+v", results)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, r := range f.cipd {
		if !r.DryRun {
			t.Errorf("%s was asked without dry_run", r.Package)
		}
	}
}

func TestRetriesOnlyTransientErrors(t *testing.T) {
	// 503 twice, then success: the item is mirrored after two retries.
	f := &fakeWorker{}
	f.flaky.Store(2)
	c := newClient(t, f)
	r := c.Do(context.Background(), Item{Kind: KindCIPD, CIPD: mirrorapi.Request{Package: "p", Version: "v"}})
	if r.Status != StatusMirrored || f.calls.Load() != 3 {
		t.Fatalf("status %q after %d calls, error %q", r.Status, f.calls.Load(), r.Error)
	}

	// A 502 means the mirror itself failed: asking again does not help.
	f = &fakeWorker{failures: map[string]int{"bad": http.StatusBadGateway}}
	c = newClient(t, f)
	r = c.Do(context.Background(), Item{Kind: KindCIPD, CIPD: mirrorapi.Request{Package: "bad", Version: "v"}})
	if r.Status != StatusFailed || f.calls.Load() != 1 {
		t.Fatalf("status %q after %d calls", r.Status, f.calls.Load())
	}

	// Out of retries.
	f = &fakeWorker{}
	f.flaky.Store(100)
	c = newClient(t, f)
	r = c.Do(context.Background(), Item{Kind: KindCIPD, CIPD: mirrorapi.Request{Package: "p", Version: "v"}})
	if r.Status != StatusFailed || f.calls.Load() != 3 {
		t.Fatalf("status %q after %d calls", r.Status, f.calls.Load())
	}
}

func TestWrongTokenFails(t *testing.T) {
	c := newClient(t, &fakeWorker{})
	c.Token = "wrong"
	r := c.Do(context.Background(), Item{Kind: KindCIPD, CIPD: mirrorapi.Request{Package: "p", Version: "v"}})
	if r.Status != StatusFailed || !strings.Contains(r.Error, "401") {
		t.Fatalf("got %+v", r)
	}
}

func TestCanceledRunReportsTheRest(t *testing.T) {
	c := newClient(t, &fakeWorker{})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	items := []Item{
		{Kind: KindCIPD, CIPD: mirrorapi.Request{Package: "a", Version: "v"}},
		{Kind: KindCIPD, CIPD: mirrorapi.Request{Package: "b", Version: "v"}},
	}
	results := Run(ctx, c, items, 1, nil)
	if len(results) != 2 {
		t.Fatalf("got %d results", len(results))
	}
	for _, r := range results {
		if r.Status != StatusFailed {
			t.Errorf("%s: status %q, want failed", r.Item, r.Status)
		}
	}
}

func TestParseCIPDListOptional(t *testing.T) {
	in := "a/b/linux-amd64 v1 optional\na/b/windows-amd64 v1 optional\na/b/windows-amd64 v1\nc/d v2\n"
	items, err := ParseCIPDList(strings.NewReader(in), "list.txt")
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 3 {
		t.Fatalf("got %d items: %+v", len(items), items)
	}
	if !items[0].Optional {
		t.Error("a line that ends in \"optional\" must be optional")
	}
	if items[1].Optional {
		t.Error("a package listed once without \"optional\" is required, whatever else is listed")
	}
	if items[2].Optional {
		t.Error("a plain line is required")
	}
	for _, bad := range []string{"a b c\n", "a b optionalx\n", "a b optional extra\n"} {
		if _, err := ParseCIPDList(strings.NewReader(bad), "list.txt"); err == nil {
			t.Errorf("%q: expected an error", bad)
		}
	}
}

func TestOptionalPackageThatDoesNotExistIsNotAFailure(t *testing.T) {
	const noPackage = "mirror failed: resolving upstream: Errors:\n  p/windows: no such package: p/windows."
	f := &fakeWorker{
		failures: map[string]int{"p/windows": http.StatusBadGateway, "p/other": http.StatusBadGateway},
		failMsg:  map[string]string{"p/windows": noPackage, "p/other": "mirror failed: no such version"},
	}
	c := newClient(t, f)
	item := func(pkg string, optional bool) Item {
		return Item{Kind: KindCIPD, CIPD: mirrorapi.Request{Package: pkg, Version: "v"}, Optional: optional}
	}

	// An optional package that upstream does not have is reported, not failed.
	results := Run(context.Background(), c, []Item{item("p/windows", true)}, 1, nil)
	if results[0].Status != StatusUnavailable || !strings.Contains(results[0].Error, "no such package") {
		t.Fatalf("got %+v", results[0])
	}
	if Summarize(results).Failed() || Errors(results) != nil {
		t.Fatal("an unavailable optional package must not fail the run")
	}

	// The same answer for a required package is a failure,
	results = Run(context.Background(), c, []Item{item("p/windows", false)}, 1, nil)
	if results[0].Status != StatusFailed {
		t.Fatalf("a required package: got %+v", results[0])
	}
	// and so is any other error for an optional one.
	results = Run(context.Background(), c, []Item{item("p/other", true)}, 1, nil)
	if results[0].Status != StatusFailed {
		t.Fatalf("another error: got %+v", results[0])
	}
}
