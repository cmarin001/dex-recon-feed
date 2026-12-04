package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

type provider interface {
	name() string
	pool(context.Context, string) (poolReading, error)
}

type discoveryProvider interface {
	newPools(context.Context) ([]poolReading, error)
}

const maxBody = 1 << 20

type upstream struct {
	id, host, authHeader, key string
	perMinute, perDay         int
	client                    *http.Client
	slots                     chan struct{}
	mu                        sync.Mutex
	cooldown                  time.Time
	recent                    []time.Time
	day                       string
	daily                     int
}

func (u *upstream) name() string { return u.id }

func (u *upstream) reserve(now time.Time) error {
	u.mu.Lock()
	defer u.mu.Unlock()
	if now.Before(u.cooldown) {
		return failed("rate_limited")
	}
	if day := now.UTC().Format("2006-01-02"); day != u.day {
		u.day, u.daily = day, 0
	}
	keep := 0
	for keep < len(u.recent) && now.Sub(u.recent[keep]) >= time.Minute {
		keep++
	}
	u.recent = u.recent[keep:]
	if len(u.recent) >= u.perMinute || u.daily >= u.perDay {
		return failed("budget_exhausted")
	}
	u.recent = append(u.recent, now)
	u.daily++
	return nil
}

func retryUntil(value string, now time.Time) time.Time {
	if seconds, err := strconv.ParseInt(value, 10, 64); err == nil && seconds >= 0 {
		if seconds > int64((1<<63-1)/time.Second) {
			return time.Unix(1<<62, 0)
		}
		return now.Add(max(time.Second, time.Duration(seconds)*time.Second))
	}
	if date, err := http.ParseTime(value); err == nil && date.After(now) {
		return date
	}
	return now.Add(time.Minute)
}

func (u *upstream) get(ctx context.Context, path string, out any) (time.Time, error) {
	select {
	case u.slots <- struct{}{}:
		defer func() { <-u.slots }()
	case <-ctx.Done():
		return time.Time{}, failed("deadline")
	}
	// No retries within a read. A later scheduled poll may retry within its own budget.
	if err := u.reserve(time.Now()); err != nil {
		return time.Time{}, err
	}
	start := time.Now()
	req, err := http.NewRequestWithContext(ctx, "GET", "https://"+u.host+path, nil)
	if err != nil {
		return time.Time{}, failed("invalid_request")
	}
	req.Header.Set("Accept", "application/json")
	if u.key != "" {
		req.Header.Set(u.authHeader, u.key)
	}
	resp, err := u.client.Do(req)
	if err != nil {
		slog.Info("upstream_request", "provider", u.id, "latency_ms", time.Since(start).Milliseconds(), "code", "transport_error")
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
			return time.Time{}, failed("deadline")
		}
		return time.Time{}, failed("provider_unavailable")
	}
	defer resp.Body.Close()
	defer func() {
		slog.Info("upstream_request", "provider", u.id, "status", resp.StatusCode, "latency_ms", time.Since(start).Milliseconds())
	}()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusTooManyRequests:
		u.mu.Lock()
		until := retryUntil(resp.Header.Get("Retry-After"), time.Now())
		if until.After(u.cooldown) {
			u.cooldown = until
		}
		u.mu.Unlock()
		return time.Time{}, failed("rate_limited")
	case http.StatusNotFound:
		return time.Time{}, failed("not_found")
	case http.StatusUnauthorized, http.StatusForbidden:
		return time.Time{}, failed("access_denied")
	default:
		return time.Time{}, failed("provider_unavailable")
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil || len(body) > maxBody || json.Unmarshal(body, out) != nil {
		if ctx.Err() != nil {
			return time.Time{}, failed("deadline")
		}
		return time.Time{}, failed("invalid_payload")
	}
	return time.Now().UTC(), nil
}

type coingecko struct{ *upstream }

type cgPool struct {
	ID   string `json:"id"`
	Type string `json:"type"`
	Attr struct {
		Address    string                     `json:"address"`
		BasePrice  json.RawMessage            `json:"base_token_price_usd"`
		QuotePrice json.RawMessage            `json:"quote_token_price_usd"`
		Liquidity  json.RawMessage            `json:"reserve_in_usd"`
		Volume     map[string]json.RawMessage `json:"volume_usd"`
		Created    time.Time                  `json:"pool_created_at"`
	} `json:"attributes"`
	Relationships map[string]struct {
		Data struct {
			ID   string `json:"id"`
			Type string `json:"type"`
		} `json:"data"`
	} `json:"relationships"`
}

