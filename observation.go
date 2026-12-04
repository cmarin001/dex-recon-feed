package main

import (
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"time"
)

const contractVersion = 1

var address = regexp.MustCompile("^[1-9A-HJ-NP-Za-km-z]{32,44}$")
var unsignedDecimal = regexp.MustCompile(`^(0|[1-9][0-9]*)(\.[0-9]+)?([eE][+-]?[0-9]+)?$`)

type observation struct {
	Version          int        `json:"version"`
	Chain            string     `json:"chain"`
	Pool             string     `json:"pool_address"`
	Base             string     `json:"base_mint"`
	Quote            string     `json:"quote_mint"`
	Tracked          string     `json:"tracked_mint"`
	Side             string     `json:"side"`
	Provider         string     `json:"provider"`
	Price            string     `json:"indicative_price_usd"`
	Liquidity        string     `json:"liquidity_usd"`
	Volume           string     `json:"volume_1h_usd"`
	Created          time.Time  `json:"pool_created_at"`
	ProviderObserved *time.Time `json:"provider_observed_at"`
	Collected        time.Time  `json:"collected_at"`
	Freshness        string     `json:"freshness"`
}

type failure struct {
	Code   string    `json:"code"`
	Causes []attempt `json:"causes,omitempty"`
}

type attempt struct {
	Provider string `json:"provider"`
	Code     string `json:"code"`
}

func (f *failure) Error() string { return f.Code }

func failed(code string) *failure { return &failure{Code: code} }

func reason(err error) string {
	var f *failure
	if errors.As(err, &f) {
		return f.Code
	}
	return "provider_unavailable"
}

func decimal(raw json.RawMessage) string {
	var value string
	if len(raw) > 0 && raw[0] == '"' {
		if json.Unmarshal(raw, &value) != nil {
			return ""
		}
	} else {
		value = string(raw)
	}
	if len(value) > 128 || !unsignedDecimal.MatchString(value) {
		return ""
	}
	return value
}

func positive(value string) bool {
	mantissa, _, _ := strings.Cut(strings.ToLower(value), "e")
	return strings.ContainsAny(mantissa, "123456789")
}

type poolReading struct {
	observation
	quotePrice string
}

func (r poolReading) forTarget(mint, side string, now time.Time, maxAge time.Duration) (observation, error) {
	o := r.observation
	if mint == "" && side == "" {
		mint, side = o.Base, "base"
	}
	if side == "quote" && mint == o.Quote && r.quotePrice != "" {
		o.Price = r.quotePrice
	} else if side != "base" || mint != o.Base {
		return observation{}, failed("identity_mismatch")
	}
	o.Tracked, o.Side = mint, side
	if err := o.validate(now, maxAge); err != nil {
		return observation{}, err
	}
	o.Freshness = "retrieval_only"
	if o.ProviderObserved != nil {
		o.Freshness = "provider_timestamped"
	}
	return o, nil
}

func (o observation) validate(now time.Time, maxAge time.Duration) error {
	if o.Version != contractVersion || o.Chain != "solana" || !address.MatchString(o.Pool) ||
		!address.MatchString(o.Base) || !address.MatchString(o.Quote) || o.Base == o.Quote ||
		!((o.Side == "base" && o.Tracked == o.Base) || (o.Side == "quote" && o.Tracked == o.Quote)) {
		return failed("identity_mismatch")
	}
	switch o.Provider {
	case "coingecko_demo", "coingecko_pro", "dexscreener":
	default:
		return failed("invalid_payload")
	}
	if !unsignedDecimal.MatchString(o.Price) || !positive(o.Price) ||
		!unsignedDecimal.MatchString(o.Liquidity) || !unsignedDecimal.MatchString(o.Volume) ||
		len(o.Price) > 128 || len(o.Liquidity) > 128 || len(o.Volume) > 128 || o.Created.IsZero() || o.Collected.IsZero() {
		return failed("invalid_payload")
	}
	if o.Created.UnixMilli() <= 0 || o.Collected.Before(o.Created) || o.Collected.After(now) {
		return failed("invalid_time")
	}
	asOf := o.Collected
	if o.ProviderObserved != nil {
		asOf = *o.ProviderObserved
		if asOf.Before(o.Created) || asOf.After(o.Collected) {
			return failed("invalid_time")
		}
	}
	if now.Sub(asOf) > maxAge {
		return failed("stale")
	}
	return nil
}
