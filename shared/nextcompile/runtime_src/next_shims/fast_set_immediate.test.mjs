// @ts-check
// Tests for the fast-set-immediate shim. They never assert an order between
// timers and immediates: workerd runs a zero-delay timeout before an
// immediate queued at the same time, Node the reverse.
import { test } from "node:test";
import assert from "node:assert/strict";

import shimDefault, {
  DANGEROUSLY_runPendingImmediatesAfterCurrentTask,
  expectNoPendingImmediates,
  unpatchedSetImmediate,
  ImmediateTracker,
  runWithNativeImmediateTracking,
} from "./fast_set_immediate.mjs";

/** Resolve after one more native immediate, so earlier immediates have run. */
function nextImmediate() {
  return new Promise((resolve) => {
    setImmediate(resolve);
  });
}

// Bug: Next calls `unpatchedSetImmediate(cb)` and
// `new Promise((r) => unpatchedSetImmediate(r))`. The shim returned a bound
// setImmediate instead of scheduling, so the callback never ran and that
// promise never settled.
void test("unpatchedSetImmediate schedules the callback with its arguments", async () => {
  /** @type {unknown[]} */
  const got = await new Promise((resolve) => {
    unpatchedSetImmediate((...args) => {
      resolve(args);
    }, "a", 2);
  });
  assert.deepEqual(got, ["a", 2]);
});

void test("unpatchedSetImmediate can resolve a promise directly, as Next uses it", async () => {
  /** @type {Promise<string>} */
  const pending = new Promise((resolve) => {
    unpatchedSetImmediate(() => {
      resolve("settled");
    });
  });
  const settled = await pending;
  assert.equal(settled, "settled");
});

void test("ImmediateTracker.onIdle runs the callback after immediates already queued", async () => {
  /** @type {string[]} */
  const order = [];
  const done = new Promise((resolve) => {
    setImmediate(() => order.push("queued-first"));
    new ImmediateTracker().onIdle(() => {
      order.push("idle");
      resolve(undefined);
    });
  });
  await done;
  assert.deepEqual(order, ["queued-first", "idle"]);
});

void test("ImmediateTracker.onIdle can be cancelled", async () => {
  let ran = false;
  const cancel = new ImmediateTracker().onIdle(() => {
    ran = true;
  });
  cancel();
  await nextImmediate();
  await nextImmediate();
  assert.equal(ran, false);
});

void test("ImmediateTracker never reports pending immediates", () => {
  const tracker = new ImmediateTracker();
  tracker.scheduleIdleCheck();
  assert.equal(tracker.hasPendingImmediates(), false);
});

void test("runWithNativeImmediateTracking calls through with the arguments", () => {
  const tracker = new ImmediateTracker();
  const out = runWithNativeImmediateTracking(tracker, (a, b) => `${a}-${String(b)}`, "x", 1);
  assert.equal(out, "x-1");
});

void test("the no-op exports never throw, and the default export mirrors the named ones", () => {
  DANGEROUSLY_runPendingImmediatesAfterCurrentTask();
  expectNoPendingImmediates();
  assert.equal(shimDefault.unpatchedSetImmediate, unpatchedSetImmediate);
  assert.equal(shimDefault.ImmediateTracker, ImmediateTracker);
  assert.equal(shimDefault.runWithNativeImmediateTracking, runWithNativeImmediateTracking);
  assert.equal(shimDefault.DANGEROUSLY_runPendingImmediatesAfterCurrentTask, DANGEROUSLY_runPendingImmediatesAfterCurrentTask);
  assert.equal(shimDefault.expectNoPendingImmediates, expectNoPendingImmediates);
});
