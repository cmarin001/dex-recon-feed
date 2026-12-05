package providers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/cmarin001/dex-recon-feed/pkg/cache"
	"github.com/cmarin001/dex-recon-feed/pkg/scheduler"
)

var (
	ErrAbsent      = errors.New("pool_not_found")
	ErrMalformed   = errors.New("bad_provider_payload")
	decimalPattern = regexp.MustCompile(`^(0|[1-9][0-9]*)(\.[0-9]+)?([eE][+-]?[0-9]+)?$`)
)

type Identity struct{ Chain, Pool, Asset string }
type Pool struct {
	Chain, Address, Base, Quote                                              string
	BaseUSD, QuoteUSD, LiquidityUSD, Volume1hUSD, Volume24hUSD, MarketCapUSD string
	Created, Retrieved, Observed, AsOf                                       time.Time
	Source                                                                   string
}

type Adapter interface {
	Name() string
	BatchSize() int
	Read(context.Context, string, []string, scheduler.Priority) (map[string][]Pool, error)
}

type HTTP struct {
	ID, Plan, Key  string
	client         *http.Client
	ledger         *scheduler.Ledger
	responses      *cache.Store[string, []Pool]
	calls, limited atomic.Uint64
}

func NewHTTP(id, plan, key string, ledger *scheduler.Ledger) (*HTTP, error) {
	if ledger == nil || (id != "dexscreener" && id != "geckoterminal" && id != "dexpaprika") ||
		(plan != "keyless" && !(id == "dexpaprika" && plan == "free" && key != "")) ||
		(plan == "keyless" && key != "") {
		return nil, errors.New("unsupported_provider_configuration")
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	transport.MaxConnsPerHost = 4
	return &HTTP{ID: id, Plan: plan, Key: key, ledger: ledger,
		client: &http.Client{Transport: transport, Timeout: 3 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}}, responses: cache.New[string, []Pool](2048, 16<<20)}, nil
}
func (h *HTTP) Name() string { return h.ID }
func (h *HTTP) BatchSize() int {
	switch h.ID {
	case "dexscreener":
		return DexBatch
	case "geckoterminal":
		return 10 // conservative public multi-pool batch size
	default:
		return 1 // keyless exact pool; free multi/prices has different semantics
	}
}
func (h *HTTP) Stats() map[string]uint64 {
	hits, misses := h.responses.Stats()
	return map[string]uint64{"calls": h.calls.Load(), "rate_limits": h.limited.Load(), "cache_hits": hits, "cache_misses": misses}
}

func (h *HTTP) Read(ctx context.Context, chain string, keys []string, priority scheduler.Priority) (map[string][]Pool, error) {
	if len(keys) == 0 || len(keys) > h.BatchSize() {
		return nil, errors.New("invalid_batch_size")
	}
	for _, key := range keys {
		if !ValidAddress(chain, key) {
			return nil, errors.New("invalid_address")
		}
	}
	out := make(map[string][]Pool, len(keys))
	pending := make([]string, 0, len(keys))
	now := time.Now()
	for _, key := range keys {
		if row, ok := h.responses.Get(chain+"/"+key, now); ok {
			out[key] = row.Value
		} else {
			pending = append(pending, key)
		}
	}
	if len(pending) == 0 {
		return out, nil
	}
	policy, rows, err := h.fetch(ctx, chain, pending, priority)
	if errors.Is(err, ErrAbsent) {
		if h.ID == "dexpaprika" {
			h.responses.Put(chain+"/"+pending[0], cache.Entry[[]Pool]{Policy: policy, Absent: true, Bytes: 128})
		}
		return out, nil
	}
	if err != nil {
		return out, err
	}
	for _, key := range pending {
		selected := make([]Pool, 0, 2)
		for _, row := range rows {
			if (h.ID == "dexscreener" && (row.Base == key || row.Quote == key)) || (h.ID != "dexscreener" && row.Address == key) {
				selected = append(selected, row)
			}
		}
		out[key] = selected
		if len(selected) > 0 {
			h.responses.Put(chain+"/"+key, cache.Entry[[]Pool]{Value: selected, Policy: policy, Observed: selected[0].Retrieved, Bytes: 128 + len(selected)*2048})
		}
	}
	return out, nil
}

