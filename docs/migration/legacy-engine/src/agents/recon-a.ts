import { poolEvidence } from "../tools/recon-evidence.js";
import { z } from "zod";
import type { Handoff } from "../../schemas/common.js";
import { reconAInput, reconAMarketRow, reconASchema } from "../../schemas/recon-a.js";
import type { Fetch } from "../tools/dexscreener.js";
import { reconAction } from "../tools/recon-action.js";
import type { CallAgent } from "./call.js";
import { geckoExactPool, usablePoolObservation, type PoolObservation } from "../tools/geckoterminal.js";
import { CandidateError } from "../orchestrator/errors.js";

/** Target-scoped Recon A path used by the worker. List-mode remains available to callers of reconA. */
export async function reconTargetPool(identity: Handoff, limits: z.infer<typeof reconAInput>["config"],
  request: Fetch, options: { watched: boolean; ttlMs: number; trigger: z.infer<typeof reconAMarketRow>["trigger"];
    discovery?: PoolObservation }) {
  const { discovery, ttlMs, watched, trigger } = options;
  const reuse = discovery && usablePoolObservation(discovery, identity, Date.now(), ttlMs);
  const prefix = watched ? "watched_" : "";
  let observation: PoolObservation;
  try {
    observation = reuse ? discovery : await geckoExactPool(identity, request);
  } catch (error) {
    if (error instanceof CandidateError) throw new CandidateError(prefix + error.message, { cause: error });
    throw error;
  }
  const { liquidity, volume, createdAt, collectedAt } = observation;
  const age = Math.floor((Date.now() - createdAt) / 1000);
  if (age < limits.min_age_sec || age > limits.max_age_sec) throw new CandidateError(prefix + "pool_age_filtered");
  if (liquidity < limits.min_liquidity_usd) throw new CandidateError(prefix + "pool_liquidity_filtered");
  if (volume < limits.min_vol_1h_usd) throw new CandidateError(prefix + "pool_volume_filtered");
  const fetchedAt = Math.floor(collectedAt / 1000);
  return reconAMarketRow.parse({...identity, age_sec:age, liquidity_usd:liquidity, vol_1h_usd:volume,
    trigger, source:"geckoterminal", discovered_at:fetchedAt, source_fetched_at:fetchedAt,
    skipped:false, reason:reuse ? "discovery_observation" : prefix + "pool_exact_match"});
}

export function reconA(call: CallAgent, identity: Handoff, data: z.input<typeof reconAInput>, request: Fetch = fetch) {
  const input = reconAInput.parse(data);
  if (input.chain !== identity.chain || input.run_id !== identity.run_id) throw new Error("Recon A identity mismatch");
  const { chain } = input;
  const network = {
    ethereum: "eth",
    polygon: "polygon_pos",
    arbitrum: "arbitrum",
    optimism: "optimism",
    base: "base",
    solana: "solana",
    bsc: "bsc",
  }[chain];
  const actions = {
    new_pairs: reconAction(
      "geckoterminal_new_pools",
      { network: chain },
      new URL("https://api.geckoterminal.com/api/v2/networks/" + network + "/new_pools"),
      request,
      undefined,
      (d, t) => poolEvidence(d, "new_pairs", chain, t),
    ),
    vol_spike: reconAction(
      "geckoterminal_trending",
      { network: chain },
      new URL("https://api.geckoterminal.com/api/v2/networks/" + network + "/trending_pools"),
      request,
      undefined,
      (d, t) => poolEvidence(d, "vol_spike", chain, t),
    ),
    liq_spike: reconAction(
      "dexscreener_search",
      { query: "trending " + chain },
      new URL("https://api.dexscreener.com/latest/dex/search?" + new URLSearchParams({ q: "trending " + chain })),
      request,
      undefined,
      (d, t) => poolEvidence(d, "liq_spike", chain, t),
    ),
  };
  const selected = [...new Set(input.modes)].map((mode) => actions[mode]);
  const wireSchema = z.strictObject({ rows: reconASchema });
  return call({
    identity,
    prompt: "recon-a-market-intel",
    schema: reconASchema,
    data: input,
    wireSchema,
    tools: [
      ...selected.map((action) => action.tool),
      reconAction(
        "dexscreener_token",
        { address: identity.token, chain },
        new URL("https://api.dexscreener.com/token-pairs/v1/" + chain + "/" + encodeURIComponent(identity.token)),
        request,
      ).tool,
    ],
    wire: (value) => wireSchema.parse(value).rows,
    local: async () => {
      const seen=new Set(input.seen);
      const rows:Array<z.infer<typeof reconASchema>[number]>=[];
      for (const action of selected) {
        await action.tool.run();
        const obs=action.observation();
        if (!obs?.ok || !Array.isArray(obs.data)) {
          rows.push({status:"ERROR",source:action.tool.name,reason:"source_unavailable"});
          continue;
        }
        for (const row of obs.data) {
          const skipped=seen.has(row.token) || row.age_sec<input.config.min_age_sec ||
            row.age_sec>input.config.max_age_sec || row.liquidity_usd<input.config.min_liquidity_usd ||
            row.vol_1h_usd<input.config.min_vol_1h_usd;
          if (!skipped) seen.add(row.token);
          rows.push({...row,chain,run_id:input.run_id,discovered_at:obs.fetched_at,
            source_fetched_at:obs.fetched_at, skipped,reason:skipped?"filtered":row.trigger});
        }
      }
      return rows;
    },
    validate: (rows) => {
      const seen = new Set(input.seen);
      const expected = selected.flatMap((action) => {
        const o = action.observation();
        return o?.ok && Array.isArray(o.data) ? [...o.data] : [];
      });
      const errors = selected.filter((a) => a.observation()?.ok === false);
      if (rows.length !== expected.length + errors.length) return false;
      return (
        selected.every((action) => action.observation() !== undefined) &&
        rows.every((row) => {
          if ("status" in row) {
            const i = errors.findIndex((a) => row.source === a.tool.name || a.tool.name.startsWith(row.source));
            if (i < 0) return false;
            errors.splice(i, 1);
            return true;
          }
          const index = expected.findIndex((item) =>
            Object.entries(item).every(([k, v]) => row[k as keyof typeof row] === v),
          );
          if (index < 0) return false;
          expected.splice(index, 1);
          const filtered =
            seen.has(row.token) ||
            row.age_sec < input.config.min_age_sec ||
            row.age_sec > input.config.max_age_sec ||
            row.vol_1h_usd < input.config.min_vol_1h_usd ||
            row.liquidity_usd < input.config.min_liquidity_usd;
          if (!row.skipped) seen.add(row.token);
          return (
            row.run_id === input.run_id &&
            row.chain === chain &&
            row.skipped === filtered &&
            selected.some(
              (action) => action.observation()?.ok && action.observation()?.fetched_at === row.source_fetched_at,
            )
          );
        })
      );
    },
  });
}
