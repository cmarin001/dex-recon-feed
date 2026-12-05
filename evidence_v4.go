package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"
)

const candidateVersion = 4
const candidatePageLimit = 24

type candidateEnvelope struct {
	Version   int              `json:"version"`
	Identity  evidenceIdentity `json:"identity"`
	Candidate json.RawMessage  `json:"candidate"`
}

type candidateState struct {
	ExpiresAt  int64  `json:"expires_at"`
	Stale      *bool  `json:"stale"`
	Assessment string `json:"assessment"`
	FeedEntry  *struct {
		Chain string `json:"chain"`
		Pool  string `json:"pair"`
		Asset string `json:"token"`
	} `json:"feed_entry"`
}

type candidateReplay struct {
	byID    map[evidenceIdentity]candidateEnvelope
	byChain map[string][]evidenceIdentity
	expiry  map[evidenceIdentity]int64
}

func validIdentity(id evidenceIdentity) bool {
	if id.Chain == "solana" {
		return address.MatchString(id.Pool) && address.MatchString(id.Asset)
	}
	return evmNetworks[id.Chain] && canonicalEVMAddress.MatchString(id.Pool) && canonicalEVMAddress.MatchString(id.Asset)
}

// Replay loads immutable, explicitly normalized offline fixtures. Replay
// cannot be combined with acquisition or used to qualify upstream providers.
func readCandidateReplay(input io.Reader, limit int64) (*candidateReplay, error) {
	data, err := io.ReadAll(io.LimitReader(input, limit+1))
	if err != nil || int64(len(data)) > limit {
		return nil, errors.New("candidate replay exceeds read budget")
	}
	var rows []candidateEnvelope
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&rows) != nil || decoder.Decode(new(any)) != io.EOF || len(rows) == 0 {
		return nil, errors.New("invalid candidate replay")
	}
	replay := &candidateReplay{make(map[evidenceIdentity]candidateEnvelope), make(map[string][]evidenceIdentity), make(map[evidenceIdentity]int64)}
	for _, row := range rows {
		id := row.Identity
		var state candidateState
		if row.Version != candidateVersion || !validIdentity(id) || replay.expiry[id] != 0 ||
			len(replay.byChain[id.Chain]) == candidatePageLimit || len(row.Candidate) > 1024*1024-4096 ||
			json.Unmarshal(row.Candidate, &state) != nil || state.Stale == nil || *state.Stale || state.ExpiresAt <= 0 ||
			(state.Assessment != "clear" && state.Assessment != "flagged" && state.Assessment != "unknown") ||
			state.FeedEntry == nil || (evidenceIdentity{state.FeedEntry.Chain, state.FeedEntry.Pool, state.FeedEntry.Asset}) != id {
			return nil, errors.New("invalid candidate fixture identity or state")
		}
		replay.byID[id] = row
		replay.byChain[id.Chain] = append(replay.byChain[id.Chain], id)
		replay.expiry[id] = state.ExpiresAt
	}
	return replay, nil
}

func candidateError(w http.ResponseWriter, status int, code string) {
	writeJSON(w, status, map[string]any{"version": candidateVersion, "error": map[string]string{"code": code}})
}

func registerCandidatesV4(mux *http.ServeMux, c *collector) {
	available := func(chain string, now time.Time) []evidenceIdentity {
		items := []evidenceIdentity{}
		if c.candidates != nil {
			for _, id := range c.candidates.byChain[chain] {
				if c.candidates.expiry[id] > now.UnixMilli() {
					items = append(items, id)
				}
			}
		}
		return items
	}
	supported := func(chain string) bool { return chain == "solana" || evmNetworks[chain] }
	mux.HandleFunc("GET /v4/readiness/{chain}", func(w http.ResponseWriter, r *http.Request) {
		chain := r.PathValue("chain")
		if !supported(chain) {
			candidateError(w, 404, "unknown_chain")
			return
		}
		status := 503
		count := len(available(chain, time.Now()))
		if count != 0 {
			status = 200
		}
		writeJSON(w, status, map[string]any{
			"version": candidateVersion, "chain": chain, "candidates_ready": count != 0, "offline_replay": c.candidates != nil,
		})
	})
	mux.HandleFunc("GET /v4/candidates/{chain}", func(w http.ResponseWriter, r *http.Request) {
		chain := r.PathValue("chain")
		if !supported(chain) {
			candidateError(w, 404, "unknown_chain")
			return
		}
		if c.candidates == nil {
			candidateError(w, 503, "entry_evidence_unavailable")
			return
		}
		writeJSON(w, 200, map[string]any{"version": candidateVersion, "chain": chain, "items": available(chain, time.Now())})
	})
	mux.HandleFunc("GET /v4/candidates/{chain}/{pool}/{asset}", func(w http.ResponseWriter, r *http.Request) {
		id := evidenceIdentity{r.PathValue("chain"), r.PathValue("pool"), r.PathValue("asset")}
		if !validIdentity(id) {
			candidateError(w, 400, "invalid_identity")
			return
		}
		if c.candidates == nil {
			candidateError(w, 503, "entry_evidence_unavailable")
			return
		}
		row, ok := c.candidates.byID[id]
		if !ok {
			candidateError(w, 404, "candidate_not_found")
			return
		}
		if c.candidates.expiry[id] <= time.Now().UnixMilli() {
			candidateError(w, 503, "candidate_expired")
			return
		}
		writeJSON(w, 200, row)
	})
}

func isLoopbackListener(addr string) bool {
	return strings.HasPrefix(addr, "127.0.0.1:") || strings.HasPrefix(addr, "[::1]:")
}
