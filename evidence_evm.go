package main

import (
	"context"
	"encoding/json"
	"math/big"
	"strconv"
	"strings"
	"time"

	"github.com/cmarin001/dex-recon-feed/evm"
)

type evmUSDAnchor struct {
	base, quote, price string
	collected          time.Time
}

func (d dexScreener) evmUSD(ctx context.Context, view evm.Snapshot) (evmUSDAnchor, error) {
	var payload struct {
		Pairs []struct {
			ChainID     string
			PairAddress string
			BaseToken   struct{ Address string }
			QuoteToken  struct{ Address string }
			PriceUSD    json.RawMessage
		}
	}
	at, err := d.get(ctx, "/latest/dex/pairs/"+view.Chain+"/"+view.Pool.Address, &payload)
	if err != nil {
		return evmUSDAnchor{}, err
	}
	var found evmUSDAnchor
	for _, p := range payload.Pairs {
		if p.ChainID != view.Chain || !strings.EqualFold(p.PairAddress, view.Pool.Address) {
			continue
		}
		b, q := strings.ToLower(p.BaseToken.Address), strings.ToLower(p.QuoteToken.Address)
		if found.base != "" || !((b == view.Pool.Token0 && q == view.Pool.Token1) ||
			(b == view.Pool.Token1 && q == view.Pool.Token0)) {
			return evmUSDAnchor{}, failed("identity_mismatch")
		}
		found = evmUSDAnchor{b, q, decimal(p.PriceUSD), at}
	}
	if !positive(found.price) {
		return evmUSDAnchor{}, failed("usd_anchor_missing")
	}
	return found, nil
}

func (c *collector) evmMark(ctx context.Context, id evidenceIdentity, view evm.Snapshot, f *evm.Feed) (*evidenceMark, error) {
	var source *dexScreener
	for _, upstream := range c.sources {
		if d, ok := upstream.(dexScreener); ok {
			source = &d
			break
		}
	}
	if source == nil {
		return nil, failed("usd_anchor_unconfigured")
	}
	anchor, err := source.evmUSD(ctx, view)
	if err != nil {
		return nil, err
	}
	// Bound the exponent before constructing an arbitrary precision value.
	if _, err := strconv.ParseFloat(anchor.price, 64); err != nil {
		return nil, failed("invalid_usd_anchor")
	}
	if _, exponent, has := strings.Cut(strings.ToLower(anchor.price), "e"); has {
		e, err := strconv.Atoi(exponent)
		if err != nil || e < -100 || e > 100 {
			return nil, failed("invalid_usd_anchor")
		}
	}
	value, ok := new(big.Rat).SetString(anchor.price)
	if !ok || value.Sign() <= 0 || value.Num().BitLen() > 512 || value.Denom().BitLen() > 512 {
		return nil, failed("invalid_usd_anchor")
	}
	text, markSource := anchor.price, "dexscreener"
	if id.Asset != anchor.base {
		ratio, ok := f.Token1PerToken0(ctx, view)
		if !ok {
			return nil, failed("pool_ratio_unavailable")
		}
		if anchor.base == view.Pool.Token0 {
			value.Quo(value, ratio)
		} else {
			value.Mul(value, ratio)
		}
		text, markSource = value.FloatString(36), "dexscreener_evm_canonical_ratio"
	}
	current, code := f.Pool(id.Chain, id.Pool, time.Now())
	if code != "" || current.BlockHash != view.BlockHash {
		return nil, failed("evm_anchor_changed")
	}
	number, _ := value.Float64()
	if number <= 0 || !positive(text) {
		return nil, failed("unusable_mark")
	}
	until := minTime(anchor.collected.Add(c.maxAge), view.RetrievalTS.Add(5*time.Second))
	if !time.Now().Before(until) {
		return nil, failed("stale_evidence")
	}
	return &evidenceMark{USD: text, USDNumber: number, Source: markSource,
		CollectedAt: anchor.collected, UsableUntil: until}, nil
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}
