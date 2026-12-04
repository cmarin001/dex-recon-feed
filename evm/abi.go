package evm

import (
	"context"
	"encoding/hex"
	"errors"
	"math/big"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/sha3"
)

func signature(s string) string {
	h := sha3.NewLegacyKeccak256()
	_, _ = h.Write([]byte(s))
	return "0x" + hex.EncodeToString(h.Sum(nil))
}

var (
	pairCreated  = signature("PairCreated(address,address,address,uint256)")
	v3Created    = signature("PoolCreated(address,address,uint24,int24,address)")
	aeroCreated  = signature("PoolCreated(address,address,bool,address,uint256)")
	v2Sync       = signature("Sync(uint112,uint112)")
	aeroSync     = signature("Sync(uint256,uint256)")
	v3Swap       = signature("Swap(address,address,int256,int256,uint160,uint128,int24)")
	v3Initialize = signature("Initialize(uint160,int24)")
)
var errEvidence = errors.New("evm_invalid_evidence")

type head struct {
	Number    string `json:"number"`
	Hash      string `json:"hash"`
	Parent    string `json:"parentHash"`
	Timestamp string `json:"timestamp"`
}

func quantity(hexValue string) (uint64, error) {
	value, ok := strings.CutPrefix(hexValue, "0x")
	if !ok || value == "" || len(value) > 1 && value[0] == '0' {
		return 0, errEvidence
	}
	return strconv.ParseUint(value, 16, 64)
}
func (h head) valid() bool {
	_, nErr := quantity(h.Number)
	stamp, tErr := quantity(h.Timestamp)
	return nErr == nil && tErr == nil && stamp > 0 && stamp <= uint64(time.Now().Add(30*time.Second).Unix()) &&
		hashPattern.MatchString(h.Hash) && hashPattern.MatchString(h.Parent)
}

type event struct {
	Address         string   `json:"address"`
	Topics          []string `json:"topics"`
	Data            string   `json:"data"`
	BlockHash       string   `json:"blockHash"`
	BlockNumber     string   `json:"blockNumber"`
	TransactionHash string   `json:"transactionHash"`
	Index           string   `json:"logIndex"`
	Removed         bool     `json:"removed"`
}

type Pool struct {
	Address      string `json:"address"`
	Factory      string `json:"factory"`
	Kind         string `json:"kind"`
	Token0       string `json:"token0"`
	Token1       string `json:"token1"`
	Stable       *bool  `json:"stable,omitempty"`
	Reserve0     string `json:"reserve0_raw,omitempty"`
	Reserve1     string `json:"reserve1_raw,omitempty"`
	SqrtPriceX96 string `json:"sqrt_price_x96,omitempty"`
	Price        *ratio `json:"token1_raw_per_token0_raw,omitempty"`
}
type ratio struct {
	Numerator   string `json:"numerator"`
	Denominator string `json:"denominator"`
}
type Discovery struct {
	Pool            Pool   `json:"pool"`
	BlockHash       string `json:"block_hash"`
	BlockNumber     string `json:"block_number"`
	TransactionHash string `json:"transaction_hash"`
	LogIndex        string `json:"log_index"`
}

func words(data string, length int) ([][]byte, error) {
	if !strings.HasPrefix(data, "0x") || len(data) != 2+64*length {
		return nil, errEvidence
	}
	raw, err := hex.DecodeString(data[2:])
	if err != nil {
		return nil, errEvidence
	}
	w := make([][]byte, length)
	for i := range w {
		w[i] = raw[32*i : 32*(i+1)]
	}
	return w, nil
}
func number(word []byte) *big.Int { return new(big.Int).SetBytes(word) }
func wordAddress(word []byte) string {
	if len(word) != 32 || number(word[:12]).Sign() != 0 {
		return ""
	}
	return addr("0x" + hex.EncodeToString(word[12:]))
}
func (p *Pool) reserves(a, b *big.Int) {
	p.Reserve0, p.Reserve1 = a.String(), b.String()
	p.Price = nil
	if (p.Stable == nil || !*p.Stable) && a.Sign() > 0 && b.Sign() > 0 {
		r := new(big.Rat).SetFrac(b, a)
		p.Price = &ratio{r.Num().String(), r.Denom().String()}
	}
}
func (p *Pool) sqrt(v *big.Int) {
	p.SqrtPriceX96 = v.String()
	p.Price = nil
	if v.Sign() > 0 {
		r := new(big.Rat).SetFrac(new(big.Int).Mul(v, v), new(big.Int).Lsh(big.NewInt(1), 192))
		p.Price = &ratio{r.Num().String(), r.Denom().String()}
	}
}
func (p *Pool) apply(e event) error {
	switch p.Kind {
	case "uniswap_v2", "aerodrome":
		topic, bits := v2Sync, 112
		if p.Kind == "aerodrome" {
			topic, bits = aeroSync, 256
		}
		if len(e.Topics) != 1 || e.Topics[0] != topic {
			return errEvidence
		}
		w, err := words(e.Data, 2)
		if err != nil {
			return err
		}
		a, b := number(w[0]), number(w[1])
		if a.BitLen() > bits || b.BitLen() > bits {
			return errEvidence
		}
		p.reserves(a, b)
	case "uniswap_v3":
		var length, index int
		switch e.Topics[0] {
		case v3Initialize:
			if len(e.Topics) != 1 {
				return errEvidence
			}
			length, index = 2, 0
		case v3Swap:
			if len(e.Topics) != 3 {
				return errEvidence
			}
			length, index = 5, 2
		default:
			return errEvidence
		}
		w, err := words(e.Data, length)
		if err != nil {
			return err
		}
		v := number(w[index])
		if v.Sign() == 0 || v.BitLen() > 160 {
			return errEvidence
		}
		p.sqrt(v)
	default:
		return errEvidence
	}
	return nil
}

