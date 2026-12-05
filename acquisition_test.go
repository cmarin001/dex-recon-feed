package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cmarin001/dex-recon-feed/pkg/providers"
	"github.com/cmarin001/dex-recon-feed/pkg/scheduler"
)

var liveSol = evidenceIdentity{"solana", "Czfq3xZZDmsdGdUyrNLtRhGc47cXcZtLG4crryfu44zE", "So11111111111111111111111111111111111111112"}
var liveEVM = evidenceIdentity{"base", "0x" + strings.Repeat("b", 40), "0x" + strings.Repeat("c", 40)}

func mockProduction(now time.Time) *production {
	makeMark := func(id evidenceIdentity) providers.Pool {
		return providers.Pool{Chain: id.Chain, Address: id.Pool, Base: id.Asset, BaseUSD: "1.23", Source: "dexscreener",
			Retrieved: now, AsOf: now}
	}
	return &production{maxAge: 29 * time.Second,
		chains:  map[string]bool{liveSol.Chain: true, liveEVM.Chain: true},
		targets: map[evidenceIdentity]scheduler.Priority{liveSol: scheduler.Held, liveEVM: scheduler.Watched},
		marks:   map[evidenceIdentity]providers.Pool{liveSol: makeMark(liveSol), liveEVM: makeMark(liveEVM)}}
}
func checkRoute(t *testing.T, handler http.Handler, path string, code int) []byte {
	t.Helper()
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	if rec.Code != code {
		t.Fatalf("%s: %d want %d: %s", path, rec.Code, code, rec.Body)
	}
	return rec.Body.Bytes()
}
func markPath(version string, id evidenceIdentity) string {
	return "/" + version + "/evidence/" + id.Chain + "/" + id.Pool + "/" + id.Asset
}

func TestAggregatorOutageKeepsUsableMarks(t *testing.T) {
	now := time.Now().Add(-time.Second)
	p := mockProduction(now)
	path := filepath.Join(t.TempDir(), "quota")
	if err := scheduler.Initialize(path); err != nil {
		t.Fatal(err)
	}
	l, err := scheduler.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	for _, scope := range []string{"dexscreener.keyless", "geckoterminal.keyless", "dexpaprika.keyless"} {
		if err = l.Result(scope, 429, time.Hour); err != nil {
			t.Fatal(err)
		}
	}
	p.ledger = l
	c := &collector{production: p}
	h := serviceRoutes(c, nil)
	body := checkRoute(t, h, markPath("v3", liveEVM), 200)
	var bundle evidenceBundle
	if json.Unmarshal(body, &bundle) != nil || bundle.Mark == nil || bundle.Mark.Source != "dexscreener" ||
		!bundle.Mark.CollectedAt.Equal(now) {
		t.Fatal(string(body))
	}
	body = checkRoute(t, h, markPath("v5", liveEVM), 200)
	if !strings.Contains(string(body), `"entry_eligible":false`) || !strings.Contains(string(body), `"status":"unsupported"`) {
		t.Fatal(string(body))
	}
	checkRoute(t, h, "/v4/candidates/base", 503)
}

func TestChainFailureIsolation(t *testing.T) {
	p := mockProduction(time.Now().Add(-time.Second))
	row := p.marks[liveEVM]
	row.AsOf = time.Now().Add(-time.Minute)
	p.marks[liveEVM] = row
	h := serviceRoutes(&collector{production: p}, nil)
	checkRoute(t, h, markPath("v3", liveEVM), 503)
	checkRoute(t, h, "/v3/readiness/base", 503)
	checkRoute(t, h, "/v4/readiness/base", 503)
	checkRoute(t, h, markPath("v3", liveSol), 200)
	checkRoute(t, h, "/v3/readiness/solana", 200)
}

func TestContractCompatibilityAndRestart(t *testing.T) {
	now := time.Now().Add(-time.Second)
	p := mockProduction(now)
	row := p.marks[liveEVM]
	row.Quote, row.QuoteUSD = "0x"+strings.Repeat("d", 40), "0.000"
	p.marks[liveEVM] = row
	c := newCollector(context.Background(), nil, time.Minute, 1)
	c.production = p
	h := serviceRoutes(c, nil)
	body := checkRoute(t, h, markPath("v3", liveEVM), 200)
	var wire map[string]json.RawMessage
	if json.Unmarshal(body, &wire) != nil || len(wire) != 5 || string(wire["version"]) != "3" {
		t.Fatal(string(body))
	}
	checkRoute(t, h, markPath("v3", evidenceIdentity{liveEVM.Chain, liveEVM.Pool, row.Quote}), 503)
	row.QuoteUSD = "0.2"
	id := evidenceIdentity{liveEVM.Chain, liveEVM.Pool, row.Quote}
	p.marks[id] = row
	checkRoute(t, h, markPath("v3", id), 200)
	checkRoute(t, h, "/readyz", 200)
	checkRoute(t, h, "/v4/readiness/base", 503)
	c.production = mockProduction(now.Add(-time.Minute))
	checkRoute(t, h, markPath("v3", liveEVM), 503)
}
