package evm

import "testing"

func TestNormalizedRatioPreservesBothAssetOrientations(t *testing.T) {
	result, ok := normalizedToken1PerToken0(&ratio{"2000000", "1000000000000000000"}, 18, 6)
	if !ok || result.RatString() != "2" || result.Inv(result).RatString() != "1/2" {
		t.Fatalf("unexpected decimal normalization: %s", result)
	}
	if v, ok := normalizedToken1PerToken0(nil, 18, 6); ok || v != nil {
		t.Fatal("stable pool with no verified price must stay unavailable")
	}
}
