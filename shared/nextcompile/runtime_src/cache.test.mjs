// @ts-check
// Tests for the next/cache primitives. Run with: node --test cache.test.mjs
//
// cache.mjs keeps per-isolate state at module scope. Each test loads its own
// module instance (a fresh isolate) so state never leaks between tests, and
// the cross-isolate tests load two instances that share only a fake KV.
import { test, afterEach, mock } from "node:test";
import assert from "node:assert/strict";

import { createRequestContext, runWithContext } from "./context.mjs";

/** @typedef {typeof import("./cache.mjs")} CacheModule */
/** @typedef {import("./cache.mjs").CacheKV} CacheKV */

let isolates = 0;

/**
 * A fresh module instance: what a new (or evicted and restarted) isolate sees.
 * @returns {Promise<CacheModule>}
 */
async function freshIsolate() {
  isolates += 1;
  const spec = `./cache.mjs?isolate=${String(isolates)}`;
  /** @type {unknown} */
  const mod = await import(spec);
  return /** @type {CacheModule} */ (mod);
}

/**
 * A Map-backed KV fake that, like Workers KV, rejects keys over 512 bytes.
 * @param {{ failPut?: boolean }} [opts]
 * @returns {CacheKV & { store: Map<string, string>, puts: string[] }}
 */
function fakeKV(opts = {}) {
  /** @type {Map<string, string>} */
  const store = new Map();
  /** @type {string[]} */
  const puts = [];
  /** @param {string} key */
  const checkKey = (key) => {
    if (new TextEncoder().encode(key).length > 512) throw new TypeError("KV key too long");
  };
  return {
    store,
    puts,
    get(key, type) {
      checkKey(key);
      const v = store.get(key);
      if (v === undefined) return Promise.resolve(null);
      return Promise.resolve(type === "json" ? /** @type {unknown} */ (JSON.parse(v)) : v);
    },
    put(key, value) {
      checkKey(key);
      if (opts.failPut) return Promise.reject(new Error("KV unavailable"));
      puts.push(key);
      store.set(key, value);
      return Promise.resolve();
    },
    delete(key) {
      store.delete(key);
      return Promise.resolve();
    },
  };
}

/** @typedef {import("./context.mjs").RequestContext & { pending: Promise<unknown>[] }} TestContext */

/**
 * A request context as the dispatcher builds it, with the waitUntil promises
 * collected in `pending`.
 * @param {CacheKV} [kv]
 * @returns {TestContext}
 */
function requestCtx(kv) {
  /** @type {Promise<unknown>[]} */
  const pending = [];
  const req = new Request("https://app.example.com/");
  const ctx = createRequestContext(req, kv ? { NEXTCOMPILE_CACHE: kv } : {}, new URL(req.url), {}, {
    waitUntil(p) { pending.push(p); },
  });
  return Object.assign(ctx, { pending });
}

/**
 * Run fn inside a request scope, like the dispatcher does.
 * @param {TestContext} ctx
 * @param {() => Promise<void>} fn
 * @returns {Promise<void>}
 */
async function inRequest(ctx, fn) {
  await runWithContext(ctx, fn);
}

afterEach(() => {
  mock.timers.reset();
  mock.restoreAll();
});

// ── revalidatePath / revalidateTag / isStale / clearStale ────────────────────

void test("revalidatePath marks only that path stale until it is cleared", async () => {
  const c = await freshIsolate();
  await c.revalidatePath("/blog");
  assert.equal(await c.isStale("/blog", [], undefined), true);
  assert.equal(await c.isStale("/about", [], undefined), false);
  await c.clearStale("/blog", [], undefined);
  assert.equal(await c.isStale("/blog", [], undefined), false);
});

void test("empty path or tag is a no-op", async () => {
  const c = await freshIsolate();
  await c.revalidatePath("");
  await c.revalidateTag("");
  assert.equal(await c.isStale("", [""], undefined), false);
});

void test("a stale marker self-heals after the window when nothing clears it", async () => {
  mock.timers.enable({ apis: ["Date"], now: 1_000_000 });
  const c = await freshIsolate();
  await c.revalidatePath("/blog");
  mock.timers.tick(59_000);
  assert.equal(await c.isStale("/blog", [], undefined), true);
  mock.timers.tick(2_000);
  assert.equal(await c.isStale("/blog", [], undefined), false);
});