func (c coingecko) reading(row cgPool, expected string, collected time.Time) (poolReading, error) {
	a := row.Attr
	base := row.Relationships["base_token"].Data
	quote := row.Relationships["quote_token"].Data
	if row.Type != "pool" || row.ID != "solana_"+expected || a.Address != expected ||
		base.Type != "token" || quote.Type != "token" ||
		!strings.HasPrefix(base.ID, "solana_") || !strings.HasPrefix(quote.ID, "solana_") {
		return poolReading{}, failed("identity_mismatch")
	}
	return poolReading{observation: observation{Version: contractVersion, Chain: "solana", Pool: a.Address,
		Base: strings.TrimPrefix(base.ID, "solana_"), Quote: strings.TrimPrefix(quote.ID, "solana_"),
		Provider: c.id, Price: decimal(a.BasePrice), Liquidity: decimal(a.Liquidity), Volume: decimal(a.Volume["h1"]),
		Created: a.Created, Collected: collected}, quotePrice: decimal(a.QuotePrice)}, nil
}

func (c coingecko) pool(ctx context.Context, pool string) (poolReading, error) {
	var payload struct{ Data *cgPool }
	at, err := c.get(ctx, "/api/v3/onchain/networks/solana/pools/"+pool, &payload)
	if err != nil {
		return poolReading{}, err
	}
	if payload.Data == nil {
		return poolReading{}, failed("invalid_payload")
	}
	return c.reading(*payload.Data, pool, at)
}

func (c coingecko) newPools(ctx context.Context) ([]poolReading, error) {
	var payload struct{ Data []json.RawMessage }
	at, err := c.get(ctx, "/api/v3/onchain/networks/solana/new_pools", &payload)
	if err != nil {
		return nil, err
	}
	if payload.Data == nil {
		return nil, failed("invalid_payload")
	}
	rows := make([]poolReading, 0, len(payload.Data))
	invalid := 0
	for _, raw := range payload.Data {
		var row cgPool
		if json.Unmarshal(raw, &row) != nil {
			invalid++
			continue
		}
		if r, err := c.reading(row, row.Attr.Address, at); err == nil {
			rows = append(rows, r)
		} else {
			invalid++
		}
	}
	slog.Info("new_pool_poll", "provider", c.id, "rows", len(rows), "invalid_rows", invalid)
	return rows, nil
}

type dexScreener struct{ *upstream }

func (d dexScreener) pool(ctx context.Context, pool string) (poolReading, error) {
	var payload struct {
		Pairs json.RawMessage
	}
	at, err := d.get(ctx, "/latest/dex/pairs/solana/"+pool, &payload)
	if err != nil {
		return poolReading{}, err
	}
	if len(payload.Pairs) == 0 {
		return poolReading{}, failed("invalid_payload")
	}
	if bytes.Equal(payload.Pairs, []byte("null")) {
		return poolReading{}, failed("not_found")
	}
	var pairs []struct {
		ChainID       string
		PairAddress   string
		BaseToken     struct{ Address string }
		QuoteToken    struct{ Address string }
		PriceUSD      json.RawMessage
		Liquidity     struct{ USD json.RawMessage }
		Volume        struct{ H1 json.RawMessage }
		PairCreatedAt *int64
	}
	if json.Unmarshal(payload.Pairs, &pairs) != nil {
		return poolReading{}, failed("invalid_payload")
	}
	var reading poolReading
	for _, row := range pairs {
		if row.ChainID != "solana" || row.PairAddress != pool {
			continue
		}
		if reading.Pool != "" {
			return poolReading{}, failed("ambiguous_pool")
		}
		var created time.Time
		if row.PairCreatedAt != nil {
			created = time.UnixMilli(*row.PairCreatedAt).UTC()
		}
		reading = poolReading{observation: observation{Version: contractVersion, Chain: "solana", Pool: pool,
			Base: row.BaseToken.Address, Quote: row.QuoteToken.Address, Provider: d.id,
			Price: decimal(row.PriceUSD), Liquidity: decimal(row.Liquidity.USD), Volume: decimal(row.Volume.H1),
			Created: created, Collected: at}}
	}
	if reading.Pool == "" {
		if len(pairs) == 0 {
			return poolReading{}, failed("not_found")
		}
		return poolReading{}, failed("identity_mismatch")
	}
	return reading, nil
}
