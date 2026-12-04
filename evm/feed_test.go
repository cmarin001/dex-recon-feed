package evm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

const poolAddr = "0x1111111111111111111111111111111111111111"
const factoryAddr = "0x2222222222222222222222222222222222222222"
const token0 = "0x3333333333333333333333333333333333333333"
const token1 = "0x4444444444444444444444444444444444444444"

func word(n int) string                 { return fmt.Sprintf("%064x", n) }
func addressWord(address string) string { return strings.Repeat("0", 24) + address[2:] }
func hash(n int) string                 { return "0x" + word(n) }
func header(n, parent int) head {
	return head{fmt.Sprintf("0x%x", n), hash(n), hash(parent), fmt.Sprintf("0x%x", time.Now().Unix())}
}
func syncEvent(h head, a, b int) event {
	return event{Address: poolAddr, Topics: []string{v2Sync}, Data: "0x" + word(a) + word(b), BlockHash: h.Hash,
		BlockNumber: h.Number, TransactionHash: hash(700), Index: "0x1"}
}
func newPair(h head) event {
	return event{Address: factoryAddr, Topics: []string{pairCreated, "0x" + addressWord(token0), "0x" + addressWord(token1)},
		Data: "0x" + addressWord(poolAddr) + word(1), BlockHash: h.Hash, BlockNumber: h.Number, TransactionHash: hash(800), Index: "0x0"}
}

type mockCaller func(string, []any) (any, error)

func (m mockCaller) call(_ context.Context, method string, params []any, out any) error {
	value, err := m(method, params)
	if err != nil {
		return err
	}
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, out)
}

func TestStateAndDiscoveryReconcile(t *testing.T) {
	c := newChain(config{Chain: "base", MaxRPCPerSecond: 100, Factories: []factory{{factoryAddr, "uniswap_v2"}}, Pools: []watch{{poolAddr, factoryAddr}}}, map[string]string{factoryAddr: "uniswap_v2"})
	f := &Feed{map[string]*chain{"base": c}}
	current := header(10, 9)
	c.rpc = mockCaller(func(method string, params []any) (any, error) {
		switch method {
		case "eth_getBlockByNumber":
			return current, nil
		case "eth_getLogs":
			if params[0].(map[string]any)["blockHash"] != current.Hash {
				t.Fatal("log query not pinned")
			}
			if current.Number == "0xb" {
				return []event{syncEvent(current, 4, 20), newPair(current)}, nil
			}
			return []event{}, nil
		case "eth_call":
			if params[1].(map[string]any)["blockHash"] != current.Hash ||
				params[1].(map[string]any)["requireCanonical"] != true {
				t.Fatal("state query not pinned")
			}
			query := params[0].(map[string]string)
			switch query["data"][:10] {
			case signature("factory()")[:10]:
				return "0x" + addressWord(factoryAddr), nil
			case signature("token0()")[:10]:
				return "0x" + addressWord(token0), nil
			case signature("token1()")[:10]:
				return "0x" + addressWord(token1), nil
			case signature("getPair(address,address)")[:10]:
				return "0x" + addressWord(poolAddr), nil
			case signature("getReserves()")[:10]:
				return "0x" + word(2) + word(6) + word(0), nil
			}
		}
		return nil, fmt.Errorf("unexpected %s", method)
	})
	if err := c.synchronize(t.Context()); err != nil {
		t.Fatal(err)
	}
	first, code := f.Pool("base", poolAddr, time.Now())
	if code != "" || first.Pool.Price.Numerator != "3" || first.SourceObservationTS != nil || first.StalenessMS != nil {
		t.Fatalf("%+v %s", first, code)
	}
	current = header(11, 10)
	if err := c.synchronize(t.Context()); err != nil {
		t.Fatal(err)
	}
	updated, code := f.Pool("base", poolAddr, time.Now())
	if code != "" || updated.Pool.Reserve1 != "20" || updated.Pool.Price.Numerator != "5" {
		t.Fatalf("%+v %s", updated, code)
	}
	discoveries, code := f.Discoveries("base", time.Now())
	if code != "" || discoveries.AnchorBlockNumber != "0xa" || len(discoveries.Events) != 1 || !discoveries.CompleteSinceAnchor {
		t.Fatalf("%+v %s", discoveries, code)
	}
	_, code = f.Pool("base", poolAddr, time.Now().Add(6*time.Second))
	if code != "stale_evidence" {
		t.Fatal(code)
	}
	current.Hash = hash(1000)
	current.Parent = hash(999)
	if err := c.synchronize(t.Context()); err != nil {
		t.Fatal(err)
	}
	reorg, code := f.Pool("base", poolAddr, time.Now())
	discoveries, _ = f.Discoveries("base", time.Now())
	if code != "" || reorg.BlockHash != hash(1000) || reorg.Pool.Reserve1 != "6" ||
		len(discoveries.Events) != 1 || discoveries.Events[0].BlockHash != hash(1000) || discoveries.AnchorBlockHash != hash(1000) {
		t.Fatalf("%+v %+v", reorg, discoveries)
	}
}