void test("revalidateTag fans out to the manifest's paths for that tag", async () => {
  const c = await freshIsolate();
  c.initCacheIndex({ tags: { posts: ["/blog", "/feed"], other: ["/x"], junk: "not-a-list" } });
  const ctx = requestCtx();
  await inRequest(ctx, () => c.revalidateTag("posts"));
  assert.deepEqual(ctx.revalidatedTags, ["posts"]);
  assert.deepEqual(ctx.revalidatedPaths, ["/blog", "/feed"]);
  assert.equal(await c.isStale("/feed", [], undefined), true);
  assert.equal(await c.isStale("/x", [], undefined), false);
  // A non-list entry or an inherited key never throws.
  await c.revalidateTag("junk");
  await c.revalidateTag("constructor");
});

void test("a tag marker stops applying to a path once that path is re-rendered, not to the other paths", async () => {
  const c = await freshIsolate();
  await c.revalidateTag("posts"); // no tag index: only the tag marker
  assert.equal(await c.isStale("/a", ["posts"], undefined), true);
  assert.equal(await c.isStale("/b", ["posts"], undefined), true);
  await c.clearStale("/a", ["posts"], undefined);
  assert.equal(await c.isStale("/a", ["posts"], undefined), false);
  assert.equal(await c.isStale("/b", ["posts"], undefined), true);
});

void test("interleaved requests each record only their own revalidations", async () => {
  const c = await freshIsolate();
  const alice = requestCtx();
  const bob = requestCtx();
  /** @type {() => void} */
  let releaseAlice = () => undefined;
  const aliceGate = new Promise((resolve) => { releaseAlice = () => { resolve(undefined); }; });
  await Promise.all([
    inRequest(alice, async () => {
      await aliceGate; // Bob's request runs while Alice's is suspended.
      await c.revalidatePath("/alice");
    }),
    inRequest(bob, async () => {
      await c.revalidatePath("/bob");
      releaseAlice();
    }),
  ]);
  assert.deepEqual(alice.revalidatedPaths, ["/alice"]);
  assert.deepEqual(bob.revalidatedPaths, ["/bob"]);
});

void test("revalidating outside a request still marks this isolate", async () => {
  const c = await freshIsolate();
  await c.revalidatePath("/cron");
  assert.equal(await c.isStale("/cron", undefined, undefined), true);
});

void test("stale markers are bounded: the oldest is dropped first", async () => {
  const c = await freshIsolate();
  for (let i = 0; i <= 10_000; i++) await c.revalidatePath(`/p/${String(i)}`);
  assert.equal(await c.isStale("/p/0", [], undefined), false);
  assert.equal(await c.isStale("/p/1", [], undefined), true);
  assert.equal(await c.isStale("/p/10000", [], undefined), true);
});

// ── KV tier: what other isolates see ─────────────────────────────────────────

void test("a revalidation in one isolate is visible to a fresh isolate through KV", async () => {
  const kv = fakeKV();
  const a = await freshIsolate();
  const b = await freshIsolate();
  await inRequest(requestCtx(kv), () => a.revalidatePath("/blog"));
  assert.ok(kv.store.has("rev:/blog"));
  assert.equal(await b.isStale("/blog", [], { NEXTCOMPILE_CACHE: kv }), true);
  await b.clearStale("/blog", [], { NEXTCOMPILE_CACHE: kv });
  assert.equal(kv.store.has("rev:/blog"), false);
  assert.equal(await a.isStale("/blog", [], { NEXTCOMPILE_CACHE: kv }), true, "isolate a still has its own marker");
  const c = await freshIsolate();
  assert.equal(await c.isStale("/blog", [], { NEXTCOMPILE_CACHE: kv }), false);
});

void test("after a re-render, a KV tag marker no longer makes that path stale (it used to for 24h)", async () => {
  const kv = fakeKV();
  const env = { NEXTCOMPILE_CACHE: kv };
  const writer = await freshIsolate();
  await inRequest(requestCtx(kv), () => writer.revalidateTag("posts"));
  assert.ok(kv.store.has("revTag:posts"));

  const reader = await freshIsolate();
  assert.equal(await reader.isStale("/blog", ["posts"], env), true);
  await reader.clearStale("/blog", ["posts"], env);
  assert.equal(await reader.isStale("/blog", ["posts"], env), false);
  // Another isolate sees the per-path clear through KV as well.
  const third = await freshIsolate();
  assert.equal(await third.isStale("/blog", ["posts"], env), false);
  // A path that shares the tag but was not re-rendered is still stale.
  assert.equal(await third.isStale("/feed", ["posts"], env), true);
});

