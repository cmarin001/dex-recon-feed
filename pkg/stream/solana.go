package stream

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"math/rand/v2"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/cmarin001/dex-recon-feed/pkg/providers"
	"github.com/cmarin001/dex-recon-feed/pkg/scheduler"
	"github.com/coder/websocket"
)

const (
	maxSolanaPools  = 32
	solanaLiveness  = 45 * time.Second
	solanaReadLimit = 128 << 10
	heliusEndpoint  = "mainnet.helius-rpc.com"
)

type Observation struct {
	Pool, MintA, MintB string
	Slot               uint64
	Commitment         string
	Ratio              *big.Rat
	Retrieved          time.Time
}

type Solana struct {
	url      *url.URL
	client   *http.Client
	ledger   *scheduler.Ledger
	pools    []Whirlpool
	mu       sync.RWMutex
	latest   map[string]Observation
	progress time.Time
	root     uint64
	verified bool
}

func NewSolana(freeKey string, pools []Whirlpool, ledger *scheduler.Ledger) (*Solana, error) {
	if freeKey == "" || ledger == nil || len(pools) == 0 || len(pools) > maxSolanaPools {
		return nil, errors.New("invalid_helius_config")
	}
	seen := make(map[string]bool)
	for _, p := range pools {
		if !p.Valid() || seen[p.Pool] {
			return nil, errors.New("invalid_whirlpool_watch")
		}
		seen[p.Pool] = true
	}
	u := &url.URL{Scheme: "https", Host: heliusEndpoint, Path: "/", RawQuery: url.Values{"api-key": []string{freeKey}}.Encode()}
	if err := providers.ValidateDestination("helius", "free", u); err != nil {
		return nil, err
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	client := &http.Client{Transport: transport, Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return &Solana{url: u, client: client, ledger: ledger, pools: append([]Whirlpool(nil), pools...), latest: make(map[string]Observation)}, nil
}

func (s *Solana) Budget() []scheduler.Bucket {
	return []scheduler.Bucket{{Key: "helius.credits", Limit: scheduler.Limit{Window: 31 * 24 * time.Hour, Max: providers.HeliusCredits}}}
}

func (s *Solana) runCost(scope string, cost int64) error {
	budgets := s.Budget()
	if scope == "helius.rpc" {
		budgets = append(budgets, scheduler.Bucket{Key: "helius.rpc", Limit: scheduler.Limit{Window: time.Second, Max: providers.HeliusPerSecond}})
	}
	return s.ledger.Acquire(scope, budgets, cost, true)
}

func (s *Solana) Run(ctx context.Context) {
	backoff := time.Second
	for ctx.Err() == nil {
		s.invalidate()
		err := s.session(ctx)
		s.invalidate()
		if errors.Is(err, scheduler.ErrDenied) {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Duration(rand.Int64N(int64(backoff))) + time.Second):
		}
		backoff = min(backoff*2, time.Minute)
	}
}

func (s *Solana) invalidate() {
	s.mu.Lock()
	defer s.mu.Unlock()
	clear(s.latest)
	s.progress = time.Time{}
	s.root = 0
	s.verified = false
}
func (s *Solana) Latest(pool string, now time.Time) (Observation, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	o, ok := s.latest[pool]
	return o, ok && s.verified && now.Sub(s.progress) < solanaLiveness && !s.progress.IsZero()
}

type rpcRequest struct {
	JSONRPC string `json:"jsonrpc"`
	ID      int    `json:"id"`
	Method  string `json:"method"`
	Params  []any  `json:"params"`
}

type account struct {
	Owner string
	Data  []string
}
type accountResult struct {
	Context struct{ Slot uint64 }
	Value   *account
}

func (s *Solana) accept(pool Whirlpool, result accountResult) {
	if result.Context.Slot == 0 || result.Value == nil || len(result.Value.Data) != 2 || result.Value.Data[1] != "base64" {
		return
	}
	raw, err := base64.StdEncoding.DecodeString(result.Value.Data[0])
	if err != nil {
		return
	}
	ratio, err := pool.WhirlpoolRatio(result.Value.Owner, raw)
	if err != nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	prior := s.latest[pool.Pool]
	if prior.Slot >= result.Context.Slot {
		return
	}
	s.latest[pool.Pool] = Observation{pool.Pool, pool.MintA, pool.MintB, result.Context.Slot, "finalized", ratio, time.Now().UTC()}
}

func (s *Solana) snapshot(ctx context.Context) error {
	if err := s.runCost("helius.rpc", 1); err != nil {
		return err
	}
	addresses := make([]string, 0, len(s.pools))
	for _, p := range s.pools {
		addresses = append(addresses, p.Pool)
	}
	indexes := make(map[string]int)
	for _, pool := range s.pools {
		for _, mint := range []string{pool.MintA, pool.MintB} {
			if _, known := indexes[mint]; !known {
				indexes[mint] = len(addresses)
				addresses = append(addresses, mint)
			}
		}
	}
	raw, err := json.Marshal(rpcRequest{"2.0", 1, "getMultipleAccounts", []any{addresses, map[string]string{"encoding": "base64", "commitment": "finalized"}}})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.url.String(), bytes.NewReader(raw))
	if err != nil {
		return errors.New("helius_request_invalid")
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.client.Do(req)
	if err != nil {
		_ = s.ledger.Result("helius.rpc", 0, 0)
		return errors.New("helius_snapshot_unreachable")
	}
	defer resp.Body.Close()
	if err = s.ledger.Result("helius.rpc", resp.StatusCode, providers.RetryAfter(resp.Header.Get("Retry-After"), time.Now())); err != nil {
		return err
	}
	if resp.StatusCode != 200 {
		return errors.New("helius_snapshot_unavailable")
	}
	var reply struct {
		Result struct {
			Context struct{ Slot uint64 }
			Value   []*account
		}
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, solanaReadLimit+1))
	if err != nil || len(data) > solanaReadLimit || json.Unmarshal(data, &reply) != nil || len(reply.Result.Value) != len(addresses) {
		return errors.New("helius_snapshot_invalid")
	}
	for i, pool := range s.pools {
		if !mintDecimals(reply.Result.Value[indexes[pool.MintA]], pool.DecimalsA) ||
			!mintDecimals(reply.Result.Value[indexes[pool.MintB]], pool.DecimalsB) {
			return errors.New("helius_mint_decimals_mismatch")
		}
		s.accept(pool, accountResult{reply.Result.Context, reply.Result.Value[i]})
	}
	s.mu.Lock()
	s.verified = true
	s.mu.Unlock()
	return nil
}

