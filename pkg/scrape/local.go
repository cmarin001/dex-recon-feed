// Package scrape supports isolated, optional metadata-only HTML acquisition.
package scrape

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

type Metadata struct {
	Markdown   string    `json:"markdown"`
	URL        string    `json:"source_url"`
	Collected  time.Time `json:"fetched_at"`
	Provenance string    `json:"provenance"`
	Trust      string    `json:"trust"`
}

type Local struct {
	client   *http.Client
	endpoint string
	token    string
	allow    map[string]bool
	slot     chan struct{}
	last     map[string]time.Time
	delay    time.Duration
}

// New requires an externally enforced egress policy. The default Compose
// profile is isolated and offers no egress until such a policy exists.
func New(endpoint string, approved []string, delay time.Duration, egressEnforced bool) (*Local, error) {
	if !egressEnforced || os.Getenv("FIRECRAWL_CLOUD") != "off" || delay < time.Second {
		return nil, errors.New("local_scraping_disabled")
	}
	token := os.Getenv("FIRECRAWL_LOCAL_TOKEN")
	if endpoint == "http://firecrawl:3002" && token == "" {
		return nil, errors.New("scraper_token_required")
	}
	if endpoint != "http://localhost:3002" && endpoint != "http://firecrawl:3002" {
		return nil, errors.New("invalid_firecrawl_endpoint")
	}
	allow := make(map[string]bool)
	for _, host := range approved {
		if host == "" || !strings.Contains(host, ".") ||
			strings.ContainsAny(host, "/:@*?#") || net.ParseIP(host) != nil ||
			strings.HasSuffix(host, "firecrawl.dev") || strings.HasSuffix(host, ".localhost") {
			return nil, errors.New("target_denied")
		}
		allow[host] = true
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	return &Local{endpoint: endpoint, token: token, allow: allow, delay: delay, slot: make(chan struct{}, 1), last: make(map[string]time.Time),
		client: &http.Client{Transport: transport, Timeout: 8 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}}}, nil
}
func (l *Local) Fetch(ctx context.Context, target string) (Metadata, error) {
	u, err := url.Parse(target)
	if err != nil || u.Scheme != "https" || !l.allow[u.Host] || u.User != nil || u.Fragment != "" {
		return Metadata{}, errors.New("target_denied")
	}
	select {
	case l.slot <- struct{}{}:
	default:
		return Metadata{}, errors.New("scrape_busy")
	}
	defer func() { <-l.slot }()
	if time.Since(l.last[u.Host]) < l.delay {
		return Metadata{}, errors.New("scrape_cooldown")
	}
	l.last[u.Host] = time.Now()
	body, err := json.Marshal(map[string]any{"url": u.String(), "formats": []string{"markdown"}})
	if err != nil {
		return Metadata{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, l.endpoint+"/v2/scrape", bytes.NewReader(body))
	if err != nil {
		return Metadata{}, errors.New("scrape_request_invalid")
	}
	req.Header.Set("Content-Type", "application/json")
	if l.token != "" {
		req.Header.Set("Authorization", "Bearer "+l.token)
	}
	resp, err := l.client.Do(req)
	if err != nil {
		return Metadata{}, errors.New("local_scraper_unavailable")
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return Metadata{}, errors.New("scrape_blocked_or_failed")
	}
	var envelope struct {
		Success bool
		Data    struct {
			Markdown string
			Source   string
			Metadata struct {
				SourceURL  string `json:"sourceURL"`
				StatusCode int    `json:"statusCode"`
			}
		}
	}
	decoder := json.NewDecoder(io.LimitReader(resp.Body, 128<<10))
	if decoder.Decode(&envelope) != nil || decoder.Decode(new(any)) != io.EOF || !envelope.Success ||
		strings.TrimSpace(envelope.Data.Markdown) == "" || envelope.Data.Source == "firecrawl-cloud" ||
		envelope.Data.Metadata.StatusCode != 200 || envelope.Data.Metadata.SourceURL != u.String() {
		return Metadata{}, errors.New("scrape_unusable")
	}
	return Metadata{envelope.Data.Markdown, u.String(), time.Now().UTC(), "scraped", "untrusted_html"}, nil
}
