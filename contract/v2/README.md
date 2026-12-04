# EVM evidence contract v2

EVM collection is enabled explicitly. Default Solana v1 routes retain their original wire contract. These read-only EVM routes are available when configured:

- `GET /v2/evm/pools/{chain}/{pool}` returns a canonical-block-derived, unfinalized pool snapshot.
- `GET /v2/evm/discovery/{chain}` returns recent factory-created pool candidates.
- Unknown chain or watchlist paths return HTTP 404. An unresolved reconciliation or expired verification returns HTTP 503 with a typed error.

Pool identity includes the configured chain and its numeric EIP-155 chain ID, the pool, verified factory, token0, token1 and pool family. EVM addresses are lowercase. Block number and log index are RPC hex quantities. Amounts are decimal integer strings. `token1_raw_per_token0_raw` is an exact fraction in raw token units. Decimal normalization and USD conversion belong to future evidence fields. A stable Aerodrome pool exposes raw reserves without a constant-product spot ratio. Uniswap V3 exposes its square-root price without inventing reserves from concentrated liquidity. Neither field is a swap quote.

`retrieval_ts` records when the collector last verified its canonical view. `verification_age_ms` is the age of that verification. `source_observation_ts` and `staleness_ms` are null because this wire version does not claim verified event wall-clock lag. `block_timestamp` is emitted separately. `latest_unfinalized` means the RPC-canonical head can still reorganize. A lagging HTTP backend, disconnected stream or conflicting log can interrupt service. A successful HTTP reconciliation can restore current block-derived evidence.

Discovery is a bounded in-memory window (up to 256 events). `anchor_block_hash` and `anchor_block_number` identify its start. `complete_since_anchor` describes the configured factory filters and becomes false when the window truncates. A changed anchor after rebootstrap means callers must treat previous history as potentially incomplete or reorged. A factory event proves creation. Initialization, funding, and routability are separate checks.