func (s *Solana) session(ctx context.Context) error {
	if err := s.runCost("helius.ws", 1); err != nil {
		return err
	}
	wsURL := *s.url
	wsURL.Scheme = "wss"
	// Use a per-handshake timeout so long-lived WSS has no HTTP body timeout.
	httpClient := *s.client
	httpClient.Timeout = 0
	dial, cancel := context.WithTimeout(ctx, 5*time.Second)
	ws, response, err := websocket.Dial(dial, wsURL.String(), &websocket.DialOptions{HTTPClient: &httpClient})
	cancel()
	if err != nil {
		status, retry := 0, time.Duration(0)
		if response != nil {
			status = response.StatusCode
			retry = providers.RetryAfter(response.Header.Get("Retry-After"), time.Now())
		}
		_ = s.ledger.Result("helius.ws", status, retry)
		return errors.New("helius_stream_unreachable")
	}
	defer ws.CloseNow()
	if err = s.ledger.Result("helius.ws", 200, 0); err != nil {
		return err
	}
	ws.SetReadLimit(solanaReadLimit)
	options := map[string]string{"encoding": "base64", "commitment": "finalized"}
	send := func(request rpcRequest) error {
		raw, err := json.Marshal(request)
		if err != nil {
			return err
		}
		write, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		return ws.Write(write, websocket.MessageText, raw)
	}
	if err = send(rpcRequest{"2.0", 1, "rootSubscribe", []any{}}); err != nil {
		return err
	}
	pending := make(map[int]Whirlpool)
	for i, p := range s.pools {
		id := i + 2
		pending[id] = p
		if err = send(rpcRequest{"2.0", id, "accountSubscribe", []any{p.Pool, options}}); err != nil {
			return err
		}
	}
	var rootID uint64
	bySubscription := make(map[uint64]Whirlpool)
	snapshotDone := false
	remaining := int64(0)
	for ctx.Err() == nil {
		// Reserve ingress before reading. Unused bytes are not refunded.
		if remaining < solanaReadLimit {
			if err = s.runCost("helius.ws", providers.HeliusCreditsPerMB); err != nil {
				return err
			}
			remaining += 1000000
		}
		read, stop := context.WithTimeout(ctx, solanaLiveness)
		_, raw, err := ws.Read(read)
		stop()
		if err != nil {
			return err
		}
		remaining -= int64(len(raw))
		var event struct {
			ID     int
			Result uint64
			Error  json.RawMessage
			Method string
			Params struct {
				Subscription uint64
				Result       json.RawMessage
			}
		}
		if json.Unmarshal(raw, &event) != nil || (len(event.Error) > 0 && string(event.Error) != "null") {
			return errors.New("helius_stream_invalid")
		}
		switch {
		case event.ID == 1:
			rootID = event.Result
		case event.ID > 1:
			p, ok := pending[event.ID]
			if !ok || event.Result == 0 {
				return errors.New("helius_subscription_mismatch")
			}
			bySubscription[event.Result] = p
			delete(pending, event.ID)
		case rootID != 0 && event.Params.Subscription == rootID && event.Method == "rootNotification":
			var root uint64
			if json.Unmarshal(event.Params.Result, &root) != nil || root == 0 {
				return errors.New("invalid_root")
			}
			s.mu.Lock()
			if root > s.root {
				s.progress = time.Now()
				s.root = root
			}
			s.mu.Unlock()
		case event.Method == "accountNotification":
			p, ok := bySubscription[event.Params.Subscription]
			var result accountResult
			if ok && json.Unmarshal(event.Params.Result, &result) == nil {
				s.accept(p, result)
			}
		}
		if rootID != 0 && len(pending) == 0 && !snapshotDone {
			if err = s.snapshot(ctx); err != nil {
				return err
			}
			snapshotDone = true
		}
	}
	return ctx.Err()
}

func mintDecimals(value *account, expected int) bool {
	if value == nil || len(value.Data) != 2 || value.Data[1] != "base64" ||
		(value.Owner != "TokenkegQfeZyiNwAJbNbGKPFXCWuBvf9Ss623VQ5DA" && value.Owner != "TokenzQdBNbLqP5VEhdkAS6EPFLC1PHnBqCXEpPxuEb") {
		return false
	}
	raw, err := base64.StdEncoding.DecodeString(value.Data[0])
	return err == nil && len(raw) >= 82 && raw[45] == 1 && int(raw[44]) == expected
}