func TestDecoderPreservesExactDomain(t *testing.T) {
	p := Pool{Kind: "uniswap_v3"}
	q96 := new(big.Int).Lsh(big.NewInt(1), 96)
	e := event{Topics: []string{v3Initialize}, Data: fmt.Sprintf("0x%064x%s", q96, word(0))}
	if err := p.apply(e); err != nil || p.Price.Numerator != "1" || p.Price.Denominator != "1" || p.Reserve0 != "" {
		t.Fatalf("%+v %v", p, err)
	}
	stable := true
	p = Pool{Kind: "aerodrome", Stable: &stable}
	e = event{Topics: []string{aeroSync}, Data: "0x" + word(3) + word(4)}
	if err := p.apply(e); err != nil || p.Price != nil || p.Reserve1 != "4" {
		t.Fatalf("%+v %v", p, err)
	}
	e.Data = "0x" + word(3)
	if !errors.Is(p.apply(e), errEvidence) {
		t.Fatal("accepted malformed ABI")
	}
}

func TestSubscriptionChainAndRemovedNotification(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer s.CloseNow()
		for range 3 {
			_, data, err := s.Read(r.Context())
			if err != nil {
				return
			}
			var q request
			if json.Unmarshal(data, &q) != nil {
				return
			}
			result := map[int]string{1: "0x2105", 2: "heads", 3: "logs"}[q.ID]
			reply, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": q.ID, "result": result})
			if s.Write(r.Context(), websocket.MessageText, reply) != nil {
				return
			}
		}
		e := syncEvent(header(10, 9), 1, 2)
		e.Removed = true
		reply, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "method": "eth_subscription",
			"params": map[string]any{"subscription": "logs", "result": e}})
		_ = s.Write(r.Context(), websocket.MessageText, reply)
	}))
	defer server.Close()
	c := newChain(config{Chain: "base", wsURL: strings.Replace(server.URL, "https:", "wss:", 1),
		MaxRPCPerSecond: 10, Factories: []factory{{factoryAddr, "uniswap_v2"}}}, map[string]string{factoryAddr: "uniswap_v2"})
	c.client = server.Client()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	wake := make(chan struct{}, 1)
	_, _ = c.stream(ctx, wake)
	if !c.invalid || c.generation != 1 {
		t.Fatalf("removed event failed to invalidate: %+v", c.current)
	}
	if len(wake) != 1 {
		t.Fatal("expected coalesced synchronization signal")
	}
}

func TestRPCThrottlePreservesCooldown(t *testing.T) {
	attempts := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		w.Header().Set("Retry-After", "120")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer server.Close()
	r := rpc{url: server.URL, client: server.Client()}
	for range 2 {
		var out string
		if err := r.call(t.Context(), "eth_chainId", []any{}, &out); !errors.Is(err, errCooldown) {
			t.Fatal(err)
		}
	}
	if attempts != 1 || time.Until(r.cooldown) < 119*time.Second {
		t.Fatalf("attempts=%d cooldown=%v", attempts, r.cooldown)
	}
}

func TestHTTPBehindStreamCannotExtendVerification(t *testing.T) {
	c := newChain(config{Chain: "ethereum", MaxRPCPerSecond: 10, Factories: []factory{{factoryAddr, "uniswap_v2"}}},
		map[string]string{factoryAddr: "uniswap_v2"})
	old := header(100, 99)
	at := time.Now().Add(-6 * time.Second)
	c.current = view{head: old, verified: at}
	c.announced = header(101, 100)
	c.rpc = mockCaller(func(method string, params []any) (any, error) {
		if method == "eth_getBlockByNumber" && params[0] == "latest" {
			return old, nil
		}
		t.Fatalf("unexpected request %s", method)
		return nil, errEvidence
	})
	if err := c.synchronize(t.Context()); !errors.Is(err, errTransport) {
		t.Fatal(err)
	}
	if !c.current.verified.Equal(at) || c.isReady(time.Now()) {
		t.Fatal("lagging HTTP backend advanced freshness")
	}
	c.extendCooldown(time.Now().Add(time.Minute))
	if err := c.synchronize(t.Context()); !errors.Is(err, errCooldown) {
		t.Fatal(err)
	}
}
