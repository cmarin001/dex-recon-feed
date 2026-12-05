import assert from "node:assert/strict";
import { readFile } from "node:fs/promises";
import { test } from "node:test";
import { ReconCache } from "../../src/cache/recon-cache.js";
import { NEW_TTL_MS } from "../../src/cache/merge.js";
import { reconTargetPool } from "../../src/agents/recon-a.js";
import { runCandidate } from "../../src/orchestrator/pipeline.js";
import { refreshRecon } from "../../src/orchestrator/recon-refresh.js";
import type { PoolObservation } from "../../src/tools/geckoterminal.js";
import { fixture } from "../phase3-fixture.js";

const identity = { chain: "solana", run_id: "fixture",
  token: "So11111111111111111111111111111111111111112", pair: "E6RbuozUjZshXH3sRKgCaoXPzfc7EMFiyu4HRxf6ERrH" } as const;
const {run_id: _run, ...target} = identity;

function pool(createdAt = Date.now() - 900_000) {
  return { id: "solana_" + target.pair,
    attributes: { address: target.pair, reserve_in_usd: "100000", volume_usd: { h1: "20000" },
      pool_created_at: new Date(createdAt).toISOString() },
    relationships: { base_token: { data: { id: "solana_" + target.token } } } };
}

async function discoveryReachesScanner(t: import("node:test").TestContext) {
  const f = await fixture(t);
  f.settings.chain.enabledChains = ["solana"];
  await f.runtime.beginCycle();
  const rug = JSON.parse(await readFile(new URL("../../fixtures/rugcheck/solana-wsol.json", import.meta.url), "utf8"));
  const abort = new AbortController();
  const requests: string[] = [];
  let candidate;
  t.mock.method(globalThis, "fetch", async (input: string | URL) => {
    const url = new URL(input);
    requests.push(url.pathname);
    if (url.pathname.endsWith("/dexes/orca/pools")) return Response.json({ data: [pool()] });
    if (url.pathname.endsWith("/new_pools")) return Response.json({ data: [] });
    if (url.hostname === "api.rugcheck.xyz") return Response.json(rug);
    if (["api.gopluslabs.io", "api.honeypot.is"].includes(url.hostname)) return new Response(null, { status: 404 });
    throw Error("unexpected request " + url.pathname);
  });
  const cache = new ReconCache();
  const result = await refreshRecon({
    targets: [], intervalMs: 5, breakerFailures: 1, breakerCooldownMs: 1,
    discovery: { sources: [{ chain: "solana", dex: "orca", pages: 1 }], triggers: ["new_pair"], max_candidates: 1 },
    marks: { mark: async () => ({source: "fixture", price_usd: 2}) },
  }, {...f.pipeline, audit: async event => {
    await f.audit(event);
    if (event.stage === "recon") {
      candidate = event.identity;
      abort.abort();
    }
  }}, cache, AbortSignal.any([abort.signal, AbortSignal.timeout(3000)]));
  assert.equal(result, undefined);
  assert.ok(candidate);
  const snapshot = cache.read(candidate);
  assert.equal(snapshot.evidence_age.security.status, "fresh");
  assert.equal(snapshot.feed_entry?.pair, target.pair);
  await runCandidate(snapshot, { ...f.pipeline, entryDecision: async () => false });
  assert.equal(f.events.find(e => e.stage === "scanner")?.status, "ok");
  assert.deepEqual(requests.filter(p => p.startsWith("/api/v2/networks/")), ["/api/v2/networks/solana/dexes/orca/pools"]);
  assert.equal(f.pipeline.positions.count, 0);
}

test("Solana discovery evidence reaches Scanner with fresh Recon B even if the second list omits the pool", async t => {
  await discoveryReachesScanner(t);
});

test("target-scoped Recon A fetches the exact pool for absent, incomplete, stale, future or mismatched observations", async () => {
  const now = Date.now();
  const observation: PoolObservation = { target, side: "base", collectedAt: now, createdAt: now - 900_000,
    liquidity: 100_000, volume: 20_000 };
  const limits = {min_liquidity_usd: 15_000, min_vol_1h_usd: 10_000, min_age_sec: 600, max_age_sec: 86_400};
  let requests = 0;
  const fetchPool: typeof fetch = async url => {
    requests++;
    assert.ok(String(url).endsWith("/pools/" + target.pair));
    return Response.json({ data: pool() });
  };
  const observations = [undefined, {...observation, liquidity: NaN}, {...observation, collectedAt: now - NEW_TTL_MS - 1},
    {...observation, collectedAt: now + 60_000}, {...observation, target: {...target, pair: target.pair.toLowerCase()}}];
  for (const discovery of observations) {
    const row = await reconTargetPool(identity, limits, fetchPool, { watched: false,
      ttlMs: NEW_TTL_MS, trigger: "vol_spike", discovery });
    assert.equal(row.reason, "pool_exact_match");
    assert.equal(row.trigger, "vol_spike");
  }
  await assert.rejects(reconTargetPool(identity, limits, fetchPool, { watched: false,
    ttlMs: NEW_TTL_MS, trigger: "vol_spike", discovery: {...observation, volume: 0} }), /pool_volume_filtered/);
  assert.equal(requests, observations.length);
});
