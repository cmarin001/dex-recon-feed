# Recon Feed HTTP contract v1

A successful exact-pool GET returns a record with `version: 1`. All addresses are case-sensitive Solana identifiers in base58 form. Returned chain, pool, base and quote are validated from one provider response. The base and quote must differ. The requested side must match `tracked_mint`. Omitting both query fields requests the base side.

| Fields | Meaning |
| --- | --- |
| `indicative_price_usd` | USD per whole unit of the tracked mint. Strictly positive. |
| `liquidity_usd` | Provider-reported pool USD liquidity or reserve. Nonnegative. |
| `volume_1h_usd` | Provider-reported rolling one-hour USD volume. Nonnegative. |
| `pool_created_at` | Reported pool creation time, RFC 3339. |
| `provider_observed_at` | Source observation time, RFC 3339 or null. Both v1 upstreams leave this null because these endpoint responses supply no documented observation timestamp. |
| `collected_at` | UTC time when the collector completed the upstream read and decoded the payload. It remains fixed across cache hits and replay. |
| `freshness` | `retrieval_only` with null source time or `provider_timestamped` with a source time. A successful response has passed the configured age check. |

The three market amounts are decimal strings. The numeric lexemes from upstream JSON numbers are retained without a binary floating-point round trip. Literal zero liquidity and volume are valid. Missing, invalid, or unpriced evidence fails the read. No fields are combined across providers. An indicative price is a market observation and cannot authorize an order or substitute for an executable swap quote.

Timestamps must satisfy creation ≤ observation (if present) ≤ collection ≤ now. Freshness is measured from the oldest relevant observation timestamp. Without a source observation timestamp, it only measures time since retrieval and cannot establish how long upstream data had been cached. Live providers can return stale evidence later even when the collector is reachable.

HTTP 400 returns `invalid_request`. HTTP 503 returns `{version:1,error:{code,causes?}}`. A lookup may exhaust providers with `no_usable_source`; its ordered `causes` contains bounded provider names and reason codes. Invalid payload, identity mismatch, invalid time, stale data, no match, quota, timeout, and transport errors are separately identified. Health routes return their own simple boolean shapes.

The [schema](response.schema.json) defines the wire shape. The Go and TypeScript validators enforce cross-field, numeric and freshness rules at runtime. This repository owns [the canonical v1 fixtures](fixtures). The DEX Orchestrator TypeScript suite keeps a checked-in copy of those fixtures so it can run offline from its own checkout.
