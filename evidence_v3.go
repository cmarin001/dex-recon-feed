package main

import (
	"context"
	"net/http"
	"regexp"
	"strconv"
	"time"

	"github.com/cmarin001/dex-recon-feed/evm"
)

const evidenceVersion = 3

var canonicalEVMAddress = regexp.MustCompile("^0x[0-9a-f]{40}$")

type evidenceIdentity struct {
	Chain string `json:"chain"`
	Pool  string `json:"pool"`
	Asset string `json:"asset"`
}

type evidenceMark struct {
	USD         string     `json:"usd"`
	USDNumber   float64    `json:"usd_number"`
	Source      string     `json:"source"`
	ObservedAt  *time.Time `json:"observed_at"`
	CollectedAt time.Time  `json:"collected_at"`
	UsableUntil time.Time  `json:"usable_until"`
}

type evidenceBundle struct {
	Version  int              `json:"version"`
	Identity evidenceIdentity `json:"identity"`
	Entry    string           `json:"entry"`
	Reason   string           `json:"reason"`
	Mark     *evidenceMark    `json:"mark"`
}

var evmNetworks = map[string]bool{
	"ethereum": true, "base": true, "polygon": true,
	"arbitrum": true, "optimism": true, "bsc": true,
}

func writeEvidenceError(w http.ResponseWriter, status int, code string) {
	writeJSON(w, status, map[string]any{"version": evidenceVersion, "error": map[string]string{"code": code}})
}

func registerEvidenceV3(mux *http.ServeMux, c *collector, feed *evm.Feed) {
	mux.HandleFunc("GET /v3/readiness/{chain}", func(w http.ResponseWriter, r *http.Request) {
		chain := r.PathValue("chain")
		now := time.Now()
		marksReady := false
		rawReady := false
		switch {
		case chain == "solana":
			marksReady = c.ready(now)
			rawReady = marksReady
		case evmNetworks[chain]:
			rawReady = feed != nil && feed.ChainReady(chain, now)
		default:
			writeEvidenceError(w, 404, "unknown_chain")
			return
		}
		status:=http.StatusServiceUnavailable
        if c.production!=nil {
            marksReady=c.production.chainReady(chain,now)
            if marksReady {status=http.StatusOK}
        }
        writeJSON(w, status, map[string]any{
			"version": evidenceVersion, "chain": chain, "raw_ready": rawReady,
			"marks_ready": marksReady, "entries_ready": false,
		})
	})

	mux.HandleFunc("GET /v3/evidence/{chain}/{pool}/{asset}", func(w http.ResponseWriter, r *http.Request) {
		id := evidenceIdentity{r.PathValue("chain"), r.PathValue("pool"), r.PathValue("asset")}
		if c.production!=nil {
            if !validIdentity(id) {writeEvidenceError(w,400,"invalid_identity");return}
            if r.URL.Query().Has("side") {writeEvidenceError(w,400,"explicit_orientation_unsupported");return}
            mark,ok:=c.production.mark(id,time.Now())
            if !ok {writeEvidenceError(w,503,"mark_unavailable_or_expired");return}
            writeJSON(w,200,evidenceBundle{Version:3,Identity:id,Entry:"ineligible",Reason:"security_not_published",Mark:&mark})
            return
        }
        if evmNetworks[id.Chain] {
			if !canonicalEVMAddress.MatchString(id.Pool) || !canonicalEVMAddress.MatchString(id.Asset) {
				writeEvidenceError(w, 400, "invalid_identity")
				return
			}
			if feed == nil {
				writeEvidenceError(w, 503, "feed_unavailable")
				return
			}
			raw, code := feed.Pool(id.Chain, id.Pool, time.Now())
			if code != "" {
				writeEvidenceError(w, 503, code)
				return
			}
			if id.Asset != raw.Pool.Token0 && id.Asset != raw.Pool.Token1 {
				writeEvidenceError(w, 409, "identity_mismatch")
				return
			}
			ctx, cancel := context.WithTimeout(r.Context(), 4*time.Second)
			defer cancel()
			mark, err := c.evmMark(ctx, id, raw, feed)
			if err != nil {
				writeEvidenceError(w, 503, reason(err))
				return
			}
			writeJSON(w, 200, evidenceBundle{Version: evidenceVersion, Identity: id,
				Entry: "ineligible", Reason: "security_not_published", Mark: mark})
			return
		}
		if id.Chain != "solana" || !address.MatchString(id.Pool) || !address.MatchString(id.Asset) {
			writeEvidenceError(w, 400, "invalid_identity")
			return
		}
		side := r.URL.Query().Get("side")
		if side != "" && side != "base" && side != "quote" {
			writeEvidenceError(w, 400, "invalid_orientation")
			return
		}
		row, err := c.resolve(r.Context(), id.Pool, id.Asset, side)
		if err != nil {
			writeEvidenceError(w, 503, reason(err))
			return
		}
		eligibilityTime := row.Collected
		if row.ProviderObserved != nil {
			eligibilityTime = *row.ProviderObserved
		}
		number, err := strconv.ParseFloat(row.Price, 64)
		until := eligibilityTime.Add(c.maxAge)
		now := time.Now()
		if err != nil || number <= 0 || !now.Before(until) {
			writeEvidenceError(w, 503, "unusable_mark")
			return
		}
		writeJSON(w, 200, evidenceBundle{
			Version: evidenceVersion, Identity: id, Entry: "ineligible", Reason: "security_not_published",
			Mark: &evidenceMark{USD: row.Price, USDNumber: number, Source: row.Provider,
				ObservedAt: row.ProviderObserved, CollectedAt: row.Collected, UsableUntil: until},
		})
	})
}
