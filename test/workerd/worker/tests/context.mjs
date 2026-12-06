// @ts-check
// Proves: context.mjs's AsyncLocalStorage scoping works in workerd. The
// request context survives await, timers, microtasks and stream callbacks, two
// interleaved requests never see each other's context, and the Cloudflare
// context symbol (@opennextjs/cloudflare's getCloudflareContext) is per request.
import assert from "node:assert/strict";
import { after, cookies, createRequestContext, getContext, headers, runWithCloudflareContext, runWithContext } from "../../runtime_src/context.mjs";
import { requestAsyncStorage } from "../../runtime_src/next_shims/async_storages.mjs";
import { test } from "../t.mjs";

const CF_SYMBOL = Symbol.for("__cloudflare-context__");

/**
 * @param {string} id
 * @returns {ReturnType<typeof createRequestContext>}
 */
function ctxFor(id) {
  const request = new Request(`https://app.test/${id}`, { headers: { "x-user": id, cookie: `sid=${id}` } });
  return createRequestContext(request, { USER: id }, new URL(request.url), { id }, null);
}

/** @param {number} ms */
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

test("context: getContext throws outside a request scope", () => {
  assert.throws(() => getContext(), Error);
});

test("context: survives await, setTimeout, queueMicrotask and a stream pull", async () => {
  const ctx = ctxFor("a");
  /** @type {unknown[]} */
  const seen = await runWithContext(ctx, async () => {
    const out = [];
    await Promise.resolve();
    out.push(getContext());
    await sleep(1);
    out.push(getContext());
    out.push(await new Promise((r) => { queueMicrotask(() => { r(getContext()); }); }));
    out.push(await new Promise((r) => { setTimeout(() => { r(getContext()); }, 0); }));
    const stream = new ReadableStream({
      pull(c) {
        c.enqueue(new TextEncoder().encode(getContext() === ctx ? "same" : "other"));
        c.close();
      },
    });
    out.push(await new Response(stream).text());
    return out;
  });
  assert.deepEqual(seen, [ctx, ctx, ctx, ctx, "same"]);
});

test("context: two interleaved requests keep their own context", async () => {
  const run = (/** @type {string} */ id, /** @type {number} */ delay) =>
    runWithContext(ctxFor(id), async () => {
      await sleep(delay);
      const h = await headers();
      const c = await cookies();
      await sleep(delay);
      return [getContext().params["id"], h.get("x-user"), c.get("sid")?.value];
    });
  const [a, b] = await Promise.all([run("a", 5), run("b", 1)]);
  assert.deepEqual(a, ["a", "a", "a"]);
  assert.deepEqual(b, ["b", "b", "b"]);
});

test("context: the Cloudflare context symbol is scoped per request", async () => {
  const read = () => /** @type {{ env: Record<string, string> } | undefined} */ (/** @type {any} */ (globalThis)[CF_SYMBOL]);
  const [x, y] = await Promise.all([
    runWithCloudflareContext({ env: { WHO: "x" } }, async () => { await sleep(3); return read()?.env["WHO"]; }),
    runWithCloudflareContext({ env: { WHO: "y" } }, async () => { await sleep(1); return read()?.env["WHO"]; }),
  ]);
  assert.deepEqual([x, y], ["x", "y"]);
});

test("context: next/headers' requestAsyncStorage sees the active request", async () => {
  const ctx = ctxFor("rs");
  const store = await runWithContext(ctx, async () => {
    await sleep(1);
    return requestAsyncStorage.getStore();
  });
  assert.ok(store, "requestAsyncStorage.getStore() returned nothing inside a request");
});

test("context: after() hands its work to ctx.waitUntil and keeps the context", async () => {
  /** @type {Promise<unknown>[]} */
  const waited = [];
  const request = new Request("https://app.test/after");
  const ctx = createRequestContext(request, {}, new URL(request.url), {}, { waitUntil: (/** @type {Promise<unknown>} */ p) => { waited.push(p); } });
  let ranWith;
  runWithContext(ctx, () => {
    after(async () => {
      await sleep(1);
      ranWith = getContext();
    });
  });
  assert.equal(waited.length, 1);
  await Promise.all(waited);
  assert.equal(ranWith, ctx);
});

test("context: after() rejects a non-function with TypeError", () => {
  const ctx = ctxFor("bad");
  runWithContext(ctx, () => {
    assert.throws(() => { after(/** @type {any} */ ("nope")); }, TypeError);
  });
});
