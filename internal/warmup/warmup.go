package warmup

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/iMu3ic/cipd-meta-service/internal/mirrorapi"
)

// Statuses of a result.
const (
	StatusPresent     = "present"      // already mirrored, nothing to do
	StatusMirrored    = "mirrored"     // mirrored by this request
	StatusWouldMirror = "would-mirror" // dry run: not mirrored yet
	StatusUnavailable = "unavailable"  // an optional package that upstream does not have
	StatusFailed      = "failed"
)

// Result is what happened to one item.
type Result struct {
	Item       string `json:"item"`
	Kind       string `json:"kind"`
	Status     string `json:"status"`
	InstanceID string `json:"instance_id,omitempty"`
	Generation string `json:"generation,omitempty"`
	Error      string `json:"error,omitempty"`
	DurationMS int64  `json:"duration_ms"`
}

// Client talks to a mirror worker.
type Client struct {
	// URL is the base URL of the worker, for example https://worker:8100.
	URL   string
	Token string
	HTTP  *http.Client
	// Retries is how many times a request is repeated after a network error
	// or a 429, 503 or 504 answer. A 502 means the mirror itself failed, and
	// is not repeated.
	Retries int
	// Backoff is the pause before the first retry; it doubles each time.
	Backoff time.Duration
	// DryRun asks the worker what would change.
	DryRun bool
}

type errorBody struct {
	Error string `json:"error"`
}

// post sends body to path and decodes a 200 answer into out.
func (c *Client) post(ctx context.Context, path string, body, out any) error {
	data, err := json.Marshal(body)
	if err != nil {
		return err
	}
	hc := c.HTTP
	if hc == nil {
		hc = http.DefaultClient
	}
	backoff := c.Backoff
	if backoff <= 0 {
		backoff = time.Second
	}
	var last error
	for attempt := 0; attempt <= c.Retries; attempt++ {
		if attempt > 0 {
			select {
			case <-time.After(backoff):
				backoff *= 2
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(c.URL, "/")+path, bytes.NewReader(data))
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+c.Token)
		resp, err := hc.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			last = err
			continue
		}
		payload, readErr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		if resp.StatusCode == http.StatusOK && readErr == nil {
			return json.Unmarshal(payload, out)
		}
		msg := strings.TrimSpace(string(payload))
		var eb errorBody
		if json.Unmarshal(payload, &eb) == nil && eb.Error != "" {
			msg = eb.Error
		}
		last = fmt.Errorf("worker answered %d: %s", resp.StatusCode, msg)
		switch resp.StatusCode {
		case http.StatusTooManyRequests, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
			continue
		}
		return last
	}
	return last
}

// Do mirrors one item.
func (c *Client) Do(ctx context.Context, it Item) Result {
	started := time.Now()
	res := Result{Item: it.Label(), Kind: it.Kind}
	var err error
	status := func(changed bool) string {
		switch {
		case !changed:
			return StatusPresent
		case c.DryRun:
			return StatusWouldMirror
		}
		return StatusMirrored
	}
	switch it.Kind {
	case KindGCS:
		req := it.GCS
		req.DryRun = c.DryRun
		var out mirrorapi.GCSResponse
		if err = c.post(ctx, "/mirror/gcs", req, &out); err == nil {
			res.Generation = out.Generation
			res.Status = status(out.Changed)
		}
	case KindCIPD:
		req := it.CIPD
		req.DryRun = c.DryRun
		var out mirrorapi.Response
		if err = c.post(ctx, "/mirror", req, &out); err == nil {
			res.InstanceID = out.InstanceID
			res.Status = status(out.Changed)
		}
	default:
		err = fmt.Errorf("unknown kind %q", it.Kind)
	}
	if err != nil {
		res.Status = StatusFailed
		res.Error = err.Error()
		if it.Optional && strings.Contains(res.Error, "no such package") {
			res.Status = StatusUnavailable
		}
	}
	res.DurationMS = time.Since(started).Milliseconds()
	return res
}

// Run mirrors the items with up to parallel requests at a time and returns the
// results in the order of the items. progress, if not nil, is called once per
// finished item, never from two goroutines at once.
func Run(ctx context.Context, c *Client, items []Item, parallel int, progress func(Result)) []Result {
	if parallel <= 0 {
		parallel = 1
	}
	results := make([]Result, len(items))
	jobs := make(chan int)
	var wg sync.WaitGroup
	var mu sync.Mutex
	for w := 0; w < parallel; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range jobs {
				r := c.Do(ctx, items[i])
				results[i] = r
				if progress != nil {
					mu.Lock()
					progress(r)
					mu.Unlock()
				}
			}
		}()
	}
loop:
	for i := range items {
		select {
		case jobs <- i:
		case <-ctx.Done():
			// The remaining items are reported as not done.
			for j := i; j < len(items); j++ {
				results[j] = Result{Item: items[j].Label(), Kind: items[j].Kind, Status: StatusFailed, Error: ctx.Err().Error()}
			}
			break loop
		}
	}
	close(jobs)
	wg.Wait()
	return results
}

// Summary counts results by status.
type Summary map[string]int

// Summarize counts the results by status.
func Summarize(results []Result) Summary {
	s := Summary{}
	for _, r := range results {
		s[r.Status]++
	}
	return s
}

// Failed reports whether any result failed.
func (s Summary) Failed() bool { return s[StatusFailed] > 0 }

// Errors returns the failed results.
func Errors(results []Result) error {
	var n int
	for _, r := range results {
		if r.Status == StatusFailed {
			n++
		}
	}
	if n == 0 {
		return nil
	}
	return fmt.Errorf("%d of %d items failed", n, len(results))
}
