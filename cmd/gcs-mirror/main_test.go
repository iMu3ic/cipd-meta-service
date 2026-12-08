package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseLine(t *testing.T) {
	sha := strings.Repeat("ab", 32)
	req, err := parseLine("bkt/dir/obj#123 sha256=" + sha + " size=42")
	if err != nil {
		t.Fatal(err)
	}
	if req.Bucket != "bkt" || req.Name != "dir/obj" || req.Generation != "123" || req.ExpectSHA256 != sha || req.ExpectSize != 42 {
		t.Fatalf("unexpected request %+v", req)
	}
	if req, err := parseLine("bkt/obj"); err != nil || req.Generation != "" {
		t.Fatalf("got %+v, %v", req, err)
	}
	for _, bad := range []string{"bkt", "bkt/obj sha256=short", "bkt/obj size=0", "bkt/obj size=x", "bkt/obj color=red"} {
		if _, err := parseLine(bad); err == nil {
			t.Errorf("parseLine(%q) succeeded", bad)
		}
	}
}

func TestRequestsFromAList(t *testing.T) {
	file := filepath.Join(t.TempDir(), "list.txt")
	if err := os.WriteFile(file, []byte("# comment\n\nb1/x#1\nb2/y size=3\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	reqs, err := requests("", file)
	if err != nil || len(reqs) != 2 || reqs[1].ExpectSize != 3 {
		t.Fatalf("got %+v, %v", reqs, err)
	}
	if _, err := requests("b/x", file); err == nil {
		t.Error("-object with -list must be refused")
	}
	if _, err := requests("", ""); err == nil {
		t.Error("no input must be refused")
	}
	empty := filepath.Join(t.TempDir(), "empty.txt")
	if err := os.WriteFile(empty, []byte("# nothing\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := requests("", empty); err == nil {
		t.Error("an empty list must be refused")
	}
	if err := os.WriteFile(file, []byte("b1/x\nbroken\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := requests("", file); err == nil || !strings.Contains(err.Error(), ":2:") {
		t.Errorf("got %v, want an error that names line 2", err)
	}
}
