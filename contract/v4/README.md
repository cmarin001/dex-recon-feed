# Candidate evidence v4

This is the replay contract for collector-only engine integration. The v3
exact USD mark endpoint continues to serve qualified indicative marks.

| Method | Path | Success |
|---|---|---|
| GET | `/v4/readiness/{chain}` | Version, chain, readiness, and offline replay flag |
| GET | `/v4/candidates/{chain}` | Version, chain and up to 24 unexpired identities |
| GET | `/v4/candidates/{chain}/{pool}/{asset}` | Version, exact identity and candidate |

An identity is `{chain,pool,asset}`. Solana identities are case-sensitive.
Ethereum, Base, Polygon, Arbitrum, Optimism and BSC use lowercase hex
identities. Responses distinguish invalid identity, missing candidate,
expired candidate and unavailable entry evidence. Status 503 blocks entries.
Readiness is scoped per chain.

Replay input is a JSON array of response envelopes. The collector verifies
identity, expiry and whether the fixture is explicitly marked stale. The
engine also enforces the strict candidate field schema before passing data
to trading policy. Expiry and observation times use Unix milliseconds.
Age uses seconds; volume and liquidity use USD, and slippage/tax use basis
points. Preserve null for unknown values. Strategy history and security
provenance must come from the publisher. An indicative mark is separate
from an executable quote.

`-candidate-replay` requires mark replay and a loopback listener. It can
exercise the integration without provider traffic. In upstream mode these
candidate endpoints return typed unavailability while the Go security,
strategy evidence and per-network production parity work is incomplete.
Do not use v4 replay readiness as a production cutover signal.
