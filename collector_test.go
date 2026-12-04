package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const pool = "E6RbuozUjZshXH3sRKgCaoXPzfc7EMFiyu4HRxf6ERrH"
const base = "So11111111111111111111111111111111111111112"
const quote = "EPjFWdd5AufqSSqeM2qN1xzybapC8G4wEGGkZwyTDt1v"

func sharedFixture(t *testing.T) observation {
	t.Helper()
	raw, err := os.ReadFile("contract/v1/fixtures/observation.json")
	if err != nil {
		t.Fatal(err)
	}
	var row observation
	if err := json.Unmarshal(raw, &row); err != nil {
		t.Fatal(err)
	}
	return row
}

func TestObservation(t *testing.T) {
	row := sharedFixture(t)
	if row.Price != "2.00000000000000000001" || row.validate(row.Collected, time.Minute) != nil {
		t.Fatal(row)
	}
	for _, tc := range []struct {
		name, code string
		change     func(*observation)
	}{
		{"case mismatch", "identity_mismatch", func(o *observation) { o.Tracked = strings.ToLower(o.Base) }},
		{"wrong side", "identity_mismatch", func(o *observation) { o.Side = "quote" }},
		{"unknown volume", "invalid_payload", func(o *observation) { o.Volume = "" }},
		{"zero volume and liquidity", "", func(o *observation) { o.Volume, o.Liquidity = "0", "0" }},
		{"zero price", "invalid_payload", func(o *observation) { o.Price = "0e30" }},
		{"missing creation time", "invalid_payload", func(o *observation) { o.Created = time.Time{} }},
		{"future creation time", "invalid_time", func(o *observation) { o.Created = o.Collected.Add(time.Second) }},
		{"future collection time", "invalid_time", func(o *observation) { o.Collected = o.Collected.Add(time.Second) }},
		{"stale observation", "stale", func(o *observation) { at := o.Created; o.ProviderObserved = &at }},
		{"future provider time", "invalid_time", func(o *observation) { at := o.Collected.Add(time.Second); o.ProviderObserved = &at }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			copy := row
			tc.change(&copy)
			err := copy.validate(row.Collected, time.Minute)
			if tc.code == "" && err == nil {
				return
			}
			if err == nil || reason(err) != tc.code {
				t.Fatalf("want %q, got %v", tc.code, err)
			}
		})
	}
	if err := row.validate(row.Collected.Add(2*time.Minute), time.Minute); reason(err) != "stale" {
		t.Fatal(err)
	}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func response(code int, body string) *http.Response {
	return &http.Response{StatusCode: code, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}
}

func testUpstream(id, host string, handler roundTrip) *upstream {
	u := makeUpstream(id, host, "", "", 20, 200)
	u.client.Transport = handler
	return u
}

func TestProviderFallbackAndCooldown(t *testing.T) {
	var primaryCalls, fallbackCalls int
	primary := coingecko{testUpstream("coingecko_demo", "api.coingecko.com", func(req *http.Request) (*http.Response, error) {
		primaryCalls++
		if req.URL.Path != "/api/v3/onchain/networks/solana/pools/"+pool {
			t.Error(req.URL.Path)
		}
		r := response(429, "")
		r.Header.Set("Retry-After", "90")
		return r, nil
	})}
	fallback := dexScreener{testUpstream("dexscreener", "api.dexscreener.com", func(req *http.Request) (*http.Response, error) {
		fallbackCalls++
		if req.URL.Path != "/latest/dex/pairs/solana/"+pool {
			t.Error(req.URL.Path)
		}
		payload, _ := json.Marshal(map[string]any{"pairs": []any{map[string]any{
			"chainId": "solana", "pairAddress": pool,
			"baseToken": map[string]string{"address": base}, "quoteToken": map[string]string{"address": quote},
			"priceUsd": "2.00000000000000000001", "volume": map[string]any{"h1": 0},
			"liquidity":     map[string]any{"usd": json.Number("12345678.000000000001")},
			"pairCreatedAt": time.Now().Add(-time.Minute).UnixMilli(),
		}}})
		return response(200, string(payload)), nil
	})}
	c := newCollector(t.Context(), []provider{primary, fallback}, time.Minute, 2)
	first, err := c.resolve(t.Context(), pool, base, "base")
	if err != nil || first.Volume != "0" || first.Liquidity != "12345678.000000000001" ||
		first.Price != "2.00000000000000000001" || first.Provider != "dexscreener" {
		t.Fatalf("row=%+v err=%v", first, err)
	}
	second, err := c.resolve(t.Context(), pool, base, "base")
	if err != nil || !first.Collected.Equal(second.Collected) || primaryCalls != 1 || fallbackCalls != 1 {
		t.Fatalf("primary=%d fallback=%d err=%v", primaryCalls, fallbackCalls, err)
	}
	_, err = c.resolve(t.Context(), pool, quote, "base")
	f, ok := err.(*failure)
	if !ok || f.Code != "no_usable_source" || len(f.Causes) != 2 ||
		f.Causes[0].Code != "rate_limited" || f.Causes[1].Code != "identity_mismatch" {
		t.Fatalf("fallback exhaustion: %+v", f)
	}
	now := time.Now().UTC().Truncate(time.Second)
	date := now.Add(2 * time.Minute)
	if got := retryUntil(date.Format(http.TimeFormat), now); !got.Equal(date) {
		t.Fatal(got)
	}
}

type testProvider struct {
	id    string
	calls atomic.Int32
	run   func(context.Context, string) (poolReading, error)
}

func (p *testProvider) name() string { return p.id }
func (p *testProvider) pool(ctx context.Context, id string) (poolReading, error) {
	p.calls.Add(1)
	return p.run(ctx, id)
}

