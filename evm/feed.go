package evm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/coder/websocket"
)

const (
	maxReplay          = 32
	maxDiscoveries     = 256
	maxVerificationAge = 5 * time.Second
)

type Feed struct{ chains map[string]*chain }

type Snapshot struct {
	Version             int        `json:"version"`
	Chain               string     `json:"chain"`
	ChainID             uint64     `json:"chain_id"`
	BlockHash           string     `json:"block_hash"`
	BlockNumber         string     `json:"block_number"`
	BlockTimestamp      time.Time  `json:"block_timestamp"`
	SourceObservationTS *time.Time `json:"source_observation_ts"`
	StalenessMS         *int64     `json:"staleness_ms"`
	RetrievalTS         time.Time  `json:"retrieval_ts"`
	VerificationAgeMS   int64      `json:"verification_age_ms"`
	Commitment          string     `json:"commitment"`
	StreamConnected     bool       `json:"stream_connected"`
	Pool                Pool       `json:"pool"`
}
type view struct {
	anchor            head
	head              head
	pools             map[string]Pool
	discovery         []Discovery
	discoveryComplete bool
	verified          time.Time
}

type chain struct {
	cfg        config
	meter      Meter
	factories  map[string]string
	rpc        caller
	client     *http.Client
	filters    []map[string]any
	watched    map[string]bool
	mu         sync.RWMutex
	current    view
	generation uint64
	connected  bool
	invalid    bool
	announced  head
	cooldown   time.Time
}

func newChain(c config, factories map[string]string) *chain {
	result := &chain{cfg: c, factories: factories, client: newHTTP(), watched: make(map[string]bool)}
	result.rpc = &rpc{url: c.httpURL, client: result.client, interval: time.Second / time.Duration(c.MaxRPCPerSecond)}
	addrs := make([]string, 0, len(c.Factories)+len(c.Pools))
	for _, f := range c.Factories {
		addrs = append(addrs, f.Address)
	}
	for _, p := range c.Pools {
		addrs = append(addrs, p.Address)
		result.watched[p.Address] = true
	}
	for batch := range slices.Chunk(addrs, 40) {
		result.filters = append(result.filters, map[string]any{"address": batch,
			"topics": []any{[]string{pairCreated, v3Created, aeroCreated, v2Sync, aeroSync, v3Swap, v3Initialize}}})
	}
	return result
}

func (f *Feed) Start(ctx context.Context) {
	for _, c := range f.chains {
		go c.run(ctx)
	}
}

func (f *Feed) Ready(now time.Time) bool {
	for _, c := range f.chains {
		if c.isReady(now) {
			return true
		}
	}
	return false
}
func (c *chain) isReady(now time.Time) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return !c.invalid && fresh(c.current.verified, now)
}
func fresh(at, now time.Time) bool {
	return !at.IsZero() && !now.Before(at) && now.Sub(at) <= maxVerificationAge
}
func (c *chain) invalidate() {
	c.mu.Lock()
	c.invalid = true
	c.generation++
	c.mu.Unlock()
}

