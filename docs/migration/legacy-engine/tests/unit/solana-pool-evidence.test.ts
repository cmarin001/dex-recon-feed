import assert from "node:assert/strict";
import { test } from "node:test";
import { PublicKey } from "@solana/web3.js";
import { assessSolanaPoolEvidence } from "../../src/tools/solana-pool-evidence.js";
import { reconRefreshInterval } from "../../src/orchestrator/recon-refresh.js";
import { NEW_TTL_MS, WATCHED_TTL_MS } from "../../src/cache/merge.js";
import { hasAdverseSecurityEvidence } from "../../src/agents/rug-check.js";

const baseMint = "So11111111111111111111111111111111111111112";
const quoteMint = "EPjFWdd5AufqSSqeM2qN1xzybapC8G4wEGGkZwyTDt1v";
const owner = "whirLbMiicVdio4qvUfM5KAg6Ct8VwpYzGff3uctyCc";
const pool = "HJPjoWUrhoZzkNfRpHuieeFk9WcZWjwy6PBjZ81ngndJ";
function fixture() {
  const bytes = Buffer.alloc(653);
  Buffer.from("3f95d10ce1806309","hex").copy(bytes);
  new PublicKey("2LecshUwdy9xi7meFgHtFJQNSKk4KdTrcpvaB56dP2NQ").toBuffer().copy(bytes,8);
  bytes.writeUInt16LE(64,43);
  bytes[49]=1;
  new PublicKey(baseMint).toBuffer().copy(bytes,101);
  new PublicKey(quoteMint).toBuffer().copy(bytes,181);
  const account = { owner: "TokenkegQfeZyiNwAJbNbGKPFXCWuBvf9Ss623VQ5DA", executable: false,
    data: { program: "spl-token", parsed: { type: "mint", info: { decimals: 9, isInitialized: true,
      mintAuthority: null, freezeAuthority: null } } } };
  return {
    expected: { pool, baseMint, quoteMint, amountIn: "100" },
    accounts: { pool: { owner, executable: false, data: [bytes.toString("base64"),"base64"] }, baseMint: account,
      quoteMint: { ...account, data: { ...account.data, parsed:{...account.data.parsed,info:{...account.data.parsed.info,decimals:6}}} },
      slot: 400, observedAt: 900 },
    exit: { observedAt: 920, payload: { inputMint: baseMint, outputMint: quoteMint, swapMode:"ExactIn", contextSlot: 412,
      inAmount: "100", outAmount: "95", otherAmountThreshold: "90", priceImpactPct: "0.001",
      routePlan: [{ bps: 10000, swapInfo: { ammKey: pool, inputMint: baseMint, outputMint: quoteMint, inAmount: "100", outAmount: "95" } }] } },
    policy: { now: 1_000, maxAgeMs: 200, maxSlotLag: 50, maxImpactBps: 20 },
  };
}

test("Whirlpool ownership and exact quote verify only their own evidence",()=>{
  const result=assessSolanaPoolEvidence(fixture());
  assert.equal(result.poolIdentity.status,"VERIFIED");
  assert.equal(result.baseMint.decimals,9);
  assert.equal(result.quoteMint.decimals,6);
  assert.equal(result.exitRoute.status,"VERIFIED");
  assert.equal(result.transactionSimulation.status,"UNKNOWN");
  assert.equal(result.poolSellability.status,"UNKNOWN");
});

test("quotes with wrong pools, directions, partial legs, amounts, impact or slot do not verify",()=>{
  const other=fixture();
  other.exit.payload.routePlan[0]!.swapInfo.ammKey=quoteMint;
  assert.equal(assessSolanaPoolEvidence(other).exitRoute.status,"UNSUPPORTED");
  const partial=fixture();
  partial.exit.payload.routePlan[0]!.bps=5000;
  assert.equal(assessSolanaPoolEvidence(partial).exitRoute.status,"UNSUPPORTED");
  const conflict=fixture();
  conflict.exit.payload.inputMint=quoteMint;
  assert.equal(assessSolanaPoolEvidence(conflict).exitRoute.status,"CONFLICTING");
  conflict.exit.payload.inputMint=baseMint;
  conflict.expected.amountIn="101";
  assert.equal(assessSolanaPoolEvidence(conflict).exitRoute.status,"CONFLICTING");
  const impact=fixture();
  impact.exit.payload.priceImpactPct="0.004";
  assert.equal(assessSolanaPoolEvidence(impact).exitRoute.status,"REJECTED");
  const stale=fixture();
  stale.exit.payload.contextSlot=500;
  assert.equal(assessSolanaPoolEvidence(stale).exitRoute.status,"STALE");
  stale.accounts.observedAt=1_100;
  assert.equal(assessSolanaPoolEvidence(stale).poolIdentity.status,"STALE");
});

test("unsupported mint programs and mismatched pool identities fail independently",()=>{
  const input=fixture();
  input.accounts.baseMint.owner="TokenzQdBNbLqP5VEhdkAS6EPFLC1PHnBqCXEpPxuEb";
  input.expected.pool=baseMint;
  const result=assessSolanaPoolEvidence(input);
  assert.equal(result.baseMint.status,"UNSUPPORTED");
  assert.equal(result.poolIdentity.status,"CONFLICTING");
  const unavailable=fixture();
  unavailable.accounts.slot=NaN;
  assert.equal(assessSolanaPoolEvidence(unavailable).poolIdentity.status,"UNAVAILABLE");
});

test("refresh periods are shorter than hard TTL and evidence absence never implies an adverse observation",()=>{
  assert.equal(reconRefreshInterval(true),45_000);
  assert.ok(reconRefreshInterval(true)<WATCHED_TTL_MS);
  assert.ok(reconRefreshInterval(false)<NEW_TTL_MS);
  assert.equal(hasAdverseSecurityEvidence({honeypot_sim_ok:null}),false);
  assert.equal(hasAdverseSecurityEvidence({honeypot_sim_ok:false}),true);
});
