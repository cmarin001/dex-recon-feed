import { z } from "zod";
import { chainSchema, normalizeAddress, targetSchema } from "../../schemas/common.js";
import type { Chain, Target } from "../../schemas/common.js";
import { getJson } from "./dexscreener.js";
import type { Fetch } from "./dexscreener.js";

import { geckoNetworks, geckoPoolFields, geckoPoolObservation } from "./geckoterminal.js";
import type { PoolObservation } from "./geckoterminal.js";
import { CandidateError, SystemError } from "../orchestrator/errors.js";

const discoveryTrigger = z.enum(["new_pair", "vol_spike", "liq_spike"]);
export const scopeSchema = z.strictObject({
  sources: z.array(z.strictObject({ chain: chainSchema, dex: z.string().regex(/^[a-z0-9_-]+$/), pages: z.number().int().min(1).max(3) })).max(8),
  triggers: z.array(discoveryTrigger).nonempty(),
  max_candidates: z.number().int().min(1).max(30),
});
export type DiscoveryScope = z.infer<typeof scopeSchema>;
type Statistics = { createdAt: number; volume: number; liquidity: number };
const pools = z.object({ data: z.array(z.unknown()) });

export async function geckoterminalPoolsByDex(chain: Chain, dex: string, page: number, request: Fetch = fetch) {
  const id = geckoNetworks[chain];
  const url = new URL(`https://api.geckoterminal.com/api/v2/networks/${id}/dexes/${encodeURIComponent(dex)}/pools?page=${page}`);
  let raw: unknown;
  try {
    raw = await getJson(url, request, { Accept: "application/json;version=20230203" });
  } catch (error) {
    throw new CandidateError(error instanceof SystemError && error.cause instanceof SyntaxError
      ? "discovery_payload_invalid" : "discovery_provider_unavailable");
  }
  const payload = pools.safeParse(raw);
  if (!payload.success) throw new CandidateError("discovery_payload_invalid");
  const collectedAt = Date.now();
  let invalidRows = 0;
  const entries = payload.data.data.flatMap(rawRow => {
    const row = geckoPoolFields.safeParse(rawRow);
    if (row.success) {
      const { attributes, relationships } = row.data;
      const base = relationships.base_token.data.id;
      const target = targetSchema.safeParse({ chain, pair: normalizeAddress(chain, attributes.address),
        token: base.startsWith(id + "_") ? normalizeAddress(chain, base.slice(id.length + 1)) : "" });
      if (target.success) {
        try {
          return [{ target: target.data, observation: geckoPoolObservation(target.data, row.data, collectedAt) }];
        } catch (error) {
          if (!(error instanceof CandidateError)) throw error;
        }
      }
    }
    invalidRows++;
    return [];
  });
  return { entries, invalidRows, scanned: payload.data.data.length };
}

function spike(value: number, previous: number | undefined, ratio: number) {
  return Number.isFinite(value) && previous !== undefined && Number.isFinite(previous) && previous > 0 && value >= previous * ratio;
}

export async function discover(scope: DiscoveryScope, request: Fetch = fetch,
  prior: ReadonlyMap<string, Statistics> = new Map(), now?: number) {
  const candidates = new Map<string, Target & { trigger: z.infer<typeof discoveryTrigger> }>();
  const statistics = new Map<string, Statistics>();
  const observations = new Map<string, PoolObservation>();
  let invalidRows = 0;
  let incompleteRows = 0;
  const counts: Partial<Record<Chain, number>> = {};
  for (const source of scope.sources) {
    for (let page = 1; page <= source.pages; page += 1) {
      const { entries, invalidRows: invalid, scanned } = await geckoterminalPoolsByDex(source.chain, source.dex, page, request);
      counts[source.chain] = (counts[source.chain] ?? 0) + scanned;
      invalidRows += invalid;
      for (const { target, observation } of entries) {
        const current = observation;
        if (![current.createdAt, current.volume, current.liquidity].every(Number.isFinite) ||
            current.createdAt <= 0 || current.createdAt > current.collectedAt) incompleteRows++;
        const pool = target.chain + ":" + target.pair;
        const key = target.chain + ":" + target.token;
        const last = prior.get(pool);
        statistics.set(pool, current);
        observations.set(pool, observation);
        const age = (now ?? observation.collectedAt) - current.createdAt;
        const trigger = scope.triggers.find(mode =>
          mode === "new_pair" ? age >= 0 && age <= 86_400_000 :
          mode === "vol_spike" ? spike(current.volume, last?.volume, 2) :
          spike(current.liquidity, last?.liquidity, 1.5));
        if (trigger && !candidates.has(key) && candidates.size < scope.max_candidates) candidates.set(key, { ...target, trigger });
      }
    }
  }
  return { targets: [...candidates.values()], counts, scope, statistics, observations, invalidRows, incompleteRows };
}
