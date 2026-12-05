package evm

import (
	"context"
	"math/big"
)

func normalizedToken1PerToken0(raw *ratio, decimals0, decimals1 uint8) (*big.Rat, bool) {
	if raw == nil {
		return nil, false
	}
	n, okN := new(big.Int).SetString(raw.Numerator, 10)
	d, okD := new(big.Int).SetString(raw.Denominator, 10)
	if !okN || !okD || n.Sign() <= 0 || d.Sign() <= 0 {
		return nil, false
	}
	scale := func(precision uint8) *big.Int {
		return new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(precision)), nil)
	}
	return new(big.Rat).SetFrac(n.Mul(n, scale(decimals0)), d.Mul(d, scale(decimals1))), true
}

// Token1PerToken0 binds decimals to the same canonical block as the pool price.
func (f *Feed) Token1PerToken0(ctx context.Context, view Snapshot) (*big.Rat, bool) {
	c := f.chains[view.Chain]
	if c == nil || view.Pool.Price == nil {
		return nil, false
	}
	read := func(token string) (uint8, bool) {
		var reply string
		err := c.rpc.call(ctx, "eth_call", []any{
			map[string]string{"to": token, "data": "0x313ce567"},
			map[string]any{"blockHash": view.BlockHash, "requireCanonical": true},
		}, &reply)
		result, parseErr := words(reply, 1)
		if err != nil || parseErr != nil || number(result[0]).BitLen() > 8 {
			return 0, false
		}
		return uint8(number(result[0]).Uint64()), true
	}
	decimals0, ok := read(view.Pool.Token0)
	if !ok {
		return nil, false
	}
	decimals1, ok := read(view.Pool.Token1)
	if !ok {
		return nil, false
	}
	return normalizedToken1PerToken0(view.Pool.Price, decimals0, decimals1)
}
