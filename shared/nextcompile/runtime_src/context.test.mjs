// Tests for per-request context & @opennextjs/cloudflare compatibility symbol.
// Run with: node --test shared/nextcompile/runtime_src/context.test.mjs
import { test } from "node:test";
import assert from "node:assert/strict";

import {
  runWithContext,
  runWithCloudflareContext,
  createRequestContext,
} from "./context.mjs";
import { dispatch } from "./dispatcher.mjs";

const CF_CONTEXT_SYMBOL = Symbol.for("__cloudflare-context__");

test("runWithContext populates Symbol.for('__cloudflare-context__') with env, ctx, cf", async () => {
  const dbBinding = { prepare: () => "ok" };
  const mediaBucket = { get: async () => null };
  const env = { DB: dbBinding, MEDIA: mediaBucket };
  const workerCtx = { waitUntil: () => {} };
  const cf = { country: "US", city: "Austin" };
  const req = new Request("https://hersi.dev/api/blog/analytics");
  Object.defineProperty(req, "cf", { value: cf });

  const reqCtx = createRequestContext(req, env, new URL(req.url), {}, workerCtx);

  let seen;
  await runWithContext(reqCtx, async () => {
    await Promise.resolve();
    seen = globalThis[CF_CONTEXT_SYMBOL];
  });

  assert.equal(seen?.env, env);
  assert.equal(seen?.env?.DB, dbBinding);
  assert.equal(seen?.env?.MEDIA, mediaBucket);
  assert.equal(seen?.ctx, workerCtx);
  assert.equal(seen?.cf, cf);
  assert.equal(globalThis[CF_CONTEXT_SYMBOL], undefined);
});

test("concurrent requests maintain isolated @opennextjs/cloudflare contexts across awaits", async () => {
  const envA = { DB: "db-a" };
  const envB = { DB: "db-b" };
  const ctxA = { waitUntil: () => "a" };
  const ctxB = { waitUntil: () => "b" };
  const cfA = { colo: "ZAG" };
  const cfB = { colo: "FRA" };

  let releaseA;
  const gateA = new Promise((r) => {
    releaseA = r;
  });

  const pA = runWithCloudflareContext({ env: envA, ctx: ctxA, cf: cfA }, async () => {
    const before = globalThis[CF_CONTEXT_SYMBOL];
    await gateA;
    const after = globalThis[CF_CONTEXT_SYMBOL];
    return { before, after };
  });

  const pB = runWithCloudflareContext({ env: envB, ctx: ctxB, cf: cfB }, async () => {
    const insideB = globalThis[CF_CONTEXT_SYMBOL];
    releaseA();
    await new Promise((r) => setTimeout(r, 5));
    const afterB = globalThis[CF_CONTEXT_SYMBOL];
    return { insideB, afterB };
  });

  const [resA, resB] = await Promise.all([pA, pB]);
  assert.equal(resA.before.env, envA);
  assert.equal(resA.after.env, envA);
  assert.equal(resA.after.ctx, ctxA);
  assert.equal(resA.after.cf, cfA);

  assert.equal(resB.insideB.env, envB);
  assert.equal(resB.afterB.env, envB);
  assert.equal(resB.afterB.ctx, ctxB);
  assert.equal(resB.afterB.cf, cfB);
});

test("external globalThis[Symbol.for('__cloudflare-context__')] fallback is preserved and restored", async () => {
  const fallback = { env: { FALLBACK: true }, ctx: undefined, cf: undefined };
  globalThis[CF_CONTEXT_SYMBOL] = fallback;
  try {
    assert.equal(globalThis[CF_CONTEXT_SYMBOL], fallback);
    const reqEnv = { DB: "req-db" };
    await runWithCloudflareContext({ env: reqEnv, ctx: undefined, cf: undefined }, async () => {
      assert.equal(globalThis[CF_CONTEXT_SYMBOL]?.env, reqEnv);
    });
    assert.equal(globalThis[CF_CONTEXT_SYMBOL], fallback);
  } finally {
    globalThis[CF_CONTEXT_SYMBOL] = undefined;
  }
});

test("dispatch() exposes Symbol.for('__cloudflare-context__') during entry.load() and handler execution", async () => {
  const dbBinding = { prepare: () => "d1" };
  const env = { DB: dbBinding };
  const workerCtx = { waitUntil: () => {} };
  const cf = { country: "KE" };
  const req = new Request("https://hersi.dev/api/blog/analytics");
  Object.defineProperty(req, "cf", { value: cf });

  let seenInLoad;
  let seenInHandler;

  const tables = {
    manifest: { routes: { ssg: {}, isr: {} }, isr: {} },
    staticTable: {
      "/api/blog/analytics": {
        kind: "api",
        async load() {
          seenInLoad = globalThis[CF_CONTEXT_SYMBOL];
          return {
            async GET() {
              seenInHandler = globalThis[CF_CONTEXT_SYMBOL];
              return Response.json({ dbOk: globalThis[CF_CONTEXT_SYMBOL]?.env?.DB === dbBinding });
            },
          };
        },
      },
    },
    dynamicTable: [],
  };

  const res = await dispatch(req, env, workerCtx, tables);
  assert.equal(res.status, 200);
  const body = await res.json();
  assert.equal(body.dbOk, true);
  assert.equal(seenInLoad?.env?.DB, dbBinding);
  assert.equal(seenInLoad?.ctx, workerCtx);
  assert.equal(seenInLoad?.cf, cf);
  assert.equal(seenInHandler?.env?.DB, dbBinding);
  assert.equal(globalThis[CF_CONTEXT_SYMBOL], undefined);
});
