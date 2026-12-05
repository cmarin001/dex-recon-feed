package main

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"testing"
	"time"
)

func TestV3SolanaMarkRequiresIdentityAndNeverPermitsEntry(t *testing.T) {
	c := newCollector(context.Background(), nil, time.Minute, 10)
	row := sharedFixture(t)
	row.Collected = time.Now().UTC().Add(-time.Second)
	row.Created = row.Collected.Add(-time.Hour)
	c.remember(cacheKey{row.Provider, row.Pool}, poolReading{observation: row, quotePrice: "1"})
	// Exercise the normal cache and resolver with its configured provider identity.
	c.sources = []provider{&fixtureV3Provider{row}}
	h := serviceRoutes(c, nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/v3/evidence/solana/"+row.Pool+"/"+row.Base+"?side=base", nil))
	var result evidenceBundle
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &result) != nil || result.Version != 3 ||
		result.Identity.Asset != row.Base || result.Entry != "ineligible" || result.Mark.USD != row.Price {
		t.Fatalf("unexpected response: %d %s", rec.Code, rec.Body.String())
	}
	for _, chain := range []string{"solana", "base", "ethereum", "polygon", "arbitrum", "optimism", "bsc"} {
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", "/v3/readiness/"+chain, nil))
		var state struct {
			Chain        string
			EntriesReady bool `json:"entries_ready"`
		}
		if rec.Code != 503 || json.Unmarshal(rec.Body.Bytes(), &state) != nil || state.Chain != chain || state.EntriesReady {
			t.Fatalf("unqualified chain reported ready: %d %s", rec.Code, rec.Body.String())
		}
	}
}

type fixtureV3Provider struct{ row observation }

func (p *fixtureV3Provider) name() string { return p.row.Provider }
func (p *fixtureV3Provider) pool(context.Context, string) (poolReading, error) {
	return poolReading{observation: p.row, quotePrice: "1"}, nil
}
