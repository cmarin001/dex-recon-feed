import assert from "node:assert/strict";
import { test } from "node:test";
import { id } from "../agent-fixture.js";
import { observeWatch } from "../resilience-watch-fixture.js";

test("REC-WATCH-01 preserves a fresh watched market missing from the discovery feed", async t => {
  const f = await observeWatch(t, 900);
  assert.equal(f.snapshot.stale, false);
  assert.equal(f.snapshot.feed_entry?.pair, id.pair);
  assert.equal(f.snapshot.feed_entry?.token, id.token);
  assert.ok(f.requests.some(path => path.endsWith("/pools/" + id.pair)));
  assert.equal(f.events.find(e => e.stage === "recon")?.status, "ok");
  assert.equal(f.positions.count, 0, "market recovery cannot execute an entry");
});

for (const [title, age, token, http, reason] of [
  ["old watched pool", 90_000, id.token, 200, "watched_pool_age_filtered"],
  ["future timestamp", -20, id.token, 200, "watched_pool_evidence_invalid"],
  ["unrelated mint", 900, "0x" + "9".repeat(40), 200, "watched_pool_identity_mismatch"],
  ["provider outage", 900, id.token, 503, "watched_pool_provider_unavailable"],
] as const) {
  test("REC-WATCH-01 fails closed for " + title, async t => {
    const f = await observeWatch(t, age, token, http);
    assert.equal(f.snapshot.stale, true);
    assert.equal(f.snapshot.feed_entry, null);
    assert.deepEqual(f.events.find(e => e.stage === "recon")?.detail, { reasons: [reason] });
    assert.equal(f.positions.count, 0);
  });
}
