// @ts-check
// Tests for the Next internal async-storage shim.
import { test } from "node:test";
import assert from "node:assert/strict";
import { AsyncLocalStorage } from "node:async_hooks";

import {
  workAsyncStorage,
  actionAsyncStorage,
  afterTaskAsyncStorage,
  requestAsyncStorage,
} from "./async_storages.mjs";
import { runWithContext, createRequestContext } from "../context.mjs";

/**
 * @param {string} url
 * @param {Record<string, string>} [hdrs]
 */
function makeCtx(url, hdrs = {}) {
  return createRequestContext(new Request(url, { headers: hdrs }), {}, new URL(url), {}, null);
}

void test("requestAsyncStorage.getStore is undefined outside a request", () => {
  assert.equal(requestAsyncStorage.getStore(), undefined);
});

void test("requestAsyncStorage.getStore reflects the active request", () => {
  const ctx = makeCtx("https://a.example/", { cookie: "a=1" });
  const store = runWithContext(ctx, () => requestAsyncStorage.getStore());
  assert.ok(store);
  assert.equal(store.headers, ctx.responseHeaders);
  assert.equal(store.cookies, "a=1");
  assert.equal(store.mutableCookies, ctx.setCookies);
  assert.equal(store.draftMode, ctx.draft);
});

void test("requestAsyncStorage.getStore gives an empty cookie string without a Cookie header", () => {
  const store = runWithContext(makeCtx("https://a.example/"), () => requestAsyncStorage.getStore());
  assert.equal(store?.cookies, "");
});

void test("interleaved requests each see their own store", async () => {
  /** @type {() => void} */
  let releaseA = () => undefined;
  const gateA = new Promise((resolve) => {
    releaseA = () => {
      resolve(undefined);
    };
  });
  const pA = runWithContext(makeCtx("https://a.example/", { cookie: "u=a" }), async () => {
    await gateA;
    return requestAsyncStorage.getStore()?.cookies;
  });
  const pB = runWithContext(makeCtx("https://a.example/", { cookie: "u=b" }), () => {
    const seen = requestAsyncStorage.getStore()?.cookies;
    releaseA();
    return Promise.resolve(seen);
  });
  assert.deepEqual(await Promise.all([pA, pB]), ["u=a", "u=b"]);
});

void test("requestAsyncStorage.run calls through and returns the result", () => {
  assert.equal(requestAsyncStorage.run({ ignored: true }, () => 42), 42);
});

void test("the other storages are real AsyncLocalStorage instances", () => {
  for (const storage of [workAsyncStorage, actionAsyncStorage, afterTaskAsyncStorage]) {
    assert.ok(storage instanceof AsyncLocalStorage);
    assert.equal(storage.run("store", () => storage.getStore()), "store");
  }
});
