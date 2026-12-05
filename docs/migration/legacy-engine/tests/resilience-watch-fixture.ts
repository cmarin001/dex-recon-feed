import assert from "node:assert/strict";
import type { TestContext } from "node:test";
import { fixture } from "./phase3-fixture.js";
import { id, securityProvider } from "./agent-fixture.js";
import { ReconCache } from "../src/cache/recon-cache.js";
import { refreshRecon } from "../src/orchestrator/recon-refresh.js";

import { localAgent } from "../src/mode/local-agent.js";

export async function observeWatch(t: TestContext, ageSec: number, token = id.token, status = 200, ai = false) {
  let modelCalls=0;
  const f = await fixture(t,async request=>{modelCalls++;return localAgent(request);});
  if (ai) f.settings.mode.mode="ai";
  await f.runtime.beginCycle();
  const requests: string[] = [];
  t.mock.method(globalThis, "fetch", async (input: string | URL, init?: RequestInit) => {
    const url = new URL(input);
    requests.push(url.pathname);
    if (url.hostname === "api.geckoterminal.com") {
      if (url.pathname.endsWith("/new_pools")) return Response.json({ data: [] });
      assert.ok(url.pathname.endsWith("/pools/" + id.pair));
      if (status !== 200) return new Response(null, { status });
      return Response.json({ data: {
        attributes: { address: id.pair, reserve_in_usd: "100000", volume_usd: { h1: "20000" },
          pool_created_at: new Date(Date.now() - ageSec * 1000).toISOString() },
        relationships: { base_token: { data: { id: "base_" + token } } },
      } });
    }
    if (url.hostname === "api.dexscreener.com") return Response.json({ pairs: [{
      chainId: "base", pairAddress: id.pair, baseToken: { address: id.token },
      priceUsd: "2", volume: { h1: 20000 }, liquidity: { usd: 100000 },
    }] });
    return securityProvider(url.href, init ?? {});
  });
  const abort = new AbortController();
  const cache = new ReconCache();
  await refreshRecon({ targets: [id], intervalMs: 5, breakerFailures: 1, breakerCooldownMs: 1 },
    { ...f.pipeline, audit: async event => {
      await f.audit(event);
      if (event.stage === "recon") abort.abort();
    } }, cache, abort.signal);
  return { snapshot: cache.read(id), events: f.events, requests, modelCalls, positions: f.pipeline.positions, equity:f.pipeline.equity };
}
