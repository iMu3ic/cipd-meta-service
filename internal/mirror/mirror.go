// Package mirror copies CIPD packages from an upstream CIPD backend into a
// Storage and records them in the index that cipd-meta-service serves.
//
// The order of writes matters: package files go first, the index goes last, so
// the service can never point at a file that does not exist yet.
package mirror

import (
	"archive/zip"
	"bufio"
	"bytes"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/iMu3ic/cipd-meta-service/internal/index"
	"github.com/iMu3ic/cipd-meta-service/internal/keylock"
	"github.com/iMu3ic/cipd-meta-service/internal/storage"
)

const (
	snapshotDir = "snapshots"

	// Limits for extracting the CIPD client: the real client is about 15 MB.
	maxClientPackage = 256 << 20
	maxClientBinary  = 256 << 20
)

// ErrConflict means a tag or ref in the index disagrees with upstream.
var ErrConflict = errors.New("conflict")

// Upstream is the source of packages, normally the public CIPD backend.
type Upstream interface {
	// Resolve returns the CIPD instance ID that version of pkg points to.
	Resolve(ctx context.Context, pkg, version string) (string, error)
	// Fetch downloads the instance file of pkg with the given instance ID
	// into the file dst.
	Fetch(ctx context.Context, pkg, instanceID, dst string) error
}

// Mirror mirrors packages.
type Mirror struct {
	Upstream Upstream
	// Files holds package files. It should refuse to overwrite them.
	Files storage.Storage
	// Indexes holds index.json and its snapshots. It must allow overwrites.
	Indexes storage.Storage
	// Now returns the current time; time.Now if nil.
	Now func() time.Time
	// ClientDigests maps a platform to the SHA-256 that the extracted CIPD
	// client must have, normally read from depot_tools'
	// cipd_client_version.digests. If it is set, a client for a platform
	// that is missing from it, or with another digest, is refused.
	ClientDigests map[string]string

	// Run may be called from several goroutines. Downloads then proceed in
	// parallel; only the read-modify-write of the index is serialized by mu,
	// and a package file is written by one goroutine at a time (files).
	mu    sync.Mutex
	files keylock.Locker
}

// Request asks to mirror one version of one package.
type Request struct {
	Package string
	// Version is a tag ("key:value"), a ref, or an instance ID.
	Version string
	// AllowMoveRef lets an existing ref point to a different instance.
	AllowMoveRef bool
	// DryRun reports what would change without downloading or writing.
	DryRun bool
}

// Result describes what a request did (or would do, for a dry run).
type Result struct {
	InstanceID string
	HexDigest  string
	// NewInstance is true if the instance was not in the index before.
	NewInstance bool
	// Uploaded is true if a package file was written to Files.
	Uploaded bool
	// Binding is the tag or ref recorded for the instance, if any.
	Binding string
	// BindingChanged is true if Binding was added or moved.
	BindingChanged bool
	// ClientChanged is true if the CIPD client binary is (or would be)
	// extracted from this instance and recorded in the index.
	ClientChanged bool
}

// Changed reports whether the index changes.
func (r *Result) Changed() bool { return r.NewInstance || r.BindingChanged || r.ClientChanged }

// InstancePath is where the file of an instance is stored.
func InstancePath(pkg, hexDigest string) string {
	return path.Join("pkgs", pkg, hexDigest+".cipd")
}

type bindingKind int

const (
	bindNone bindingKind = iota // the version is an instance ID
	bindTag
	bindRef
)

func kindOf(version string) bindingKind {
	if index.IsInstanceDigest(version) {
		return bindNone
	}
	if _, ok := index.HexFromInstanceID(version); ok {
		return bindNone
	}
	if strings.Contains(version, ":") {
		return bindTag
	}
	return bindRef
}

func (m *Mirror) now() time.Time {
	if m.Now != nil {
		return m.Now()
	}
	return time.Now()
}

