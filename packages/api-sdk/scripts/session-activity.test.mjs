import assert from "node:assert/strict";
import test from "node:test";
import {
  SESSION_ACTIVITY_HEADER,
  SESSION_ACTIVITY_PASSIVE,
  createPassivePollTracker,
  passiveSessionActivityHeaders,
  withPassiveSessionActivity,
} from "../node_modules/.cache/api-sdk-test/index.js";

test("exports canonical passive session activity header constants", () => {
  assert.equal(SESSION_ACTIVITY_HEADER, "X-Memoh-Session-Activity");
  assert.equal(SESSION_ACTIVITY_PASSIVE, "passive");
});

test("passiveSessionActivityHeaders merges record, tuple array, and Headers inputs without mutating them", () => {
  const fresh = passiveSessionActivityHeaders();
  assert.equal(fresh instanceof Headers, true);
  assert.equal(fresh.get(SESSION_ACTIVITY_HEADER), "passive");

  const recordInput = Object.freeze({
    "X-Memoh-Tenant-ID": "tnt_01",
    "x-memoh-session-activity": "active",
  });
  const fromRecord = passiveSessionActivityHeaders(recordInput);
  assert.equal(fromRecord.get("X-Memoh-Tenant-ID"), "tnt_01");
  assert.equal(fromRecord.get(SESSION_ACTIVITY_HEADER), "passive");
  assert.equal(recordInput["x-memoh-session-activity"], "active");

  const tupleInput = [
    ["X-Custom", "v1"],
    ["Accept-Language", "en-US"],
  ];
  const fromTuples = passiveSessionActivityHeaders(tupleInput);
  assert.equal(fromTuples.get("X-Custom"), "v1");
  assert.equal(fromTuples.get("Accept-Language"), "en-US");
  assert.equal(fromTuples.get(SESSION_ACTIVITY_HEADER), "passive");
  assert.equal(tupleInput.length, 2);

  const existingHeaders = new Headers({
    "X-Request-Origin": "poll",
    "x-memoh-session-activity": "interactive",
  });
  const fromHeaders = passiveSessionActivityHeaders(existingHeaders);
  assert.notEqual(fromHeaders, existingHeaders);
  assert.equal(fromHeaders.get("X-Request-Origin"), "poll");
  assert.equal(fromHeaders.get(SESSION_ACTIVITY_HEADER), "passive");
  assert.equal(existingHeaders.get(SESSION_ACTIVITY_HEADER), "interactive");
});

test("withPassiveSessionActivity preserves CallOptions fields and caller headers without mutation", () => {
  const emptyOpts = withPassiveSessionActivity();
  assert.equal(new Headers(emptyOpts.headers).get(SESSION_ACTIVITY_HEADER), "passive");

  const controller = new AbortController();
  const callerHeaders = new Headers({ "X-Trace-Hint": "keep-me" });
  const onHeader = () => {};
  const inputOptions = Object.freeze({
    signal: controller.signal,
    timeoutMs: 5_000,
    headers: callerHeaders,
    onHeader,
  });

  const merged = withPassiveSessionActivity(inputOptions);
  assert.notEqual(merged, inputOptions);
  assert.equal(merged.signal, controller.signal);
  assert.equal(merged.timeoutMs, 5_000);
  assert.equal(merged.onHeader, onHeader);
  assert.notEqual(merged.headers, callerHeaders);
  assert.equal(new Headers(merged.headers).get("X-Trace-Hint"), "keep-me");
  assert.equal(new Headers(merged.headers).get(SESSION_ACTIVITY_HEADER), "passive");
  assert.equal(callerHeaders.has(SESSION_ACTIVITY_HEADER), false);
});

test("createPassivePollTracker distinguishes initial loads, key switches, invalidations, resets, disabled polling, and interactive scopes from passive polls", async () => {
  const tracker = createPassivePollTracker();

  // Initial fetch is interactive; repeated fetch for the same key with prior data is passive.
  assert.equal(tracker.consume({ key: "q:1", hasPriorData: false }), false);
  assert.equal(tracker.consume({ key: "q:1", hasPriorData: true }), true);

  // Without prior data (e.g. initial load failed), retry stays interactive.
  assert.equal(tracker.consume({ key: "q:1", hasPriorData: false }), false);

  // Explicit cache invalidation stays interactive; subsequent tick returns to passive.
  assert.equal(tracker.consume({ key: "q:1", hasPriorData: true, invalidated: true }), false);
  assert.equal(tracker.consume({ key: "q:1", hasPriorData: true }), true);

  // Disabled polling never marks fetches passive.
  assert.equal(tracker.consume({ key: "q:1", hasPriorData: true, pollingEnabled: false }), false);

  // Switching target key resets to interactive for the first fetch of the new key.
  assert.equal(tracker.consume({ key: "q:2", hasPriorData: true }), false);
  assert.equal(tracker.consume({ key: "q:2", hasPriorData: true }), true);

  // reset() forces the next fetch of the same key to be interactive again.
  tracker.reset();
  assert.equal(tracker.consume({ key: "q:2", hasPriorData: true }), false);
  assert.equal(tracker.consume({ key: "q:2", hasPriorData: true }), true);

  // runInteractive() keeps overlapping/nested manual refreshes interactive and recovers on rejection.
  let releaseFirst;
  const firstPending = new Promise((resolve) => {
    releaseFirst = resolve;
  });
  const firstRun = tracker.runInteractive(async () => {
    assert.equal(tracker.consume({ key: "q:2", hasPriorData: true }), false);
    await firstPending;
    return "ok";
  });
  await assert.rejects(
    tracker.runInteractive(async () => {
      assert.equal(tracker.consume({ key: "q:2", hasPriorData: true }), false);
      throw new Error("boom");
    }),
    /boom/,
  );
  // First interactive scope is still active, so fetch remains interactive until it settles.
  assert.equal(tracker.consume({ key: "q:2", hasPriorData: true }), false);
  releaseFirst();
  assert.equal(await firstRun, "ok");
  // Once all interactive scopes finish, automated poll ticks are passive again.
  assert.equal(tracker.consume({ key: "q:2", hasPriorData: true }), true);

  // resolveHeaders & resolveCallOptions preserve inputs on interactive and merge immutably on passive.
  const baseHeaders = { "X-Custom": "1" };
  tracker.reset();
  assert.equal(tracker.resolveHeaders({ key: "q:3", hasPriorData: false }, baseHeaders), baseHeaders);
  const passiveHeaders = tracker.resolveHeaders({ key: "q:3", hasPriorData: true }, baseHeaders);
  assert.equal(passiveHeaders instanceof Headers, true);
  assert.equal(passiveHeaders.get("X-Custom"), "1");
  assert.equal(passiveHeaders.get(SESSION_ACTIVITY_HEADER), SESSION_ACTIVITY_PASSIVE);
  assert.equal("X-Memoh-Session-Activity" in baseHeaders, false);

  const controller = new AbortController();
  const baseOptions = Object.freeze({ signal: controller.signal, timeoutMs: 2_000 });
  tracker.reset();
  assert.equal(tracker.resolveCallOptions({ key: "q:4", hasPriorData: false }, baseOptions), baseOptions);
  const passiveOptions = tracker.resolveCallOptions({ key: "q:4", hasPriorData: true }, baseOptions);
  assert.notEqual(passiveOptions, baseOptions);
  assert.equal(passiveOptions?.signal, controller.signal);
  assert.equal(passiveOptions?.timeoutMs, 2_000);
  assert.equal(new Headers(passiveOptions?.headers).get(SESSION_ACTIVITY_HEADER), SESSION_ACTIVITY_PASSIVE);
});
