package index

import (
	"strings"
	"testing"
)

func TestHexFromInstanceID(t *testing.T) {
	const (
		id  = "8NKSPFuh_JFg9QueS8wP8tCQsQ7byycxivMZTa_vyAsC"
		hex = "f0d2923c5ba1fc9160f50b9e4bcc0ff2d090b10edbcb27318af3194dafefc80b"
	)
	got, ok := HexFromInstanceID(id)
	if !ok || got != hex {
		t.Fatalf("got (%q, %v), want (%q, true)", got, ok, hex)
	}
	for _, bad := range []string{"", "latest", "version:1.0", id[:43], id[:43] + "A"} {
		if _, ok := HexFromInstanceID(bad); ok {
			t.Errorf("HexFromInstanceID(%q) unexpectedly succeeded", bad)
		}
	}
}

func TestParseInstanceIDSHA1(t *testing.T) {
	const sha1ID = "e00dc04ad5029579cffc146324c365377f8bcd1d" // infra/python/wheels/six-py2_py3 version:1.10.0
	algo, h, ok := ParseInstanceID(sha1ID)
	if !ok || algo != HashSHA1 || h != sha1ID {
		t.Fatalf("got (%q, %q, %v), want (%q, %q, true)", algo, h, ok, HashSHA1, sha1ID)
	}
	algo, h, ok = ParseInstanceID("8NKSPFuh_JFg9QueS8wP8tCQsQ7byycxivMZTa_vyAsC")
	if !ok || algo != HashSHA256 || h != "f0d2923c5ba1fc9160f50b9e4bcc0ff2d090b10edbcb27318af3194dafefc80b" {
		t.Fatalf("SHA-256 form: got (%q, %q, %v)", algo, h, ok)
	}
	if got, ok := HexFromInstanceID(sha1ID); !ok || got != sha1ID {
		t.Fatalf("HexFromInstanceID(sha1) = (%q, %v)", got, ok)
	}
	// too short, too long, upper case, not hex
	for _, bad := range []string{sha1ID[:39], sha1ID + "0", strings.ToUpper(sha1ID), strings.Repeat("g", 40)} {
		if _, _, ok := ParseInstanceID(bad); ok {
			t.Errorf("ParseInstanceID(%q) unexpectedly succeeded", bad)
		}
	}
}

func TestAlgoOfHex(t *testing.T) {
	for in, want := range map[string]string{
		strings.Repeat("a", 64): HashSHA256,
		strings.Repeat("a", 40): HashSHA1,
	} {
		if got, ok := AlgoOfHex(in); !ok || got != want {
			t.Errorf("AlgoOfHex(%d chars) = (%q, %v), want %q", len(in), got, ok, want)
		}
	}
	for _, bad := range []string{"", strings.Repeat("a", 39), strings.Repeat("a", 41), strings.Repeat("a", 63), strings.Repeat("A", 40)} {
		if _, ok := AlgoOfHex(bad); ok {
			t.Errorf("AlgoOfHex(%q) unexpectedly succeeded", bad)
		}
	}
}
