// @ts-check
// A minimal test registry that runs inside workerd. The Node runner fetches
// /run and turns each result into a node:test subtest. Assertions use workerd's
// own node:assert, so a failure carries the real error type from the runtime.

/**
 * @typedef {{ waitUntil: (p: Promise<unknown>) => void }} WorkerCtx
 * @typedef {(ctx: WorkerCtx) => unknown} TestFn
 * @typedef {{ name: string, fn?: TestFn, todo?: string }} TestCase
 * @typedef {{ name: string, status: "pass" | "fail" | "todo", reason?: string, error?: { name: string, message: string, stack: string } }} TestResult
 */

/** @type {TestCase[]} */
const cases = [];

/**
 * Register a test.
 * @param {string} name
 * @param {TestFn} fn
 */
export function test(name, fn) {
  cases.push({ name, fn });
}

/**
 * Register a known gap or bug, documented with a reason. The runner reports
 * it as a node:test todo, so it is visible but does not fail the suite.
 * @param {string} name
 * @param {string} reason
 */
export function todo(name, reason) {
  cases.push({ name, todo: reason });
}

/**
 * Run every registered test in order and collect results.
 * @param {WorkerCtx} ctx
 * @returns {Promise<TestResult[]>}
 */
export async function runAll(ctx) {
  /** @type {TestResult[]} */
  const out = [];
  for (const c of cases) {
    if (c.todo !== undefined || !c.fn) {
      out.push({ name: c.name, status: "todo", reason: c.todo ?? "" });
      continue;
    }
    try {
      await c.fn(ctx);
      out.push({ name: c.name, status: "pass" });
    } catch (err) {
      const e = err instanceof Error ? err : new Error(String(err));
      out.push({ name: c.name, status: "fail", error: { name: e.name, message: e.message, stack: e.stack ?? "" } });
    }
  }
  return out;
}