void test("a tag revalidated again after a re-render makes the path stale again", async () => {
  mock.timers.enable({ apis: ["Date"], now: 1_000_000 });
  const kv = fakeKV();
  const env = { NEXTCOMPILE_CACHE: kv };
  const writer = await freshIsolate();
  const reader = await freshIsolate();
  await inRequest(requestCtx(kv), () => writer.revalidateTag("posts"));
  mock.timers.tick(1_000);
  await reader.clearStale("/blog", ["posts"], env);
  mock.timers.tick(1_000);
  await inRequest(requestCtx(kv), () => writer.revalidateTag("posts"));
  assert.equal(await reader.isStale("/blog", ["posts"], env), true);
});

void test("KV marker writes that fail are logged, and this isolate still sees the marker", async () => {
  const warn = mock.method(console, "warn", () => undefined);
  const c = await freshIsolate();
  await inRequest(requestCtx(fakeKV({ failPut: true })), () => c.revalidatePath("/blog"));
  assert.equal(await c.isStale("/blog", [], undefined), true);
  assert.equal(warn.mock.callCount(), 1);
});

// ── unstable_cache ───────────────────────────────────────────────────────────

void test("unstable_cache memoizes by arguments", async () => {
  const c = await freshIsolate();
  let calls = 0;
  const get = c.unstable_cache((/** @type {number} */ id) => { calls += 1; return { id }; }, ["user"]);
  assert.deepEqual(await get(1), { id: 1 });
  assert.deepEqual(await get(1), { id: 1 });
  assert.deepEqual(await get(2), { id: 2 });
  assert.equal(calls, 2);
});

void test("a caller mutating its result cannot change what the next caller gets", async () => {
  const c = await freshIsolate();
  const get = c.unstable_cache(() => ({ role: "user" }), ["profile"]);
  const first = await get();
  const second = await get();
  second.role = "admin";
  const third = await get();
  assert.equal(third.role, "user");
  assert.notEqual(third, second);
  assert.equal(first.role, "user");
});

void test("two functions with the same (or no) key parts do not share entries", async () => {
  const c = await freshIsolate();
  const users = c.unstable_cache(() => "users");
  const posts = c.unstable_cache(() => "posts");
  assert.equal(await users(), "users");
  assert.equal(await posts(), "posts");
});

void test("revalidate is a TTL in seconds", async () => {
  mock.timers.enable({ apis: ["Date"], now: 1_000_000 });
  const c = await freshIsolate();
  let calls = 0;
  const get = c.unstable_cache(() => { calls += 1; return calls; }, ["n"], { revalidate: 10 });
  assert.equal(await get(), 1);
  mock.timers.tick(9_000);
  assert.equal(await get(), 1);
  mock.timers.tick(2_000);
  assert.equal(await get(), 2);
});

void test("revalidate: 0 is rejected, like Next", async () => {
  const c = await freshIsolate();
  assert.throws(() => c.unstable_cache(() => 1, ["x"], { revalidate: 0 }), Error);
});

void test("revalidateTag invalidates older entries for good, not just for the stale window", async () => {
  mock.timers.enable({ apis: ["Date"], now: 1_000_000 });
  const c = await freshIsolate();
  let calls = 0;
  const get = c.unstable_cache(() => { calls += 1; return calls; }, ["n"], { tags: ["posts"] });
  assert.equal(await get(), 1);
  mock.timers.tick(1);
  await c.revalidateTag("posts");
  mock.timers.tick(120_000); // well past the 60s marker window
  assert.equal(await get(), 2);
  assert.equal(await get(), 2);
});

void test("memoized entries are bounded: the least recently used is recomputed", async () => {
  const c = await freshIsolate();
  /** @type {Map<number, number>} */
  const calls = new Map();
  const get = c.unstable_cache((/** @type {number} */ n) => { calls.set(n, (calls.get(n) ?? 0) + 1); return n; }, ["lru"]);
  for (let i = 0; i <= 1_000; i++) await get(i);
  await get(1_000);
  assert.equal(calls.get(1_000), 1, "recent entry still cached");
  await get(0);
  assert.equal(calls.get(0), 2, "oldest entry was evicted");
});