func discoveryEvent(kind string, e event) (Discovery, error) {
	var topic string
	var nt, nw, addrIndex int
	switch kind {
	case "uniswap_v2":
		topic, nt, nw, addrIndex = pairCreated, 3, 2, 0
	case "uniswap_v3":
		topic, nt, nw, addrIndex = v3Created, 4, 2, 1
	case "aerodrome":
		topic, nt, nw, addrIndex = aeroCreated, 4, 2, 0
	default:
		return Discovery{}, errEvidence
	}
	if len(e.Topics) != nt || e.Topics[0] != topic {
		return Discovery{}, errEvidence
	}
	w, err := words(e.Data, nw)
	if err != nil {
		return Discovery{}, err
	}
	p := Pool{Kind: kind, Factory: addr(e.Address), Address: wordAddress(w[addrIndex])}
	if !hashPattern.MatchString(e.Topics[1]) || !hashPattern.MatchString(e.Topics[2]) {
		return Discovery{}, errEvidence
	}
	tokens, err := words(e.Topics[1]+strings.TrimPrefix(e.Topics[2], "0x"), 2)
	if err != nil {
		return Discovery{}, err
	}
	p.Token0, p.Token1 = wordAddress(tokens[0]), wordAddress(tokens[1])
	if p.Address == "" || p.Factory == "" || p.Token0 == "" || p.Token1 == "" || p.Token0 == p.Token1 {
		return Discovery{}, errEvidence
	}
	if kind == "aerodrome" {
		w, err := words(e.Topics[3], 1)
		if err != nil || number(w[0]).BitLen() > 1 {
			return Discovery{}, errEvidence
		}
		stable := number(w[0]).Sign() != 0
		p.Stable = &stable
	}
	return Discovery{p, e.BlockHash, e.BlockNumber, e.TransactionHash, e.Index}, nil
}

func (c *chain) readPool(ctx context.Context, h head, w watch) (Pool, error) {
	p := Pool{Address: w.Address, Factory: w.Factory, Kind: c.factories[w.Factory]}
	call := func(method string, length int) ([][]byte, error) {
		var data string
		err := c.rpc.call(ctx, "eth_call", []any{
			map[string]string{"to": w.Address, "data": signature(method)[:10]},
			map[string]any{"blockHash": h.Hash, "requireCanonical": true},
		}, &data)
		if err != nil {
			return nil, err
		}
		return words(data, length)
	}
	for _, field := range []struct {
		method string
		value  *string
	}{
		{"factory()", &p.Factory}, {"token0()", &p.Token0}, {"token1()", &p.Token1},
	} {
		v, err := call(field.method, 1)
		if err != nil {
			return Pool{}, err
		}
		*field.value = wordAddress(v[0])
	}
	if p.Factory != w.Factory || p.Token0 == "" || p.Token1 == "" || p.Token0 == p.Token1 {
		return Pool{}, errEvidence
	}
	memberSelector := "getPair(address,address)"
	args := strings.Repeat("0", 24) + p.Token0[2:] + strings.Repeat("0", 24) + p.Token1[2:]
	if p.Kind == "uniswap_v3" {
		v, err := call("fee()", 1)
		if err != nil {
			return Pool{}, err
		}
		if number(v[0]).BitLen() > 24 {
			return Pool{}, errEvidence
		}
		memberSelector = "getPool(address,address,uint24)"
		args += hex.EncodeToString(v[0])
	}
	if p.Kind == "aerodrome" {
		v, err := call("stable()", 1)
		if err != nil {
			return Pool{}, err
		}
		if number(v[0]).BitLen() > 1 {
			return Pool{}, errEvidence
		}
		stable := number(v[0]).Sign() != 0
		p.Stable = &stable
		memberSelector = "getPool(address,address,bool)"
		args += hex.EncodeToString(v[0])
	}
	var member string
	if err := c.rpc.call(ctx, "eth_call", []any{
		map[string]string{"to": p.Factory, "data": signature(memberSelector)[:10] + args},
		map[string]any{"blockHash": h.Hash, "requireCanonical": true},
	}, &member); err != nil {
		return Pool{}, err
	}
	vMember, err := words(member, 1)
	if err != nil || wordAddress(vMember[0]) != p.Address {
		return Pool{}, errEvidence
	}
	if p.Kind == "uniswap_v3" {
		v, err := call("slot0()", 7)
		if err != nil {
			return Pool{}, err
		}
		value := number(v[0])
		if value.BitLen() > 160 {
			return Pool{}, errEvidence
		}
		p.sqrt(value)
		return p, nil
	}
	v, err := call("getReserves()", 3)
	if err != nil {
		return Pool{}, err
	}
	a, b := number(v[0]), number(v[1])
	if p.Kind == "uniswap_v2" && (a.BitLen() > 112 || b.BitLen() > 112) {
		return Pool{}, errEvidence
	}
	p.reserves(a, b)
	return p, nil
}
