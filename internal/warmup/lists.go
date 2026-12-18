// Package warmup mirrors everything a DEPS file needs ahead of time, by
// sending the requests to a mirror worker.
package warmup

import (
	"bufio"
	"encoding/hex"
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/iMu3ic/cipd-meta-service/internal/mirrorapi"
)

// Kinds of items.
const (
	KindCIPD = "cipd"
	KindGCS  = "gcs"
)

// Item is one thing to mirror: a CIPD package version or a GCS object.
type Item struct {
	Kind string
	CIPD mirrorapi.Request
	GCS  mirrorapi.GCSRequest
	// Optional marks a package whose name came from expanding ${{platform}}.
	// For some platforms such a package does not exist, and that is reported
	// as unavailable, not as a failure.
	Optional bool
}

// Label names the item in reports.
func (it Item) Label() string {
	if it.Kind == KindGCS {
		s := it.GCS.Bucket + "/" + it.GCS.Name
		if it.GCS.Generation != "" {
			s += "#" + it.GCS.Generation
		}
		return s
	}
	return it.CIPD.Package + "@" + it.CIPD.Version
}

// ParseCIPDList reads "<package> <version> [optional]" lines. Blank lines and
// lines that start with # are skipped. A line that appears twice is kept once,
// and it is optional only if every copy is.
func ParseCIPDList(r io.Reader, name string) ([]Item, error) {
	var items []Item
	seen := map[string]int{}
	sc := bufio.NewScanner(r)
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		optional := false
		if len(fields) == 3 && fields[2] == "optional" {
			optional = true
			fields = fields[:2]
		}
		if len(fields) != 2 {
			return nil, fmt.Errorf("%s:%d: want \"<package> <version> [optional]\", got %q", name, n, line)
		}
		it := Item{Kind: KindCIPD, CIPD: mirrorapi.Request{Package: fields[0], Version: fields[1]}, Optional: optional}
		k := it.Label()
		if i, dup := seen[k]; dup {
			if !optional {
				items[i].Optional = false
			}
			continue
		}
		seen[k] = len(items)
		items = append(items, it)
	}
	return items, sc.Err()
}

// ParseGCSList reads "bucket/object[#generation] [sha256=HEX] [size=N]" lines,
// the format of gcs-mirror -list. Blank lines and lines that start with # are
// skipped, and so are duplicates.
func ParseGCSList(r io.Reader, name string) ([]Item, error) {
	var items []Item
	seen := map[string]bool{}
	sc := bufio.NewScanner(r)
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		req, err := parseGCSLine(line)
		if err != nil {
			return nil, fmt.Errorf("%s:%d: %w", name, n, err)
		}
		it := Item{Kind: KindGCS, GCS: req}
		if k := it.Label() + "|" + req.ExpectSHA256; !seen[k] {
			seen[k] = true
			items = append(items, it)
		}
	}
	return items, sc.Err()
}

func parseGCSLine(line string) (mirrorapi.GCSRequest, error) {
	fields := strings.Fields(line)
	target := fields[0]
	generation := ""
	if i := strings.LastIndex(target, "#"); i >= 0 {
		if _, err := strconv.ParseUint(target[i+1:], 10, 64); err == nil {
			generation = target[i+1:]
			target = target[:i]
		}
	}
	bucket, object, ok := strings.Cut(target, "/")
	if !ok || bucket == "" || object == "" {
		return mirrorapi.GCSRequest{}, fmt.Errorf("want \"bucket/object[#generation] [sha256=HEX] [size=N]\", got %q", line)
	}
	req := mirrorapi.GCSRequest{Bucket: bucket, Name: object, Generation: generation}
	for _, f := range fields[1:] {
		key, value, _ := strings.Cut(f, "=")
		switch key {
		case "sha256":
			if b, err := hex.DecodeString(value); err != nil || len(b) != 32 {
				return req, fmt.Errorf("invalid sha256 %q", value)
			}
			req.ExpectSHA256 = strings.ToLower(value)
		case "size":
			size, err := strconv.ParseInt(value, 10, 64)
			if err != nil || size <= 0 {
				return req, fmt.Errorf("invalid size %q", value)
			}
			req.ExpectSize = size
		default:
			return req, fmt.Errorf("unknown option %q", f)
		}
	}
	return req, nil
}
