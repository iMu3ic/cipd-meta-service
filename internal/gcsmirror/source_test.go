package gcsmirror

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestHTTPSourceUsesConfiguredProxy(t *testing.T) {
	var gotURL string
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotURL = r.URL.String()
		if !strings.HasPrefix(gotURL, "http://storage.example/") {
			t.Errorf("proxy received URL %q", gotURL)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"name":"object","bucket":"bucket","generation":"123","metageneration":"1","size":"4"}`)
	}))
	defer proxy.Close()

	source := &HTTPSource{
		BaseURL:  "http://storage.example",
		ProxyURL: proxy.URL,
	}
	meta, err := source.Metadata(context.Background(), "bucket", "object", "")
	if err != nil {
		t.Fatal(err)
	}
	if meta.Generation != "123" || meta.Size != 4 {
		t.Fatalf("metadata = %#v", meta)
	}
	if gotURL == "" {
		t.Fatal("request did not pass through configured proxy")
	}
}

func TestHTTPSourceRejectsInvalidProxyURL(t *testing.T) {
	source := &HTTPSource{ProxyURL: "not a URL"}
	if _, err := source.httpClient(); err == nil {
		t.Fatal("expected invalid proxy URL error")
	}
}
