import { reconC } from "../agents/recon-c.js";
import { socialActions } from "../tools/social.js";
import { randomUUID } from "node:crypto";
import { setTimeout as sleep } from "node:timers/promises";
import type { Target } from "../../schemas/common.js";
import type { MarketSnapshot } from "../../schemas/recon-snapshot.js";
import { toRugChecks } from "../../schemas/recon-checks.js";
import { marketMarkSchema } from "../market-data/contract.js";
import { dexScreenerMarks } from "../market-data/dexscreener.js";
import { reconTargetPool } from "../agents/recon-a.js";
import { reconB } from "../agents/recon-b.js";
import type { ReconStore } from "../cache/contract.js";
import { NEW_TTL_MS, WATCHED_TTL_MS, reconKey } from "../cache/merge.js";
import { elapsed, failureKind, log, startTimer, withLogContext } from "../logging/operational.js";
import { discover } from "../tools/discovery.js";
import type { LoopOptions } from "./loop.js";
import type { Pipeline } from "./pipeline.js";
import { CandidateError } from "./errors.js";

const discoveryIntervalMs = 60_000;
const minimumWakeMs = 5_000;
// Start the next collection before the oldest observation becomes ineligible.
export const reconRefreshInterval = (watched: boolean) => (watched ? WATCHED_TTL_MS : NEW_TTL_MS) * 0.75;
const marketLimits = {min_liquidity_usd:15000,min_vol_1h_usd:10000,min_age_sec:600,max_age_sec:86400};
type Schedule = { target: Target; watched: boolean; trigger: MarketSnapshot["trigger"]; due: number; momentumWatching?:boolean };

