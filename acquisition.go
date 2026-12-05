package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"math/big"
	"net/http"
	"os"
	"strconv"
	"sync"
	"time"

	"github.com/cmarin001/dex-recon-feed/evm"
	"github.com/cmarin001/dex-recon-feed/pkg/providers"
	"github.com/cmarin001/dex-recon-feed/pkg/scheduler"
	"github.com/cmarin001/dex-recon-feed/pkg/stream"
)

type productionConfig struct {
	Targets       []productionTarget `json:"targets"`
	MarkMaxAgeMS  int64              `json:"mark_max_age_ms"`
	RefreshMS     int64              `json:"refresh_ms"`
	PaprikaFree   bool               `json:"dexpaprika_free_key"`
	Helius        []stream.Whirlpool `json:"helius_whirlpools"`
	AlchemyConfig string             `json:"alchemy_free_realtime_config"`
}
type productionTarget struct {
	Chain string `json:"chain"`
	Pool  string `json:"pool"`
	Asset string `json:"asset"`
	Class string `json:"class"`
}
type production struct {
	config     productionConfig
	maxAge     time.Duration
	solana     *stream.Solana
	evm        *evm.Feed
	ledger     *scheduler.Ledger
	mu         sync.RWMutex
	marks      map[evidenceIdentity]providers.Pool
	anchors    map[evidenceIdentity]providers.Pool
	whirlpools map[string]stream.Whirlpool
	chains     map[string]bool
	targets    map[evidenceIdentity]scheduler.Priority
	vendors    []*providers.HTTP
	batches    map[string][]*scheduler.Batcher[string, []providers.Pool]
}

var priorities = map[string]scheduler.Priority{"held": scheduler.Held, "watched": scheduler.Watched,
	"discovery": scheduler.Discovery, "backfill": scheduler.Backfill}

func loadProduction(ctx context.Context, path string, ledger *scheduler.Ledger) (*production, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	decoder := json.NewDecoder(io.LimitReader(file, (256<<10)+1))
	decoder.DisallowUnknownFields()
	var config productionConfig
	if decoder.Decode(&config) != nil || decoder.Decode(new(any)) != io.EOF || len(config.Targets) == 0 ||
		len(config.Targets) > 500 || config.MarkMaxAgeMS < 1000 || config.MarkMaxAgeMS > 90000 ||
		config.RefreshMS < 1000 || config.RefreshMS > 60000 {
		return nil, errors.New("invalid_production_configuration")
	}
	p := &production{config: config, maxAge: time.Duration(config.MarkMaxAgeMS) * time.Millisecond, ledger: ledger,
		marks: make(map[evidenceIdentity]providers.Pool), anchors: make(map[evidenceIdentity]providers.Pool),
		whirlpools: make(map[string]stream.Whirlpool), chains: make(map[string]bool),
		targets: make(map[evidenceIdentity]scheduler.Priority), batches: make(map[string][]*scheduler.Batcher[string, []providers.Pool])}
	for _, t := range config.Targets {
		id := evidenceIdentity{t.Chain, t.Pool, t.Asset}
		priority, known := priorities[t.Class]
		if _, exists := p.targets[id]; !known || exists || !validIdentity(id) {
			return nil, errors.New("invalid_production_target")
		}
		p.targets[id], p.chains[t.Chain] = priority, true
	}
	if config.AlchemyConfig != "" {
		p.evm, err = evm.LoadAlchemyFree(config.AlchemyConfig, providers.AlchemyMeter{Ledger: ledger})
		if err != nil {
			return nil, err
		}
	}
	if len(config.Helius) > 0 {
		if !p.chains["solana"] {
			return nil, errors.New("helius_requires_solana_targets")
		}
		for _, pool := range config.Helius {
			admitted := false
			for _, asset := range []string{pool.MintA, pool.MintB} {
				if class, ok := p.targets[evidenceIdentity{"solana", pool.Pool, asset}]; ok && class <= scheduler.Watched {
					admitted = true
				}
			}
			if !admitted {
				return nil, errors.New("helius_pool_not_admitted")
			}
			p.whirlpools[pool.Pool] = pool
		}
		p.solana, err = stream.NewSolana(os.Getenv("HELIUS_FREE_API_KEY"), config.Helius, ledger)
		if err != nil {
			return nil, err
		}
	}
	for _, name := range []string{"dexscreener", "dexpaprika", "geckoterminal"} {
		plan, key := "keyless", ""
		if name == "dexpaprika" && config.PaprikaFree {
			plan, key = "free", os.Getenv("DEXPAPRIKA_FREE_API_KEY")
		}
		vendor, err := providers.NewHTTP(name, plan, key, ledger)
		if err != nil {
			return nil, err
		}
		p.vendors = append(p.vendors, vendor)
	}
	for chain := range p.chains {
		for _, vendor := range p.vendors {
			p.batches[chain] = append(p.batches[chain], scheduler.NewBatcher(ctx, vendor.BatchSize(), 250*time.Millisecond,
				func(ctx context.Context, priority scheduler.Priority, keys []string) (map[string][]providers.Pool, error) {
					return vendor.Read(ctx, chain, keys, priority)
				}))
		}
	}
	return p, nil
}

