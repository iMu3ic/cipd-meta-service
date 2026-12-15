// Package gcsmirror copies objects from Google Cloud Storage into a blob store
// and records them in the manifest that cipd-meta-service answers GCS requests
// from.
//
// Blobs are stored by the SHA-256 of their content and written first; the
// manifest is written last, so the service never points at a missing blob.
package gcsmirror

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/iMu3ic/cipd-meta-service/internal/gcs"
	"github.com/iMu3ic/cipd-meta-service/internal/storage"
)

const snapshotDir = "snapshots"

// Meta is what the source says about one generation of an object.
type Meta struct {
	Bucket         string
	Name           string
	Generation     string
	Metageneration string
	Size           int64
	MD5Hash        string
	CRC32C         string
	ContentType    string
	Metadata       map[string]string
}

// Source is where objects come from, normally Google Cloud Storage.
type Source interface {
	// Metadata describes an object. An empty generation means the live one.
	Metadata(ctx context.Context, bucket, name, generation string) (*Meta, error)
	// Download writes the content of one generation to w.
	Download(ctx context.Context, bucket, name, generation string, w io.Writer) error
}

// ErrSourceNotFound is returned by a Source for an object that does not exist.
var ErrSourceNotFound = errors.New("object not found at the source")

// Mirror mirrors objects.
type Mirror struct {
	Source Source
	// Blobs holds the content. It should refuse to overwrite blobs.
	Blobs storage.Storage
	// Indexes holds the manifest and its snapshots. It must allow overwrites.
	Indexes storage.Storage
	// Now returns the current time; time.Now if nil.
	Now func() time.Time
}

// Request asks to mirror one object.
type Request struct {
	Bucket string
	Name   string
	// Generation pins a version. Empty means the live one, which then also
	// becomes the live one of the manifest.
	Generation string
	// ExpectSHA256 and ExpectSize, if set, are checked against the content,
	// for example the values pinned in a DEPS file.
	ExpectSHA256 string
	ExpectSize   int64
	// DryRun reports what would change without downloading or writing.
	DryRun bool
}

// Result describes what a request did, or would do for a dry run.
type Result struct {
	Generation string
	// NewObject is true if this generation was not in the manifest before.
	NewObject bool
	// Uploaded is true if a new blob was written.
	Uploaded bool
	// LiveChanged is true if the live generation of the object changes.
	LiveChanged     bool
	MetadataChanged bool
}

// Changed reports whether the manifest changes.
func (r *Result) Changed() bool { return r.NewObject || r.LiveChanged || r.MetadataChanged }

func (m *Mirror) now() time.Time {
	if m.Now != nil {
		return m.Now()
	}
	return time.Now()
}

