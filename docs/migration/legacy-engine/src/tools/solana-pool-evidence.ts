import { PublicKey } from "@solana/web3.js";
import { z } from "zod";

const orcaProgram = "whirLbMiicVdio4qvUfM5KAg6Ct8VwpYzGff3uctyCc";
const tokenProgram = "TokenkegQfeZyiNwAJbNbGKPFXCWuBvf9Ss623VQ5DA";
const whirlpoolDiscriminator = "3f95d10ce1806309";
const amount = z.string().regex(/^[1-9]\d{0,19}$/).refine(value => BigInt(value) <= 2n ** 64n - 1n);
const slot = z.number().int().nonnegative();
const allocation = z.union([z.number().int().nonnegative(), z.string().regex(/^\d{1,5}$/).transform(Number)]);
const account = z.object({ owner: z.string(), executable: z.boolean(), data: z.unknown() });
const mint = z.object({ program: z.literal("spl-token"), parsed: z.object({
  type: z.literal("mint"),
  info: z.object({ decimals: z.number().int().min(0).max(255), isInitialized: z.literal(true),
    mintAuthority: z.string().nullable(), freezeAuthority: z.string().nullable() }),
}) });
const quote = z.object({
  inputMint: z.string(), outputMint: z.string(), swapMode: z.literal("ExactIn"),
  inAmount: amount, outAmount: amount, otherAmountThreshold: amount, contextSlot: slot,
  priceImpactPct: z.string().regex(/^\d+(\.\d+)?$/).transform(Number).pipe(z.number().finite().min(0).max(1)),
  routePlan: z.array(z.object({ percent: allocation.nullish(), bps: allocation.nullish(), swapInfo: z.object({
    ammKey: z.string(), inputMint: z.string(), outputMint: z.string(), inAmount: amount, outAmount: amount,
  }) })).min(1),
});

type Status = "VERIFIED" | "REJECTED" | "UNKNOWN" | "STALE" | "UNAVAILABLE" | "UNSUPPORTED" | "CONFLICTING";
type Finding = { status: Status; reason: string };
const finding = (status: Status, reason: string): Finding => ({ status, reason });

/** Decode only the supported Whirlpool layout. Resolve other venues through separate decoders. */
function checkPool(expected: { pool: string; baseMint: string; quoteMint: string }, raw: unknown): Finding {
  const parsed = account.safeParse(raw);
  if (!parsed.success) return finding(raw == null ? "UNAVAILABLE" : "UNKNOWN", "pool_account_missing_or_invalid");
  if (parsed.data.owner !== orcaProgram) return finding("UNSUPPORTED", "pool_program_not_supported");
  const data = z.tuple([z.string(), z.literal("base64")]).safeParse(parsed.data.data);
  if (!data.success || parsed.data.executable) return finding("REJECTED", "invalid_pool_account");
  const bytes = Buffer.from(data.data[0], "base64");
  if (bytes.length !== 653 || bytes.subarray(0, 8).toString("hex") !== whirlpoolDiscriminator) {
    return finding("UNSUPPORTED", "unknown_whirlpool_layout");
  }
  const a = new PublicKey(bytes.subarray(101, 133));
  const b = new PublicKey(bytes.subarray(181, 213));
  const mints = [a.toBase58(), b.toBase58()];
  if (expected.baseMint === expected.quoteMint || !mints.includes(expected.baseMint) || !mints.includes(expected.quoteMint)) {
    return finding("CONFLICTING", "pool_mints_differ");
  }
  const [derived] = PublicKey.findProgramAddressSync([
    Buffer.from("whirlpool"), bytes.subarray(8, 40), a.toBuffer(), b.toBuffer(), bytes.subarray(43, 45),
  ], new PublicKey(orcaProgram));
  if (derived.toBase58() !== expected.pool) return finding("CONFLICTING", "pool_pda_differs");
  if (bytes.subarray(49, 65).every(byte => byte === 0)) return finding("REJECTED", "zero_active_liquidity");
  return finding("VERIFIED", "whirlpool_pda_mints_and_active_liquidity");
}