func price(row providers.Pool, id evidenceIdentity) string {
	if row.Chain != id.Chain || row.Address != id.Pool {
		return ""
	}
	switch id.Asset {
	case row.Base:
		return row.BaseUSD
	case row.Quote:
		return row.QuoteUSD
	}
	return ""
}
func (p *production) update(ctx context.Context, id evidenceIdentity, priority scheduler.Priority) {
	pair, streamed := p.whirlpools[id.Pool]
	streamed = streamed && id.Chain == "solana"
	anchorID := id
	if id.Asset == pair.MintA {
		anchorID.Asset = pair.MintB
	} else if id.Asset == pair.MintB {
		anchorID.Asset = pair.MintA
	}
	p.mu.RLock()
	anchor := p.anchors[id]
	p.mu.RUnlock()
	_, anchored := p.markFor(anchorID, anchor, time.Now())
	found := false
	for i, batch := range p.batches[id.Chain] {
		key := id.Pool
		if p.vendors[i].Name() == "dexscreener" {
			key = id.Asset
		}
		rows, _ := batch.Get(ctx, key, priority)
		for _, row := range rows {
			now := time.Now()
			if _, ok := p.markFor(id, row, now); !found && ok {
				p.mu.Lock()
				prior, exists := p.marks[id]
				if !exists || !row.AsOf.Before(prior.AsOf) {
					p.marks[id] = row
				}
				p.mu.Unlock()
				found = true
			}
			if streamed && id.Asset != anchorID.Asset {
				if _, ok := p.markFor(anchorID, row, now); ok {
					p.mu.Lock()
					prior, exists := p.anchors[id]
					if !exists || !row.AsOf.Before(prior.AsOf) {
						p.anchors[id] = row
					}
					p.mu.Unlock()
					anchored = true
				}
			}
		}
		if found && (!streamed || anchored) {
			return
		}
	}
}
func (p *production) run(ctx context.Context) {
	if p.solana != nil {
		go p.solana.Run(ctx)
	}
	for priority := scheduler.Held; priority <= scheduler.Backfill; priority++ {
		go func() {
			ticker := time.NewTicker(time.Duration(p.config.RefreshMS) * time.Millisecond)
			defer ticker.Stop()
			for ctx.Err() == nil {
				var work sync.WaitGroup
				for id, class := range p.targets {
					if class != priority {
						continue
					}
					work.Add(1)
					go func() { defer work.Done(); p.update(ctx, id, class) }()
				}
				work.Wait()
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
				}
			}
		}()
	}
}

