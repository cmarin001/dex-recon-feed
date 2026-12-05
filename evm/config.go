package evm

import (
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"regexp"
	"strings"
 "github.com/cmarin001/dex-recon-feed/pkg/providers"
)

var (
	addressPattern = regexp.MustCompile(`^0x[0-9a-fA-F]{40}$`)
	hashPattern    = regexp.MustCompile(`^0x[0-9a-f]{64}$`)
	envPattern     = regexp.MustCompile(`^[A-Z][A-Z0-9_]{0,79}$`)
	chainIDs       = map[string]uint64{"ethereum": 1, "base": 8453, "arbitrum": 42161, "optimism": 10, "polygon": 137, "bsc": 56}
)

type factory struct {
	Address string `json:"address"`
	Kind    string `json:"kind"`
}
type watch struct {
	Address string `json:"address"`
	Factory string `json:"factory"`
}
type config struct {
	Chain           string    `json:"chain"`
	HTTPEnv         string    `json:"http_env"`
	WSEnv           string    `json:"ws_env"`
	MaxRPCPerSecond int       `json:"max_rpc_per_second"`
	Factories       []factory `json:"factories"`
	Pools           []watch   `json:"pools"`
	httpURL         string
	wsURL           string
}

func addr(value string) string {
	if !addressPattern.MatchString(value) {
		return ""
	}
	v := strings.ToLower(value)
	if v == "0x"+strings.Repeat("0", 40) {
		return ""
	}
	return v
}

func endpoint(name, scheme string) string {
	if !envPattern.MatchString(name) {
		return ""
	}
	u, err := url.Parse(os.Getenv(name))
	if err != nil || u.Scheme != scheme || u.Hostname() == "" || u.User != nil || u.Fragment != "" {
		return ""
	}
	return u.String()
}

func Load(path string) (*Feed, error) {return load(path,nil)}

// LoadAlchemyFree applies the production opt-in caps and requires a meter.
func LoadAlchemyFree(path string,meter Meter)(*Feed,error){
    if meter==nil{return nil,fmt.Errorf("missing EVM quota meter")}
    return load(path,meter)
}
func load(path string,meter Meter) (*Feed, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > 131072 {
		return nil, fmt.Errorf("invalid EVM configuration file")
	}
	decoder := json.NewDecoder(io.LimitReader(file, 131073))
	decoder.DisallowUnknownFields()
	var configs []config
	var extra any
	if err := decoder.Decode(&configs); err != nil || decoder.Decode(&extra) != io.EOF || len(configs) == 0 || len(configs) > len(chainIDs) {
		return nil, fmt.Errorf("invalid EVM configuration")
	}
	if meter!=nil && len(configs)!=1{return nil,fmt.Errorf("only one real-time EVM chain is allowed")}
    feed := &Feed{chains: make(map[string]*chain)}
	for _, c := range configs {
		if chainIDs[c.Chain] == 0 || feed.chains[c.Chain] != nil {
			return nil, fmt.Errorf("invalid or duplicate EVM chain")
		}
		c.httpURL, c.wsURL = endpoint(c.HTTPEnv, "https"), endpoint(c.WSEnv, "wss")
		if c.httpURL == "" || c.wsURL == "" || c.MaxRPCPerSecond < 1 || c.MaxRPCPerSecond > 100 ||
			len(c.Factories) < 1 || len(c.Factories) > 16 || len(c.Pools) > 64 {
			return nil, fmt.Errorf("invalid EVM limits or endpoint configuration for %s", c.Chain)
		}
		if meter!=nil {
            httpURL,_:=url.Parse(c.httpURL)
            wsURL,_:=url.Parse(c.wsURL)
            if len(c.Pools)==0 || len(c.Pools)>providers.AlchemyMaxRealtimePools || len(c.Factories)>1 ||
                providers.ValidateAlchemy(c.Chain,httpURL)!=nil || providers.ValidateAlchemy(c.Chain,wsURL)!=nil {
                return nil,fmt.Errorf("invalid free EVM stream configuration")
            }
        }
        factories := make(map[string]string)
		for i, f := range c.Factories {
			f.Address = addr(f.Address)
			if f.Address == "" || factories[f.Address] != "" || (f.Kind != "uniswap_v2" && f.Kind != "uniswap_v3" && f.Kind != "aerodrome") {
				return nil, fmt.Errorf("invalid EVM factory for %s", c.Chain)
			}
			factories[f.Address], c.Factories[i] = f.Kind, f
		}
		pools := make(map[string]bool)
		for i, p := range c.Pools {
			p.Address, p.Factory = addr(p.Address), addr(p.Factory)
			if p.Address == "" || factories[p.Address] != "" || pools[p.Address] || factories[p.Factory] == "" {
				return nil, fmt.Errorf("invalid EVM pool for %s", c.Chain)
			}
			pools[p.Address], c.Pools[i] = true, p
		}
		lane:=newChain(c,factories)
        lane.meter=meter
        lane.rpc.(*rpc).meter=meter
        feed.chains[c.Chain] = lane
	}
	return feed, nil
}
