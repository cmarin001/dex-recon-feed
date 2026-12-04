# ADR. Keep Recon A authoritative in-process during collector evaluation

**Status** Accepted for the v1 paper experiment.

Discovery already exposes identity-bound market statistics. The worker should reuse those statistics, with an exact-pool fallback and independent market and security freshness checks. A separate process could improve provider reuse, measurement and replay. Making it required would add an availability dependency to Recon A before production evidence exists.

Keep discovery handoff and exact-pool fallback in the existing worker. The new Go module uses a bounded in-memory cache with provider-and-pool keyed coalescing, scheduled GET polling and optional normalized JSONL capture and replay. It selects one whole provider response per observation. DEX Screener fallback uses its reported base-side USD price. CoinGecko can also serve the quote side when it reports that side's USD price. Source identity and evidence age are checked on every read.

The TypeScript adapter is default-off, Solana-only, loopback-only and paper-only. It compares outcomes without supplying decision evidence. Existing Recon B, Merge, Scanner, Rug Check and execution paths keep their current responsibilities. The Go process needs no access to their journals, wallets or credentials. Compare request counts, usable market snapshots, latency and skip reasons with the same allowlisted observation set before considering a different integration. Polling and retrieval timestamps do not establish real-time delivery or market-data age when the source timestamp is absent.

Alternatives considered were making the collector a required worker dependency, adding durable broker and cache infrastructure, and deriving quote-side USD prices from different feeds. The v1 experiment needs one process, an explicit provenance boundary and a reversible integration.
