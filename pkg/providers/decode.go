package providers

import (
	"encoding/json"
	"regexp"
	"time"
)

type dexPair struct {
	Chain     string                   `json:"chainId"`
	Address   string                   `json:"pairAddress"`
	Base      struct{ Address string } `json:"baseToken"`
	Quote     struct{ Address string } `json:"quoteToken"`
	Price     json.RawMessage          `json:"priceUsd"`
	MarketCap json.RawMessage          `json:"marketCap"`
	Created   int64                    `json:"pairCreatedAt"`
	Volume    struct{ H1, H24 json.RawMessage }
	Liquidity struct{ USD json.RawMessage }
}

type geckoPool struct {
	Attributes struct {
		Address string
		Base    json.RawMessage                   `json:"base_token_price_usd"`
		Quote   json.RawMessage                   `json:"quote_token_price_usd"`
		Reserve json.RawMessage                   `json:"reserve_in_usd"`
		Created time.Time                         `json:"pool_created_at"`
		Volume  struct{ H1, H24 json.RawMessage } `json:"volume_usd"`
	}
	Relationships struct {
		Base  struct{ Data struct{ ID string } } `json:"base_token"`
		Quote struct{ Data struct{ ID string } } `json:"quote_token"`
	}
}

type paprikaPool struct {
	ID, Chain string
	Created   string `json:"created_at"`
	PriceTime string `json:"price_time"`
	Tokens    []struct{ ID string }
}

func decode(id, chain string, body []byte, retrieved, asOf time.Time) ([]Pool, error) {
	makeRow := func(pool, base, quote string) Pool {
		return Pool{Chain: chain, Address: canonical(chain, pool), Base: canonical(chain, base), Quote: canonical(chain, quote),
			Source: id, Retrieved: retrieved, AsOf: asOf}
	}
	var rows []Pool
	switch id {
	case "dexscreener":
		var response []dexPair
		if len(body) == 0 || body[0] != '[' || json.Unmarshal(body, &response) != nil {
			return nil, ErrMalformed
		}
		for _, p := range response {
			if p.Chain != network(id, chain) {
				continue
			}
			row := makeRow(p.Address, p.Base.Address, p.Quote.Address)
			row.BaseUSD, row.MarketCapUSD = decimal(p.Price), decimal(p.MarketCap)
			row.LiquidityUSD, row.Volume1hUSD, row.Volume24hUSD = decimal(p.Liquidity.USD), decimal(p.Volume.H1), decimal(p.Volume.H24)
			if p.Created > 0 {
				row.Created = time.UnixMilli(p.Created)
			}
			rows = append(rows, row)
		}
	case "geckoterminal":
		var response struct{ Data []geckoPool }
		if json.Unmarshal(body, &response) != nil || response.Data == nil {
			return nil, ErrMalformed
		}
		prefix := network(id, chain) + "_"
		for _, p := range response.Data {
			base, quote := p.Relationships.Base.Data.ID, p.Relationships.Quote.Data.ID
			if len(base) <= len(prefix) || len(quote) <= len(prefix) || base[:len(prefix)] != prefix || quote[:len(prefix)] != prefix {
				continue
			}
			a := p.Attributes
			row := makeRow(a.Address, base[len(prefix):], quote[len(prefix):])
			row.BaseUSD, row.QuoteUSD = decimal(a.Base), decimal(a.Quote)
			row.Created, row.LiquidityUSD = a.Created, decimal(a.Reserve)
			row.Volume1hUSD, row.Volume24hUSD = decimal(a.Volume.H1), decimal(a.Volume.H24)
			rows = append(rows, row)
		}
	case "dexpaprika":
		var p paprikaPool
		if json.Unmarshal(body, &p) != nil || p.Chain != network(id, chain) || len(p.Tokens) != 2 {
			return nil, ErrMalformed
		}
		row := makeRow(p.ID, p.Tokens[0].ID, p.Tokens[1].ID)
		row.Created, _ = time.Parse(time.RFC3339Nano, p.Created)
		row.Observed, _ = time.Parse(time.RFC3339Nano, p.PriceTime)
		// The response's last price is orientation-dependent. Until a
		// provider fixture proves the exact USD side, expose neither.
		rows = append(rows, row)
	}
	valid := rows[:0]
	for _, row := range rows {
		if ValidAddress(chain, row.Address) && ValidAddress(chain, row.Base) && ValidAddress(chain, row.Quote) && row.Base != row.Quote {
			valid = append(valid, row)
		}
	}
	if len(rows) > 0 && len(valid) == 0 {
		return nil, ErrMalformed
	}
	return valid, nil
}

var solanaAddress = regexp.MustCompile(`^[1-9A-HJ-NP-Za-km-z]{32,44}$`)
var hexAddress = regexp.MustCompile(`^0x[0-9a-f]{40}$`)

func ValidAddress(chain, address string) bool {
	switch chain {
	case "solana":
		return solanaAddress.MatchString(address)
	case "ethereum", "base", "polygon", "arbitrum", "optimism", "bsc":
		return hexAddress.MatchString(address)
	default:
		return false
	}
}
