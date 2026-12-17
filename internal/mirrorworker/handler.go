// Package mirrorworker exposes a small authenticated HTTP API for on-demand
// mirroring. Deploy it only in the sync zone with write access to the mirror.
package mirrorworker

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/iMu3ic/cipd-meta-service/internal/gcsmirror"
	"github.com/iMu3ic/cipd-meta-service/internal/mirror"
	"github.com/iMu3ic/cipd-meta-service/internal/mirrorapi"
)

// DefaultMaxParallel is how many mirror jobs run at the same time unless
// Handler.MaxParallel says otherwise.
const DefaultMaxParallel = 4

type Handler struct {
	Mirror  *mirror.Mirror
	GCS     *gcsmirror.Mirror
	Token   string
	Timeout time.Duration
	// MaxParallel bounds the jobs that run at once; DefaultMaxParallel if not
	// positive. Jobs download in parallel. Writing a manifest is serialized
	// inside Mirror and GCS, so the manifests stay consistent.
	MaxParallel int

	mu      sync.Mutex
	flights map[string]*flight
	slots   chan struct{}
}

// acquire waits for a free job slot and returns the function that frees it.
// The time budget of a job starts after this, not while it waits for a slot.
func (h *Handler) acquire() (release func()) {
	h.mu.Lock()
	if h.slots == nil {
		n := h.MaxParallel
		if n <= 0 {
			n = DefaultMaxParallel
		}
		h.slots = make(chan struct{}, n)
	}
	slots := h.slots
	h.mu.Unlock()
	slots <- struct{}{}
	return func() { <-slots }
}

type flight struct {
	done      chan struct{}
	result    *mirror.Result
	gcsResult *gcsmirror.Result
	err       error
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost || (r.URL.Path != "/mirror" && r.URL.Path != "/mirror/gcs") {
		http.NotFound(w, r)
		return
	}
	if h.Token == "" {
		http.Error(w, `{"error":"worker token is not configured"}`, http.StatusServiceUnavailable)
		return
	}
	{
		got := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if subtle.ConstantTimeCompare([]byte(got), []byte(h.Token)) != 1 {
			http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
			return
		}
	}
	if r.URL.Path == "/mirror/gcs" {
		h.serveGCS(w, r)
		return
	}
	var req mirrorapi.Request
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		http.Error(w, `{"error":"invalid request"}`, http.StatusBadRequest)
		return
	}
	if req.Package == "" || req.Version == "" {
		http.Error(w, `{"error":"package and version are required"}`, http.StatusBadRequest)
		return
	}

	started := time.Now()
	key := req.Package + "\x00" + req.Version
	h.mu.Lock()
	if h.flights == nil {
		h.flights = make(map[string]*flight)
	}
	f := h.flights[key]
	if f == nil {
		f = &flight{done: make(chan struct{})}
		h.flights[key] = f
		h.mu.Unlock()
		timeout := h.Timeout
		if timeout <= 0 {
			timeout = 8 * time.Minute
		}
		// The job's time budget starts when it gets a slot, not while it
		// waits behind other jobs.
		release := h.acquire()
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		f.result, f.err = h.Mirror.Run(ctx, mirror.Request{Package: req.Package, Version: req.Version})
		cancel()
		release()
		h.mu.Lock()
		delete(h.flights, key)
		close(f.done)
		h.mu.Unlock()
	} else {
		h.mu.Unlock()
		select {
		case <-f.done:
		case <-r.Context().Done():
			http.Error(w, `{"error":"request canceled"}`, http.StatusRequestTimeout)
			return
		}
	}
	if f.err != nil {
		slog.Error("mirror_worker_failed", "package", req.Package, "version", req.Version, "duration_ms", time.Since(started).Milliseconds(), "error", f.err)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadGateway)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": fmt.Sprintf("mirror failed: %v", f.err)})
		return
	}
	slog.Info("mirror_worker_completed", "package", req.Package, "version", req.Version, "instance_id", f.result.InstanceID, "uploaded", f.result.Uploaded, "duration_ms", time.Since(started).Milliseconds())
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(mirrorapi.Response{InstanceID: f.result.InstanceID})
}

// serveGCS mirrors one GCS object. Objects download in parallel; the GCS
// mirror serializes the writes of the manifest.
func (h *Handler) serveGCS(w http.ResponseWriter, r *http.Request) {
	if h.GCS == nil {
		http.Error(w, `{"error":"GCS mirroring is not configured"}`, http.StatusServiceUnavailable)
		return
	}
	var req mirrorapi.GCSRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil || req.Bucket == "" || req.Name == "" {
		http.Error(w, `{"error":"bucket and name are required"}`, http.StatusBadRequest)
		return
	}
	started := time.Now()
	key := "gcs\x00" + req.Bucket + "\x00" + req.Name + "\x00" + req.Generation
	h.mu.Lock()
	if h.flights == nil {
		h.flights = make(map[string]*flight)
	}
	f := h.flights[key]
	if f == nil {
		f = &flight{done: make(chan struct{})}
		h.flights[key] = f
		h.mu.Unlock()
		timeout := h.Timeout
		if timeout <= 0 {
			timeout = 8 * time.Minute
		}
		release := h.acquire()
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		f.gcsResult, f.err = h.GCS.Run(ctx, gcsmirror.Request{Bucket: req.Bucket, Name: req.Name, Generation: req.Generation})
		cancel()
		release()
		h.mu.Lock()
		delete(h.flights, key)
		close(f.done)
		h.mu.Unlock()
	} else {
		h.mu.Unlock()
		select {
		case <-f.done:
		case <-r.Context().Done():
			http.Error(w, `{"error":"request canceled"}`, http.StatusRequestTimeout)
			return
		}
	}
	if f.err != nil {
		slog.Error("gcs_mirror_worker_failed", "bucket", req.Bucket, "object", req.Name, "generation", req.Generation, "duration_ms", time.Since(started).Milliseconds(), "error", f.err)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadGateway)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": fmt.Sprintf("GCS mirror failed: %v", f.err)})
		return
	}
	slog.Info("gcs_mirror_worker_completed", "bucket", req.Bucket, "object", req.Name, "generation", f.gcsResult.Generation, "duration_ms", time.Since(started).Milliseconds())
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(mirrorapi.GCSResponse{Generation: f.gcsResult.Generation})
}