func (m *Mirror) loadIndex(ctx context.Context) (*index.Index, []byte, error) {
	rc, err := m.Indexes.Get(ctx, index.FileName)
	if errors.Is(err, storage.ErrNotFound) {
		return &index.Index{}, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	defer rc.Close()
	var raw bytes.Buffer
	idx, err := index.Parse(io.TeeReader(rc, &raw))
	if err != nil {
		return nil, nil, fmt.Errorf("existing index is invalid, refusing to touch it: %w", err)
	}
	return idx, raw.Bytes(), nil
}

// plan is what a request means for the index as it is right now.
type plan struct {
	idx      *index.Index
	oldRaw   []byte
	res      *Result
	existing *index.Instance
}

// plan loads the index and works out what the request would change. It is
// called twice by Run: before the download, to find out whether there is
// anything to do, and again under the lock just before the index is written,
// because another request may have changed the index in the meantime.
func (m *Mirror) plan(ctx context.Context, req Request, kind bindingKind, id, digest string) (*plan, error) {
	idx, oldRaw, err := m.loadIndex(ctx)
	if err != nil {
		return nil, err
	}
	res := &Result{InstanceID: id, HexDigest: digest}

	var existing *index.Instance
	var current string // what the tag or ref points to now, if anything
	var hasCurrent bool
	if p := idx.Packages[req.Package]; p != nil {
		for i := range p.Instances {
			if p.Instances[i].HexDigest == digest {
				existing = &p.Instances[i]
			}
		}
		switch kind {
		case bindTag:
			current, hasCurrent = p.Tags[req.Version]
		case bindRef:
			current, hasCurrent = p.Refs[req.Version]
		}
	}
	res.NewInstance = existing == nil
	if _, isClient := index.ClientPlatform(req.Package); isClient {
		res.ClientChanged = existing == nil || existing.Client == nil
	}
	if kind != bindNone {
		res.Binding = req.Version
		res.BindingChanged = !hasCurrent || current != digest
	}
	if hasCurrent && current != digest {
		if kind == bindTag || !req.AllowMoveRef {
			return nil, fmt.Errorf("%w: %s of %s points to %s in the index, but upstream says %s",
				ErrConflict, req.Version, req.Package, current, digest)
		}
	}
	return &plan{idx: idx, oldRaw: oldRaw, res: res, existing: existing}, nil
}

// Run mirrors one version of one package. It is safe to call concurrently.
func (m *Mirror) Run(ctx context.Context, req Request) (*Result, error) {
	if !index.ValidPackageName(req.Package) {
		return nil, fmt.Errorf("invalid package name %q", req.Package)
	}
	kind := kindOf(req.Version)
	switch {
	case req.Version == "":
		return nil, errors.New("empty version")
	case kind == bindTag && !index.ValidTag(req.Version):
		return nil, fmt.Errorf("invalid tag %q", req.Version)
	case kind == bindRef && !index.ValidRef(req.Version):
		return nil, fmt.Errorf("invalid ref %q", req.Version)
	}

	id, err := m.Upstream.Resolve(ctx, req.Package, req.Version)
	if err != nil {
		return nil, fmt.Errorf("resolving %s@%s upstream: %w", req.Package, req.Version, err)
	}
	algo, digest, ok := index.ParseInstanceID(id)
	if !ok {
		return nil, fmt.Errorf("%s@%s: upstream instance %q is neither a SHA-256 nor a SHA-1 instance ID", req.Package, req.Version, id)
	}

	// First look, to find out whether there is anything to do.
	m.mu.Lock()
	first, err := m.plan(ctx, req, kind, id, digest)
	m.mu.Unlock()
	if err != nil {
		return nil, err
	}
	if req.DryRun || !first.res.Changed() {
		return first.res, nil
	}

	// The slow part, outside the index lock: download, verify and upload the
	// file, and extract the CIPD client from it.
	var inst index.Instance
	uploaded := false
	if first.existing != nil {
		inst = *first.existing
	} else {
		rel := InstancePath(req.Package, digest)
		size, up, err := m.ensureFile(ctx, req.Package, id, algo, digest, rel)
		if err != nil {
			return nil, err
		}
		uploaded = up
		inst = index.Instance{HashAlgo: algo, HexDigest: digest, Size: size, File: rel}
	}
	if first.res.ClientChanged {
		client, err := m.extractClient(ctx, req.Package, inst)
		if err != nil {
			return nil, err
		}
		inst.Client = client
	}

	// Commit against the index as it is now.
	m.mu.Lock()
	defer m.mu.Unlock()
	cur, err := m.plan(ctx, req, kind, id, digest)
	if err != nil {
		return nil, err
	}
	cur.res.Uploaded = uploaded
	if !cur.res.Changed() {
		return cur.res, nil // a concurrent request already recorded all of it
	}
	if cur.existing != nil {
		// Another request recorded the instance; keep what it recorded, and
		// add the client only if it is still missing.
		merged := *cur.existing
		if merged.Client == nil {
			merged.Client = inst.Client
		}
		inst = merged
	}
	if cur.res.ClientChanged && inst.Client == nil {
		return nil, fmt.Errorf("%s: the index changed during the request and the CIPD client was not extracted, retry", req.Package)
	}

	p := cur.idx.AddInstance(req.Package, inst)
	switch kind {
	case bindTag:
		p.Tags[req.Version] = digest
	case bindRef:
		p.Refs[req.Version] = digest
	}
	data, err := cur.idx.Marshal()
	if err != nil {
		return nil, fmt.Errorf("new index is invalid: %w", err)
	}

	if cur.oldRaw != nil {
		name := fmt.Sprintf("%s/index-%s.json", snapshotDir, m.now().UTC().Format("20060102T150405.000000000Z"))
		if err := m.Indexes.Put(ctx, name, bytes.NewReader(cur.oldRaw), int64(len(cur.oldRaw))); err != nil {
			return nil, fmt.Errorf("saving the previous index: %w", err)
		}
	}
	if err := m.Indexes.Put(ctx, index.FileName, bytes.NewReader(data), int64(len(data))); err != nil {
		return nil, fmt.Errorf("writing the index: %w", err)
	}
	return cur.res, nil
}

// newHash returns a hash for the algorithm of an instance ID.
func newHash(algo string) (hash.Hash, error) {
	switch algo {
	case index.HashSHA256:
		return sha256.New(), nil
	case index.HashSHA1:
		return sha1.New(), nil
	}
	return nil, fmt.Errorf("unsupported hash algorithm %q", algo)
}

// ensureFile makes sure the instance file is in Files and matches digest,
// which is computed with algo: the algorithm of the instance ID, SHA-256 for
// current packages and SHA-1 for legacy ones. It returns the file size and
// whether a new file was written.
func (m *Mirror) ensureFile(ctx context.Context, pkg, id, algo, digest, rel string) (int64, bool, error) {
	// Two requests may want the same file (a tag and a ref of one instance):
	// the second waits, then finds the file in place and only verifies it.
	defer m.files.Lock(rel)()
	exists, err := m.Files.Exists(ctx, rel)
	if err != nil {
		return 0, false, err
	}
	if exists {
		// A previous run may have stopped before it updated the index. Do not
		// trust the stored file blindly.
		rc, err := m.Files.Get(ctx, rel)
		if err != nil {
			return 0, false, err
		}
		defer rc.Close()
		h, err := newHash(algo)
		if err != nil {
			return 0, false, err
		}
		n, err := io.Copy(h, rc)
		if err != nil {
			return 0, false, err
		}
		if got := hex.EncodeToString(h.Sum(nil)); got != digest {
			return 0, false, fmt.Errorf("stored file %s has digest %s, expected %s: remove it manually", rel, got, digest)
		}
		return n, false, nil
	}

	dir, err := os.MkdirTemp("", "cipd-mirror-*")
	if err != nil {
		return 0, false, err
	}
	defer os.RemoveAll(dir)
	tmp := filepath.Join(dir, "pkg.cipd")
	if err := m.Upstream.Fetch(ctx, pkg, id, tmp); err != nil {
		return 0, false, fmt.Errorf("downloading %s@%s: %w", pkg, id, err)
	}
	f, err := os.Open(tmp)
	if err != nil {
		return 0, false, err
	}
	defer f.Close()
	h, err := newHash(algo)
	if err != nil {
		return 0, false, err
	}
	size, err := io.Copy(h, f)
	if err != nil {
		return 0, false, err
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != digest {
		return 0, false, fmt.Errorf("downloaded file digest %s does not match instance %s", got, digest)
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return 0, false, err
	}
	if err := m.Files.Put(ctx, rel, f, size); err != nil {
		return 0, false, fmt.Errorf("uploading %s: %w", rel, err)
	}
	return size, true, nil
}

// extractClient takes the CIPD client binary out of the package file of inst,
// stores it in Files and returns its description for the index.
func (m *Mirror) extractClient(ctx context.Context, pkg string, inst index.Instance) (*index.Client, error) {
	platform, _ := index.ClientPlatform(pkg)

	rc, err := m.Files.Get(ctx, inst.File)
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", inst.File, err)
	}
	defer rc.Close()
	pkgData, err := io.ReadAll(io.LimitReader(rc, maxClientPackage+1))
	if err != nil {
		return nil, err
	}
	if len(pkgData) > maxClientPackage {
		return nil, fmt.Errorf("%s is larger than %d bytes", inst.File, maxClientPackage)
	}
	zr, err := zip.NewReader(bytes.NewReader(pkgData), int64(len(pkgData)))
	if err != nil {
		return nil, fmt.Errorf("%s is not a package file: %w", inst.File, err)
	}
	var entry *zip.File
	for _, f := range zr.File {
		if f.Name == "cipd" || f.Name == "cipd.exe" {
			if entry != nil {
				return nil, fmt.Errorf("%s: more than one cipd binary", inst.File)
			}
			entry = f
		}
	}
	if entry == nil {
		return nil, fmt.Errorf("%s: no cipd or cipd.exe in the package", inst.File)
	}
	er, err := entry.Open()
	if err != nil {
		return nil, err
	}
	defer er.Close()
	bin, err := io.ReadAll(io.LimitReader(er, maxClientBinary+1))
	if err != nil {
		return nil, err
	}
	if len(bin) > maxClientBinary {
		return nil, fmt.Errorf("the client in %s is larger than %d bytes", inst.File, maxClientBinary)
	}

	sum256 := sha256.Sum256(bin)
	digest := hex.EncodeToString(sum256[:])
	if m.ClientDigests != nil {
		want, ok := m.ClientDigests[platform]
		if !ok {
			return nil, fmt.Errorf("platform %s is not in the client digests file", platform)
		}
		if want != digest {
			return nil, fmt.Errorf("the client for %s has SHA-256 %s, the digests file expects %s; refusing it", platform, digest, want)
		}
	}
	sum1 := sha1.Sum(bin)

	rel := path.Join("clients", platform, digest, entry.Name)
	exists, err := m.Files.Exists(ctx, rel)
	if err != nil {
		return nil, err
	}
	if exists {
		if err := m.verifyStored(ctx, rel, digest); err != nil {
			return nil, err
		}
	} else if err := m.Files.Put(ctx, rel, bytes.NewReader(bin), int64(len(bin))); err != nil {
		return nil, fmt.Errorf("uploading %s: %w", rel, err)
	}
	return &index.Client{
		File:   rel,
		SHA256: digest,
		SHA1:   hex.EncodeToString(sum1[:]),
		Size:   int64(len(bin)),
	}, nil
}

// verifyStored checks that a stored file has the given SHA-256.
func (m *Mirror) verifyStored(ctx context.Context, rel, digest string) error {
	rc, err := m.Files.Get(ctx, rel)
	if err != nil {
		return err
	}
	defer rc.Close()
	h := sha256.New()
	if _, err := io.Copy(h, rc); err != nil {
		return err
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != digest {
		return fmt.Errorf("stored file %s has digest %s, expected %s: remove it manually", rel, got, digest)
	}
	return nil
}

// ParseClientDigests reads depot_tools' cipd_client_version.digests: lines of
// "<platform> <algorithm> <hex digest>", with # comments. Only sha256 is used.
func ParseClientDigests(r io.Reader) (map[string]string, error) {
	digests := make(map[string]string)
	sc := bufio.NewScanner(r)
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		f := strings.Fields(line)
		if len(f) != 3 {
			return nil, fmt.Errorf("line %d: want \"<platform> <algorithm> <digest>\", got %q", n, line)
		}
		if f[1] != "sha256" {
			continue
		}
		digest := strings.ToLower(f[2])
		if len(digest) != 64 {
			return nil, fmt.Errorf("line %d: %q is not a SHA-256 digest", n, f[2])
		}
		digests[f[0]] = digest
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if len(digests) == 0 {
		return nil, errors.New("no sha256 digests found")
	}
	return digests, nil
}
