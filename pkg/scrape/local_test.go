package scrape

import (
	"context"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"
)

type spy func(*http.Request) (*http.Response, error)

func (f spy) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestFirecrawlNoCloudEgress(t *testing.T) {
	t.Setenv("FIRECRAWL_CLOUD", "auto")
	if _, err := New("http://localhost:3002", []string{"example.com"}, time.Second, true); err == nil {
		t.Fatal("auto permitted")
	}
	t.Setenv("FIRECRAWL_CLOUD", "off")
	if _, err := New("http://localhost:3002", []string{"example.com"}, time.Second, false); err == nil {
		t.Fatal("missing policy permitted")
	}
	c, err := New("http://localhost:3002", []string{"example.com"}, time.Second, true)
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	c.client.Transport = spy(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.URL.Host != "localhost:3002" || r.URL.Path != "/v2/scrape" {
			t.Fatal(r.URL)
		}
		return nil, context.DeadlineExceeded
	})
	_, _ = c.Fetch(context.Background(), "https://api.firecrawl.dev")
	_, _ = c.Fetch(context.Background(), "https://127.0.0.1")
	if _, err = c.Fetch(context.Background(), "https://example.com/a"); err == nil || calls != 1 {
		t.Fatal(calls, err)
	}
	compose, err := os.ReadFile("../../compose.production.yml")
	if err != nil {
		t.Fatal(err)
	}
	s := string(compose)
	if !strings.Contains(s, `FIRECRAWL_CLOUD: "off"`) ||
		!strings.Contains(s, "networks: [scrape_private]") || !strings.Contains(s, "scrape_private:\n    internal: true") {
		t.Fatal("configured sidecar egress boundary changed")
	}
}