func TestCoalescingCancellationCacheAndReadiness(t *testing.T) {
	row := sharedFixture(t)
	row.Collected = time.Now().UTC()
	row.Created = row.Collected.Add(-time.Minute)
	started, unblock := make(chan struct{}), make(chan struct{})
	p := &testProvider{id: row.Provider, run: func(ctx context.Context, pool string) (poolReading, error) {
		close(started)
		select {
		case <-unblock:
			return poolReading{observation: row, quotePrice: "1"}, nil
		case <-ctx.Done():
			return poolReading{}, ctx.Err()
		}
	}}
	c := newCollector(t.Context(), []provider{p}, time.Minute, 1)
	s := routes(c)
	check := func(path string, status int) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		if rec.Code != status {
			t.Errorf("%s: status=%d body=%s", path, rec.Code, rec.Body)
		}
		return rec
	}
	check("/healthz", 200)
	check("/readyz", 503)
	check("/v1/pools/base/"+pool, 400)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cancelled := make(chan error, 1)
	go func() { _, err := c.resolve(ctx, pool, base, "base"); cancelled <- err }()
	<-started
	cancel()
	if reason(<-cancelled) != "deadline" {
		t.Fatal("cancel did not release waiter")
	}
	var waiting sync.WaitGroup
	for range 10 {
		waiting.Add(1)
		go func() {
			defer waiting.Done()
			got, err := c.resolve(t.Context(), pool, quote, "quote")
			if err != nil || !got.Collected.Equal(row.Collected) || got.Price != "1" {
				t.Errorf("row=%+v err=%v", got, err)
			}
		}()
	}
	close(unblock)
	waiting.Wait()
	if p.calls.Load() != 1 {
		t.Fatalf("provider calls: %d", p.calls.Load())
	}
	check("/v1/pools/solana/"+pool, 200)
	check("/readyz", 200)
	if c.ready(row.Collected.Add(61 * time.Second)) {
		t.Fatal("expired snapshot reports ready")
	}
}

func TestCaptureReplayPreservesTimeAndBounds(t *testing.T) {
	row := sharedFixture(t)
	data, err := json.Marshal(row)
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.CreateTemp(t.TempDir(), "capture")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	cap := &capture{file: f, remaining: int64(len(data) + 1)}
	cap.write(row)
	cap.write(row)
	if _, err := f.Seek(0, 0); err != nil {
		t.Fatal(err)
	}
	rows, err := readReplay(f, int64(len(data)+1), 1)
	if err != nil || len(rows) != 1 || !rows[pool+":base"].Collected.Equal(row.Collected) {
		t.Fatalf("rows=%v error=%v", rows, err)
	}
	c := newCollector(t.Context(), nil, time.Second, 1)
	c.replay = rows
	got, err := c.resolve(t.Context(), pool, base, "base")
	if reason(err) != "stale" || !got.Collected.Equal(row.Collected) {
		t.Fatalf("replay must not refresh the captured timestamp: %+v %v", got, err)
	}
}

func TestCoinGeckoDiscoveryAndExactContract(t *testing.T) {
	created := time.Now().UTC().Add(-15 * time.Minute).Format(time.RFC3339)
	row := `{"id":"solana_` + pool + `","type":"pool","attributes":{"address":"` + pool +
		`","base_token_price_usd":"2","quote_token_price_usd":"0.99999","pool_created_at":"` + created +
		`","reserve_in_usd":"42.00000000000000000001","volume_usd":{"h1":"0"}},"relationships":{"base_token":{"data":{"id":"solana_` +
		base + `","type":"token"}},"quote_token":{"data":{"id":"solana_` + quote + `","type":"token"}}}}`
	u := testUpstream("coingecko_demo", "api.coingecko.com", func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/api/v3/onchain/networks/solana/new_pools":
			return response(200, `{"data":[null,`+row+`]}`), nil
		case "/api/v3/onchain/networks/solana/pools/" + pool:
			return response(200, `{"data":`+row+`}`), nil
		case "/api/v3/onchain/networks/solana/pools/" + strings.ToLower(pool):
			return response(200, `{"data":`+row+`}`), nil
		default:
			t.Error(req.URL.Path)
			return response(404, ""), nil
		}
	})
	cg := coingecko{u}
	discovered, err := cg.newPools(t.Context())
	if err != nil || len(discovered) != 1 {
		t.Fatalf("new pools error=%v count=%d", err, len(discovered))
	}
	exact, err := cg.pool(t.Context(), pool)
	if err != nil {
		t.Fatal(err)
	}
	for _, reading := range []poolReading{discovered[0], exact} {
		o, err := reading.forTarget(quote, "quote", time.Now(), time.Minute)
		if err != nil || o.Price != "0.99999" || o.Volume != "0" || o.Liquidity != "42.00000000000000000001" ||
			o.ProviderObserved != nil || o.Freshness != "retrieval_only" {
			t.Fatalf("row=%+v err=%v", o, err)
		}
	}
	if _, err := cg.pool(t.Context(), strings.ToLower(pool)); reason(err) != "identity_mismatch" {
		t.Fatal(err)
	}
}

func TestProviderBudgets(t *testing.T) {
	u := upstream{perMinute: 1, perDay: 2}
	at := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
	if err := u.reserve(at); err != nil {
		t.Fatal(err)
	}
	if err := u.reserve(at.Add(time.Second)); reason(err) != "budget_exhausted" {
		t.Fatal(err)
	}
	if err := u.reserve(at.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := u.reserve(at.Add(time.Hour)); reason(err) != "budget_exhausted" {
		t.Fatal(err)
	}
	if err := u.reserve(at.Add(24 * time.Hour)); err != nil {
		t.Fatal(err)
	}
}
