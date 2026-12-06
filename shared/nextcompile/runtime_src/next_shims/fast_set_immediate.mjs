// @ts-check
// Shim for next/dist/server/node-environment-extensions/fast-set-immediate.external.js
// (aliased by the legacy engine's esbuild config). Next's original patches
// require("node:timers").setImmediate at load time, which throws on
// esbuild's read-only ESM namespace wrapper in Workers. This shim keeps the
// exported surface and drops the patching.
//
// Scheduling order: workerd runs a zero-delay setTimeout BEFORE a
// setImmediate queued at the same time (Node does the reverse). Nothing here
// relies on either order; where Next's contract says "in a native
// immediate", we use setImmediate so the callback still queues behind the
// immediates already pending, on both runtimes.

/**
 * @typedef {(...args: unknown[]) => void} ImmediateCallback
 */

/**
 * @typedef {(callback: ImmediateCallback, ...args: unknown[]) => unknown} ScheduleImmediate
 */

/** No-op: fast immediates are never captured in this shim. */
export function DANGEROUSLY_runPendingImmediatesAfterCurrentTask() {
  // Intentionally empty: nothing is captured, so nothing is pending.
}

/** No-op: nothing is ever pending (see above). */
export function expectNoPendingImmediates() {
  // Intentionally empty: there is no captured-immediate queue to check.
}

/**
 * Schedule `callback(...args)` in a native immediate, or a zero-delay timer
 * where setImmediate does not exist (workerd without Node compat).
 *
 * Next exports its *original* `setImmediate` under this name and calls it
 * directly: `unpatchedSetImmediate(() => ...)` and
 * `new Promise((r) => unpatchedSetImmediate(r))`. So this must schedule the
 * callback, not return a scheduler.
 *
 * @type {ScheduleImmediate}
 */
export const unpatchedSetImmediate =
  typeof globalThis.setImmediate === "function"
    ? (callback, ...args) => globalThis.setImmediate(callback, ...args)
    : (callback, ...args) => setTimeout(callback, 0, ...args);

/**
 * Cancel a handle returned by unpatchedSetImmediate.
 *
 * @param {unknown} handle
 */
function cancelImmediate(handle) {
  if (typeof globalThis.setImmediate === "function") {
    globalThis.clearImmediate(/** @type {NodeJS.Immediate} */ (handle));
  } else {
    clearTimeout(/** @type {number} */ (handle));
  }
}

export class ImmediateTracker {
  /** No native immediates are tracked, so none are ever pending. */
  hasPendingImmediates() {
    return false;
  }

  scheduleIdleCheck() {
    // Intentionally empty: there is no sentinel to schedule.
  }

  /**
   * Call `callback` asynchronously in a native immediate (Next's contract),
   * so it runs after the immediates already queued. Returns a function that
   * cancels the call.
   *
   * @param {() => void} callback
   * @returns {() => void}
   */
  onIdle(callback) {
    let cancelled = false;
    const handle = unpatchedSetImmediate(() => {
      if (!cancelled) callback();
    });
    return () => {
      cancelled = true;
      cancelImmediate(handle);
    };
  }
}

/**
 * Run `callback(...args)` directly: there is no tracking to set up.
 *
 * @template {unknown[]} TArgs
 * @template TResult
 * @param {ImmediateTracker} _tracker
 * @param {(...args: TArgs) => TResult} callback
 * @param {TArgs} args
 * @returns {TResult}
 */
export function runWithNativeImmediateTracking(_tracker, callback, ...args) {
  return callback(...args);
}

export default {
  DANGEROUSLY_runPendingImmediatesAfterCurrentTask,
  expectNoPendingImmediates,
  unpatchedSetImmediate,
  ImmediateTracker,
  runWithNativeImmediateTracking,
};