func (c *chain) streamState(ok bool) {
	c.mu.Lock()
	c.connected = ok
	if !ok {
		c.announced = head{}
	}
	c.mu.Unlock()
}
func (c *chain) streamConnected() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.connected
}
func (f *Feed) Pool(name, address string, now time.Time) (Snapshot, string) {
	c := f.chains[name]
	if c == nil || !c.watched[addr(address)] {
		return Snapshot{}, "unknown_pool"
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	v := c.current
	p, ok := v.pools[addr(address)]
	if c.invalid || !ok || !fresh(v.verified, now) {
		return Snapshot{}, "stale_evidence"
	}
	seconds, _ := quantity(v.head.Timestamp)
	return Snapshot{Version: 2, Chain: name, ChainID: chainIDs[name], BlockHash: v.head.Hash, BlockNumber: v.head.Number,
		BlockTimestamp: time.Unix(int64(seconds), 0).UTC(), RetrievalTS: v.verified,
		VerificationAgeMS: now.Sub(v.verified).Milliseconds(), Commitment: "latest_unfinalized",
		StreamConnected: c.connected, Pool: p}, ""
}

type DiscoveryView struct {
	AnchorBlockHash     string      `json:"anchor_block_hash"`
	AnchorBlockNumber   string      `json:"anchor_block_number"`
	Version             int         `json:"version"`
	Chain               string      `json:"chain"`
	BlockHash           string      `json:"block_hash"`
	BlockNumber         string      `json:"block_number"`
	CompleteSinceAnchor bool        `json:"complete_since_anchor"`
	Events              []Discovery `json:"events"`
}

func (f *Feed) Discoveries(name string, now time.Time) (DiscoveryView, string) {
	c := f.chains[name]
	if c == nil {
		return DiscoveryView{}, "unknown_chain"
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	v := c.current
	if c.invalid || !fresh(v.verified, now) {
		return DiscoveryView{}, "stale_evidence"
	}
	events := append([]Discovery{}, v.discovery...)
	return DiscoveryView{Version: 2, Chain: name, BlockHash: v.head.Hash, BlockNumber: v.head.Number, AnchorBlockHash: v.anchor.Hash, AnchorBlockNumber: v.anchor.Number, CompleteSinceAnchor: v.discoveryComplete, Events: events}, ""
}

func (c *chain) checkID(ctx context.Context) error {
	var hexID string
	if err := c.rpc.call(ctx, "eth_chainId", []any{}, &hexID); err != nil {
		return err
	}
	id, err := quantity(hexID)
	if err != nil || id != chainIDs[c.cfg.Chain] {
		return errDenied
	}
	return nil
}

func (c *chain) block(ctx context.Context, number string) (head, error) {
	var h head
	err := c.rpc.call(ctx, "eth_getBlockByNumber", []any{number, false}, &h)
	if err != nil {
		return h, err
	}
	if !h.valid() || (number != "latest" && h.Number != number) {
		return h, errEvidence
	}
	return h, nil
}

func (c *chain) blockEvents(ctx context.Context, v *view, h head) error {
	var events []event
	for _, filter := range c.filters {
		var logs []event
		err := c.rpc.call(ctx, "eth_getLogs", []any{map[string]any{
			"blockHash": h.Hash, "address": filter["address"], "topics": filter["topics"],
		}}, &logs)
		if err != nil {
			return err
		}
		events = append(events, logs...)
		if len(events) > 4096 {
			return errEvidence
		}
	}
	for _, e := range events {
		if e.Removed || e.BlockHash != h.Hash || e.BlockNumber != h.Number || !hashPattern.MatchString(e.TransactionHash) ||
			len(e.Topics) < 1 || len(e.Topics) > 4 {
			return errEvidence
		}
		if _, err := quantity(e.Index); err != nil {
			return errEvidence
		}
	}
	sort.Slice(events, func(i, j int) bool {
		a, _ := quantity(events[i].Index)
		b, _ := quantity(events[j].Index)
		return a < b
	})
	for i, e := range events {
		if i > 0 && e.Index == events[i-1].Index {
			// The filter address chunks are disjoint. Repeated indices are invalid evidence.
			return errEvidence
		}
		a := addr(e.Address)
		if kind := c.factories[a]; kind != "" {
			d, err := discoveryEvent(kind, e)
			if err != nil {
				return err
			}
			v.discovery = append(v.discovery, d)
			continue
		}
		p, ok := v.pools[a]
		if !ok {
			return errEvidence
		}
		if err := p.apply(e); err != nil {
			return err
		}
		v.pools[a] = p
	}
	if len(v.discovery) > maxDiscoveries {
		v.discovery = slices.Clone(v.discovery[len(v.discovery)-maxDiscoveries:])
		v.discoveryComplete = false
	}
	v.head = h
	return nil
}

func (c *chain) bootstrap(ctx context.Context, h head) (view, error) {
	v := view{anchor: h, head: h, discoveryComplete: true, pools: make(map[string]Pool, len(c.cfg.Pools))}
	for _, w := range c.cfg.Pools {
		p, err := c.readPool(ctx, h, w)
		if err != nil {
			return view{}, err
		}
		v.pools[p.Address] = p
	}
	// The snapshot already represents end-of-block pool state. Process discovery
	// in that block without allowing older logs to overwrite the snapshot.
	pools := v.pools
	v.pools = clonePools(pools)
	if err := c.blockEvents(ctx, &v, h); err != nil {
		return view{}, err
	}
	v.pools = pools
	return v, nil
}

func clonePools(pools map[string]Pool) map[string]Pool {
	copy := make(map[string]Pool, len(pools))
	for a, p := range pools {
		copy[a] = p
	}
	return copy
}

func (c *chain) synchronize(ctx context.Context) error {
	c.mu.RLock()
	v, g, invalid, announced, blocked := c.current, c.generation, c.invalid, c.announced, c.cooldown
	c.mu.RUnlock()
	if time.Now().Before(blocked) {
		return errCooldown
	}
	latest, err := c.block(ctx, "latest")
	if err != nil {
		return err
	}
	timestamp, _ := quantity(latest.Timestamp)
	if time.Since(time.Unix(int64(timestamp), 0)) > 45*time.Second {
		return errEvidence
	}
	start, _ := quantity(v.head.Number)
	end, _ := quantity(latest.Number)
	if n, err := quantity(announced.Number); err == nil && (end < n || end == n && latest.Hash != announced.Hash) {
		return errTransport
	}
	var anchor *head
	replayLimit := uint64(maxReplay)
	if c.meter != nil {
		replayLimit = 10
	}
	switch {
	case invalid || v.head.Hash == "" || end < start || end-start > replayLimit || end == start && latest.Hash != v.head.Hash:
		anchor = &latest
	case latest.Hash != v.head.Hash:
		v.pools = clonePools(v.pools)
		v.discovery = slices.Clone(v.discovery)
		for n := start; n < end; {
			n++
			next := latest
			if n != end {
				next, err = c.block(ctx, fmt.Sprintf("0x%x", n))
				if err != nil {
					return err
				}
			}
			if next.Parent != v.head.Hash {
				anchor = &latest
				break
			}
			if err := c.blockEvents(ctx, &v, next); err != nil {
				return err
			}
		}
	}
	if anchor != nil {
		// Invalidate the published view before a potentially slow rebootstrap.
		c.mu.Lock()
		if g != c.generation {
			c.mu.Unlock()
			return nil
		}
		c.invalid = true
		c.mu.Unlock()
		v, err = c.bootstrap(ctx, *anchor)
		if err != nil {
			return err
		}
	}
	if anchor != nil || latest.Hash != c.publishedHash() {
		confirm, err := c.block(ctx, latest.Number)
		if err != nil {
			return err
		}
		if confirm.Hash != latest.Hash {
			return errEvidence
		}
	}
	v.verified = time.Now().UTC()
	c.mu.Lock()
	if ctx.Err() == nil && c.generation == g {
		c.current = v
		c.invalid = false
	}
	c.mu.Unlock()
	return nil
}

func (c *chain) publishedHash() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.current.head.Hash
}

func (c *chain) run(ctx context.Context) {
	for {
		err := c.checkID(ctx)
		if err == nil {
			break
		}
		if ctx.Err() != nil || errors.Is(err, errDenied) {
			return
		}
		slog.Warn("evm_chain_identity_unavailable", "chain", c.cfg.Chain, "reason", err)
		if pause(ctx, 5*time.Second) != nil {
			return
		}
	}
	child, cancel := context.WithCancel(ctx)
	defer cancel()
	wake := make(chan struct{}, 1)
	go c.watchStream(child, cancel, wake)
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	var last time.Time
	for child.Err() == nil {
		if err := c.synchronize(child); err != nil {
			if errors.Is(err, errDenied) {
				c.invalidate()
				slog.Error("evm_access_denied", "chain", c.cfg.Chain)
				return
			}
			if errors.Is(err, errEvidence) {
				c.invalidate()
			}
			if errors.Is(err, errCooldown) {
				if client, ok := c.rpc.(*rpc); ok {
					c.extendCooldown(client.blockedUntil())
				}
			}
			slog.Warn("evm_sync_failed", "chain", c.cfg.Chain, "reason", err)
		}
		last = time.Now()
	wait:
		for {
			select {
			case <-child.Done():
				return
			case <-wake:
				break wait
			case <-ticker.C:
				if !c.streamConnected() || time.Since(last) >= 3*time.Second {
					break wait
				}
			}
		}
	}
}

func (c *chain) extendCooldown(until time.Time) {
	c.mu.Lock()
	if until.After(c.cooldown) {
		c.cooldown = until
	}
	c.mu.Unlock()
}

func (c *chain) watchStream(ctx context.Context, stop context.CancelFunc, wake chan<- struct{}) {
	failures := 0
	for ctx.Err() == nil {
		c.mu.RLock()
		blocked := c.cooldown
		c.mu.RUnlock()
		if pause(ctx, time.Until(blocked)) != nil {
			return
		}
		start := time.Now()
		err, until := c.stream(ctx, wake)
		c.streamState(false)
		if errors.Is(err, errDenied) {
			c.invalidate()
			stop()
			slog.Error("evm_access_denied", "chain", c.cfg.Chain)
			return
		}
		if ctx.Err() != nil {
			return
		}
		if time.Since(start) > time.Minute {
			failures = 0
		}
		failures = min(failures+1, 6)
		slog.Warn("evm_stream_disconnected", "chain", c.cfg.Chain, "reason", err)
		if errors.Is(err, errCooldown) {
			if until.IsZero() {
				until = time.Now().Add(time.Minute)
			}
			c.extendCooldown(until)
		}
		delay := max(5*time.Second, time.Duration(rand.Int64N(int64(time.Second<<failures))), time.Until(until))
		if pause(ctx, delay) != nil {
			return
		}
	}
}

func (c *chain) stream(ctx context.Context, wake chan<- struct{}) (error, time.Time) {
	dial, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	if c.meter != nil {
		if err := c.meter.Request("eth_subscribe"); err != nil {
			return errCooldown, time.Now().Add(time.Minute)
		}
	}
	ws, res, err := websocket.Dial(dial, c.cfg.wsURL, &websocket.DialOptions{HTTPClient: c.client})
	if err != nil {
		if res != nil {
			if c.meter != nil {
				_ = c.meter.Result("alchemy.rpc", res.StatusCode, time.Until(retryAfter(res.Header.Get("Retry-After"), time.Now())))
			}
			switch res.StatusCode {
			case http.StatusUnauthorized, http.StatusForbidden:
				return errDenied, time.Time{}
			case http.StatusTooManyRequests:
				return errCooldown, retryAfter(res.Header.Get("Retry-After"), time.Now())
			}
		}
		return errTransport, time.Time{}
	}
	defer ws.CloseNow()
	readLimit := int64(1 << 20)
	if c.meter != nil {
		readLimit = 32 << 10
	}
	ws.SetReadLimit(readLimit)
	remaining := int64(0)
	receive := func(ctx context.Context) ([]byte, error) {
		if c.meter != nil && remaining < readLimit {
			const slab = 64 << 10
			if err := c.meter.StreamBytes(slab); err != nil {
				return nil, err
			}
			remaining += slab
		}
		_, data, err := ws.Read(ctx)
		remaining -= int64(len(data))
		return data, err
	}
	var chainID string
	if err := subscribe(dial, ws, 1, "eth_chainId", []any{}, &chainID, receive); err != nil {
		return err, time.Time{}
	}
	got, err := quantity(chainID)
	if err != nil || got != chainIDs[c.cfg.Chain] {
		return errDenied, time.Time{}
	}
	ids := make(map[string]bool)
	var heads string
	if err := subscribe(dial, ws, 2, "eth_subscribe", []any{"newHeads"}, &heads, receive); err != nil || heads == "" {
		if err == nil {
			err = errPayload
		}
		return err, time.Time{}
	}
	ids[heads] = true
	for i, filter := range c.filters {
		var id string
		if err := subscribe(dial, ws, i+3, "eth_subscribe", []any{"logs", filter}, &id, receive); err != nil || id == "" || ids[id] {
			if err == nil {
				err = errPayload
			}
			return err, time.Time{}
		}
		ids[id] = true
	}
	c.streamState(true)
	if c.meter != nil {
		if err := c.meter.Result("alchemy.rpc", 200, 0); err != nil {
			return errCooldown, time.Now().Add(time.Minute)
		}
	}
	kick := func() {
		select {
		case wake <- struct{}{}:
		default:
		}
	}
	kick()
	for {
		read, done := context.WithTimeout(ctx, 30*time.Second)
		data, err := receive(read)
		done()
		if err != nil {
			return errTransport, time.Time{}
		}
		var message response
		if json.Unmarshal(data, &message) != nil || message.Method != "eth_subscription" || !ids[message.Params.Subscription] {
			return errEvidence, time.Time{}
		}
		if message.Params.Subscription == heads {
			var h head
			if json.Unmarshal(message.Params.Result, &h) != nil || !h.valid() {
				return errEvidence, time.Time{}
			}
			c.mu.Lock()
			c.announced = h
			c.mu.Unlock()
			kick()
		} else {
			var e event
			if json.Unmarshal(message.Params.Result, &e) != nil || e.BlockHash == "" {
				return errEvidence, time.Time{}
			}
			if e.Removed {
				c.invalidate()
				kick()
			}
		}
	}
}

// ChainReady reports only the readiness of the requested raw EVM lane.
func (f *Feed) ChainReady(name string, now time.Time) bool {
	c := f.chains[name]
	return c != nil && c.isReady(now)
}
