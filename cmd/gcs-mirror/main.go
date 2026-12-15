// Command gcs-mirror copies objects from Google Cloud Storage into a blob store
// (a Nexus raw repository or a local directory) and records them in the
// manifest that cipd-meta-service answers GCS requests from.
//
// It needs internet access and write access to the stores, so run it only in
// the sync zone, never next to the build runners.
package main

import (
	"bufio"
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"

	"github.com/iMu3ic/cipd-meta-service/internal/gcsmirror"
	"github.com/iMu3ic/cipd-meta-service/internal/nexus"
	"github.com/iMu3ic/cipd-meta-service/internal/storage"
	"github.com/iMu3ic/cipd-meta-service/internal/storage/localfs"
)

func main() { os.Exit(run()) }

func run() int {
	object := flag.String("object", "", "one object: bucket/object or bucket/object#generation")
	list := flag.String("list", "", "file with one \"bucket/object[#generation] [sha256=HEX] [size=N]\" per line, instead of -object")
	apiURL := flag.String("api-url", gcsmirror.DefaultAPIURL, "GCS JSON API endpoint")
	storeDir := flag.String("store-dir", "", "local store directory (alternative to Nexus, for testing)")
	nexusBlobs := flag.String("nexus-blobs-url", "", "Nexus raw repository for blobs (should forbid redeploy)")
	nexusIndex := flag.String("nexus-index-url", "", "Nexus raw repository for gcs-manifest.json (must allow redeploy)")
	dryRun := flag.Bool("dry-run", false, "show what would change without downloading or writing")
	flag.Parse()

	reqs, err := requests(*object, *list)
	if err != nil {
		log.Print(err)
		return 2
	}

	var blobs, indexes storage.Storage
	switch {
	case *storeDir != "" && *nexusBlobs == "" && *nexusIndex == "":
		st := localfs.New(*storeDir)
		blobs, indexes = st, st
	case *storeDir == "" && *nexusBlobs != "" && *nexusIndex != "":
		// Write credentials come from the environment, not from flags, so
		// they do not end up in process lists or shell history.
		user, pass := os.Getenv("NEXUS_USER"), os.Getenv("NEXUS_PASSWORD")
		blobs = nexus.New(*nexusBlobs, user, pass)
		indexes = nexus.New(*nexusIndex, user, pass)
	default:
		log.Print("set either -store-dir, or both -nexus-blobs-url and -nexus-index-url")
		return 2
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	m := &gcsmirror.Mirror{
		Source:  &gcsmirror.HTTPSource{BaseURL: *apiURL},
		Blobs:   blobs,
		Indexes: indexes,
	}
	failed := 0
	for _, req := range reqs {
		req.DryRun = *dryRun
		label := req.Bucket + "/" + req.Name
		if req.Generation != "" {
			label += "#" + req.Generation
		}
		res, err := m.Run(ctx, req)
		if err != nil {
			log.Printf("FAIL %s: %v", label, err)
			failed++
			continue
		}
		log.Printf("ok %s generation=%s new_object=%t uploaded=%t live_changed=%t metadata_changed=%t",
			label, res.Generation, res.NewObject, res.Uploaded, res.LiveChanged, res.MetadataChanged)
	}
	if failed > 0 {
		log.Printf("%d of %d requests failed", failed, len(reqs))
		return 1
	}
	return 0
}

func requests(object, list string) ([]gcsmirror.Request, error) {
	if list == "" {
		if object == "" {
			return nil, fmt.Errorf("set -object or -list")
		}
		req, err := parseLine(object)
		if err != nil {
			return nil, err
		}
		return []gcsmirror.Request{req}, nil
	}
	if object != "" {
		return nil, fmt.Errorf("-list cannot be combined with -object")
	}
	f, err := os.Open(list)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var reqs []gcsmirror.Request
	sc := bufio.NewScanner(f)
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		req, err := parseLine(line)
		if err != nil {
			return nil, fmt.Errorf("%s:%d: %w", list, n, err)
		}
		reqs = append(reqs, req)
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if len(reqs) == 0 {
		return nil, fmt.Errorf("%s: no objects listed", list)
	}
	return reqs, nil
}

// parseLine reads "bucket/object[#generation] [sha256=HEX] [size=N]".
func parseLine(line string) (gcsmirror.Request, error) {
	fields := strings.Fields(line)
	bucket, name, generation, err := gcsmirror.ParseTarget(fields[0])
	if err != nil {
		return gcsmirror.Request{}, err
	}
	req := gcsmirror.Request{Bucket: bucket, Name: name, Generation: generation}
	for _, f := range fields[1:] {
		key, value, _ := strings.Cut(f, "=")
		switch key {
		case "sha256":
			if len(value) != 64 {
				return req, fmt.Errorf("invalid sha256 %q", value)
			}
			req.ExpectSHA256 = value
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
