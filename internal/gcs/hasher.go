package gcs

import (
	"crypto/md5"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"hash"
	"hash/crc32"
)

var castagnoli = crc32.MakeTable(crc32.Castagnoli)

// Hasher computes SHA-256, MD5 and CRC-32C of what is written to it, and counts
// the bytes.
type Hasher struct {
	sha  hash.Hash
	md5  hash.Hash
	crc  hash.Hash32
	size int64
}

// NewHasher returns an empty Hasher.
func NewHasher() *Hasher {
	return &Hasher{sha: sha256.New(), md5: md5.New(), crc: crc32.New(castagnoli)}
}

func (h *Hasher) Write(p []byte) (int, error) {
	h.sha.Write(p)
	h.md5.Write(p)
	h.crc.Write(p)
	h.size += int64(len(p))
	return len(p), nil
}

// Size is the number of bytes written.
func (h *Hasher) Size() int64 { return h.size }

// SHA256 is the hex digest.
func (h *Hasher) SHA256() string { return hex.EncodeToString(h.sha.Sum(nil)) }

// MD5 is the base64 digest, as in the GCS md5Hash field.
func (h *Hasher) MD5() string { return base64.StdEncoding.EncodeToString(h.md5.Sum(nil)) }

// CRC32C is the base64 of the big-endian CRC-32C, as in the GCS crc32c field.
func (h *Hasher) CRC32C() string {
	var b [4]byte
	binary.BigEndian.PutUint32(b[:], h.crc.Sum32())
	return base64.StdEncoding.EncodeToString(b[:])
}
