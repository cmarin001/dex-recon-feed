// Package stream acquires narrowly scoped on-chain market observations.
package stream

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"math/big"
)

const WhirlpoolProgram = "whirLbMiicVdio4qvUfM5KAg6Ct8VwpYzGff3uctyCc"

func decodeAddress(text string) []byte {
	const alphabet = "123456789ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz"
	var value big.Int
	radix := big.NewInt(58)
	zeros := 0
	for zeros < len(text) && text[zeros] == '1' {
		zeros++
	}
	for _, ch := range text {
		i := bytes.IndexRune([]byte(alphabet), ch)
		if i < 0 {
			return nil
		}
		value.Mul(&value, radix)
		value.Add(&value, big.NewInt(int64(i)))
	}
	data := value.Bytes()
	if len(data)+zeros != 32 {
		return nil
	}
	return append(make([]byte, zeros), data...)
}

type Whirlpool struct {
	Pool      string `json:"pool"`
	MintA     string `json:"mint_a"`
	MintB     string `json:"mint_b"`
	DecimalsA int    `json:"decimals_a"`
	DecimalsB int    `json:"decimals_b"`
}

func (w Whirlpool) Valid() bool {
	a, b := decodeAddress(w.MintA), decodeAddress(w.MintB)
	return len(decodeAddress(w.Pool)) == 32 && len(a) == 32 && len(b) == 32 &&
		bytes.Compare(a, b) < 0 && w.DecimalsA >= 0 && w.DecimalsA <= 18 && w.DecimalsB >= 0 && w.DecimalsB <= 18
}

// WhirlpoolRatio decodes token B / token A from Orca's Whirlpool account.
// https://github.com/orca-so/whirlpools/blob/main/programs/whirlpool/src/state/whirlpool.rs
func (w Whirlpool) WhirlpoolRatio(owner string, data []byte) (*big.Rat, error) {
	discriminator := sha256.Sum256([]byte("account:Whirlpool"))
	if owner != WhirlpoolProgram || len(data) != 653 || !bytes.Equal(data[:8], discriminator[:8]) ||
		!w.Valid() || !bytes.Equal(data[101:133], decodeAddress(w.MintA)) ||
		!bytes.Equal(data[181:213], decodeAddress(w.MintB)) {
		return nil, errors.New("whirlpool_identity_mismatch")
	}
	var sqrt [16]byte
	for i := range sqrt {
		sqrt[i] = data[80-i]
	}
	n := new(big.Int).SetBytes(sqrt[:])
	if n.Sign() == 0 {
		return nil, errors.New("invalid_sqrt_price")
	}
	denom := new(big.Int).Lsh(big.NewInt(1), 128)
	pow := func(n int) *big.Int { return new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(n)), nil) }
	n.Mul(n, n).Mul(n, pow(w.DecimalsA))
	denom.Mul(denom, pow(w.DecimalsB))
	return new(big.Rat).SetFrac(n, denom), nil
}