function checkMint(raw: unknown) {
  const parsed = account.safeParse(raw);
  if (!parsed.success) return { ...finding("UNAVAILABLE", "mint_account_missing_or_invalid"), decimals: null };
  if (parsed.data.owner !== tokenProgram) {
    return { ...finding("UNSUPPORTED", "mint_program_or_extensions_not_supported"), decimals: null };
  }
  const info = mint.safeParse(parsed.data.data);
  if (!info.success || parsed.data.executable) {
    return { ...finding("UNKNOWN", "unrecognized_mint_state"), decimals: null };
  }
  const { decimals, mintAuthority, freezeAuthority } = info.data.parsed.info;
  return { ...(mintAuthority === null && freezeAuthority === null
    ? finding("VERIFIED", "legacy_mint_without_mutable_authorities")
    : finding("REJECTED", "mint_or_freeze_authority_present")), decimals };
}

const fresh = (now: number, observedAt: number, maxAgeMs: number) =>
  Number.isSafeInteger(observedAt) && observedAt > 0 && observedAt <= now && now - observedAt <= maxAgeMs;

export function assessSolanaPoolEvidence(input: {
  expected: { pool: string; baseMint: string; quoteMint: string; amountIn: string };
  accounts: { pool: unknown; baseMint: unknown; quoteMint: unknown; slot: number | null; observedAt: number };
  exit: { payload: unknown; observedAt: number };
  policy: { now: number; maxAgeMs: number; maxSlotLag: number; maxImpactBps: number };
}) {
  const { expected, accounts, exit, policy } = input;
  const { now, maxAgeMs, maxSlotLag, maxImpactBps } = policy;
  const rpcSlot = slot.safeParse(accounts.slot).data;
  const unavailable = rpcSlot === undefined ? finding("UNAVAILABLE", "missing_rpc_context_slot")
    : !fresh(now, accounts.observedAt, maxAgeMs) ? finding("STALE", "rpc_snapshot_stale") : null;
  const poolIdentity = unavailable ?? checkPool(expected, accounts.pool);
  const baseMint = unavailable ? { ...unavailable, decimals: null } : checkMint(accounts.baseMint);
  const quoteMint = unavailable ? { ...unavailable, decimals: null } : checkMint(accounts.quoteMint);
  let exitRoute: Finding = exit.payload == null ? finding("UNAVAILABLE", "quote_unavailable")
    : finding("UNKNOWN", "quote_payload_invalid");
  const row = quote.safeParse(exit.payload);
  if (row.success) {
    const q = row.data;
    if (unavailable || rpcSlot === undefined) {
      exitRoute = unavailable ?? finding("UNAVAILABLE", "missing_rpc_context_slot");
    } else if (!fresh(now, exit.observedAt, maxAgeMs) || Math.abs(q.contextSlot - rpcSlot) > maxSlotLag) {
      exitRoute = finding("STALE", "quote_expired_or_slot_drift");
    } else if (q.inputMint !== expected.baseMint || q.outputMint !== expected.quoteMint ||
      q.inAmount !== expected.amountIn || BigInt(q.otherAmountThreshold) > BigInt(q.outAmount)) {
      exitRoute = finding("CONFLICTING", "quote_direction_amount_or_minimum_mismatch");
    } else if (q.priceImpactPct * 10_000 > maxImpactBps) {
      exitRoute = finding("REJECTED", "quote_impact_limit");
    } else {
      const leg = q.routePlan[0]!;
      const wholeRoute = (leg.bps != null || leg.percent != null) &&
        (leg.bps == null || leg.bps === 10_000) && (leg.percent == null || leg.percent === 100);
      const swap = leg.swapInfo;
      const poolBound = q.routePlan.length === 1 && wholeRoute && swap.ammKey === expected.pool &&
        swap.inputMint === q.inputMint && swap.outputMint === q.outputMint &&
        swap.inAmount === q.inAmount && swap.outAmount === q.outAmount;
      exitRoute = poolBound
        ? finding("VERIFIED", "exact_pool_quote_observed")
        : finding("UNSUPPORTED", "quote_is_not_exact_pool_evidence");
    }
  }
  return { poolIdentity, baseMint, quoteMint, exitRoute,
    quoteFields: row.success ? { contextSlot: row.data.contextSlot, amountIn: row.data.inAmount,
      amountOut: row.data.outAmount, minimumOut: row.data.otherAmountThreshold, routeLegs: row.data.routePlan.length } : null,
    quoteValidationIssues: !row.success && exit.payload != null
      ? row.error.issues.map(issue => issue.path.join(".")) : [],
    transactionSimulation: finding("UNKNOWN", "unsigned_execution_simulation_not_performed"),
    poolSellability: finding("UNKNOWN", "route_and_identity_do_not_prove_sellability"),
  };
}
