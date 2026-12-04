package main

import (
	"context"
	"os"
	"testing"
	"time"
)

func TestProviderSmoke(t *testing.T) {
	selected := os.Getenv("RECON_FEED_SMOKE_PROVIDER")
	if selected == "" {
		t.Skip("set RECON_FEED_SMOKE_PROVIDER explicitly to allow read-only upstream calls")
	}
	id, mint := os.Getenv("RECON_FEED_SMOKE_POOL"), os.Getenv("RECON_FEED_SMOKE_MINT")
	if !address.MatchString(id) || !address.MatchString(mint) {
		t.Fatal("set a Solana pool and its base mint")
	}
	var source provider
	switch selected {
	case "dexscreener":
		source = dexScreener{makeUpstream(selected, "api.dexscreener.com", "", "", 2, 2)}
	case "coingecko_demo", "coingecko_pro":
		host, header, key := "api.coingecko.com", "x-cg-demo-api-key", os.Getenv("COINGECKO_DEMO_API_KEY")
		if selected == "coingecko_pro" {
			host, header, key = "pro-api.coingecko.com", "x-cg-pro-api-key", os.Getenv("COINGECKO_PRO_API_KEY")
		}
		if key == "" {
			t.Fatal("selected CoinGecko plan requires its API credential")
		}
		cg := coingecko{makeUpstream(selected, host, header, key, 2, 2)}
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		_, err := cg.newPools(ctx)
		cancel()
		if err != nil {
			t.Fatalf("new-pool smoke: %s", reason(err))
		}
		source = cg
	default:
		t.Fatal("unknown smoke provider")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	row, err := source.pool(ctx, id)
	if err != nil {
		t.Fatalf("exact-pool smoke: %s", reason(err))
	}
	if _, err = row.forTarget(mint, "base", time.Now(), time.Minute); err != nil {
		t.Fatalf("market evidence: %s", reason(err))
	}
}
