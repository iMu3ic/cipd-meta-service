package gcsmirror

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// DefaultAPIURL is the public GCS endpoint.
const DefaultAPIURL = "https://storage.googleapis.com"

// HTTPSource reads public objects through the GCS JSON API, anonymously.
type HTTPSource struct {
	// BaseURL is the API endpoint; DefaultAPIURL if empty.
	BaseURL string
	// Client is the HTTP client; a plain one if nil. It should not have an
	// overall timeout: objects can be large.
	Client *http.Client
	// ProxyURL optionally routes only GCS source requests through an HTTP proxy.
	ProxyURL string
}

func (s *HTTPSource) base() string {
	if s.BaseURL == "" {
		return DefaultAPIURL
	}
	return strings.TrimRight(s.BaseURL, "/")
}

func (s *HTTPSource) httpClient() (*http.Client, error) {
	if s.Client != nil {
		return s.Client, nil
	}
	if s.ProxyURL == "" {
		return &http.Client{}, nil
	}
	proxyURL, err := url.ParseRequestURI(s.ProxyURL)
	if err != nil || (proxyURL.Scheme != "http" && proxyURL.Scheme != "https") || proxyURL.Host == "" {
		return nil, fmt.Errorf("invalid GCS upstream proxy URL %q", s.ProxyURL)
	}
	return &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)}}, nil
}

func (s *HTTPSource) get(ctx context.Context, rawURL string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept-Encoding", "identity")
	client, err := s.httpClient()
	if err != nil {
		return nil, err
	}
	return client.Do(req)
}

func objectURL(prefix, base, bucket, name string) string {
	return base + prefix + url.PathEscape(bucket) + "/o/" + url.PathEscape(name)
}

type metadataResponse struct {
	Name           string            `json:"name"`
	Bucket         string            `json:"bucket"`
	Generation     string            `json:"generation"`
	Metageneration string            `json:"metageneration"`
	Size           string            `json:"size"`
	MD5Hash        string            `json:"md5Hash"`
	CRC32C         string            `json:"crc32c"`
	ContentType    string            `json:"contentType"`
	Metadata       map[string]string `json:"metadata"`
}

// Metadata implements Source.
func (s *HTTPSource) Metadata(ctx context.Context, bucket, name, generation string) (*Meta, error) {
	q := url.Values{}
	q.Set("alt", "json")
	q.Set("projection", "noAcl")
	q.Set("fields", "name,bucket,generation,metageneration,size,md5Hash,crc32c,contentType,metadata")
	if generation != "" {
		q.Set("generation", generation)
	}
	resp, err := s.get(ctx, objectURL("/storage/v1/b/", s.base(), bucket, name)+"?"+q.Encode())
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, ErrSourceNotFound
	}
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, fmt.Errorf("%s: %s", resp.Status, strings.TrimSpace(string(msg)))
	}
	var m metadataResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&m); err != nil {
		return nil, fmt.Errorf("decoding metadata: %w", err)
	}
	size, err := strconv.ParseInt(m.Size, 10, 64)
	if err != nil {
		return nil, fmt.Errorf("invalid size %q in the metadata", m.Size)
	}
	return &Meta{
		Bucket:         m.Bucket,
		Name:           m.Name,
		Generation:     m.Generation,
		Metageneration: m.Metageneration,
		Size:           size,
		MD5Hash:        m.MD5Hash,
		CRC32C:         m.CRC32C,
		ContentType:    m.ContentType,
		Metadata:       m.Metadata,
	}, nil
}

// Download implements Source.
func (s *HTTPSource) Download(ctx context.Context, bucket, name, generation string, w io.Writer) error {
	q := url.Values{}
	q.Set("alt", "media")
	q.Set("generation", generation)
	resp, err := s.get(ctx, objectURL("/download/storage/v1/b/", s.base(), bucket, name)+"?"+q.Encode())
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return ErrSourceNotFound
	}
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("%s: %s", resp.Status, strings.TrimSpace(string(msg)))
	}
	_, err = io.Copy(w, resp.Body)
	return err
}

// ParseTarget splits "bucket/object" or "bucket/object#generation".
func ParseTarget(s string) (bucket, name, generation string, err error) {
	bucket, rest, ok := strings.Cut(s, "/")
	if !ok || bucket == "" || rest == "" {
		return "", "", "", fmt.Errorf("want bucket/object[#generation], got %q", s)
	}
	name = rest
	if i := strings.LastIndex(rest, "#"); i >= 0 {
		if _, perr := strconv.ParseUint(rest[i+1:], 10, 64); perr == nil {
			name, generation = rest[:i], rest[i+1:]
		}
	}
	if name == "" {
		return "", "", "", fmt.Errorf("want bucket/object[#generation], got %q", s)
	}
	return bucket, name, generation, nil
}
