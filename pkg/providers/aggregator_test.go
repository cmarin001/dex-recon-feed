package providers

import (
	"context"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cmarin001/dex-recon-feed/pkg/scheduler"
)

type transport func(*http.Request) (*http.Response, error)

func (f transport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestFreeOnlyOutboundRegistry(t *testing.T) {
	for _, s := range Registry() {
		u, _ := url.Parse("https://" + s.Host)
		if err := ValidateDestination(s.Provider, s.Plan, u); err != nil {
			t.Fatal(err)
		}
		if s.Plan != "keyless" && s.Plan != "free" {
			t.Fatal(s)
		}
	}
	for _, target := range []string{"https://api.firecrawl.dev", "https://pro-api.coingecko.com", "https://api-pro.dexpaprika.com",
		"https://api.mainnet-beta.solana.com", "https://api.dexscreener.com.example.net"} {
		u, _ := url.Parse(target)
		if ValidateDestination("dexscreener", "keyless", u) == nil {
			t.Fatal(target)
		}
	}
	u, _ := url.Parse("wss://base-mainnet.g.alchemy.com/v2/example-free-key")
	if ValidateAlchemy("base", u) != nil || ValidateAlchemy("ethereum", u) == nil {
		t.Fatal("incorrect Alchemy chain binding")
	}
	t.Log("No authenticated external account was exercised by this offline test")
}

func TestHeaderCacheAndObservationExpiry(t *testing.T) {
	path := filepath.Join(t.TempDir(), "quota")
	if err := scheduler.Initialize(path); err != nil {
		t.Fatal(err)
	}
	l, err := scheduler.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	p, err := NewHTTP("dexscreener", "keyless", "", l)
	if err != nil {
		t.Fatal(err)
	}
	base := "0x" + strings.Repeat("1", 40)
	pool := "0x" + strings.Repeat("2", 40)
	quote := "0x" + strings.Repeat("3", 40)
	calls := 0
	p.client.Transport = transport(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.URL.Path != "/tokens/v1/base/"+base {
			t.Error(r.URL.Path)
		}
		h := make(http.Header)
		h.Set("Cache-Control", "public, max-age=37")
		h.Set("Age", "4")
		return &http.Response{StatusCode: 200, Header: h, Body: io.NopCloser(strings.NewReader(
			`[{"chainId":"base","pairAddress":"` + pool + `","baseToken":{"address":"` + base + `"},"quoteToken":{"address":"` + quote + `"},"priceUsd":"1.002","volume":{"h1":0}}]`))}, nil
	})
	first, err := p.Read(context.Background(), "base", []string{base}, scheduler.Held)
	if err != nil || len(first[base]) != 1 {
		t.Fatal(first, err)
	}
	second, err := p.Read(context.Background(), "base", []string{base}, scheduler.Held)
	entry, _ := p.responses.Get("base/"+base, time.Now())
	if err != nil || calls != 1 || len(second[base]) != 1 || second[base][0] != first[base][0] ||
		first[base][0].Volume1hUSD != "0" || first[base][0].Volume24hUSD != "" ||
		entry.Policy.Until.Sub(first[base][0].Retrieved) != 33*time.Second ||
		first[base][0].Retrieved.Sub(first[base][0].AsOf) != 4*time.Second {
		t.Fatal(second, calls, err)
	}
}