void test("a non-serializable result is returned uncached instead of failing the call", async () => {
  const warn = mock.method(console, "warn", () => undefined);
  const c = await freshIsolate();
  const kv = fakeKV();
  let calls = 0;
  const get = c.unstable_cache(() => { calls += 1; return 10n; }, ["big"]);
  /** @type {bigint[]} */
  const got = [];
  await inRequest(requestCtx(kv), async () => {
    got.push(await get(), await get());
  });
  assert.deepEqual(got, [10n, 10n]);
  assert.equal(calls, 2);
  assert.ok(warn.mock.callCount() >= 1);
});

void test("undefined results are cached too", async () => {
  const c = await freshIsolate();
  let calls = 0;
  /** @returns {string | undefined} */
  const nothing = () => { calls += 1; return undefined; };
  const get = c.unstable_cache(nothing, ["u"]);
  assert.equal(await get(), undefined);
  assert.equal(await get(), undefined);
  assert.equal(calls, 1);
});

void test("unstable_cache persists to KV under a short hashed key, inside waitUntil", async () => {
  const kv = fakeKV();
  const ctx = requestCtx(kv);
  const writer = await freshIsolate();
  const longArg = "x".repeat(2_000); // would blow KV's 512-byte key limit unhashed
  const get = writer.unstable_cache((/** @type {string} */ s) => ({ len: s.length }), ["long"]);
  await inRequest(ctx, async () => { await get(longArg); });
  assert.equal(ctx.pending.length, 1);
  await Promise.all(ctx.pending);
  assert.equal(kv.puts.length, 1);
  assert.match(kv.puts[0] ?? "", /^uc:[0-9a-f]{64}$/);
});

void test("a KV entry is read back by a fresh isolate without calling the function", async () => {
  const kv = fakeKV();
  let calls = 0;
  const fn = (/** @type {number} */ n) => { calls += 1; return { n }; };
  const ctx = requestCtx(kv);
  const writer = await freshIsolate();
  await inRequest(ctx, async () => { await writer.unstable_cache(fn, ["same"])(7); });
  await Promise.all(ctx.pending);
  assert.equal(calls, 1);

  const reader = await freshIsolate();
  /** @type {unknown[]} */
  const got = [];
  await inRequest(requestCtx(kv), async () => { got.push(await reader.unstable_cache(fn, ["same"])(7)); });
  assert.deepEqual(got, [{ n: 7 }]);
  assert.equal(calls, 1, "served from KV");
});

void test("a KV entry older than a KV tag marker is not used", async () => {
  mock.timers.enable({ apis: ["Date"], now: 1_000_000 });
  const kv = fakeKV();
  let calls = 0;
  const fn = () => { calls += 1; return calls; };
  const ctx = requestCtx(kv);
  const writer = await freshIsolate();
  await inRequest(ctx, async () => { await writer.unstable_cache(fn, ["t"], { tags: ["posts"] })(); });
  await Promise.all(ctx.pending);
  mock.timers.tick(1_000);
  await inRequest(requestCtx(kv), () => writer.revalidateTag("posts"));

  const reader = await freshIsolate();
  /** @type {unknown[]} */
  const got = [];
  await inRequest(requestCtx(kv), async () => { got.push(await reader.unstable_cache(fn, ["t"], { tags: ["posts"] })()); });
  assert.deepEqual(got, [2]);
});

void test("KV read and write failures fall back to computing, and are logged", async () => {
  const warn = mock.method(console, "warn", () => undefined);
  const kv = fakeKV({ failPut: true });
  mock.method(kv, "get", () => Promise.reject(new Error("KV down")));
  const ctx = requestCtx(kv);
  const c = await freshIsolate();
  /** @type {unknown[]} */
  const got = [];
  await inRequest(ctx, async () => { got.push(await c.unstable_cache(() => "fresh", ["f"])()); });
  await Promise.all(ctx.pending);
  assert.deepEqual(got, ["fresh"]);
  assert.equal(warn.mock.callCount(), 2);
});

void test("a NEXTCOMPILE_CACHE binding that is not KV disables tier 2 instead of throwing", async () => {
  const c = await freshIsolate();
  const env = { NEXTCOMPILE_CACHE: { get: "not a function" } };
  await c.revalidatePath("/blog");
  assert.equal(await c.isStale("/blog", ["t"], env), true);
  await c.clearStale("/blog", ["t"], env);
  assert.equal(await c.isStale("/blog", ["t"], env), false);
  assert.equal(await c.isStale("/blog", ["t"], { NEXTCOMPILE_CACHE: "string" }), false);
});
