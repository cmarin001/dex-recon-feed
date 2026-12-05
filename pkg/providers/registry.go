// Package providers contains read-only, money-free acquisition adapters.
package providers

import (
	"errors"
	"net/url"
	"strings"
	"time"

	"github.com/cmarin001/dex-recon-feed/pkg/scheduler"
)

const (
	// https://docs.dexscreener.com/api/reference
	DexMarketPerMin   = 300
	DexMetadataPerMin = 60
	DexBatch          = 30
	// https://api.geckoterminal.com/docs/v2/swagger.json
	GeckoPerMin = 8
	// https://dexpaprika.com/api/pricing
	PaprikaKeylessPerMin  = 15
	PaprikaFreePerMin     = 30
	PaprikaKeylessCredits = 10000
	PaprikaFreeCredits    = 100000
	// https://www.helius.dev/pricing and /blog/laserstream-websockets
	HeliusCredits           = 1000000
	HeliusPerSecond         = 10
	HeliusWsConnections     = 5
	HeliusSubsPerConnection = 1000
	HeliusCreditsPerMB      = 20
	// https://www.alchemy.com/docs/reference/pricing-plans
	// https://support.alchemy.com/articles/9672691060-how-are-websockets-priced
	AlchemyCredits              = 30000000
	AlchemyPerSecond            = 300
	AlchemyCUsPerByteHundredths = 4
	AlchemyMaxRealtimePools     = 4
)

type Service struct{ Provider, Host, Plan, Auth string }

func Registry() []Service {
	services := []Service{
		{"dexscreener", "api.dexscreener.com", "keyless", "none"},
		{"geckoterminal", "api.geckoterminal.com", "keyless", "none"},
		{"dexpaprika", "api.dexpaprika.com", "keyless", "none"},
		{"dexpaprika", "api.dexpaprika.com", "free", "free-key"},
		{"helius", "mainnet.helius-rpc.com", "free", "free-key"},
	}
	for _, host := range alchemyHosts {
		services = append(services, Service{"alchemy", host, "free", "free-key"})
	}
	return services
}

func ValidateDestination(provider, plan string, u *url.URL) error {
	if u == nil || u.User != nil || u.Fragment != "" || u.Port() != "" ||
		(u.Scheme != "https" && !(provider == "helius" && u.Scheme == "wss")) {
		return errors.New("destination_denied")
	}
	for _, service := range Registry() {
		if provider == service.Provider && plan == service.Plan && u.Host == service.Host {
			return nil
		}
	}
	return errors.New("destination_denied")
}

func budget(id, auth string) []scheduler.Bucket {
	minute := func(key string, max, reserved int64) scheduler.Bucket {
		return scheduler.Bucket{Key: key, Limit: scheduler.Limit{Window: time.Minute, Max: max, Reserved: reserved}}
	}
	switch id {
	case "dexscreener":
		return []scheduler.Bucket{minute("dex.market", DexMarketPerMin, 30)}
	case "geckoterminal":
		return []scheduler.Bucket{minute("gecko.ip", GeckoPerMin, 2)}
	case "dexpaprika":
		rate, credits := int64(PaprikaKeylessPerMin), int64(PaprikaKeylessCredits)
		if auth == "free" {
			rate, credits = PaprikaFreePerMin, PaprikaFreeCredits
		}
		return []scheduler.Bucket{minute("paprika."+auth, rate, 2),
			{Key: "paprika.credits." + auth, Limit: scheduler.Limit{Window: 30 * 24 * time.Hour, Max: credits, Reserved: credits / 10}}}
	}
	return nil
}

func network(provider, chain string) string {
	switch provider {
	case "geckoterminal":
		if chain == "ethereum" {
			return "eth"
		}
		if chain == "polygon" {
			return "polygon_pos"
		}
	case "dexpaprika":
		if chain == "bsc" {
			return "binance-smart-chain"
		}
	}
	return chain
}

func canonical(chain, address string) string {
	if chain == "solana" {
		return address
	}
	return strings.ToLower(address)
}

var alchemyHosts = map[string]string{
	"ethereum": "eth-mainnet.g.alchemy.com", "base": "base-mainnet.g.alchemy.com",
	"polygon": "polygon-mainnet.g.alchemy.com", "arbitrum": "arb-mainnet.g.alchemy.com",
	"optimism": "opt-mainnet.g.alchemy.com", "bsc": "bnb-mainnet.g.alchemy.com",
}

// https://www.alchemy.com/docs/reference/node-supported-chains
func ValidateAlchemy(chain string, u *url.URL) error {
	if u == nil || u.User != nil || u.Fragment != "" || u.RawQuery != "" || u.Port() != "" ||
		(u.Scheme != "https" && u.Scheme != "wss") || alchemyHosts[chain] == "" || u.Host != alchemyHosts[chain] ||
		!strings.HasPrefix(u.Path, "/v2/") || strings.Contains(strings.TrimPrefix(u.Path, "/v2/"), "/") ||
		u.Path == "/v2/" || u.Path == "/v2/demo" {
		return errors.New("destination_denied")
	}
	return nil
}

type AlchemyMeter struct{ Ledger *scheduler.Ledger }

func (m AlchemyMeter) Request(method string) error {
	// https://www.alchemy.com/docs/reference/compute-unit-costs
	cost, known := map[string]int64{"eth_chainId": 5, "eth_getBlockByNumber": 20, "eth_getLogs": 60,
		"eth_call": 26, "eth_subscribe": 10}[method]
	if !known {
		return errors.New("prohibited_rpc_method")
	}
	return m.Ledger.Acquire("alchemy.rpc", []scheduler.Bucket{
		{Key: "alchemy.throughput", Limit: scheduler.Limit{Window: time.Second, Max: AlchemyPerSecond}},
		{Key: "alchemy.credits", Limit: scheduler.Limit{Window: 31 * 24 * time.Hour, Max: AlchemyCredits}},
	}, cost, true)
}
func (m AlchemyMeter) StreamBytes(bytes int64) error {
	return m.Ledger.Acquire("alchemy.stream", []scheduler.Bucket{
		{Key: "alchemy.credits", Limit: scheduler.Limit{Window: 31 * 24 * time.Hour, Max: AlchemyCredits}},
	}, (bytes*AlchemyCUsPerByteHundredths+99)/100, true)
}
func (m AlchemyMeter) Result(scope string, status int, retry time.Duration) error {
	return m.Ledger.Result(scope, status, retry)
}