export async function refreshRecon(options: LoopOptions, pipeline: Pipeline, cache: ReconStore, signal: AbortSignal) {
  const schedules = new Map<string, Schedule>();
  let baseline: Awaited<ReturnType<typeof discover>>["statistics"] | undefined;
  let observations: Awaited<ReturnType<typeof discover>>["observations"] | undefined;
  let discoveryDue = 0;
  const request: typeof fetch = (input, init) => fetch(input, {
    ...init, signal: init?.signal ? AbortSignal.any([signal, init.signal]) : signal,
  });
  while (!signal.aborted) {
    const started = Date.now();
    const watched = new Map<string, Target>();
    for (const { chain, token, pair } of [...(options.watched?.() ?? options.targets), ...pipeline.positions.list()]) {
      const target = { chain, token, pair };
      watched.set(reconKey(target), target);
    }
    for (const [key, target] of watched) {
      if (pipeline.mode && !pipeline.mode.chain.enabledChains.includes(target.chain) && !pipeline.positions.get(target)) continue;
      const existing = schedules.get(key);
      if (!existing?.watched || existing.target.pair !== target.pair) {
        schedules.set(key, { target, watched: true, trigger: "new_pair", due: started });
      }
    }
    for (const [key, item] of schedules) {
      if (item.watched && !watched.has(key)) {
        schedules.delete(key);
        cache.remove(item.target);
      }
    }
    if (options.discovery && started >= discoveryDue) {
      discoveryDue = started + discoveryIntervalMs;
      try {
        const scopeNow = pipeline.mode ? {...options.discovery,sources:options.discovery.sources.filter(source=>
          pipeline.mode!.chain.enabledChains.includes(source.chain))} : options.discovery;
        const found = await discover(scopeNow, request, baseline);
        baseline = found.statistics;
        observations = found.observations;
        const scope = {
          chains: [...new Set(found.scope.sources.map(({ chain }) => chain))],
          triggers: found.scope.triggers,
          pools_scanned: Object.values(found.counts).reduce((total, count) => total + count, 0),
        };
        for (const [key, item] of schedules) {
          if (!item.watched && !baseline.has(item.target.chain + ":" + item.target.pair)) {
            schedules.delete(key);
            cache.remove(item.target);
          }
        }
        for (const { chain, token, pair, trigger } of found.targets) {
          const target = { chain, token, pair };
          const key = reconKey(target);
          if (!schedules.has(key)) schedules.set(key, { target, watched: false, trigger, due: started });
        }
        log("info", "discovery.completed", { count: scope.pools_scanned });
        await pipeline.audit({
          stage: "market_discovery",
          status: "ok",
          gaps: [],
          detail: { ...scope, counts: found.counts, invalid_rows: found.invalidRows, incomplete_rows: found.incompleteRows },
        });
      } catch (error) {
        baseline = undefined;
        const reason = error instanceof CandidateError ? error.message : failureKind(error);
        log("warn", "discovery.failed", { failure_kind: reason });
        await pipeline.audit({ stage: "market_discovery", status: "failed", gaps: ["discovery_unavailable"], detail: { reason } });
      }
    }
    const momentum=pipeline.executionMode!=="live" && !pipeline.live ? pipeline.mode?.momentumConfig() : undefined;
    const activelyDiscovered=new Set<string>();
    if (momentum && baseline && options.discovery) {
      for (const [key,item] of schedules) {
        if (item.watched) continue;
        const observation=baseline.get(item.target.chain+":"+item.target.pair);
        if (!observation) continue;
        const age=(started-observation.createdAt)/1000;
        if (age<momentum.minPoolAgeSec || age>momentum.maxPoolAgeSec ||
            !(observation.liquidity>=momentum.minLiquidityUsd && observation.volume>=momentum.minVolumeHourUsd)) continue;
        activelyDiscovered.add(key);
        if (activelyDiscovered.size>=options.discovery.max_candidates) break;
      }
    }
    for (const item of schedules.values()) cache.track(item.target, item.watched);
    for (const item of schedules.values()) {
      if (signal.aborted) break;
      if (cache.isRejected(item.target)) continue;
      if (!item.watched && pipeline.mode && !pipeline.mode.chain.enabledChains.includes(item.target.chain)) continue;
      const revisit=activelyDiscovered.has(reconKey(item.target));
      if (revisit && !item.momentumWatching) item.due=Math.min(started,item.due);
      item.momentumWatching=revisit;
      if (item.due > started) continue;
      item.due = Date.now() + (revisit ? discoveryIntervalMs : reconRefreshInterval(item.watched));
      const identity = { ...item.target, run_id: randomUUID() };
      await withLogContext({ run_id: identity.run_id, chain: identity.chain }, async () => {
        const reconStarted = startTimer();
        const ttlMs = item.watched ? WATCHED_TTL_MS : NEW_TTL_MS;
        let gaps: string[] = [],
          reasons: string[] = [];
        try {
          const row = await reconTargetPool(identity, marketLimits, request, {
            watched: item.watched, trigger: item.trigger, ttlMs,
            discovery: observations?.get(identity.chain + ":" + identity.pair),
          });
          const sourceTime = row.source_fetched_at * 1000;
          const field = (value: number) => ({ value, source: row.source, fetched_at: sourceTime });
          const priceTime = Date.now();
          const price = marketMarkSchema.parse(await (options.marks ?? dexScreenerMarks).mark(identity,signal));
          const indicative = (value:number)=>({value,source:price.source,fetched_at:priceTime});
          const market = {
            source_fetched_at: sourceTime,
            trigger: row.trigger,
            liquidity_usd: field(row.liquidity_usd),
            vol_1h_usd: field(row.vol_1h_usd),
            age_sec: field(row.age_sec),
            price_usd: indicative(price.price_usd),
            vol_24h_usd:price.vol_24h_usd===undefined?undefined:indicative(price.vol_24h_usd),
            market_cap_usd:price.market_cap_usd===undefined?undefined:indicative(price.market_cap_usd),
          };
          try {
            const risk = await reconB(
              pipeline.call,
              identity,
              row.age_sec,
              request,
              options.goPlusAccessToken,
              options.etherscanApiKey,
            );
            const checks_raw = toRugChecks(risk.checks_raw);
            const sources = Object.entries(risk.provenance).filter(([, source]) => source.ok);
            const fetched_at = sources.length ? Math.min(...sources.map(([, s]) => s.fetched_at * 1000)) : Date.now();
            const provenance = Object.fromEntries(
              sources.map(([name, s]) => [name, { source: name, ok: true, fetched_at: s.fetched_at * 1000 }]),
            );
            for (const [key, value] of Object.entries(checks_raw)) {
              if (typeof value === "number" && sources.length)
                provenance[key] = { source: sources.map(([n]) => n).join("+"), fetched_at, ok: true };
            }
            const snapshot={
              target: item.target,
              market,
              security: {
                source_fetched_at: fetched_at,
                checks_raw,
                provenance,
                assessment: risk.sources_disagree || !sources.length ? "unknown" : "clear",
                sources_disagree: risk.sources_disagree,
              },
            } as const;
            cache.put(snapshot);
            if (pipeline.mode) pipeline.mode.observe(cache.read(identity));
            reasons = [risk.reason];
          } catch (error) {
            gaps = ["recon_b_incomplete"];
            reasons = [failureKind(error)];
            cache.put({ target: item.target, market });
          }
        } catch (error) {
          cache.put({ target: item.target, market_failed_at: Date.now() });
          gaps = ["recon_a_missing"];
          reasons = [error instanceof CandidateError && /^(?:watched_)?pool_/.test(error.message)
            ? error.message : failureKind(error)];
        }
        await pipeline.audit({
          identity,
          stage: "recon",
          status: gaps.length ? "failed" : "ok",
          gaps,
          detail: { reasons },
        });
        log("info", "recon.completed", { outcome: gaps.length ? "failed" : "ok", duration_ms: elapsed(reconStarted) });
        const actions = socialActions([identity.token], 60, request, options.social);
        if (actions.length && !signal.aborted && !gaps.length && (!pipeline.mode || pipeline.mode.usesModels())) {
          try {
            const social = await reconC(
              pipeline.call,
              identity,
              { run_id: identity.run_id, chain: identity.chain, tokens: [identity.token], window_minutes: 60 },
              actions,
            );
            await pipeline.audit({ identity, stage: "recon-c", status: "ok", gaps: [], detail: social });
          } catch (error) {
            await pipeline.audit({
              identity,
              stage: "recon-c",
              status: "failed",
              gaps: ["social_unavailable"],
              detail: failureKind(error),
            });
          }
        }
      });
    }
    const next = [...schedules.values()].reduce((due, item) =>
      !cache.isRejected(item.target)
        ? Math.min(due, item.due) : due, options.discovery ? discoveryDue : started + discoveryIntervalMs);
    await sleep(Math.max(minimumWakeMs, next - Date.now()), undefined, { signal }).catch(
      (error: unknown) => {
        if (!signal.aborted) throw error;
      },
    );
  }
}
