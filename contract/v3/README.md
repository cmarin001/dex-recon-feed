# V3 mark pilot

`GET /v3/evidence/{chain}/{pool}/{asset}` returns one mark or a typed error. Solana requires the `side` query parameter and exact case. EVM requires a configured watched pool, canonical lowercase addresses and DEX Screener enabled for the USD anchor. EVM quote-side conversion uses the block-pinned token decimals and the pool-family price ratio; if the pool family lacks a verified ratio the quote-side mark is unavailable.

The mark publishes the collector's USD decimal, a compatibility numeric value for the existing engine, source, nullable source observation time, collection time, and expiry. EVM conversion to a decimal is rounded to 36 places. The chain snapshot is rechecked after the USD request and any quote-side decimal lookups. The output includes no claim of finalized state, and expires at the earlier of the provider deadline and a short canonical verification deadline.

All successful responses carry `entry: ineligible` and `reason: security_not_published`. `GET /v3/readiness/{chain}` responds 503 while entries are unavailable. Its signals distinguish raw reachability and available Solana marks. V1/V2 paths retain their original behavior. This contract does not qualify a network for cutover.

For an isolated paper pilot, create the internal network `docker network create --internal dex-recon-private`, then use `docker compose -f compose.pilot.yml up`. The Compose file publishes no host port. The sample starts the Solana exact-pool source. Provide an owner-managed EVM configuration and provider environment in a staging override to exercise configured EVM pools.
