import { assessSolanaPoolEvidence } from "../src/tools/solana-pool-evidence.ts";

const [pool = "HJPjoWUrhoZzkNfRpHuieeFk9WcZWjwy6PBjZ81ngndJ",
  baseMint = "So11111111111111111111111111111111111111112",
  quoteMint = "EPjFWdd5AufqSSqeM2qN1xzybapC8G4wEGGkZwyTDt1v", amountIn = "10000000"] = process.argv.slice(2);
if (![pool, baseMint, quoteMint].every(key => /^[1-9A-HJ-NP-Za-km-z]{32,44}$/.test(key)) ||
  !/^[1-9][0-9]{0,18}$/.test(amountIn)) throw new Error("Expected public pool, base mint, quote mint and atomic amount");
const endpoints = [
  ["accounts", "https://api.mainnet-beta.solana.com", {
    method: "POST", headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ jsonrpc: "2.0", id: 1, method: "getMultipleAccounts",
      params: [[pool, baseMint, quoteMint], { commitment: "finalized", encoding: "jsonParsed" }] }),
  }],
  ["exitQuote", "https://api.jup.ag/swap/v1/quote?" + new URLSearchParams({
    inputMint: baseMint, outputMint: quoteMint, amount: amountIn, onlyDirectRoutes: "true", slippageBps: "50",
  }), process.env.JUPITER_API_KEY ? { headers: { "x-api-key": process.env.JUPITER_API_KEY } } : {}],
];
const rows = await Promise.all(endpoints.map(async ([source, url, init]) => {
  const observedAt = Date.now();
  try {
    const response = await fetch(url, { ...init, redirect: "error", signal: AbortSignal.timeout(8000) });
    return { source, observedAt, durationMs: Date.now() - observedAt, http: response.status,
      data: response.ok ? await response.json() : null };
  } catch (error) {
    return { source, observedAt, durationMs: Date.now() - observedAt, http: null,
      error: error instanceof Error ? error.name : "unknown", data: null };
  }
}));
const [accounts, quote] = rows;
const [poolAccount, base, settlement] = accounts.data?.result?.value ?? [];
const contextSlot = accounts.data?.result?.context?.slot ?? null;
const evidence = assessSolanaPoolEvidence({
  expected: { pool, baseMint, quoteMint, amountIn },
  accounts: { pool: poolAccount, baseMint: base, quoteMint: settlement, slot: contextSlot, observedAt: accounts.observedAt },
  exit: { payload: quote.data, observedAt: quote.observedAt },
  policy: { now: Date.now(), maxAgeMs: 15000, maxSlotLag: 80, maxImpactBps: 100 },
});
console.log(JSON.stringify({ observedAt: new Date().toISOString(), pool, baseMint, quoteMint, amountIn,
  contextSlot, probes: rows.map(({ data, ...metrics }) => metrics), evidence }, null, 2));
