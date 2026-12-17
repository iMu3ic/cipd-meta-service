package index

import (
	"encoding/base64"
	"encoding/hex"
)

// IsHexDigest reports whether s looks like a hex-encoded SHA-256 digest.
func IsHexDigest(s string) bool { return hexDigestRe.MatchString(s) }

// AlgoOfHex returns the hash algorithm (HashSHA256 or HashSHA1) that a
// lowercase hex digest belongs to, judging by its length.
func AlgoOfHex(s string) (string, bool) {
	switch {
	case hexDigestRe.MatchString(s):
		return HashSHA256, true
	case sha1HexRe.MatchString(s):
		return HashSHA1, true
	}
	return "", false
}

// IsInstanceDigest reports whether s is a hex digest of a supported algorithm:
// SHA-256 (64 characters) or legacy SHA-1 (40 characters).
func IsInstanceDigest(s string) bool {
	_, ok := AlgoOfHex(s)
	return ok
}

// ParseInstanceID decodes a CIPD instance ID into its hash algorithm and hex
// digest. Two forms exist: the 44-character base64 form of a SHA-256 digest
// (what current packages use), and the 40-character hex form of a SHA-1 digest
// (older packages, such as infra/python/wheels/*).
func ParseInstanceID(id string) (algo, hexDigest string, ok bool) {
	if sha1HexRe.MatchString(id) {
		return HashSHA1, id, true
	}
	if len(id) != 44 {
		return "", "", false
	}
	raw, err := base64.URLEncoding.DecodeString(id)
	if err != nil || len(raw) != 33 || raw[32] != 2 {
		return "", "", false
	}
	return HashSHA256, hex.EncodeToString(raw[:32]), true
}

// HexFromInstanceID converts a CIPD instance ID (SHA-256 in base64 form, or
// legacy SHA-1 in hex form) into a hex digest.
func HexFromInstanceID(id string) (string, bool) {
	_, h, ok := ParseInstanceID(id)
	return h, ok
}