func (m *Mirror) loadManifest(ctx context.Context) (*gcs.Manifest, []byte, error) {
	rc, err := m.Indexes.Get(ctx, gcs.ManifestFileName)
	if errors.Is(err, storage.ErrNotFound) {
		return &gcs.Manifest{}, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	defer rc.Close()
	var raw bytes.Buffer
	manifest, err := gcs.Parse(io.TeeReader(rc, &raw))
	if err != nil {
		return nil, nil, fmt.Errorf("the existing manifest is invalid, refusing to touch it: %w", err)
	}
	return manifest, raw.Bytes(), nil
}

// Run mirrors one object.
func (m *Mirror) Run(ctx context.Context, req Request) (*Result, error) {
	if req.Bucket == "" || req.Name == "" {
		return nil, errors.New("bucket and object name are required")
	}
	if req.Generation != "" {
		if _, err := strconv.ParseUint(req.Generation, 10, 64); err != nil {
			return nil, fmt.Errorf("invalid generation %q", req.Generation)
		}
	}
	manifest, oldRaw, err := m.loadManifest(ctx)
	if err != nil {
		return nil, err
	}

	meta, err := m.Source.Metadata(ctx, req.Bucket, req.Name, req.Generation)
	if err != nil {
		return nil, fmt.Errorf("metadata of %s/%s: %w", req.Bucket, req.Name, err)
	}
	if meta.Generation == "" || (req.Generation != "" && meta.Generation != req.Generation) {
		return nil, fmt.Errorf("%s/%s: the source answered with generation %q, asked for %q", req.Bucket, req.Name, meta.Generation, req.Generation)
	}
	res := &Result{Generation: meta.Generation}
	wantLive := req.Generation == ""

	existing, err := manifest.Find(req.Bucket, req.Name, meta.Generation)
	switch {
	case err == nil:
		if existing.Size != meta.Size || (meta.MD5Hash != "" && existing.MD5Hash != meta.MD5Hash) || (meta.CRC32C != "" && existing.CRC32C != meta.CRC32C) {
			return nil, fmt.Errorf("%w: %s/%s generation %s differs from what the manifest has", gcs.ErrConflict, req.Bucket, req.Name, meta.Generation)
		}
		res.MetadataChanged = existing.Metageneration != meta.Metageneration || existing.ContentType != meta.ContentType || !equalMetadata(existing.Metadata, meta.Metadata)
		if res.MetadataChanged {
			existing.Metageneration = meta.Metageneration
			existing.ContentType = meta.ContentType
			existing.Metadata = cloneMetadata(meta.Metadata)
		}
	case errors.Is(err, gcs.ErrNotFound):
		existing = nil
		res.NewObject = true
	default:
		return nil, err
	}
	res.LiveChanged = wantLive && manifest.LiveGeneration(req.Bucket, req.Name) != meta.Generation
	if req.DryRun || !res.Changed() {
		return res, nil
	}

	obj := existing
	if res.NewObject {
		var uploaded bool
		if obj, uploaded, err = m.fetch(ctx, req, meta); err != nil {
			return nil, err
		}
		res.Uploaded = uploaded
	}
	if err := manifest.Add(*obj, wantLive); err != nil {
		return nil, err
	}
	data, err := manifest.Marshal()
	if err != nil {
		return nil, fmt.Errorf("the new manifest is invalid: %w", err)
	}
	if oldRaw != nil {
		name := fmt.Sprintf("%s/gcs-manifest-%s.json", snapshotDir, m.now().UTC().Format("20060102T150405.000000000Z"))
		if err := m.Indexes.Put(ctx, name, bytes.NewReader(oldRaw), int64(len(oldRaw))); err != nil {
			return nil, fmt.Errorf("saving the previous manifest: %w", err)
		}
	}
	if err := m.Indexes.Put(ctx, gcs.ManifestFileName, bytes.NewReader(data), int64(len(data))); err != nil {
		return nil, fmt.Errorf("writing the manifest: %w", err)
	}
	return res, nil
}

func equalMetadata(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

func cloneMetadata(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

// fetch downloads one generation, checks it against what the source and the
// request say, stores the blob and returns the manifest entry.
func (m *Mirror) fetch(ctx context.Context, req Request, meta *Meta) (*gcs.Object, bool, error) {
	tmp, err := os.CreateTemp("", "gcs-mirror-*")
	if err != nil {
		return nil, false, err
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()

	h := gcs.NewHasher()
	if err := m.Source.Download(ctx, req.Bucket, req.Name, meta.Generation, io.MultiWriter(tmp, h)); err != nil {
		return nil, false, fmt.Errorf("downloading %s/%s generation %s: %w", req.Bucket, req.Name, meta.Generation, err)
	}
	what := fmt.Sprintf("%s/%s generation %s", req.Bucket, req.Name, meta.Generation)
	switch {
	case h.Size() != meta.Size:
		return nil, false, fmt.Errorf("%s: downloaded %d bytes, the source says %d", what, h.Size(), meta.Size)
	case meta.MD5Hash != "" && h.MD5() != meta.MD5Hash:
		return nil, false, fmt.Errorf("%s: the MD5 of the download does not match the source's md5Hash", what)
	case meta.CRC32C != "" && h.CRC32C() != meta.CRC32C:
		return nil, false, fmt.Errorf("%s: the CRC-32C of the download does not match the source's crc32c", what)
	case req.ExpectSHA256 != "" && !strings.EqualFold(h.SHA256(), req.ExpectSHA256):
		return nil, false, fmt.Errorf("%s: SHA-256 is %s, expected %s", what, h.SHA256(), req.ExpectSHA256)
	case req.ExpectSize != 0 && h.Size() != req.ExpectSize:
		return nil, false, fmt.Errorf("%s: size is %d, expected %d", what, h.Size(), req.ExpectSize)
	}

	rel := gcs.BlobPath(h.SHA256())
	uploaded, err := m.storeBlob(ctx, rel, h.SHA256(), tmp, h.Size())
	if err != nil {
		return nil, false, err
	}
	return &gcs.Object{
		Bucket:         req.Bucket,
		Name:           req.Name,
		Generation:     meta.Generation,
		Metageneration: meta.Metageneration,
		Size:           h.Size(),
		SHA256:         h.SHA256(),
		MD5Hash:        h.MD5(),
		CRC32C:         h.CRC32C(),
		ContentType:    meta.ContentType,
		Metadata:       meta.Metadata,
		File:           rel,
	}, uploaded, nil
}

// storeBlob writes the content unless the blob is already there. An existing
// blob is checked, not trusted.
func (m *Mirror) storeBlob(ctx context.Context, rel, digest string, content *os.File, size int64) (bool, error) {
	exists, err := m.Blobs.Exists(ctx, rel)
	if err != nil {
		return false, err
	}
	if exists {
		rc, err := m.Blobs.Get(ctx, rel)
		if err != nil {
			return false, err
		}
		defer rc.Close()
		sum := sha256.New()
		if _, err := io.Copy(sum, rc); err != nil {
			return false, err
		}
		if got := hex.EncodeToString(sum.Sum(nil)); got != digest {
			return false, fmt.Errorf("stored blob %s has digest %s, expected %s: remove it manually", rel, got, digest)
		}
		return false, nil
	}
	if _, err := content.Seek(0, io.SeekStart); err != nil {
		return false, err
	}
	if err := m.Blobs.Put(ctx, rel, content, size); err != nil {
		return false, fmt.Errorf("uploading %s: %w", rel, err)
	}
	return true, nil
}
