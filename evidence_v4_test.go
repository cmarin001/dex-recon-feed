package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func replayFixture(t *testing.T, identities ...evidenceIdentity) string {
	t.Helper()
	rows := make([]candidateEnvelope, 0, len(identities))
	for _, id := range identities {
		body, err := json.Marshal(map[string]any{
			"stale": false, "assessment": "clear", "expires_at": time.Now().Add(time.Minute).UnixMilli(),
			"feed_entry": map[string]string{"chain": id.Chain, "pair": id.Pool, "token": id.Asset},
		})
		if err != nil {
			t.Fatal(err)
		}
		rows = append(rows, candidateEnvelope{Version: 4, Identity: id, Candidate: body})
	}
	data, err := json.Marshal(rows)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestCandidateVersionIdentityAndChainReadiness(t *testing.T) {
	sol := evidenceIdentity{"solana", "E6RbuozUjZshXH3sRKgCaoXPzfc7EMFiyu4HRxf6ERrH", "So11111111111111111111111111111111111111112"}
	base := evidenceIdentity{"base", "0x" + strings.Repeat("1", 40), "0x" + strings.Repeat("2", 40)}
	c := newCollector(context.Background(), nil, time.Minute, 16)
	raw := replayFixture(t, sol, base)
	var err error
	c.candidates, err = readCandidateReplay(strings.NewReader(raw), 8192)
	if err != nil {
		t.Fatal(err)
	}
	mux := routes(c)
	request := func(path string, status int) string {
		t.Helper()
		result := httptest.NewRecorder()
		mux.ServeHTTP(result, httptest.NewRequest(http.MethodGet, path, nil))
		if result.Code != status {
			t.Fatalf("%s: got %d: %s", path, result.Code, result.Body)
		}
		return result.Body.String()
	}
	body := request("/v4/candidates/solana/"+sol.Pool+"/"+sol.Asset, 200)
	var row candidateEnvelope
	if err := json.Unmarshal([]byte(body), &row); err != nil || row.Version != 4 || row.Identity != sol {
		t.Fatalf("wrong identity: %v %s", err, body)
	}
	request("/v4/candidates/base/"+base.Pool+"/"+sol.Asset, 400)
	request("/v4/readiness/base", 200)
	request("/v4/readiness/bsc", 503)
	c.candidates.expiry[sol] = time.Now().UnixMilli() - 1
	request("/v4/candidates/solana/"+sol.Pool+"/"+sol.Asset, 503)
	request("/v4/readiness/solana", 503)
	request("/v4/readiness/base", 200)
	c.candidates = nil
	if body := request("/v4/candidates/solana", 503); !strings.Contains(body, "entry_evidence_unavailable") {
		t.Fatal(body)
	}
	for _, bad := range []string{
		strings.Replace(raw, `"version":4`, `"version":3`, 1),
		strings.Replace(raw, `"token":"`+sol.Asset, `"token":"other`, 1),
		replayFixture(t, sol, sol),
	} {
		if _, err := readCandidateReplay(strings.NewReader(bad), 8192); err == nil {
			t.Fatal("accepted invalid replay")
		}
	}
}