func RetryAfter(value string, now time.Time) time.Duration {
	if seconds, err := strconv.ParseInt(value, 10, 32); err == nil && seconds > 0 {
		return time.Duration(seconds) * time.Second
	}
	if when, err := http.ParseTime(value); err == nil && when.After(now) {
		return when.Sub(now)
	}
	return 0
}
func (h *HTTP) fetch(ctx context.Context, chain string, keys []string, priority scheduler.Priority) (cache.Policy, []Pool, error) {
	var empty cache.Policy
	group := strings.Join(keys, ",")
	netID := network(h.ID, chain)
	var endpoint string
	switch h.ID {
	case "dexscreener":
		endpoint = "https://api.dexscreener.com/tokens/v1/" + netID + "/" + group
	case "geckoterminal":
		endpoint = "https://api.geckoterminal.com/api/v2/networks/" + netID + "/pools/multi/" + group
	case "dexpaprika":
		endpoint = "https://api.dexpaprika.com/networks/" + netID + "/pools/" + group
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return empty, nil, err
	}
	if err = ValidateDestination(h.ID, h.Plan, req.URL); err != nil {
		return empty, nil, err
	}
	if h.Key != "" {
		req.Header.Set("Authorization", h.Key)
	}
	scope := h.ID + "." + h.Plan
	var prior cache.Entry[[]Pool]
	if h.ID == "dexpaprika" {
		prior, _ = h.responses.Get(chain+"/"+keys[0], time.Now())
		if prior.Policy.ETag != "" {
			req.Header.Set("If-None-Match", prior.Policy.ETag)
		}
		if prior.Policy.Modified != "" {
			req.Header.Set("If-Modified-Since", prior.Policy.Modified)
		}
	}
	if err = h.ledger.Acquire(scope, budget(h.ID, h.Plan), 1, priority == scheduler.Held); err != nil {
		return empty, nil, err
	}
	h.calls.Add(1)
	resp, err := h.client.Do(req)
	if err != nil {
		_ = h.ledger.Result(scope, 0, 0)
		return empty, nil, errors.New("upstream_unreachable")
	}
	defer resp.Body.Close()
	now := time.Now()
	if h.ID == "dexpaprika" && h.Plan == "free" && resp.StatusCode == 200 && resp.Header.Get("X-Api-Plan") != "free" {
		_ = h.ledger.Result(scope, 403, 0)
		return empty, nil, errors.New("free_plan_unverified")
	}
	policy := cache.ResponsePolicy(resp.Header, now)
	if resp.StatusCode == 429 {
		h.limited.Add(1)
	}
	if err = h.ledger.Result(scope, resp.StatusCode, RetryAfter(resp.Header.Get("Retry-After"), now)); err != nil {
		return empty, nil, err
	}
	if resp.StatusCode == 304 && prior.Bytes > 0 {
		if policy.ETag == "" {
			policy.ETag = prior.Policy.ETag
		}
		if policy.Modified == "" {
			policy.Modified = prior.Policy.Modified
		}
		if prior.Absent {
			return policy, nil, ErrAbsent
		}
		return policy, prior.Value, nil
	}
	if resp.StatusCode == 404 {
		return policy, nil, ErrAbsent
	}
	if resp.StatusCode != 200 {
		return empty, nil, fmt.Errorf("upstream_http_%d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, (2<<20)+1))
	if err != nil || len(body) > 2<<20 {
		return empty, nil, ErrMalformed
	}
	observed := now
	if date, err := http.ParseTime(resp.Header.Get("Date")); err == nil && date.Before(now) {
		observed = date
	}
	if age, err := strconv.ParseInt(resp.Header.Get("Age"), 10, 32); err == nil && age > 0 {
		before := now.Add(-time.Duration(age) * time.Second)
		if before.Before(observed) {
			observed = before
		}
	}
	rows, err := decode(h.ID, chain, body, now, observed)
	return policy, rows, err
}

func decimal(raw json.RawMessage) string {
	text := strings.Trim(string(raw), "\"")
	if len(text) > 128 || !decimalPattern.MatchString(text) {
		return ""
	}
	n, err := strconv.ParseFloat(text, 64)
	if err != nil || n < 0 {
		return ""
	}
	return text
}

// TokenPrice is a provider-wide USD anchor. It is never an exact-pool mark.
type TokenPrice struct {
	Chain     string
	Token     string
	USD       string
	Observed  time.Time
	Retrieved time.Time
}

func (h *HTTP) TokenPrices(ctx context.Context, chain string, tokens []string, priority scheduler.Priority) ([]TokenPrice, error) {
	const maxPaprikaTokens = 10 // https://github.com/coinpaprika/skills/blob/main/dexpaprika-api/SKILL.md
	if h.ID != "dexpaprika" || h.Plan != "free" || len(tokens) < 1 || len(tokens) > maxPaprikaTokens {
		return nil, errors.New("unsupported_batch_prices")
	}
	seen := make(map[string]bool)
	for _, token := range tokens {
		if !ValidAddress(chain, token) || seen[token] {
			return nil, errors.New("invalid_token_batch")
		}
		seen[token] = true
	}
	scope := "dexpaprika.free"
	url := "https://api.dexpaprika.com/networks/" + network(h.ID, chain) + "/multi/prices?tokens=" + strings.Join(tokens, ",")
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	if err = ValidateDestination(h.ID, h.Plan, req.URL); err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", h.Key)
	if err = h.ledger.Acquire(scope, budget(h.ID, h.Plan), int64(len(tokens)), priority == scheduler.Held); err != nil {
		return nil, err
	}
	h.calls.Add(1)
	resp, err := h.client.Do(req)
	if err != nil {
		_ = h.ledger.Result(scope, 0, 0)
		return nil, errors.New("upstream_unreachable")
	}
	defer resp.Body.Close()
	now := time.Now()
	if resp.StatusCode == 429 {
		h.limited.Add(1)
	}
	if err = h.ledger.Result(scope, resp.StatusCode, RetryAfter(resp.Header.Get("Retry-After"), now)); err != nil {
		return nil, err
	}
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("upstream_http_%d", resp.StatusCode)
	}
	if resp.Header.Get("X-Api-Plan") != "free" {
		_ = h.ledger.Result(scope, 403, 0)
		return nil, errors.New("free_plan_unverified")
	}
	var reply []struct {
		Chain, ID string
		Price     json.RawMessage `json:"price_usd"`
		Updated   time.Time       `json:"last_updated"`
	}
	decoder := json.NewDecoder(io.LimitReader(resp.Body, 64<<10))
	if decoder.Decode(&reply) != nil || decoder.Decode(new(any)) != io.EOF || len(reply) > len(tokens) {
		return nil, ErrMalformed
	}
	out := make([]TokenPrice, 0, len(reply))
	for _, row := range reply {
		token := canonical(chain, row.ID)
		value := decimal(row.Price)
		if row.Chain != network(h.ID, chain) || !seen[token] || value == "" || row.Updated.IsZero() || row.Updated.After(now) {
			return nil, ErrMalformed
		}
		delete(seen, token)
		out = append(out, TokenPrice{chain, token, value, row.Updated, now})
	}
	return out, nil
}
