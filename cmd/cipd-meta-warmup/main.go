// Command cipd-meta-warmup mirrors, ahead of time, everything a DEPS file
// needs. It sends the CIPD packages and GCS objects from two lists (made by
// scripts/deps2list.py) to a mirror worker, which downloads them from the
// internet and stores them. It needs the address and the token of the worker,
// and no storage credentials.
package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"sort"
	"syscall"
	"time"

	"github.com/iMu3ic/cipd-meta-service/internal/warmup"
)

func main() {
	log.SetFlags(0)
	workerURL := flag.String("worker-url", "", "base URL of the mirror worker, for example https://worker:8100")
	tokenEnv := flag.String("token-env", "CIPD_MIRROR_WORKER_TOKEN", "environment variable that holds the worker token")
	caFile := flag.String("ca-file", "", "PEM file with the CA of the worker's certificate (system roots if empty)")
	cipdList := flag.String("cipd-list", "", "file with \"<package> <version>\" lines")
	gcsList := flag.String("gcs-list", "", "file with \"bucket/object[#generation] [sha256=HEX] [size=N]\" lines")
	parallel := flag.Int("parallel", 4, "requests in flight at the same time; keep it at most the worker's -max-parallel")
	timeout := flag.Duration("request-timeout", 15*time.Minute, "time limit of one request to the worker")
	retries := flag.Int("retries", 2, "repeat a request after a network error or a 429, 503 or 504 answer")
	dryRun := flag.Bool("dry-run", false, "only report what is not mirrored yet")
	report := flag.String("report", "", "write the results as JSON to this file")
	flag.Parse()

	if *workerURL == "" {
		log.Fatal("set -worker-url")
	}
	token := os.Getenv(*tokenEnv)
	if token == "" {
		log.Fatalf("the worker token is empty: set %s", *tokenEnv)
	}
	if *cipdList == "" && *gcsList == "" {
		log.Fatal("set -cipd-list or -gcs-list")
	}

	var items []warmup.Item
	if *cipdList != "" {
		got, err := readList(*cipdList, warmup.ParseCIPDList)
		if err != nil {
			log.Fatal(err)
		}
		items = append(items, got...)
	}
	if *gcsList != "" {
		got, err := readList(*gcsList, warmup.ParseGCSList)
		if err != nil {
			log.Fatal(err)
		}
		items = append(items, got...)
	}
	if len(items) == 0 {
		log.Fatal("the lists are empty")
	}

	httpClient, err := newHTTPClient(*caFile, *timeout)
	if err != nil {
		log.Fatal(err)
	}
	client := &warmup.Client{URL: *workerURL, Token: token, HTTP: httpClient, Retries: *retries, DryRun: *dryRun}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	total := len(items)
	done := 0
	results := warmup.Run(ctx, client, items, *parallel, func(r warmup.Result) {
		done++
		line := fmt.Sprintf("[%d/%d] %-12s %s", done, total, r.Status, r.Item)
		if r.Error != "" {
			line += ": " + r.Error
		}
		log.Print(line)
	})

	summary := warmup.Summarize(results)
	var statuses []string
	for s := range summary {
		statuses = append(statuses, s)
	}
	sort.Strings(statuses)
	for _, s := range statuses {
		log.Printf("%-12s %d", s, summary[s])
	}
	if *report != "" {
		if err := writeReport(*report, results); err != nil {
			log.Fatal(err)
		}
	}
	if err := warmup.Errors(results); err != nil {
		log.Fatal(err)
	}
	if *dryRun && summary[warmup.StatusWouldMirror] > 0 {
		os.Exit(2) // not failed, but not complete: lets a CI job tell them apart
	}
}

func readList(path string, parse func(io.Reader, string) ([]warmup.Item, error)) ([]warmup.Item, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return parse(f, path)
}

func newHTTPClient(caFile string, timeout time.Duration) (*http.Client, error) {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	if caFile != "" {
		pem, err := os.ReadFile(caFile)
		if err != nil {
			return nil, err
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("%s: no certificates found", caFile)
		}
		tr.TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	}
	return &http.Client{Transport: tr, Timeout: timeout}, nil
}

func writeReport(path string, results []warmup.Result) error {
	data, err := json.MarshalIndent(struct {
		Summary warmup.Summary  `json:"summary"`
		Results []warmup.Result `json:"results"`
	}{warmup.Summarize(results), results}, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(data, '\n'), 0o644)
}
