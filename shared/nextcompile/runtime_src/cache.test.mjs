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
  assert.equal(await c.isStale("/blog", undefined), true);
  assert.equal(await c.isStale("/about", undefined), false);
  await c.clearStale("/blog", undefined);
  assert.equal(await c.isStale("/blog", undefined), false);
});

void test("empty path or tag is a no-op", async () => {
  const c = await freshIsolate();
  await c.revalidatePath("");
  await c.revalidateTag("");
  assert.equal(await c.isStale("", undefined), false);
});

void test("a stale marker stays until the path is re-rendered: expiring it brought back the build-time HTML", async () => {
  mock.timers.enable({ apis: ["Date"], now: 1_000_000 });
  const c = await freshIsolate();
  await c.revalidatePath("/blog");
  mock.timers.tick(61_000);
  assert.equal(await c.isStale("/blog", undefined), true);
  await c.clearStale("/blog", undefined);
  assert.equal(await c.isStale("/blog", undefined), false);
});

void test("revalidateTag fans out to the manifest's paths for that tag", async () => {
  const c = await freshIsolate();
  c.initCacheIndex({ tags: { posts: ["/blog", "/feed"], other: ["/x"], junk: "not-a-list" } });
  const ctx = requestCtx();
  await inRequest(ctx, () => c.revalidateTag("posts"));
  assert.deepEqual(ctx.revalidatedTags, ["posts"]);
  assert.deepEqual(ctx.revalidatedPaths, ["/blog", "/feed"]);
  assert.equal(await c.isStale("/feed", undefined), true);
  assert.equal(await c.isStale("/x", undefined), false);
  // A non-list entry or an inherited key never throws.
  await c.revalidateTag("junk");
  await c.revalidateTag("constructor");
});

void test("a tag marker stops applying to a path once that path is re-rendered, not to the other paths", async () => {
  const c = await freshIsolate();
  c.initCacheIndex({ tags: { posts: ["/a", "/b"] } });
  await c.revalidateTag("posts");
  assert.equal(await c.isStale("/a", undefined), true);
  assert.equal(await c.isStale("/b", undefined), true);
  await c.clearStale("/a", undefined);
  assert.equal(await c.isStale("/a", undefined), false);
  assert.equal(await c.isStale("/b", undefined), true);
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
  assert.equal(await c.isStale("/cron", undefined), true);
});

void test("stale markers are bounded, and a dropped marker still counts until the path is re-rendered", async () => {
  mock.timers.enable({ apis: ["Date"], now: 1_000_000 });
  const c = await freshIsolate();
  for (let i = 0; i <= 10_000; i++) await c.revalidatePath(`/p/${String(i)}`);
  // /p/0 fell out of the bounded map; it must not turn fresh again.
  assert.equal(await c.isStale("/p/0", undefined), true);
  assert.equal(await c.isStale("/p/1", undefined), true);
  assert.equal(await c.isStale("/p/10000", undefined), true);
  mock.timers.tick(1);
  await c.clearStale("/p/0", undefined);
  assert.equal(await c.isStale("/p/0", undefined), false);
});

// ── KV tier: what other isolates see ─────────────────────────────────────────

void test("a revalidation in one isolate is visible to a fresh isolate through KV", async () => {
  const kv = fakeKV();
  const a = await freshIsolate();
  const b = await freshIsolate();
  await inRequest(requestCtx(kv), () => a.revalidatePath("/blog"));
  assert.ok(kv.store.has("rev:/blog"));
  const seen = await b.readStaleness("/blog", { NEXTCOMPILE_CACHE: kv });
  assert.equal(seen.stale, true);
  await b.clearStale("/blog", { NEXTCOMPILE_CACHE: kv }, seen);
  assert.equal(kv.store.has("rev:/blog"), false);
  assert.equal(await a.isStale("/blog", { NEXTCOMPILE_CACHE: kv }), true, "isolate a still has its own marker");
  const c = await freshIsolate();
  assert.equal(await c.isStale("/blog", { NEXTCOMPILE_CACHE: kv }), false);
});

void test("after a re-render, a KV tag marker no longer makes that path stale (it used to for 24h)", async () => {
  const kv = fakeKV();
  const env = { NEXTCOMPILE_CACHE: kv };
  const writer = await freshIsolate();
  writer.initCacheIndex({ tags: { posts: ["/blog", "/feed"] } });
  await inRequest(requestCtx(kv), () => writer.revalidateTag("posts"));
  assert.ok(kv.store.has("revTag:posts"));

  const reader = await freshIsolate();
  const seen = await reader.readStaleness("/blog", env);
  assert.equal(seen.stale, true);
  await reader.clearStale("/blog", env, seen);
  assert.equal(await reader.isStale("/blog", env), false);
  // Another isolate sees the per-path clear through KV as well.
  const third = await freshIsolate();
  assert.equal(await third.isStale("/blog", env), false);
  // A path that shares the tag but was not re-rendered is still stale.
  assert.equal(await third.isStale("/feed", env), true);
});

void test("a tag revalidated again after a re-render makes the path stale again", async () => {
  mock.timers.enable({ apis: ["Date"], now: 1_000_000 });
  const kv = fakeKV();
  const env = { NEXTCOMPILE_CACHE: kv };
  const writer = await freshIsolate();
  const reader = await freshIsolate();
  writer.initCacheIndex({ tags: { posts: ["/blog"] } });
  await inRequest(requestCtx(kv), () => writer.revalidateTag("posts"));
  mock.timers.tick(1_000);
  await reader.clearStale("/blog", env, await reader.readStaleness("/blog", env));
  assert.equal(await reader.isStale("/blog", env), false);
  mock.timers.tick(1_000);
  await inRequest(requestCtx(kv), () => writer.revalidateTag("posts"));
  assert.equal(await reader.isStale("/blog", env), true);
});

