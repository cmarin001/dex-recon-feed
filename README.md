# DEX Recon Feed

A standalone Go 1.24 module for read-only Solana pool evidence. It runs scheduled discovery and serves exact-pool reads. The [DEX Orchestrator worker](https://github.com/cmarin001/dex-orchestrator) can compare it in paper shadow mode over the v1 HTTP contract.

## Run

From the repository root:

```sh
go test -race ./...
go run . -coingecko demo -dexscreener
```

Supply `COINGECKO_DEMO_API_KEY` through your local environment when using Demo. `-coingecko pro` requires an eligible paid plan and `COINGECKO_PRO_API_KEY`. Both plans are disabled by default. `-dexscreener` explicitly enables the exact-pool fallback and can also run alone. `-watch` accepts up to 20 comma-separated Solana pool addresses for scheduled reads. The default poll interval is one minute. The collector polls the first new-pools page and seeds its exact-pool cache from usable rows.

| Source | Host | Documented reads | Limits |
| --- | --- | --- | --- |
| CoinGecko Demo Onchain, powered by GeckoTerminal | `api.coingecko.com` | `GET /api/v3/onchain/networks/solana/new_pools`, `GET /api/v3/onchain/networks/solana/pools/{address}` | The current Demo documentation lists 100 calls/minute and the pricing page lists 10,000 monthly calls. |
| CoinGecko Pro Onchain | `pro-api.coingecko.com` | Same paths with the Pro key header on the Pro host | Account plan governs the limits and endpoint access. |
| DEX Screener | `api.dexscreener.com` | `GET /latest/dex/pairs/solana/{pairId}` | The endpoint reference lists 300 calls/minute. Check your account terms. |

The collector uses the authenticated CoinGecko Onchain APIs. The separate public GeckoTerminal beta has its own quota and remains the worker's existing in-process upstream. Host selection is fixed by the enabled adapters. Upstream redirects and environment proxies are disabled. No credentials appear in request URLs or logs.

Each provider defaults to 20 requests per rolling minute and 200 per UTC day, shared across scheduled and on-demand work in this process. All attempted upstream requests count, including failed responses. Lower `-requests-per-minute` and `-requests-per-day` to fit the plan and leave room for every other client using the same allocation. The local counters reset on process restart and do not coordinate across instances. A 429 cools down that provider using `Retry-After` seconds or an HTTP date, with a one-minute default when the header provides no future time. A later poll can retry. The collector makes no inline retries and tries at most one exact request per configured provider per resolution. Cache hits keep the original collection time.

[Demo discovery](https://docs.coingecko.com/demo/reference/latest-pools-network) · [Demo exact pool](https://docs.coingecko.com/demo/reference/pool-address) · [Pro discovery](https://docs.coingecko.com/reference/latest-pools-network) · [Pro exact pool](https://docs.coingecko.com/reference/pool-address) · [CoinGecko limits](https://docs.coingecko.com/docs/errors-and-rate-limits) · [CoinGecko plans](https://www.coingecko.com/en/api/pricing) · [Public GeckoTerminal limits](https://support.coingecko.com/articles/6867086195-does-geckoterminal-have-an-api) · [DEX Screener reference](https://docs.dexscreener.com/api/reference)

## Endpoints and captures

- `GET /v1/pools/solana/{pool}` defaults to the pool's base mint. Supply both `tracked_mint` and `side` for an explicit identity check.
- `GET /healthz` returns process health.
- `GET /readyz` returns 200 once at least one usable, unexpired observation is cached or replayable. It returns 503 otherwise. Readiness does not test upstreams or guarantee a specific pool.
- `-capture path.jsonl` writes normalized observations to a new mode-0600 file, bounded by `-max-file-bytes` (default 1 MiB). When a new line would exceed the budget it is skipped. Check upstream terms before retaining or sharing captures.
- `go run . -replay path.jsonl` uses the same endpoints offline with original timestamps and no provider traffic. The latest valid record per pool and side is indexed. Stale evidence returns an error under the configured `-max-age` rather than acquiring a newer timestamp.

The listener defaults to `127.0.0.1:8876`. The v1 service has no remote authentication. Run the companion in the same local network namespace as the worker for the shadow experiment.

[Wire contract](contract/v1/README.md) · [JSON Schema](contract/v1/response.schema.json) · [ADR](ADR.md)

## Opt-in shadow and smoke

For a local paper worker, set `RECON_FEED_SHADOW=true` and optionally `RECON_FEED_URL=http://127.0.0.1:8876`. The adapter permits an HTTP loopback origin only, uses a 1.25-second timeout and at most two concurrent requests, and validates the exact base orientation. The worker uses its in-process data for decisions. The comparison event `recon.feed_shadow` exposes counts, duration, usable evidence and skip reasons for both paths, plus equality of comparable values. Local request count covers the target-scoped Recon A market fetch. Discovery and the existing market mark are reported by the worker's existing provider logs. Local duration includes the separate mark. Feed count is loopback attempts; the collector logs actual upstream requests separately. A usable market snapshot can still fail strategy, freshness at Merge, or security gates.

The smoke test issues one documented exact-pool GET for DEX Screener or one discovery GET and one exact-pool GET for CoinGecko. Run it only for a permitted account and a known existing pool and base mint:

```sh
RECON_FEED_SMOKE_PROVIDER=dexscreener \
RECON_FEED_SMOKE_POOL='<pool>' RECON_FEED_SMOKE_MINT='<base mint>' \
go test -run '^TestProviderSmoke$' -count=1 -v .
```

For CoinGecko, use `coingecko_demo` or `coingecko_pro` and the matching key. CI runs offline.

## Verification at the pinned revision

The Solana handoff fixture made one discovery-list request and zero target-scoped GeckoTerminal requests. Recon B was fresh and the candidate reached Scanner. The fixture then stopped at Rug Check with `risk_not_clear`. In a paired offline run, both paths returned one usable snapshot. Local Recon A and its mark took 0.15 ms with zero target-scoped GeckoTerminal requests, and the mocked shadow HTTP request took 2.84 ms. The values matched. With the collector unavailable, the same fixture reached Scanner and logged the shadow transport failure.

A local Go HTTP server replayed one shared fixture. The TypeScript shadow client made one loopback request, obtained one usable snapshot, and matched the three numeric market values against the fixture reference. The single loopback measurement was 21.03 ms. The reference was supplied by the test, so it has no measured provider latency. Separate mocked runs yielded one usable snapshot in three HTTP attempts, then reported `no_usable_source` and `unavailable`; both failures left the authoritative evidence untouched.

The optional DEX Screener provider smoke was attempted and returned a transport error before an HTTP response. CoinGecko live smoke requires the selected plan's credential and was not run. The comparison above uses offline evidence and provides no current upstream success rate.

## EVM streaming

Run the EVM adapter by itself or alongside the existing collector:

```sh
go run . -evm-config examples/evm.json
```

Supply the HTTPS and WSS endpoint environment variables specified in the JSON file. Use different chain-specific endpoint pairs for different networks. Use exact factory deployments and verified pool addresses. Keep secrets in endpoint environment variables, and use provider-approved dispatch limits.

[EVM configuration, scope and capacity](docs/evm-streaming.md) · [EVM v2 endpoints](contract/v2/README.md)

## Engine boundary migration

The Recon A, B and C prompts are versioned in [prompts](prompts/).
The pinned [legacy recon references](docs/migration/legacy-engine/) document
behavior to preserve while porting acquisition to Go. The [v4 candidate
contract](contract/v4/) currently supports offline replay. Production
candidate readiness stays false until complete market, security and strategy
evidence has been qualified per chain.


## Free-only production acquisition

Load `examples/production.json` as the admission configuration. Initialize
a new volume once with `-initialize-quota-ledger -quota-ledger=/state/quota.json`.
Run with `-production-config=/config/production.json -quota-ledger=/state/quota.json`
or use `compose.production.yml`. The state directory must be writable by the
collector UID. Do not initialize a replacement ledger to bypass an existing
quota window. Share the ledger volume across any replicas on the same egress IP.
Only the holder of the outbound lease dispatches requests.

The production mode serves cached exact-pool indicative marks on v3 and per-field
diagnostics on v5. Candidate eligibility remains disabled where required security
and strategy evidence has not been qualified. Helius and Alchemy are optional.
Use dedicated credentials for an independently verified free-only account.
The existing EVM opt-in is capped at one chain, one factory and four pools.
It cannot replace the base cached coverage. Public Solana RPC and legacy direct
provider flags are not available in the production process.

The optional metadata sidecar is egress-isolated in Compose. Server mode applies
the public-only guard by default. Keep this profile off until network policy
permits only approved HTML destinations. Its local token is separate from any
provider credential. Metadata cannot enter a trading bundle.
