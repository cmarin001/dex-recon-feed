import { candleSchema } from "../../schemas/early-momentum.js";
import { z } from "zod";
import { normalizeAddress } from "../../schemas/common.js";
import type { Target } from "../../schemas/common.js";
import { CandidateError, SystemError } from "../orchestrator/errors.js";
import { getJson } from "./dexscreener.js";
import type { Fetch } from "./dexscreener.js";

export const geckoNetworks = { ethereum: "eth", polygon: "polygon_pos", arbitrum: "arbitrum", optimism:"optimism", bsc: "bsc", base: "base", solana: "solana" };
const response = z.object({
  data: z.object({
    attributes: z.object({ address: z.string(), reserve_in_usd: z.string() }),
    relationships: z.object({ base_token: z.object({ data: z.object({ id: z.string() }) }) }),
  }),
});

const poolUrl = ({chain,pair}: Target) =>
  new URL(`https://api.geckoterminal.com/api/v2/networks/${geckoNetworks[chain]}/pools/${encodeURIComponent(pair)}`);
export const geckoPoolFields = z.object({
  id: z.string().optional(),
  attributes: z.object({ address: z.string(), pool_created_at: z.unknown().optional(),
    reserve_in_usd: z.unknown().optional(), volume_usd: z.unknown().optional() }),
  relationships: response.shape.data.shape.relationships,
});

export type PoolObservation = {
  target: Target;
  side: "base";
  createdAt: number;
  collectedAt: number;
  liquidity: number;
  volume: number;
};

function decimal(value: unknown) {
  return typeof value === "string" && /^\d+(?:\.\d+)?(?:e[+-]?\d+)?$/i.test(value) ? Number(value) : NaN;
}

export function geckoPoolObservation(target: Target, row: z.infer<typeof geckoPoolFields>, collectedAt: number): PoolObservation {
  const { attributes, relationships, id } = row;
  const network = geckoNetworks[target.chain];
  const normalize = (value: string) => normalizeAddress(target.chain, value);
  if ((id !== undefined && normalize(id) !== `${network}_${target.pair}`) ||
      normalize(attributes.address) !== target.pair ||
      normalize(relationships.base_token.data.id) !== `${network}_${target.token}`) {
    throw new CandidateError("pool_identity_mismatch");
  }
  const liquidity = decimal(attributes.reserve_in_usd);
  const hourly = z.object({h1: z.unknown().optional()}).safeParse(attributes.volume_usd);
  const volume = decimal(hourly.data?.h1);
  const time = z.iso.datetime({offset:true}).safeParse(attributes.pool_created_at);
  const createdAt = time.success ? Date.parse(time.data) : NaN;
  return { target, side: "base", createdAt, collectedAt, liquidity, volume };
}

export function usablePoolObservation(observation: PoolObservation, target: Target, now: number, ttlMs: number) {
  const { chain, token, pair } = observation.target;
  return chain === target.chain && token === target.token && pair === target.pair && observation.side === "base" &&
    Number.isSafeInteger(observation.collectedAt) && observation.collectedAt <= now &&
    now - observation.collectedAt <= ttlMs && Number.isSafeInteger(observation.createdAt) &&
    observation.createdAt > 0 && observation.createdAt <= observation.collectedAt &&
    [observation.liquidity, observation.volume].every(value => Number.isFinite(value) && value >= 0);
}

export async function geckoExactPool(target: Target, request: Fetch = fetch) {
  let raw: unknown;
  try {
    raw = await getJson(poolUrl(target), request, { Accept: "application/json;version=20230203" });
  } catch (error) {
    if (error instanceof CandidateError) throw new CandidateError("pool_not_found");
    if (error instanceof SystemError) throw new CandidateError(
      error.cause instanceof SyntaxError ? "pool_evidence_invalid" : "pool_provider_unavailable");
    throw error;
  }
  const collectedAt = Date.now();
  const result = z.object({data:geckoPoolFields}).safeParse(raw);
  if (!result.success) throw new CandidateError("pool_evidence_invalid");
  const observation = geckoPoolObservation(target, result.data.data, collectedAt);
  if (!usablePoolObservation(observation, target, collectedAt, 0)) throw new CandidateError("pool_evidence_invalid");
  return observation;
}

export async function geckoTerminal(target: Target, request: Fetch = fetch) {
  const { chain, pair, token } = target;
  const network = geckoNetworks[chain];
  const payload = response.safeParse(await getJson(poolUrl(target), request, { Accept: "application/json;version=20230203" }));
  if (payload.success) {
    const { attributes, relationships } = payload.data.data;
    const reserve = Number(attributes.reserve_in_usd);
    if (normalizeAddress(chain, attributes.address) === pair &&
        normalizeAddress(chain, relationships.base_token.data.id) === `${network}_${token}` &&
        attributes.reserve_in_usd.trim() && Number.isFinite(reserve) && reserve >= 0) {
      return { liquidity_usd: reserve };
    }
  }
  throw new CandidateError("GeckoTerminal returned no matching pool");
}

const minuteOhlcv = z.object({
  data:z.object({attributes:z.object({ohlcv_list:z.array(z.tuple([
    z.number().int().nonnegative(),z.number(),z.number(),z.number(),z.number(),z.number(),
  ])).max(240)})}),
  meta:z.object({base:z.object({address:z.string()}),quote:z.object({address:z.string()})}),
});

export async function geckoMinuteCandles(target:Target, at:number, request:Fetch=fetch) {
  const {chain,pair,token}=target;
  const url=new URL(`https://api.geckoterminal.com/api/v2/networks/${geckoNetworks[chain]}/pools/${encodeURIComponent(pair)}/ohlcv/minute`);
  url.search=new URLSearchParams({aggregate:"1",limit:"120",currency:"usd",token,
    include_empty_intervals:"false",before_timestamp:String(Math.floor(at/1000))}).toString();
  const parsed=minuteOhlcv.safeParse(await getJson(url,request,{Accept:"application/json;version=20230203"}));
  if (!parsed.success || ![parsed.data.meta.base.address,parsed.data.meta.quote.address].some(address=>normalizeAddress(chain,address)===token)) {
    throw new CandidateError("GeckoTerminal returned no matching OHLCV token");
  }
  const candles=parsed.data.data.attributes.ohlcv_list
    .filter(([timestamp])=>timestamp*1000+60_000<=at)
    .map(([timestamp,open,high,low,close,volumeUsd])=>candleSchema.parse({openAt:timestamp*1000,open,high,low,close,volumeUsd}))
    .sort((a,b)=>a.openAt-b.openAt);
  if (new Set(candles.map(c=>c.openAt)).size!==candles.length) throw new CandidateError("GeckoTerminal returned duplicate candles");
  return candles;
}