void test("KV marker writes that fail are logged, and this isolate still sees the marker", async () => {
  const warn = mock.method(console, "warn", () => undefined);
  const c = await freshIsolate();
  await inRequest(requestCtx(fakeKV({ failPut: true })), () => c.revalidatePath("/blog"));
  assert.equal(await c.isStale("/blog", undefined), true);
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

void test("cookies() and headers() inside unstable_cache reject instead of caching one visitor's data for all", async () => {
  const c = await freshIsolate();
  const ctxMod = await import("./context.mjs");
  const whoAmI = c.unstable_cache(async () => (await ctxMod.cookies()).get("user")?.value, ["who"]);
  const agent = c.unstable_cache(async () => (await ctxMod.headers()).get("user-agent"), ["ua"]);
  /**
   * @param {string} user
   * @returns {TestContext}
   */
  const visitor = (user) => {
    const req = new Request("https://app.example.com/", { headers: { cookie: `user=${user}`, "user-agent": user } });
    return Object.assign(createRequestContext(req, {}, new URL(req.url), {}, null), { pending: [] });
  };
  for (const user of ["alice", "bob"]) {
    await inRequest(visitor(user), async () => {
      await assert.rejects(whoAmI(), /cookies.*unstable_cache/);
      await assert.rejects(agent(), /headers.*unstable_cache/);
    });
  }
  // Outside the cached function the accessors still work in the same request.
  await inRequest(visitor("carol"), async () => {
    await assert.rejects(whoAmI());
    assert.equal((await ctxMod.cookies()).get("user")?.value, "carol");
  });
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
  assert.equal(await c.isStale("/blog", env), true);
  await c.clearStale("/blog", env, { token: "ignored without KV" });
  assert.equal(await c.isStale("/blog", env), false);
  assert.equal(await c.isStale("/blog", { NEXTCOMPILE_CACHE: "string" }), false);
});

// ── tag revalidation outlives the stale window (L10) and render races (L11) ──

void test("an isStale sweep of an old tag marker cannot bring back pre-revalidation data", async () => {
  mock.timers.enable({ apis: ["Date"], now: 1_000_000 });
  const c = await freshIsolate();
  let calls = 0;
  const get = c.unstable_cache(() => { calls += 1; return calls; }, ["n"], { tags: ["posts"] });
  assert.equal(await get(), 1);
  mock.timers.tick(1);
  await c.revalidateTag("posts");
  mock.timers.tick(120_000);
  // isStale() no longer sweeps markers after a window; either way the
  // memoized entry from before revalidateTag must not come back.
  assert.equal(await c.isStale("/feed", undefined), false, "no manifest maps posts to /feed");
  assert.equal(await get(), 2, "the entry from before revalidateTag must not be served");
});

void test("an unstable_cache memory hit honours a tag revalidated on another isolate", async () => {
  mock.timers.enable({ apis: ["Date"], now: 1_000_000 });
  const kv = fakeKV();
  const a = await freshIsolate();
  const b = await freshIsolate();
  let calls = 0;
  const get = a.unstable_cache(() => { calls += 1; return calls; }, ["n"], { tags: ["posts"], revalidate: false });
  const ctxA = requestCtx(kv);
  await inRequest(ctxA, async () => {
    assert.equal(await get(), 1);
  });
  await Promise.all(ctxA.pending);
  mock.timers.tick(1_000);
  await inRequest(requestCtx(kv), () => b.revalidateTag("posts"));
  mock.timers.tick(1_000);
  await inRequest(requestCtx(kv), async () => {
    assert.equal(await get(), 2, "isolate A must see isolate B's revalidateTag");
  });
});

void test("a tag marker evicted from the bounded map still invalidates older entries", async () => {
  mock.timers.enable({ apis: ["Date"], now: 1_000_000 });
  const c = await freshIsolate();
  let calls = 0;
  const get = c.unstable_cache(() => { calls += 1; return calls; }, ["n"], { tags: ["posts"] });
  assert.equal(await get(), 1);
  mock.timers.tick(1);
  await c.revalidateTag("posts");
  for (let i = 0; i < 10_001; i++) await c.revalidateTag(`other-${String(i)}`);
  assert.equal(await get(), 2);
});

void test("clearStale keeps a revalidatePath that landed during the re-render", async () => {
  mock.timers.enable({ apis: ["Date"], now: 1_000_000 });
  const c = await freshIsolate();
  const renderStartedAt = Date.now();
  mock.timers.tick(500);
  await c.revalidatePath("/blog"); // arrives mid-render
  mock.timers.tick(500);
  await c.clearStale("/blog", undefined, { renderStartedAt });
  assert.equal(await c.isStale("/blog", undefined), true, "the newer revalidation must survive");
  await c.clearStale("/blog", undefined, { renderStartedAt: Date.now() });
  assert.equal(await c.isStale("/blog", undefined), false);
});

void test("clearStale keeps a revalidateTag that landed during the re-render, here and in KV", async () => {
  mock.timers.enable({ apis: ["Date"], now: 1_000_000 });
  const kv = fakeKV();
  const env = { NEXTCOMPILE_CACHE: kv };
  const c = await freshIsolate();
  const renderStartedAt = Date.now();
  mock.timers.tick(500);
  c.initCacheIndex({ tags: { posts: ["/blog"] } });
  const seen = await c.readStaleness("/blog", env); // nothing yet
  await inRequest(requestCtx(kv), async () => {
    await c.revalidateTag("posts");
    await c.revalidatePath("/blog");
  });
  mock.timers.tick(500);
  await c.clearStale("/blog", env, { renderStartedAt, token: seen.token });
  assert.equal(await c.isStale("/blog", env), true);
  assert.ok(kv.store.has("rev:/blog"), "a KV path marker newer than the render stays");
  const other = await freshIsolate();
  assert.equal(await other.isStale("/blog", env), true, "other isolates still see it stale");
});

void test("clearStale logs a KV failure and still clears this isolate; a junk marker still counts as stale", async () => {
  const warn = mock.method(console, "warn", () => undefined);
  const broken = fakeKV();
  mock.method(broken, "get", () => Promise.reject(new Error("KV down")));
  const c = await freshIsolate();
  await c.revalidatePath("/blog");
  await c.clearStale("/blog", { NEXTCOMPILE_CACHE: broken }, { token: "1:x" });
  assert.equal(await c.isStale("/blog", undefined), false);
  assert.equal(warn.mock.callCount(), 1);

  const kv = fakeKV();
  kv.store.set("rev:/blog", "junk");
  const seen = await c.readStaleness("/blog", { NEXTCOMPILE_CACHE: kv });
  assert.deepEqual(seen, { stale: true, token: "junk" });
  await c.clearStale("/blog", { NEXTCOMPILE_CACHE: kv }, seen);
  assert.equal(kv.store.has("rev:/blog"), false);
});

void test("an unstable_cache memory hit whose KV tag check fails is recomputed, not trusted", async () => {
  const warn = mock.method(console, "warn", () => undefined);
  const kv = fakeKV();
  const c = await freshIsolate();
  let calls = 0;
  const get = c.unstable_cache(() => { calls += 1; return calls; }, ["n"], { tags: ["posts"] });
  const first = requestCtx(kv);
  await inRequest(first, async () => {
    assert.equal(await get(), 1);
  });
  await Promise.all(first.pending);
  mock.method(kv, "get", () => Promise.reject(new Error("KV down")));
  await inRequest(requestCtx(kv), async () => {
    assert.equal(await get(), 2);
  });
  assert.ok(warn.mock.callCount() >= 1);
});

// ── round 2: draft mode, compute races, durable markers ──────────────────────

/**
 * A KV fake that honours expirationTtl against Date.now(), so tests can see
 * what happens once Workers KV drops a key.
 * @returns {CacheKV & { store: Map<string, { value: string, expiresAt: number }>, ttls: Map<string, number | undefined> }}
 */
function expiringKV() {
  /** @type {Map<string, { value: string, expiresAt: number }>} */
  const store = new Map();
  /** @type {Map<string, number | undefined>} */
  const ttls = new Map();
  /** @param {string} key */
  const live = (key) => {
    const hit = store.get(key);
    if (!hit) return undefined;
    if (Date.now() >= hit.expiresAt) {
      store.delete(key);
      return undefined;
    }
    return hit.value;
  };
  return {
    store,
    ttls,
    get(key, type) {
      const v = live(key);
      if (v === undefined) return Promise.resolve(null);
      return Promise.resolve(type === "json" ? /** @type {unknown} */ (JSON.parse(v)) : v);
    },
    put(key, value, opts) {
      const ttl = opts?.expirationTtl;
      ttls.set(key, ttl);
      store.set(key, { value, expiresAt: ttl === undefined ? Number.POSITIVE_INFINITY : Date.now() + ttl * 1000 });
      return Promise.resolve();
    },
    delete(key) {
      store.delete(key);
      return Promise.resolve();
    },
  };
}

void test("unstable_cache neither reads nor writes the cache in draft mode, like Next", async () => {
  const kv = fakeKV();
  const c = await freshIsolate();
  let published = true;
  let calls = 0;
  const get = c.unstable_cache(() => { calls += 1; return published ? "published" : "DRAFT"; }, ["post"], { tags: ["posts"] });

  const visitor = requestCtx(kv);
  await inRequest(visitor, async () => {
    assert.equal(await get(), "published");
  });
  await Promise.all(visitor.pending);

  published = false; // the CMS now returns draft content to draft viewers
  const editor = requestCtx(kv);
  editor.draft.enabled = true;
  await inRequest(editor, async () => {
    assert.equal(await get(), "DRAFT", "a draft viewer must not be served the cached published value");
    assert.equal(await get(), "DRAFT");
  });
  await Promise.all(editor.pending);
  assert.equal(calls, 3);

  published = true;
  const next = requestCtx(kv);
  await inRequest(next, async () => {
    assert.equal(await get(), "published", "draft data must never be stored for public visitors");
  });
  assert.equal(calls, 3, "the published entry from before is still the cached one");
  const fresh = await freshIsolate();
  const getFresh = fresh.unstable_cache(() => "recomputed", ["post"], { tags: ["posts"] });
  // Same key on a fresh isolate (the function source differs, so use the KV
  // store directly): no draft value was ever persisted.
  for (const v of kv.store.values()) assert.ok(!v.includes("DRAFT"), "draft data reached KV");
  await inRequest(requestCtx(kv), async () => {
    assert.equal(await getFresh(), "recomputed");
  });
});

void test("a revalidateTag that lands while unstable_cache computes is not hidden by the new entry", async () => {
  mock.timers.enable({ apis: ["Date"], now: 1_000_000 });
  const c = await freshIsolate();
  let calls = 0;
  /** @type {() => void} */
  let release = () => undefined;
  const gate = new Promise((resolve) => { release = () => { resolve(undefined); }; });
  /** @type {() => void} */
  let markStarted = () => undefined;
  const started = new Promise((resolve) => { markStarted = () => { resolve(undefined); }; });
  const get = c.unstable_cache(async () => {
    calls += 1;
    if (calls === 1) {
      markStarted(); // reads the database here, before the write below
      await gate;
    }
    return `v${String(calls)}`;
  }, ["n"], { tags: ["posts"] });
  const first = get();
  await started;
  mock.timers.tick(10);
  await c.revalidateTag("posts"); // a write + revalidate lands mid-compute
  mock.timers.tick(10);
  release();
  assert.equal(await first, "v1");
  assert.equal(await get(), "v2", "the value computed before the revalidation must not count as fresh");
});

void test("a KV unstable_cache entry cannot outlive its tag's revalidation marker", async () => {
  mock.timers.enable({ apis: ["Date"], now: 1_000_000 });
  const kv = expiringKV();
  let calls = 0;
  // One function object, so every isolate derives the same cache key.
  const load = () => { calls += 1; return `v${String(calls)}`; };
  const opts = { tags: ["posts"], revalidate: 604_800 };

  const writer = await freshIsolate();
  const first = requestCtx(kv);
  await inRequest(first, async () => {
    assert.equal(await writer.unstable_cache(load, ["n"], opts)(), "v1");
  });
  await Promise.all(first.pending);
  mock.timers.tick(1_000);
  await inRequest(requestCtx(kv), () => writer.revalidateTag("posts"));
  mock.timers.tick(25 * 60 * 60 * 1000); // a day and an hour: past a 24h marker TTL, inside the 7-day entry TTL

  const reader = await freshIsolate();
  await inRequest(requestCtx(kv), async () => {
    assert.equal(await reader.unstable_cache(load, ["n"], opts)(), "v2", "a fresh isolate served the pre-revalidation KV entry");
  });
});

void test("an unstable_cache memory copy is checked against a KV tag marker for as long as it lives", async () => {
  mock.timers.enable({ apis: ["Date"], now: 1_000_000 });
  const kv = expiringKV();
  let calls = 0;
  const load = () => { calls += 1; return `v${String(calls)}`; };
  const holder = await freshIsolate();
  const get = holder.unstable_cache(load, ["n"], { tags: ["posts"], revalidate: false });
  const first = requestCtx(kv);
  await inRequest(first, async () => {
    assert.equal(await get(), "v1");
  });
  await Promise.all(first.pending);
  mock.timers.tick(1_000);
  const writer = await freshIsolate();
  await inRequest(requestCtx(kv), () => writer.revalidateTag("posts"));
  mock.timers.tick(25 * 60 * 60 * 1000);
  await inRequest(requestCtx(kv), async () => {
    assert.equal(await get(), "v2", "the long-lived isolate kept serving its pre-revalidation copy");
  });
});

void test("route revalidation markers stay until the route is re-rendered, here and in KV", async () => {
  mock.timers.enable({ apis: ["Date"], now: 1_000_000 });
  const kv = expiringKV();
  const env = { NEXTCOMPILE_CACHE: kv };
  const c = await freshIsolate();
  c.initCacheIndex({ tags: { posts: ["/blog"] } });
  await inRequest(requestCtx(kv), async () => {
    await c.revalidatePath("/about");
    await c.revalidateTag("posts");
  });
  mock.timers.tick(2 * 24 * 60 * 60 * 1000); // no request for two days
  assert.equal(await c.isStale("/about", undefined), true, "this isolate forgot the revalidation");
  assert.equal(await c.isStale("/blog", undefined), true, "this isolate forgot the tag revalidation");
  const other = await freshIsolate();
  const aboutSeen = await other.readStaleness("/about", env);
  const blogSeen = await other.readStaleness("/blog", env);
  assert.equal(aboutSeen.stale, true, "KV dropped the path marker");
  assert.equal(blogSeen.stale, true, "KV dropped the tag marker");
  await other.clearStale("/about", env, aboutSeen);
  await other.clearStale("/blog", env, blogSeen);
  mock.timers.tick(2 * 24 * 60 * 60 * 1000);
  const third = await freshIsolate();
  assert.equal(await third.isStale("/about", env), false);
  assert.equal(await third.isStale("/blog", env), false, "a re-rendered path must stay cleared");
});

// ── round 3: marker tokens, lifecycle, KV read errors, page/layout ──────────

/** @type {{ ssg: Record<string, string>, isr: Record<string, string> }} */
const prerenderedRoutes = {
  ssg: { "/": "/index.html", "/about": "/about.html", "/blog": "/blog.html", "/blog/a": "/blog/a.html", "/blog/b": "/blog/b.html" },
  isr: { "/blog/a/comments": "/blog/a/comments.html", "/docs/x": "/docs/x.html", "/docs/x/y": "/docs/x/y.html", "/shop": "/shop.html", "/shop/1": "/shop/1.html" },
};

void test("the write-back deletes only the KV marker it saw, not a newer one with an older clock (bug: <= time compare)", async () => {
  mock.timers.enable({ apis: ["Date"], now: 1_000_000 });
  const kv = fakeKV();
  const env = { NEXTCOMPILE_CACHE: kv };
  const writer = await freshIsolate();
  const renderer = await freshIsolate();
  writer.initCacheIndex({}, prerenderedRoutes);
  renderer.initCacheIndex({}, prerenderedRoutes);
  await inRequest(requestCtx(kv), () => writer.revalidatePath("/about"));
  const seen = await renderer.readStaleness("/about", env);
  assert.equal(seen.stale, true);
  const renderStartedAt = Date.now();
  // Mid-render, an isolate whose clock runs 5 ms behind revalidates again.
  mock.timers.setTime(renderStartedAt - 5);
  await inRequest(requestCtx(kv), () => writer.revalidatePath("/about"));
  mock.timers.setTime(renderStartedAt + 50);
  await renderer.clearStale("/about", env, { renderStartedAt, token: seen.token });
  assert.ok(kv.store.has("rev:/about"), "the newer revalidation was deleted with the old one");
  assert.equal(await (await freshIsolate()).isStale("/about", env), true);
  // The marker it saw is cleared once nothing newer landed.
  const again = await renderer.readStaleness("/about", env);
  await renderer.clearStale("/about", env, { renderStartedAt: Date.now(), token: again.token });
  assert.equal(kv.store.has("rev:/about"), false);
});

void test("KV markers carry a unique token and a 30-day TTL (bug: kept forever, compared by time)", async () => {
  const kv = expiringKV();
  const c = await freshIsolate();
  c.initCacheIndex({ tags: { posts: ["/blog"] } }, prerenderedRoutes);
  await inRequest(requestCtx(kv), async () => {
    await c.revalidatePath("/about");
    await c.revalidateTag("posts");
  });
  const thirtyDays = 30 * 24 * 60 * 60;
  assert.equal(kv.ttls.get("rev:/about"), thirtyDays);
  assert.equal(kv.ttls.get("rev:/blog"), thirtyDays);
  assert.equal(kv.ttls.get("revTag:posts"), thirtyDays);
  assert.match(kv.store.get("rev:/about")?.value ?? "", /^\d+:[0-9a-f-]{36}$/);
});

void test("only pages with pre-rendered HTML get path markers (bug: a KV write per arbitrary path)", async () => {
  const kv = fakeKV();
  const c = await freshIsolate();
  c.initCacheIndex({ tags: { posts: ["/blog", "/api/feed", "/dashboard"] } }, prerenderedRoutes);
  const ctx = requestCtx(kv);
  await inRequest(ctx, async () => {
    await c.revalidatePath("/dashboard"); // dynamic, never served from R2
    await c.revalidatePath("/about");
    await c.revalidateTag("posts");
  });
  assert.deepEqual([...kv.store.keys()].sort(), ["rev:/about", "rev:/blog", "revTag:posts"]);
  assert.equal(await c.isStale("/dashboard", undefined), false);
  assert.deepEqual(ctx.revalidatedPaths, ["/dashboard", "/about", "/blog"]);
});

void test("evicted markers never make a page stale that was not revalidated (bug: floor poisoned every page)", async () => {
  mock.timers.enable({ apis: ["Date"], now: 1_000_000 });
  const c = await freshIsolate();
  /** @type {Record<string, string>} */
  const ssg = { "/quiet": "/quiet.html" };
  for (let i = 0; i <= 10_000; i++) ssg[`/p/${String(i)}`] = `/p/${String(i)}.html`;
  c.initCacheIndex({}, { ssg, isr: {} });
  for (let i = 0; i <= 10_000; i++) await c.revalidatePath(`/p/${String(i)}`);
  for (let i = 0; i < 10_001; i++) await c.revalidateTag(`t-${String(i)}`);
  assert.equal(await c.isStale("/quiet", undefined), false, "a page nobody revalidated must stay cached");
  assert.equal(await c.isStale("/p/0", undefined), true, "the first marker must survive 10,001 others");
  assert.equal(await c.isStale("/p/10000", undefined), true);
});

void test("a KV read error serves the cached page and logs loudly (bug: the request was a 500)", async () => {
  const error = mock.method(console, "error", () => undefined);
  const kv = fakeKV();
  mock.method(kv, "get", () => Promise.reject(new Error("KV down")));
  const c = await freshIsolate();
  assert.deepEqual(await c.readStaleness("/about", { NEXTCOMPILE_CACHE: kv }), { stale: false, token: null });
  assert.equal(error.mock.callCount(), 1);
  await c.revalidatePath("/about");
  assert.equal(await c.isStale("/about", { NEXTCOMPILE_CACHE: kv }), true, "this isolate's own marker still counts");
});

void test("revalidatePath(path, 'page' | 'layout') covers the pre-rendered paths Next would (bug: type ignored)", async () => {
  const c = await freshIsolate();
  c.initCacheIndex({}, prerenderedRoutes);
  /**
   * @param {string} path
   * @param {"page" | "layout" | undefined} type
   * @returns {Promise<string[]>}
   */
  const marked = async (path, type) => {
    const iso = await freshIsolate();
    iso.initCacheIndex({}, prerenderedRoutes);
    await iso.revalidatePath(path, type);
    const all = [...Object.keys(prerenderedRoutes.ssg), ...Object.keys(prerenderedRoutes.isr)];
    /** @type {string[]} */
    const out = [];
    for (const p of all) if (await iso.isStale(p, undefined)) out.push(p);
    return out.sort();
  };
  assert.deepEqual(await marked("/blog/a", undefined), ["/blog/a"]);
  assert.deepEqual(await marked("/blog/a/", undefined), ["/blog/a"]);
  assert.deepEqual(await marked("/blog/[slug]", "page"), ["/blog/a", "/blog/b"]);
  assert.deepEqual(await marked("/blog", "layout"), ["/blog", "/blog/a", "/blog/a/comments", "/blog/b"]);
  assert.deepEqual(await marked("/blog", "page"), ["/blog"]);
  assert.deepEqual(await marked("/(marketing)/about", "page"), ["/about"]);
  assert.deepEqual(await marked("/docs/[...slug]", "page"), ["/docs/x", "/docs/x/y"]);
  assert.deepEqual(await marked("/shop/[[...p]]", "page"), ["/shop", "/shop/1"]);
  assert.deepEqual(await marked("/@modal/blog/[slug]", "page"), ["/blog/a", "/blog/b"]);
  assert.equal((await marked("/", "layout")).length, 10);
  assert.deepEqual(await marked("/", "page"), ["/"]);
  assert.deepEqual(await marked("/nope/[x]", "page"), []);
});

void test("a memoized entry older than the marker TTL is recomputed, so it can't outlive a lost tag marker", async () => {
  mock.timers.enable({ apis: ["Date"], now: 1_000_000 });
  const kv = expiringKV();
  let calls = 0;
  const load = () => { calls += 1; return `v${String(calls)}`; };
  const c = await freshIsolate();
  const get = c.unstable_cache(load, ["n"], { tags: ["posts"], revalidate: 365 * 24 * 60 * 60 });
  const first = requestCtx(kv);
  await inRequest(first, async () => { assert.equal(await get(), "v1"); });
  await Promise.all(first.pending);
  assert.equal(kv.ttls.get([...kv.ttls.keys()].find((k) => k.startsWith("uc:")) ?? ""), 30 * 24 * 60 * 60);
  mock.timers.tick(31 * 24 * 60 * 60 * 1000);
  await inRequest(requestCtx(kv), async () => { assert.equal(await get(), "v2"); });
});

// ── KV write fan-out (Workers caps subrequests: 50 free, 1000 paid) ──────────

/**
 * routes with n pre-rendered pages under /p, plus / and /blog.
 * @param {number} n
 * @returns {{ ssg: Record<string, string>, isr: Record<string, string> }}
 */
function manyPages(n) {
  /** @type {Record<string, string>} */
  const ssg = { "/": "/index.html", "/blog": "/blog.html" };
  for (let i = 0; i < n; i++) ssg[`/p/${String(i)}`] = `/p/${String(i)}.html`;
  return { ssg, isr: {} };
}

void test("revalidatePath('/', 'layout') over 5,000 pages writes one KV sweep marker, not 5,000 (bug: blew the subrequest limit)", async () => {
  mock.timers.enable({ apis: ["Date"], now: 1_000_000 });
  const kv = fakeKV();
  const env = { NEXTCOMPILE_CACHE: kv };
  const writer = await freshIsolate();
  writer.initCacheIndex({}, manyPages(5_000));
  await inRequest(requestCtx(kv), () => writer.revalidatePath("/", "layout"));
  assert.ok(kv.puts.length <= writer.MAX_PATH_MARKER_WRITES, `wrote ${String(kv.puts.length)} KV keys`);

  // Another isolate sees every page as stale through the one marker.
  const reader = await freshIsolate();
  reader.initCacheIndex({}, manyPages(5_000));
  const deployedAt = 500_000;
  assert.equal(await reader.isStale("/p/4999", env, deployedAt), true);
  assert.equal(await reader.isStale("/", env, deployedAt), true);

  // A re-render clears that one page, for every isolate, and only that page.
  mock.timers.tick(1_000);
  const seen = await reader.readStaleness("/p/4999", env, deployedAt);
  await reader.clearStale("/p/4999", env, { ...seen, renderStartedAt: Date.now() });
  const third = await freshIsolate();
  assert.equal(await third.isStale("/p/4999", env, deployedAt), false);
  assert.equal(await third.isStale("/p/1", env, deployedAt), true);

  // A sweep older than the deploy does not apply to the new build's HTML.
  assert.equal(await third.isStale("/p/1", env, 2_000_000), false);

  // A sweep that lands after the re-render makes the page stale again.
  mock.timers.tick(1_000);
  await inRequest(requestCtx(kv), () => writer.revalidatePath("/p", "layout"));
  assert.equal(await third.isStale("/p/4999", env, deployedAt), true);
});

void test("a tag on 5,000 pages writes its tag marker plus one sweep marker (bug: a KV write per page)", async () => {
  const kv = fakeKV();
  const env = { NEXTCOMPILE_CACHE: kv };
  const pages = manyPages(5_000);
  const writer = await freshIsolate();
  writer.initCacheIndex({ tags: { posts: Object.keys(pages.ssg) } }, pages);
  const ctx = requestCtx(kv);
  await inRequest(ctx, () => writer.revalidateTag("posts"));
  assert.deepEqual([...kv.puts].sort(), ["rev:*", "revTag:posts"]);
  assert.equal(ctx.revalidatedPaths.length, 5_002, "the request still reports every path it revalidated");
  const reader = await freshIsolate();
  assert.equal(await reader.isStale("/p/123", env), true);
});

void test("small fan-outs keep exact per-path markers", async () => {
  const kv = fakeKV();
  const c = await freshIsolate();
  c.initCacheIndex({}, manyPages(3));
  await inRequest(requestCtx(kv), () => c.revalidatePath("/p", "layout"));
  assert.deepEqual([...kv.puts].sort(), ["rev:/p/0", "rev:/p/1", "rev:/p/2"]);
  const reader = await freshIsolate();
  assert.equal(await reader.isStale("/blog", { NEXTCOMPILE_CACHE: kv }), false);
});

void test("a failed sweep-marker read serves the cached page", async () => {
  const kv = fakeKV();
  kv.store.set("rev:*", "1:x");
  const broken = { ...kv, get: (/** @type {string} */ key) => key === "rev:*" ? Promise.reject(new Error("KV down")) : kv.get(key) };
  mock.method(console, "error", () => undefined);
  const c = await freshIsolate();
  assert.equal(await c.isStale("/blog", { NEXTCOMPILE_CACHE: broken }), false);
});

// A sweep applies to a page only when it is strictly newer than the HTML the
// deploy prerendered: one stamped at the very render time was already in it.
void test("a sweep at the prerender time does not apply; one a millisecond later does", async () => {
  const kv = fakeKV();
  const env = { NEXTCOMPILE_CACHE: kv };
  const c = await freshIsolate();
  const renderedAt = 1_000_000;
  kv.store.set("rev:*", `${String(renderedAt)}:sweep`);
  assert.equal(await c.isStale("/page", env, renderedAt), false);
  kv.store.set("rev:*", `${String(renderedAt + 1)}:sweep`);
  assert.deepEqual(await c.readStaleness("/page", env, renderedAt), { stale: true, token: null, swept: true });
});

// ── one isolate, mixed traffic ───────────────────────────────────────────────
//
// A live isolate serves every kind of request one after another: with and
// without a request scope, with and without KV, cached and draft. The tests
// above mostly isolate one case per module instance; these run the
// contrasting cases through one instance, so a branch that only goes wrong
// after the other side ran (stale module state, a bound, a floor) shows.

/**
 * A KV fake that hands back exactly what was stored, of any type, the way a
 * binding shared with another app (or an older deployment) might.
 * @returns {CacheKV & { raw: Map<string, unknown>, puts: string[], deletes: string[] }}
 */
function rawKV() {
  /** @type {Map<string, unknown>} */
  const raw = new Map();
  /** @type {string[]} */
  const puts = [];
  /** @type {string[]} */
  const deletes = [];
  return {
    raw,
    puts,
    deletes,
    get(key, type) {
      const v = raw.get(key);
      if (v === undefined) return Promise.resolve(null);
      return Promise.resolve(type === "json" && typeof v === "string" ? /** @type {unknown} */ (JSON.parse(v)) : v);
    },
    put(key, value) {
      puts.push(key);
      raw.set(key, value);
      return Promise.resolve();
    },
    delete(key) {
      deletes.push(key);
      raw.delete(key);
      return Promise.resolve();
    },
  };
}

/**
 * The KV path markers one revalidatePath call writes, in order.
 * @param {CacheModule} c
 * @param {ReturnType<typeof fakeKV>} kv
 * @param {string} path
 * @param {"page" | "layout"} [type]
 * @returns {Promise<string[]>}
 */
async function markersWritten(c, kv, path, type) {
  const before = kv.puts.length;
  await inRequest(requestCtx(kv), () => c.revalidatePath(path, type));
  return kv.puts.slice(before).sort();
}

void test("initCacheIndex: a missing tag map, a missing ssg or isr half, and no routes at all", async () => {
  const c = await freshIsolate();
  const ctx = requestCtx();
  c.initCacheIndex(null);
  await inRequest(ctx, () => c.revalidateTag("posts"));
  assert.deepEqual(ctx.revalidatedPaths, [], "no tag map: a tag fans out to nothing");

  const tags = { posts: ["/a", "/b", "/dyn", 7] };
  c.initCacheIndex({ tags }, { ssg: { "/a": "/a.html" } });
  const onlySSG = requestCtx();
  await inRequest(onlySSG, () => c.revalidateTag("posts"));
  assert.deepEqual(onlySSG.revalidatedPaths, ["/a"], "routes without isr: only the ssg page is pre-rendered");

  c.initCacheIndex({ tags }, { isr: { "/b": "/b.html" } });
  const onlyISR = requestCtx();
  await inRequest(onlyISR, () => c.revalidateTag("posts"));
  assert.deepEqual(onlyISR.revalidatedPaths, ["/b"], "routes without ssg: only the isr page is pre-rendered");

  c.initCacheIndex({ tags }, null);
  const noRoutes = requestCtx();
  await inRequest(noRoutes, () => c.revalidateTag("posts"));
  assert.deepEqual(noRoutes.revalidatedPaths, ["/a", "/b", "/dyn"], "no routes: every listed string path counts");
  assert.equal(await c.isStale("/dyn", undefined), true);
});

void test("revalidatePath normalizes the path the same way with and without a manifest", async () => {
  const kv = fakeKV();
  const c = await freshIsolate();
  // No manifest: the normalized path is marked, whatever it is.
  assert.deepEqual(await markersWritten(c, kv, "about/"), ["rev:/about"]);
  assert.deepEqual(await markersWritten(c, kv, "//"), ["rev:/"]);
  assert.deepEqual(await markersWritten(c, kv, "/"), ["rev:/"]);
  assert.equal(await c.isStale("/about", undefined), true);

  c.initCacheIndex({}, prerenderedRoutes);
  assert.deepEqual(await markersWritten(c, kv, "blog/a"), ["rev:/blog/a"], "no leading slash");
  assert.deepEqual(await markersWritten(c, kv, "/blog/a///"), ["rev:/blog/a"], "trailing slashes");
  assert.deepEqual(await markersWritten(c, kv, "///"), ["rev:/"], "only slashes is the root");
  assert.deepEqual(await markersWritten(c, kv, "/dashboard"), [], "not pre-rendered: no marker");
  assert.equal(await c.isStale("/dashboard", undefined), false);
});

void test("page and layout scopes, run one after another in one isolate", async () => {
  const kv = fakeKV();
  const c = await freshIsolate();
  c.initCacheIndex({}, prerenderedRoutes);
  assert.deepEqual(await markersWritten(c, kv, "/blog", "page"), ["rev:/blog"], "a page pattern does not cover its subtree");
  assert.deepEqual(await markersWritten(c, kv, "/blog/a", "layout"), ["rev:/blog/a", "rev:/blog/a/comments"]);
  assert.deepEqual(await markersWritten(c, kv, "/blog/[slug]/comments", "page"), ["rev:/blog/a/comments"]);
  assert.deepEqual(await markersWritten(c, kv, "/docs/[...rest]", "layout"), ["rev:/docs/x", "rev:/docs/x/y"]);
  assert.deepEqual(await markersWritten(c, kv, "/docs/x/y/z", "page"), [], "a pattern longer than every path");
  assert.deepEqual(await markersWritten(c, kv, "/(shop)/shop/[[...p]]", "layout"), ["rev:/shop", "rev:/shop/1"]);
  assert.deepEqual(await markersWritten(c, kv, "/about"), ["rev:/about"]);
  assert.deepEqual(await markersWritten(c, kv, "/blog/[slug]"), [], "no type: a pattern is taken literally");
});

void test("empty paths and tags record nothing, next to real revalidations in the same request", async () => {
  const kv = fakeKV();
  const c = await freshIsolate();
  c.initCacheIndex({ tags: { posts: ["/blog"] } }, prerenderedRoutes);
  const ctx = requestCtx(kv);
  await inRequest(ctx, async () => {
    await c.revalidatePath("");
    await c.revalidatePath("/about");
    await c.revalidateTag("");
    await c.revalidateTag("posts");
    await c.revalidatePath("");
  });
  assert.deepEqual(ctx.revalidatedPaths, ["/about", "/blog"]);
  assert.deepEqual(ctx.revalidatedTags, ["posts"]);
  assert.deepEqual([...kv.puts].sort(), ["rev:/about", "rev:/blog", "revTag:posts"]);
  // Outside a request scope the same calls mark this isolate and write no KV.
  await c.revalidateTag("posts");
  await c.revalidatePath("/blog/a");
  assert.equal(kv.puts.length, 3);
  assert.equal(await c.isStale("/blog/a", undefined), true);
});

void test("exactly MAX_PATH_MARKER_WRITES pages get per-path markers; one more page gets the sweep", async () => {
  const kv = fakeKV();
  const c = await freshIsolate();
  const n = c.MAX_PATH_MARKER_WRITES;
  // /p/0../p/(n-1), plus "/" and "/blog".
  c.initCacheIndex({ tags: { few: ["/blog"], all: Object.keys(manyPages(n).ssg) } }, manyPages(n));
  const perPath = await markersWritten(c, kv, "/p", "layout");
  assert.equal(perPath.length, n);
  assert.ok(!perPath.includes("rev:*"));
  assert.deepEqual(await markersWritten(c, kv, "/", "layout"), ["rev:*"], `${String(n + 2)} pages: one sweep marker`);
  assert.deepEqual(await markersWritten(c, kv, "/blog", "layout"), ["rev:/blog"], "a small scope afterwards is exact again");

  const before = kv.puts.length;
  await inRequest(requestCtx(kv), async () => {
    await c.revalidateTag("all");
    await c.revalidateTag("few");
  });
  assert.deepEqual(kv.puts.slice(before).sort(), ["rev:*", "rev:/blog", "revTag:all", "revTag:few"]);
});

void test("readStaleness against every kind of KV marker value, in one isolate", async () => {
  const kv = rawKV();
  const env = { NEXTCOMPILE_CACHE: kv };
  const c = await freshIsolate();
  const deployedAt = 1_000;

  // No marker at all.
  assert.deepEqual(await c.readStaleness("/a", env, deployedAt), { stale: false, token: null });
  // A per-path token.
  kv.raw.set("rev:/a", "2000:tok");
  assert.deepEqual(await c.readStaleness("/a", env, deployedAt), { stale: true, token: "2000:tok" });
  // An empty string is no marker.
  kv.raw.set("rev:/a", "");
  assert.deepEqual(await c.readStaleness("/a", env, deployedAt), { stale: false, token: null });
  // A non-string value (another app's JSON) is no marker either.
  kv.raw.set("rev:/a", { at: 5 });
  assert.deepEqual(await c.readStaleness("/a", env, deployedAt), { stale: false, token: null });

  // A sweep newer than the deploy and no re-render: stale, nothing to delete.
  kv.raw.delete("rev:/a");
  kv.raw.set("rev:*", "3000:sweep");
  assert.deepEqual(await c.readStaleness("/a", env, deployedAt), { stale: true, token: null, swept: true });
  // A re-render after the sweep: fresh.
  kv.raw.set("rev:/a", "cleared:4000");
  assert.deepEqual(await c.readStaleness("/a", env, deployedAt), { stale: false, token: null });
  // A re-render before the sweep: stale again, and the cleared token is what
  // the next write-back must compare against.
  kv.raw.set("rev:/a", "cleared:2500");
  assert.deepEqual(await c.readStaleness("/a", env, deployedAt), { stale: true, token: "cleared:2500", swept: true });
  // A legacy bare-epoch sweep reads the same as a token.
  kv.raw.set("rev:*", "2600");
  assert.equal((await c.readStaleness("/a", env, deployedAt)).swept, true);
  kv.raw.set("rev:*", "2400");
  assert.equal((await c.readStaleness("/a", env, deployedAt)).stale, false);
  // A sweep marker that carries no time counts as just now.
  kv.raw.set("rev:*", "garbage");
  assert.equal((await c.readStaleness("/a", env, deployedAt)).stale, true);
  // A non-string or empty sweep is no sweep.
  kv.raw.set("rev:*", 99_999);
  assert.equal((await c.readStaleness("/a", env, deployedAt)).stale, false);
  kv.raw.set("rev:*", "");
  assert.equal((await c.readStaleness("/a", env, deployedAt)).stale, false);
  // Without KV only this isolate's markers count.
  assert.deepEqual(await c.readStaleness("/a", undefined, deployedAt), { stale: false, token: null });
  assert.equal(await c.isStale("/a", env), false, "deployedAt defaults to 0");
});

void test("clearStale: defaults, a moved token, a sweep record, and no KV, in one isolate", async () => {
  mock.timers.enable({ apis: ["Date"], now: 1_000_000 });
  const kv = rawKV();
  const env = { NEXTCOMPILE_CACHE: kv };
  const c = await freshIsolate();

  // No renderStartedAt: the render counts as starting now, so a marker set
  // before now is cleared.
  await c.revalidatePath("/a");
  mock.timers.tick(5);
  await c.clearStale("/a", undefined);
  assert.equal(await c.isStale("/a", undefined), false);

  // The KV token moved since it was read: leave it alone.
  kv.raw.set("rev:/a", "1:old");
  const seen = await c.readStaleness("/a", env);
  kv.raw.set("rev:/a", "2:new");
  await c.clearStale("/a", env, seen);
  assert.equal(kv.raw.get("rev:/a"), "2:new");
  assert.deepEqual(kv.deletes, []);

  // The token is unchanged: deleted.
  await c.clearStale("/a", env, { token: "2:new", renderStartedAt: Date.now() });
  assert.deepEqual(kv.deletes, ["rev:/a"]);

  // A sweep made the page stale and there is no per-path token: a cleared
  // record is written, with a TTL, instead of deleting anything.
  kv.raw.set("rev:*", `${String(Date.now() - 1)}:sweep`);
  const swept = await c.readStaleness("/a", env);
  assert.deepEqual(swept, { stale: true, token: null, swept: true });
  await c.clearStale("/a", env, { ...swept, renderStartedAt: Date.now() });
  assert.equal(kv.raw.get("rev:/a"), `cleared:${String(Date.now())}`);
  assert.equal(kv.raw.get("rev:*"), `${String(Date.now() - 1)}:sweep`, "the shared sweep stays");
  assert.equal(await c.isStale("/a", env), false);

  // Nothing seen in KV: no KV call at all.
  const puts = kv.puts.length;
  await c.clearStale("/a", env, {});
  await c.clearStale("/a", env, { token: null, swept: false });
  assert.equal(kv.puts.length, puts);
  assert.deepEqual(kv.deletes, ["rev:/a"]);
});

void test("a re-render older than the marker leaves this isolate's marker, a newer one clears it", async () => {
  mock.timers.enable({ apis: ["Date"], now: 1_000_000 });
  const c = await freshIsolate();
  await c.revalidatePath("/a");
  await c.clearStale("/a", undefined, { renderStartedAt: Date.now() - 1 });
  assert.equal(await c.isStale("/a", undefined), true);
  await c.clearStale("/b", undefined, { renderStartedAt: Date.now() }); // never marked
  assert.equal(await c.isStale("/b", undefined), false);
  await c.clearStale("/a", undefined, { renderStartedAt: Date.now() });
  assert.equal(await c.isStale("/a", undefined), false);
});

void test("unstable_cache options: keys, tags and revalidate, validated and applied per function", async () => {
  mock.timers.enable({ apis: ["Date"], now: 1_000_000 });
  const c = await freshIsolate();
  assert.throws(() => c.unstable_cache(() => 1, ["k"], { revalidate: 0 }), /revalidate must be false or > 0/);

  let a = 0;
  let b = 0;
  let d = 0;
  const noOpts = c.unstable_cache(() => { a += 1; return a; });
  const ttl = c.unstable_cache(() => { b += 1; return b; }, ["ttl"], { revalidate: 10 });
  // A tags value that is not a list is ignored rather than iterated.
  const badTags = c.unstable_cache(() => { d += 1; return d; }, ["bad"], /** @type {{ tags?: string[] }} */ (/** @type {unknown} */ ({ tags: "posts" })));
  assert.equal(await noOpts(), 1);
  assert.equal(await ttl(), 1);
  assert.equal(await badTags(), 1);
  await c.revalidateTag("posts");
  mock.timers.tick(10_000);
  assert.equal(await noOpts(), 1, "no revalidate: kept");
  assert.equal(await badTags(), 1, "the string was not treated as tag list ['p','o',...] or as 'posts'");
  assert.equal(await ttl(), 2, "10 s TTL elapsed");
  mock.timers.tick(9_999);
  assert.equal(await ttl(), 2, "just inside the new entry's TTL");
});

void test("unstable_cache in and out of a request scope, draft and not, with and without KV", async () => {
  const kv = fakeKV();
  const c = await freshIsolate();
  let calls = 0;
  const get = c.unstable_cache(() => { calls += 1; return { n: calls }; }, ["mixed"]);

  assert.deepEqual(await get(), { n: 1 }, "outside a request: memory only");
  assert.deepEqual(await get(), { n: 1 });
  const plain = requestCtx();
  await inRequest(plain, async () => { assert.deepEqual(await get(), { n: 1 }); });
  const draft = requestCtx(kv);
  draft.draft.enabled = true;
  await inRequest(draft, async () => { assert.deepEqual(await get(), { n: 2 }, "draft computes"); });
  await inRequest(requestCtx(kv), async () => { assert.deepEqual(await get(), { n: 1 }, "draft stored nothing"); });
  assert.equal(kv.puts.length, 0, "a memory hit writes nothing to KV");
  assert.equal(calls, 2);
});

void test("unstable_cache hits hand out undefined and JSON values alike; unserializable results are never stored", async () => {
  const warn = mock.method(console, "warn", () => undefined);
  const kv = fakeKV();
  const c = await freshIsolate();
  const counts = { u: 0, v: 0, big: 0 };
  const undef = c.unstable_cache(() => { counts.u += 1; return /** @type {unknown} */ (undefined); }, ["u"]);
  const value = c.unstable_cache(() => { counts.v += 1; return [counts.v]; }, ["v"]);
  const big = c.unstable_cache(() => { counts.big += 1; return 1n; }, ["big"]);
  const ctx = requestCtx(kv);
  await inRequest(ctx, async () => {
    for (let i = 0; i < 2; i++) {
      assert.equal(await undef(), undefined);
      assert.deepEqual(await value(), [1]);
      assert.equal(await big(), 1n);
    }
  });
  await Promise.all(ctx.pending);
  assert.deepEqual(counts, { u: 1, v: 1, big: 2 });
  assert.equal(warn.mock.callCount(), 2, "one warning per unserializable result");
  const stored = [...kv.store.values()].map((s) => /** @type {unknown} */ (JSON.parse(s)));
  assert.equal(stored.length, 2);
  assert.ok(stored.some((s) => typeof s === "object" && s !== null && !("value" in s)), "undefined is stored without a value");
  assert.ok(stored.some((s) => typeof s === "object" && s !== null && "value" in s && JSON.stringify(s.value) === "[1]"));
});

void test("unstable_cache KV entry TTLs follow revalidate: at least 60 s, at most the marker TTL, else an hour", async () => {
  const kv = expiringKV();
  const c = await freshIsolate();
  const thirtyDays = 30 * 24 * 60 * 60;
  /** @type {[string, number | false | undefined, number][]} */
  const cases = [
    ["short", 30, 3600],
    ["exactly-min", 60, 60],
    ["minutes", 600, 600],
    ["year", 365 * 24 * 60 * 60, thirtyDays],
    ["forever", false, 3600],
    ["unset", undefined, 3600],
  ];
  const ctx = requestCtx(kv);
  await inRequest(ctx, async () => {
    for (const [name, revalidate] of cases) {
      const opts = revalidate === undefined ? {} : { revalidate };
      await c.unstable_cache(() => name, [name], opts)();
    }
  });
  await Promise.all(ctx.pending);
  const ttls = [...kv.ttls.values()];
  assert.deepEqual(ttls, cases.map(([, , want]) => want));
});

void test("unstable_cache KV reads: a valid entry is used, junk and tag-invalidated entries are recomputed", async () => {
  mock.timers.enable({ apis: ["Date"], now: 1_000_000 });
  const kv = rawKV();
  const c = await freshIsolate();
  let calls = 0;
  const load = (/** @type {string} */ k) => { calls += 1; return `${k}${String(calls)}`; };
  const plain = c.unstable_cache(load, ["kv-read"]);
  const tagged = c.unstable_cache(load, ["kv-read-tagged"], { tags: ["posts", "users"] });

  // Seed KV through a writer isolate with the same functions and keys.
  const writer = await freshIsolate();
  const w = requestCtx(kv);
  await inRequest(w, async () => {
    assert.equal(await writer.unstable_cache(load, ["kv-read"])("a"), "a1");
    assert.equal(await writer.unstable_cache(load, ["kv-read-tagged"], { tags: ["posts", "users"] })("b"), "b2");
    assert.equal(await writer.unstable_cache(load, ["kv-read"])("junk"), "junk3");
  });
  await Promise.all(w.pending);
  const keys = [...kv.raw.keys()];
  assert.equal(keys.length, 3);
  const junkKey = /** @type {string} */ (keys[2]);
  kv.raw.set(junkKey, JSON.stringify({ value: "forged", at: "yesterday" }));

  mock.timers.tick(1_000);
  kv.raw.set("revTag:users", `${String(Date.now())}:tok`); // newer than the tagged entry
  await inRequest(requestCtx(kv), async () => {
    assert.equal(await plain("a"), "a1", "a valid KV entry is served without calling fn");
    assert.equal(await tagged("b"), "b4", "an entry older than a tag marker is recomputed");
    assert.equal(await plain("junk"), "junk5", "an entry without a numeric time is recomputed");
    assert.equal(await plain("a"), "a1", "and then served from memory");
  });
  assert.equal(calls, 5);
});

void test("unstable_cache tag markers in KV: legacy, junk and numeric values, checked on every memory hit", async () => {
  mock.timers.enable({ apis: ["Date"], now: 1_000_000 });
  const warn = mock.method(console, "warn", () => undefined);
  const kv = rawKV();
  const c = await freshIsolate();
  let calls = 0;
  const get = c.unstable_cache(() => { calls += 1; return calls; }, ["tagcheck"], { tags: ["a", "b"] });
  const untagged = c.unstable_cache(() => { calls += 1; return calls; }, ["untagged"]);
  const inKV = async (/** @type {() => Promise<number>} */ f) => {
    let out = 0;
    const ctx = requestCtx(kv);
    await inRequest(ctx, async () => { out = await f(); });
    await Promise.all(ctx.pending);
    return out;
  };

  assert.equal(await inKV(get), 1);
  assert.equal(await inKV(untagged), 2);
  mock.timers.tick(10);
  kv.raw.set("revTag:a", String(Date.now() - 20)); // a legacy bare-epoch marker, older than the entry
  kv.raw.set("revTag:b", Date.now() - 20); // a numeric value
  assert.equal(await inKV(get), 1, "both markers predate the entry");
  kv.raw.set("revTag:b", "0"); // carries no time: counts as just now
  assert.equal(await inKV(get), 3);
  kv.raw.set("revTag:b", { at: 1 }); // not a string or number: just now too
  assert.equal(await inKV(get), 4);
  kv.raw.delete("revTag:b");
  mock.timers.tick(10);
  assert.equal(await inKV(get), 4, "markers gone: the newest entry is fresh");

  // A failing KV tag check on a memory hit recomputes; an untagged memory hit
  // never reads tags, so it is unaffected.
  const broken = { ...kv, get: () => Promise.reject(new Error("KV down")) };
  let out = 0;
  const ctx = requestCtx(broken);
  await inRequest(ctx, async () => {
    out = await untagged();
    assert.equal(await get(), 5);
  });
  assert.equal(out, 2);
  assert.ok(warn.mock.callCount() >= 2, "the tag check and the KV read both warn");
});

void test("unstable_cache memory hits: TTL edge, evicted tag floor and the marker-TTL cap, in one isolate", async () => {
  mock.timers.enable({ apis: ["Date"], now: 1_000_000 });
  const c = await freshIsolate();
  let calls = 0;
  const next = () => { calls += 1; return calls; };
  const ttl = c.unstable_cache(next, ["ttl"], { revalidate: 5 });
  const tagged = c.unstable_cache(next, ["tagged"], { tags: ["keep"], revalidate: false });
  const other = c.unstable_cache(next, ["other"], { tags: ["unrelated"] });

  assert.equal(await ttl(), 1);
  assert.equal(await tagged(), 2);
  mock.timers.tick(4_999);
  assert.equal(await ttl(), 1, "1 ms inside the TTL");
  mock.timers.tick(1);
  assert.equal(await ttl(), 3, "at the TTL");
  assert.equal(await tagged(), 2, "revalidate: false never expires by time");

  // A tag revalidated before the entry was stored does not apply.
  await c.revalidateTag("unrelated");
  mock.timers.tick(1);
  assert.equal(await other(), 4);
  assert.equal(await other(), 4);
  // Revalidated after it was stored: recomputed, then kept.
  mock.timers.tick(1);
  await c.revalidateTag("unrelated");
  mock.timers.tick(1);
  assert.equal(await other(), 5);
  assert.equal(await other(), 5);

  // 10,001 tags push the oldest out; entries stored before the evicted one
  // can no longer prove their tags fresh.
  mock.timers.tick(1);
  for (let i = 0; i <= 10_000; i++) await c.revalidateTag(`flood-${String(i)}`);
  mock.timers.tick(1);
  assert.equal(await tagged(), 6, "stored before the evicted floor: recomputed");
  assert.equal(await tagged(), 6, "stored after it: a hit");

  // An entry with tags older than a KV marker lives is recomputed.
  mock.timers.tick(30 * 24 * 60 * 60 * 1000);
  assert.equal(await tagged(), 7);
  assert.equal(await ttl(), 8);
});

void test("KV marker writes: none without KV, a token with KV, a warning when KV fails, in one isolate", async () => {
  const warn = mock.method(console, "warn", () => undefined);
  const kv = fakeKV();
  const failing = fakeKV({ failPut: true });
  const c = await freshIsolate();
  await inRequest(requestCtx(), () => c.revalidatePath("/a"));
  await inRequest(requestCtx(kv), () => c.revalidatePath("/b"));
  await inRequest(requestCtx(failing), () => c.revalidateTag("t"));
  await inRequest(requestCtx(kv), () => c.revalidateTag("t"));
  assert.deepEqual(kv.puts, ["rev:/b", "revTag:t"]);
  assert.match(kv.store.get("revTag:t") ?? "", /^\d+:[0-9a-f-]{36}$/);
  assert.equal(warn.mock.callCount(), 1);
  assert.match(String(warn.mock.calls[0]?.arguments[0]), /writing KV stale marker failed/);
  for (const p of ["/a", "/b"]) assert.equal(await c.isStale(p, undefined), true);
});

void test("a NEXTCOMPILE_CACHE binding of the wrong shape, each way, disables tier 2", async () => {
  const c = await freshIsolate();
  const fn = () => Promise.resolve(null);
  /** @type {unknown[]} */
  const notKV = [
    undefined,
    null,
    "kv",
    { get: fn, put: fn },
    { get: fn, delete: fn },
    { put: fn, delete: fn },
    { get: "x", put: fn, delete: fn },
    { get: fn, put: "x", delete: fn },
    { get: fn, put: fn, delete: "x" },
  ];
  await c.revalidatePath("/a");
  for (const [i, binding] of notKV.entries()) {
    assert.deepEqual(await c.readStaleness("/a", { NEXTCOMPILE_CACHE: binding }), { stale: true, token: null }, `binding ${String(i)}`);
    assert.deepEqual(await c.readStaleness("/b", { NEXTCOMPILE_CACHE: binding }), { stale: false, token: null });
  }
  const kv = fakeKV();
  kv.store.set("rev:/b", "1:t");
  assert.deepEqual(await c.readStaleness("/b", { NEXTCOMPILE_CACHE: kv }), { stale: true, token: "1:t" }, "a real KV after the junk ones");
});

void test("a KV outage on one request does not stick: the next request reads the markers again", async () => {
  const error = mock.method(console, "error", () => undefined);
  const kv = fakeKV();
  kv.store.set("rev:/a", "1:tok");
  let down = true;
  const flaky = { ...kv, get: (/** @type {string} */ key) => down ? Promise.reject(new Error("KV down")) : kv.get(key) };
  const env = { NEXTCOMPILE_CACHE: flaky };
  const c = await freshIsolate();
  assert.deepEqual(await c.readStaleness("/a", env), { stale: false, token: null }, "served from cache during the outage");
  down = false;
  assert.deepEqual(await c.readStaleness("/a", env), { stale: true, token: "1:tok" });
  assert.deepEqual(await c.readStaleness("/b", env), { stale: false, token: null });
  down = true;
  assert.equal(await c.isStale("/a", env), false);
  assert.equal(error.mock.callCount(), 2);
});

void test("unstable_cache with and without KV in one isolate: KV is read and written only when bound", async () => {
  mock.timers.enable({ apis: ["Date"], now: 1_000_000 });
  const warn = mock.method(console, "warn", () => undefined);
  const kv = fakeKV();
  let calls = 0;
  /** @param {string} k */
  const load = (k) => { calls += 1; return k === "none" ? undefined : `${k}${String(calls)}`; };
  const writer = await freshIsolate();
  const reader = await freshIsolate();
  const w = requestCtx(kv);
  await inRequest(w, async () => {
    assert.equal(await writer.unstable_cache(load, ["k"])("x"), "x1");
    assert.equal(await writer.unstable_cache(load, ["k"])("none"), undefined);
  });
  await Promise.all(w.pending);
  assert.equal(kv.store.size, 2);

  // No KV: the reader computes and stores nothing in KV.
  assert.equal(await reader.unstable_cache(load, ["k"])("y"), "y3");
  await inRequest(requestCtx(), async () => {
    assert.equal(await reader.unstable_cache(load, ["k"])("z"), "z4");
  });
  assert.equal(kv.store.size, 2);

  // With KV: both stored entries, with and without a value, are read back.
  await inRequest(requestCtx(kv), async () => {
    assert.equal(await reader.unstable_cache(load, ["k"])("x"), "x1");
    assert.equal(await reader.unstable_cache(load, ["k"])("none"), undefined);
  });
  assert.equal(calls, 4, "both came from KV");
  // And are now memory hits, even with KV gone.
  assert.equal(await reader.unstable_cache(load, ["k"])("x"), "x1");
  assert.equal(await reader.unstable_cache(load, ["k"])("none"), undefined);
  assert.equal(calls, 4);

  // A failed tag-marker or entry read falls back to computing; once KV is
  // back, entries are read from it again.
  const tagged = reader.unstable_cache(load, ["k"], { tags: ["posts"] });
  const untagged = reader.unstable_cache(load, ["k"]);
  let down = true;
  const flaky = { ...kv, get: (/** @type {string} */ key, /** @type {"json" | undefined} */ type) => down ? Promise.reject(new Error("KV down")) : kv.get(key, type) };
  const f = requestCtx(flaky);
  await inRequest(f, async () => {
    assert.equal(await tagged("t"), "t5", "the tag-marker read failed");
    assert.equal(await untagged("w"), "w6", "the entry read failed");
    down = false;
    mock.timers.tick(1);
    assert.equal(await tagged("u"), "u7");
  });
  await Promise.all(f.pending);
  assert.equal(warn.mock.callCount(), 2);
  const fresh = await freshIsolate();
  await inRequest(requestCtx(kv), async () => {
    assert.equal(await fresh.unstable_cache(load, ["k"])("w"), "w6", "the value computed during the outage was still written");
  });
  assert.equal(calls, 7);
});
