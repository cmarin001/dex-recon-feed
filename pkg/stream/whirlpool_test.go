package stream

import (
	"crypto/sha256"
	"math/big"
	"testing"
)

func TestWhirlpoolOrientationAndIdentity(t *testing.T) {
	pool := Whirlpool{
		Pool:      "Czfq3xZZDmsdGdUyrNLtRhGc47cXcZtLG4crryfu44zE",
		MintA:     "So11111111111111111111111111111111111111112",
		MintB:     "EPjFWdd5AufqSSqeM2qN1xzybapC8G4wEGGkZwyTDt1v",
		DecimalsA: 9, DecimalsB: 6,
	}
	data := make([]byte, 653)
	d := sha256.Sum256([]byte("account:Whirlpool"))
	copy(data, d[:8])
	copy(data[101:], decodeAddress(pool.MintA))
	copy(data[181:], decodeAddress(pool.MintB))
	data[73] = 1 // 1 in Q64.64
	ratio, err := pool.WhirlpoolRatio(WhirlpoolProgram, data)
	if err != nil || ratio.Cmp(big.NewRat(1000, 1)) != 0 {
		t.Fatalf("ratio=%v err=%v", ratio, err)
	}
	if _, err = pool.WhirlpoolRatio("wrong-owner", data); err == nil {
		t.Fatal("wrong venue accepted")
	}
	data[181] ^= 1
	if _, err = pool.WhirlpoolRatio(WhirlpoolProgram, data); err == nil {
		t.Fatal("wrong orientation accepted")
	}
}