func (p *production) markFor(id evidenceIdentity, row providers.Pool, now time.Time) (evidenceMark, bool) {
	value := price(row, id)
	number, err := strconv.ParseFloat(value, 64)
	deadline := row.AsOf.Add(p.maxAge)
	if err != nil || number <= 0 || row.AsOf.IsZero() || row.AsOf.After(now) || !now.Before(deadline) {
		return evidenceMark{}, false
	}
	var observed *time.Time
	if !row.Observed.IsZero() {
		if row.Observed.After(row.Retrieved) {
			return evidenceMark{}, false
		}
		observed = &row.Observed
		if earlier := row.Observed.Add(p.maxAge); earlier.Before(deadline) {
			deadline = earlier
		}
	}
	if !now.Before(deadline) {
		return evidenceMark{}, false
	}
	return evidenceMark{USD: value, USDNumber: number, Source: row.Source, ObservedAt: observed, CollectedAt: row.Retrieved, UsableUntil: deadline}, true
}
func (p *production) mark(id evidenceIdentity, now time.Time) (evidenceMark, bool) {
	p.mu.RLock()
	row, anchorRow := p.marks[id], p.anchors[id]
	p.mu.RUnlock()
	mark, ok := p.markFor(id, row, now)
	if id.Chain != "solana" || p.solana == nil {
		return mark, ok
	}
	state, ready := p.solana.Latest(id.Pool, now)
	if !ready || !now.Before(state.Retrieved.Add(p.maxAge)) {
		return mark, ok
	}
	asset, anchor := state.MintA, state.MintB
	ratio := new(big.Rat).Set(state.Ratio)
	if id.Asset == state.MintB {
		asset, anchor = state.MintB, state.MintA
		ratio.Inv(ratio)
	}
	if asset != id.Asset {
		return mark, ok
	}
	anchorMark, usable := p.markFor(evidenceIdentity{id.Chain, id.Pool, anchor}, anchorRow, now)
	if !usable {
		return mark, ok
	}
	usd, valid := new(big.Rat).SetString(anchorMark.USD)
	if !valid || usd.Sign() <= 0 {
		return mark, ok
	}
	usd.Mul(usd, ratio)
	text := usd.FloatString(30)
	number, _ := usd.Float64()
	if number <= 0 || math.IsInf(number, 0) || !positive(text) {
		return mark, ok
	}
	deadline := anchorMark.UsableUntil
	if until := state.Retrieved.Add(p.maxAge); until.Before(deadline) {
		deadline = until
	}
	return evidenceMark{USD: text, USDNumber: number, Source: "helius_whirlpool_" + anchorRow.Source,
		CollectedAt: state.Retrieved, UsableUntil: deadline}, true
}
func (p *production) chainReady(chain string, now time.Time) bool {
	for id, priority := range p.targets {
		if id.Chain == chain && priority <= scheduler.Watched {
			if _, ok := p.mark(id, now); ok {
				return true
			}
		}
	}
	return false
}
func (p *production) diagnostics(w http.ResponseWriter, r *http.Request) {
	id := evidenceIdentity{r.PathValue("chain"), r.PathValue("pool"), r.PathValue("asset")}
	if !validIdentity(id) {
		writeJSON(w, 400, map[string]string{"error": "invalid_identity"})
		return
	}
	now := time.Now()
	mark, ok := p.mark(id, now)
	field := map[string]any{"status": "unknown"}
	if ok {
		field = map[string]any{"status": "available", "mark": mark, "trust": "api",
			"retrieval_age_ms": now.Sub(mark.CollectedAt).Milliseconds()}
	}
	var onchain any
	if id.Chain == "solana" && p.solana != nil {
		if row, valid := p.solana.Latest(id.Pool, now); valid && now.Before(row.Retrieved.Add(p.maxAge)) && (id.Asset == row.MintA || id.Asset == row.MintB) {
			onchain = map[string]any{"source": "helius", "kind": "account_state", "slot": row.Slot, "commitment": row.Commitment,
				"token_b_per_token_a": row.Ratio.RatString(), "token_a": row.MintA, "token_b": row.MintB,
				"signature": nil, "retrieved_at": row.Retrieved, "usable_until": row.Retrieved.Add(p.maxAge)}
		}
	}
	writeJSON(w, 200, map[string]any{"version": 5, "identity": id, "mark": field, "onchain": onchain,
		"security": map[string]string{"status": "unsupported"},
		"strategy": map[string]string{"status": "unsupported"}, "entry_eligible": false})
}

func (p *production) metrics(w http.ResponseWriter, r *http.Request) {
	vendors := make(map[string]map[string]uint64)
	queue := make(map[string]any)
	for i, vendor := range p.vendors {
		vendors[vendor.Name()] = vendor.Stats()
		for chain, batches := range p.batches {
			batch := batches[i]
			queue[chain+"/"+vendor.Name()] = map[string]any{"depth_held_watched_discovery_backfill": batch.Depth(), "batch_sizes": batch.Histogram()}
		}
	}
	writeJSON(w, 200, map[string]any{"version": 5, "providers": vendors, "queues": queue, "quota": p.ledger.Status()})
}
