# EVM streaming addendum

## First implementation

The existing collector shipped Solana only. The EVM adapter adds IDs for Ethereum (1), Base (8453), Arbitrum One (42161), Optimism (10), Polygon (137) and BNB Smart Chain (56). Every chain is individually configured by the operator. Use one chain-specific WebSocket and HTTPS RPC pair per chain. A provider account can pay for multiple chains, but standard eth_subscribe subscriptions belong to a connection and an execution chain.

The first slice subscribes to newHeads and address-filtered logs. HTTP verifies the announced head and reads complete, block-hash-pinned logs before applying ordered updates. Watches initialize with block-pinned eth_call and verify that the configured factory maps the actual token pair and fee or stable parameter to the watched pool. Endpoint pairs must support EIP-1898 calls and blockHash log filters. On stream loss the collector uses bounded head polling. On a fork or a gap longer than 32 blocks it invalidates the old view and rebuilds at a new anchor. A short gap replays contiguous block logs. HTTP and WSS share a per-chain cooldown. Readiness checks reject evidence after five seconds without successful verification. Configure the sum of per-chain dispatch rates below any shared account entitlement. The current implementation stores continuity and cooldown state in memory.

| Pool family | Factory discovery | Watched state | First slice |
| --- | --- | --- | --- |
| Uniswap V2 and ABI-compatible forks verified per factory | PairCreated | Sync for raw reserves and raw ratio | Supported |
| Uniswap V3 | PoolCreated, then Initialize for a usable spot | Initialize and Swap for square-root price | Supported. Active liquidity is not token reserves. |
| Aerodrome classic | PoolCreated distinguishes stable and volatile | Sync for reserves, volatile ratio only | Supported |
| Aerodrome Slipstream and Camelot V3 | Exact deployment factory and version-specific event ABI | Protocol-specific concentrated state. Camelot V3 uses Algebra. | Separate decoders required |
| Camelot V2 | Verified Camelot factory event | Dedicated stable and volatile invariant support and event verification | Follow-on |
| Uniswap V4 | PoolManager Initialize keyed by pool ID | PoolManager events keyed by pool ID and hook policy | Follow-on |

The near-term latency target is 1 s p99 **after the reference observer sees the included block or log**. Ethereum L1's nominal 12-second slot cadence rules out an equivalent transaction-submission-to-inclusion promise. Base Flashblocks and Arbitrum sequencer feeds may expose earlier provisional data. The first slice uses EVM latest block evidence and does not implement preconfirmation or a finalized-state rail. HTTP reconciliation is deliberately on the publication path. Live provider credentials, block-lag tests and a canary are needed before claiming SLO attainment.

[Execution subscriptions](https://geth.ethereum.org/docs/interacting-with-geth/rpc/pubsub) · [Block-pinned eth_call](https://eips.ethereum.org/EIPS/eip-1898) · [Aerodrome interfaces](https://github.com/aerodrome-finance/contracts/tree/main/contracts/interfaces) · [Uniswap V3](https://github.com/Uniswap/v3-core)

## Throughput and costs

Group filtered emitters by chain, split at a conservative provider-qualified address limit, and keep a head subscription per chain. A compatibility configuration with one subscription per pool plus four factories and one head per chain requires 255 subscriptions for 250 EVM pools on one chain. Grouping 254 addresses into 40-address groups reduces that model to eight subscriptions. Actual event billing depends on delivered events and which RPCs are needed to reconcile them.

Qualify 20 total pools with 10 Solana and 10 EVM, then 500 total with 250 per ecosystem. For EVM planning, 0.02 logs/s/pool, 1,000 bytes per log, 30 days and 0.04 Alchemy CU/byte give 20.736M CU at 10 pools and 518.4M CU at 250 pools. At the current published flat $0.525/M CU, those are $10.89 and $272.16 for pool-log bytes only. Headers, queries, discovery, duplicate delivery and backup are additional. Combined with the previous Solana plan cases, the illustrative paid baseline is $10.89 plus extras if the 10-pool Solana Free allocation fits, or $59.89 plus extras with Helius Developer. At 250 Solana pools with Helius Business and 250 EVM pools, the modeled baseline is $771.16 plus extras. A 500-pool watchlist alone does not require dedicated nodes. Move to dedicated RPC or a self-hosted indexer when contracted throughput, backfill, fault tolerance or costs fail measured requirements.

[Alchemy WSS limits](https://www.alchemy.com/docs/reference/subscription-api) · [Alchemy pricing](https://www.alchemy.com/pricing) · [Helius plans](https://www.helius.dev/docs/billing/plans)
