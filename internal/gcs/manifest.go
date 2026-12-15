// Package gcs describes Google Cloud Storage objects that were mirrored into a
// blob store: which generations of which objects exist, their hashes, and where
// the bytes are. The service answers GCS API requests from this manifest.
package gcs

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"
)

const (
	// ManifestFileName is the name of the manifest file in a store.
	ManifestFileName = "gcs-manifest.json"

	maxManifestSize = 64 << 20 // 64 MiB
)

var (
	// ErrNotFound means the manifest has no such object.
	ErrNotFound = errors.New("not found")
	// ErrInvalid means a manifest is not valid.
	ErrInvalid = errors.New("invalid manifest")
	// ErrConflict means an object disagrees with what the manifest already has.
	ErrConflict = errors.New("conflict")

	bucketRe     = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{1,220}$`)
	generationRe = regexp.MustCompile(`^[0-9]{1,20}$`)
	sha256Re     = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// Object is one generation of one GCS object.
type Object struct {
	Bucket string `json:"bucket"`
	Name   string `json:"name"`
	// Generation is a decimal number kept as a string, as in the GCS API.
	Generation     string `json:"generation"`
	Metageneration string `json:"metageneration,omitempty"`
	Size           int64  `json:"size"`
	// SHA256 is the hex digest of the content; it names the blob in the store.
	SHA256 string `json:"sha256"`
	// MD5Hash and CRC32C are base64, in the form the GCS API uses. CRC32C is
	// the big-endian CRC-32C (Castagnoli) of the content.
	MD5Hash     string            `json:"md5_hash"`
	CRC32C      string            `json:"crc32c"`
	ContentType string            `json:"content_type,omitempty"`
	Metadata    map[string]string `json:"metadata,omitempty"`
	// File is the path of the blob relative to the blob store root.
	File string `json:"file"`
}

// BlobPath is where the content with the given SHA-256 is stored.
func BlobPath(sha256Hex string) string {
	return path.Join("cas", sha256Hex[:2], sha256Hex)
}

// ETag is a stable opaque tag of the object.
func (o *Object) ETag() string {
	return base64.RawURLEncoding.EncodeToString([]byte(o.Generation + "-" + o.SHA256[:16]))
}

// Manifest lists mirrored objects.
type Manifest struct {
	Objects []Object `json:"objects"`
	// Live maps "bucket/name" to the generation that is served when a client
	// does not ask for a particular one.
	Live map[string]string `json:"live"`

	byKey map[string]*Object
}

func objectKey(bucket, name, generation string) string {
	return bucket + "/" + name + "#" + generation
}

func liveKey(bucket, name string) string { return bucket + "/" + name }

// Parse reads and validates a manifest.
func Parse(r io.Reader) (*Manifest, error) {
	data, err := io.ReadAll(io.LimitReader(r, maxManifestSize+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxManifestSize {
		return nil, fmt.Errorf("%w: larger than %d bytes", ErrInvalid, maxManifestSize)
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var m Manifest
	if err := dec.Decode(&m); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	if dec.More() {
		return nil, fmt.Errorf("%w: trailing data", ErrInvalid)
	}
	if err := m.Validate(); err != nil {
		return nil, err
	}
	return &m, nil
}

// Load reads a manifest from a file. A missing file is reported as an error
// that satisfies errors.Is(err, os.ErrNotExist).
func Load(file string) (*Manifest, error) {
	f, err := os.Open(file)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return Parse(f)
}

// Validate checks the manifest and builds its lookup table.
func (m *Manifest) Validate() error {
	byKey := make(map[string]*Object, len(m.Objects))
	for i := range m.Objects {
		o := &m.Objects[i]
		if err := o.validate(); err != nil {
			return err
		}
		k := objectKey(o.Bucket, o.Name, o.Generation)
		if byKey[k] != nil {
			return fmt.Errorf("%w: duplicate object %s", ErrInvalid, k)
		}
		byKey[k] = o
	}
	for k, generation := range m.Live {
		bucket, name, ok := strings.Cut(k, "/")
		if !ok || byKey[objectKey(bucket, name, generation)] == nil {
			return fmt.Errorf("%w: live entry %s=%s names no object", ErrInvalid, k, generation)
		}
	}
	m.byKey = byKey
	return nil
}

func (o *Object) validate() error {
	bad := func(format string, args ...any) error {
		return fmt.Errorf("%w: object %s/%s: %s", ErrInvalid, o.Bucket, o.Name, fmt.Sprintf(format, args...))
	}
	switch {
	case !bucketRe.MatchString(o.Bucket):
		return bad("invalid bucket name")
	case o.Name == "" || len(o.Name) > 1024 || !utf8.ValidString(o.Name) || hasControl(o.Name):
		return bad("invalid object name")
	case !generationRe.MatchString(o.Generation):
		return bad("invalid generation %q", o.Generation)
	case o.Metageneration != "" && !generationRe.MatchString(o.Metageneration):
		return bad("invalid metageneration %q", o.Metageneration)
	case o.Size < 0:
		return bad("negative size")
	case !sha256Re.MatchString(o.SHA256):
		return bad("invalid sha256")
	case !validBase64Len(o.MD5Hash, 16):
		return bad("invalid md5_hash")
	case !validBase64Len(o.CRC32C, 4):
		return bad("invalid crc32c")
	case len(o.ContentType) > 256 || hasControl(o.ContentType):
		return bad("invalid content_type")
	case !strings.HasPrefix(o.File, "cas/") || !filepath.IsLocal(o.File) || strings.ContainsRune(o.File, '\\'):
		return bad("unsafe blob path %q", o.File)
	}
	for k, v := range o.Metadata {
		if k == "" || len(k) > 128 || len(v) > 1024 || hasControl(k) || hasControl(v) || strings.ContainsAny(k, ":() ") {
			return bad("invalid metadata entry %q", k)
		}
	}
	return nil
}

func hasControl(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}

func validBase64Len(s string, n int) bool {
	b, err := base64.StdEncoding.DecodeString(s)
	return err == nil && len(b) == n
}

// Find returns an object. An empty generation means the live one.
func (m *Manifest) Find(bucket, name, generation string) (*Object, error) {
	if generation == "" {
		generation = m.Live[liveKey(bucket, name)]
		if generation == "" {
			return nil, fmt.Errorf("%w: %s/%s", ErrNotFound, bucket, name)
		}
	}
	o := m.byKey[objectKey(bucket, name, generation)]
	if o == nil {
		return nil, fmt.Errorf("%w: %s/%s generation %s", ErrNotFound, bucket, name, generation)
	}
	return o, nil
}

// LiveGeneration returns the generation served for an object when a client does
// not ask for one, or "" if there is none.
func (m *Manifest) LiveGeneration(bucket, name string) string {
	return m.Live[liveKey(bucket, name)]
}

// HasBucket reports whether any object of the bucket is mirrored.
func (m *Manifest) HasBucket(bucket string) bool {
	for i := range m.Objects {
		if m.Objects[i].Bucket == bucket {
			return true
		}
	}
	return false
}

// List returns the live objects of a bucket whose names start with prefix,
// sorted by name.
func (m *Manifest) List(bucket, prefix string) []*Object {
	var out []*Object
	for i := range m.Objects {
		o := &m.Objects[i]
		if o.Bucket == bucket && strings.HasPrefix(o.Name, prefix) && m.Live[liveKey(o.Bucket, o.Name)] == o.Generation {
			out = append(out, o)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// Add records an object. Adding the same object again is a no-op. A generation
// that is already there with other content is an error: GCS generations do not
// change. If live is true, or the object has no live generation yet, the new
// object becomes the live one.
func (m *Manifest) Add(o Object, live bool) error {
	if err := o.validate(); err != nil {
		return err
	}
	if m.byKey == nil {
		m.byKey = make(map[string]*Object)
	}
	if old := m.byKey[objectKey(o.Bucket, o.Name, o.Generation)]; old != nil {
		if old.SHA256 != o.SHA256 || old.Size != o.Size {
			return fmt.Errorf("%w: %s/%s generation %s is already mirrored with other content", ErrConflict, o.Bucket, o.Name, o.Generation)
		}
	} else {
		m.Objects = append(m.Objects, o)
		// The slice may have moved: rebuild the pointers.
		m.byKey = make(map[string]*Object, len(m.Objects))
		for i := range m.Objects {
			x := &m.Objects[i]
			m.byKey[objectKey(x.Bucket, x.Name, x.Generation)] = x
		}
	}
	if m.Live == nil {
		m.Live = make(map[string]string)
	}
	if k := liveKey(o.Bucket, o.Name); live || m.Live[k] == "" {
		m.Live[k] = o.Generation
	}
	return nil
}

// Marshal validates the manifest and returns its JSON form, with objects in a
// stable order.
func (m *Manifest) Marshal() ([]byte, error) {
	sort.Slice(m.Objects, func(i, j int) bool {
		a, b := &m.Objects[i], &m.Objects[j]
		if a.Bucket != b.Bucket {
			return a.Bucket < b.Bucket
		}
		if a.Name != b.Name {
			return a.Name < b.Name
		}
		if len(a.Generation) != len(b.Generation) {
			return len(a.Generation) < len(b.Generation)
		}
		return a.Generation < b.Generation
	})
	if m.Objects == nil {
		m.Objects = []Object{}
	}
	if m.Live == nil {
		m.Live = map[string]string{}
	}
	if err := m.Validate(); err != nil {
		return nil, err
	}
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(data, '\n'), nil
}

// Hashes computes the identifiers of a content: SHA-256 (hex), MD5 and CRC-32C
// (base64, as the GCS API writes them).
func Hashes(content []byte) (sha256Hex, md5B64, crc32cB64 string) {
	s := sha256.Sum256(content)
	h := NewHasher()
	h.Write(content)
	return hex.EncodeToString(s[:]), h.MD5(), h.CRC32C()
}
