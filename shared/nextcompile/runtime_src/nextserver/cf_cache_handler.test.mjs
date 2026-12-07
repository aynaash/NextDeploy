// @ts-check
// Behaviour tests for the Cloudflare-backed Next.js CacheHandler.
// Run with: node --test shared/nextcompile/runtime_src/nextserver/cf_cache_handler.test.mjs
//
// Time is controlled with node:test's Date mock, never with sleeps.

import { test, beforeEach, mock } from "node:test";
import assert from "node:assert/strict";

import { CloudflareCacheHandler, resetLocalCacheForTests, localCacheStatsForTests } from "./cf_cache_handler.mjs";

/** @typedef {import("./cf_cache_handler.mjs").R2ObjectLike} R2ObjectLike */

/**
 * @type {typeof globalThis & {
 *   __nextdeployEnv?: unknown,
 *   __nextdeployWorkerCtx?: unknown,
 *   __nextdeployWorkerCtxALS?: unknown,
 *   __nextdeployVFS?: unknown,
 * }}
 */
const g = globalThis;

/**
 * @param {unknown} v
 * @returns {v is Record<string, unknown>}
 */
function isRecord(v) {
  return typeof v === "object" && v !== null;
}

/**
 * @param {unknown} v
 * @returns {string}
 */
function text(v) {
  assert.ok(v instanceof Uint8Array, "expected bytes");
  return new TextDecoder().decode(v);
}

/**
 * @param {unknown} v
 * @returns {boolean} whether v is a Node Buffer (what Next expects)
 */
function isNodeBuffer(v) {
  return v instanceof Uint8Array && v.constructor.name === "Buffer";
}

/**
 * An in-memory R2 bucket. Values are stored as strings (JSON for cache
 * entries) or as ready-made objects (release assets).
 *
 * @param {Iterable<[string, string | R2ObjectLike]>} [initial]
 */
function fakeR2(initial = []) {
  /** @type {Map<string, string | R2ObjectLike>} */
  const store = new Map(initial);
  let puts = 0;
  const bucket = {
    /** @param {string} k */
    get(k) {
      const v = store.get(k);
      if (v === undefined) return Promise.resolve(null);
      if (typeof v !== "string") return Promise.resolve(v);
      /** @type {R2ObjectLike} */
      const obj = { body: v, json: () => Promise.resolve(/** @type {unknown} */ (JSON.parse(v))) };
      return Promise.resolve(obj);
    },
    /**
     * @param {string} k
     * @param {string} v
     */
    put(k, v) {
      puts++;
      store.set(k, v);
      return Promise.resolve();
    },
  };
  return { store, bucket, putCount: () => puts };
}

/** An in-memory KV namespace. */
function fakeKV() {
  /** @type {Map<string, string>} */
  const store = new Map();
  const kv = {
    /** @param {string} k */
    get(k) {
      return Promise.resolve(store.get(k) ?? null);
    },
    /**
     * @param {string} k
     * @param {string} v
     */
    put(k, v) {
      store.set(k, v);
      return Promise.resolve();
    },
  };
  return { store, kv };
}

/** A worker ctx whose waitUntil promises the test can flush. */
function fakeCtx() {
  /** @type {Promise<unknown>[]} */
  const pending = [];
  return {
    ctx: {
      /** @param {Promise<unknown>} p */
      waitUntil(p) {
        pending.push(p);
      },
    },
    flush: () => Promise.all(pending.splice(0)),
  };
}

/** Silence console.error for tests that trigger logged failures on purpose. */
function quietConsoleError() {
  const original = console.error;
  console.error = () => undefined;
  return () => {
    console.error = original;
  };
}

/**
 * @param {unknown} m
 * @returns {typeof import("./cf_cache_handler.mjs")}
 */
function asCacheModule(m) {
  assert.ok(isRecord(m) && typeof m["CloudflareCacheHandler"] === "function");
  return /** @type {typeof import("./cf_cache_handler.mjs")} */ (m);
}

/**
 * A second, independent instance of the module: what a new isolate sees.
 *
 * @param {string} tag
 */
async function freshIsolate(tag) {
  const spec = new URL(`./cf_cache_handler.mjs?isolate=${tag}`, import.meta.url).href;
  return asCacheModule(await import(spec));
}

beforeEach(() => {
  resetLocalCacheForTests();
  g.__nextdeployEnv = undefined;
  g.__nextdeployWorkerCtx = undefined;
  g.__nextdeployWorkerCtxALS = undefined;
  g.__nextdeployVFS = { files: {}, dirs: {} };
  mock.timers.reset();
});

void test("set persists to R2 in the background and get reads it back after L1 is gone", async () => {
  const r2 = fakeR2();
  const { ctx, flush } = fakeCtx();
  g.__nextdeployEnv = { ASSETS: r2.bucket };
  g.__nextdeployWorkerCtx = ctx;

  const handler = new CloudflareCacheHandler({ assetVersion: "v1" });
  await handler.set("/blog", { kind: "APP_PAGE", html: "<h1>v1</h1>" }, { tags: ["posts"] });
  await flush();
  assert.ok(r2.store.has("_nextdeploy/cache/v1/blog.json"));

  resetLocalCacheForTests();
  const hit = await handler.get("/blog");
  assert.equal(hit?.value?.html, "<h1>v1</h1>");
});

void test("revalidateTag with ctx tags makes the entry miss in L1 and in R2", (t) => {
  t.mock.timers.enable({ apis: ["Date"], now: 1_000 });
  const r2 = fakeR2();
  g.__nextdeployEnv = { ASSETS: r2.bucket };
  const handler = new CloudflareCacheHandler({ assetVersion: "v1" });
  return (async () => {
    await handler.set("/blog", { kind: "FETCH", data: { body: "x" } }, { tags: ["posts"] });
    t.mock.timers.setTime(2_000);
    await handler.revalidateTag("posts");
    assert.equal(await handler.get("/blog", { kind: "FETCH" }), null);
    resetLocalCacheForTests();
    // A fresh L1 still misses within this isolate's local tag knowledge…
    await handler.revalidateTag(["posts"]);
    assert.equal(await handler.get("/blog", { kind: "FETCH" }), null);
  })();
});

void test("x-next-cache-tags on an APP_PAGE value invalidates it (bug: header tags were ignored)", async (t) => {
  t.mock.timers.enable({ apis: ["Date"], now: 1_000 });
  const r2 = fakeR2();
  g.__nextdeployEnv = { ASSETS: r2.bucket };
  const handler = new CloudflareCacheHandler({ assetVersion: "v1" });
  const value = { kind: "APP_PAGE", html: "x", headers: { "x-next-cache-tags": "posts,_N_T_/p" } };
  await handler.set("/p", value, {});
  await handler.set("/q", { ...value, headers: { "x-next-cache-tags": "other" } }, {});

  t.mock.timers.setTime(2_000);
  await handler.revalidateTag("_N_T_/p");
  assert.equal(await handler.get("/p", { kind: "APP_PAGE" }), null);
  assert.equal((await handler.get("/q", { kind: "APP_PAGE" }))?.value?.html, "x");
});

void test("ctx.softTags revalidated after the entry was written make it miss", async (t) => {
  t.mock.timers.enable({ apis: ["Date"], now: 1_000 });
  g.__nextdeployEnv = {};
  const handler = new CloudflareCacheHandler({ assetVersion: "v1" });
  await handler.set("fetch-key", { kind: "FETCH", data: { body: "x" } }, {});
  t.mock.timers.setTime(2_000);
  await handler.revalidateTag("_N_T_/layout");
  assert.ok(await handler.get("fetch-key", { kind: "FETCH" }));
  assert.equal(await handler.get("fetch-key", { kind: "FETCH", softTags: ["_N_T_/layout"] }), null);
});

void test("a revalidated entry is a miss, not the older build-time HTML (bug: stale rollback)", async (t) => {
  t.mock.timers.enable({ apis: ["Date"], now: 5_000 });
  const r2 = fakeR2([["_nextdeploy/releases/v1/blog.html", { body: "<h1>build</h1>", uploaded: new Date(1_000) }]]);
  g.__nextdeployEnv = { ASSETS: r2.bucket };
  const handler = new CloudflareCacheHandler({ assetVersion: "v1" });
  await handler.set("/blog", { kind: "APP_PAGE", html: "<h1>isr</h1>", headers: { "x-next-cache-tags": "posts" } }, {});
  t.mock.timers.setTime(6_000);
  await handler.revalidateTag("posts");

  assert.equal(await handler.get("/blog", { kind: "APP_PAGE" }), null);
  resetLocalCacheForTests();
  await handler.revalidateTag("posts");
  assert.equal(await handler.get("/blog", { kind: "APP_PAGE" }), null);
});

void test("build-time HTML and RSC load from R2 release assets; /_not-found keeps 404; FETCH skips them", async () => {
  const r2 = fakeR2([
    ["_nextdeploy/releases/v1/docs/advanced/nextcompile.html", { body: "<h1>NextCompile</h1>" }],
    ["_nextdeploy/releases/v1/docs/advanced/nextcompile.rsc", { body: '0:["$","h1",null,{}]\n' }],
    ["_nextdeploy/releases/v1/_not-found.html", { body: "<h1>Not Found</h1>" }],
    ["_nextdeploy/releases/v1/index.html", { body: "<h1>Home</h1>" }],
  ]);
  g.__nextdeployEnv = { ASSETS: r2.bucket };
  const handler = new CloudflareCacheHandler({ assetVersion: "v1" });

  const hit = await handler.get("/docs/advanced/nextcompile", { kind: "APP_PAGE" });
  assert.equal(hit?.value?.kind, "APP_PAGE");
  assert.equal(hit.value.html, "<h1>NextCompile</h1>");
  assert.equal(hit.value["status"], undefined);
  assert.ok(isNodeBuffer(hit.value.rscData));
  assert.equal(text(hit.value.rscData), '0:["$","h1",null,{}]\n');

  const notFound = await handler.get("/_not-found", { kind: "APP_PAGE" });
  assert.equal(notFound?.value?.["status"], 404);
  assert.equal((await handler.get("/"))?.value?.html, "<h1>Home</h1>");

  resetLocalCacheForTests();
  assert.equal(await handler.get("/docs/advanced/nextcompile", { kind: "FETCH" }), null);
});

void test("build-time HTML only answers App Router page lookups (bug: PAGES/APP_ROUTE got an APP_PAGE value)", async () => {
  const r2 = fakeR2([["_nextdeploy/releases/v1/blog.html", { body: "<h1>pages</h1>" }]]);
  g.__nextdeployEnv = { ASSETS: r2.bucket };
  const handler = new CloudflareCacheHandler({ assetVersion: "v1" });
  assert.equal(await handler.get("/blog", { kind: "PAGES" }), null);
  assert.equal(await handler.get("/blog", { kind: "APP_ROUTE" }), null);
  assert.equal(await handler.get("/blog", { kindHint: "pages" }), null);
  assert.equal(await handler.get("/blog", { fetchCache: true }), null);
  assert.ok(await handler.get("/blog", { kindHint: "app" }));
});

void test("Next 16.4 owner-scoped route-cache keys find the build-time HTML (bug: never matched)", async () => {
  const r2 = fakeR2([
    ["_nextdeploy/releases/v1/docs.html", { body: "<h1>Docs</h1>" }],
    ["_nextdeploy/releases/v1/index.html", { body: "<h1>Home</h1>" }],
  ]);
  g.__nextdeployEnv = { ASSETS: r2.bucket };
  const handler = new CloudflareCacheHandler({ assetVersion: "v1" });
  const hash = "ab12cd34";
  const docs = await handler.get(`/route-cache/APP_PAGE/${hash}/$/docs`, { kind: "APP_PAGE" });
  assert.equal(docs?.value?.html, "<h1>Docs</h1>");
  const home = await handler.get(`/route-cache/APP_PAGE/${hash}/$/index`, { kind: "APP_PAGE" });
  assert.equal(home?.value?.html, "<h1>Home</h1>");
  assert.equal(await handler.get(`/route-cache/APP_ROUTE/${hash}/$/docs`, {}), null);
});

void test("build-time HTML whose meta tags were revalidated after upload is a miss", async (t) => {
  t.mock.timers.enable({ apis: ["Date"], now: 10_000 });
  g.__nextdeployVFS = {
    files: { ".next/server/app/news.meta": JSON.stringify({ headers: { "x-next-cache-tags": "news" } }) },
    dirs: {},
  };
  const r2 = fakeR2([["_nextdeploy/releases/v1/news.html", { body: "<h1>News</h1>", uploaded: new Date(5_000) }]]);
  g.__nextdeployEnv = { ASSETS: r2.bucket };
  const handler = new CloudflareCacheHandler({ assetVersion: "v1" });

  const first = await handler.get("/news", { kind: "APP_PAGE" });
  assert.equal(first?.value?.html, "<h1>News</h1>");
  assert.equal(first.lastModified, 5_000);

  await handler.revalidateTag("news");
  assert.equal(await handler.get("/news", { kind: "APP_PAGE" }), null);
});

void test("build-time segment prefetches load from .segments using VFS .meta segmentPaths", async () => {
  g.__nextdeployVFS = {
    files: {
      ".next/server/app/docs.meta": JSON.stringify({
        segmentPaths: ["/_tree", "/docs/__PAGE__"],
        headers: { "x-next-meta": "ok" },
      }),
    },
    dirs: {},
  };
  const r2 = fakeR2([
    ["_nextdeploy/releases/v1/docs.html", { body: "<h1>Docs Shell</h1>" }],
    ["_nextdeploy/releases/v1/docs.rsc", { body: '0:["$","div",null,{}]\n' }],
    ["_nextdeploy/releases/v1/docs.segments/_tree.segment.rsc", { body: "seg-tree-data" }],
    ["_nextdeploy/releases/v1/docs.segments/docs/__PAGE__.segment.rsc", { body: "seg-page-data" }],
  ]);
  g.__nextdeployEnv = { ASSETS: r2.bucket };
  const handler = new CloudflareCacheHandler({ assetVersion: "v1" });
  const hit = await handler.get("/docs", { kind: "APP_PAGE" });
  assert.deepEqual(hit?.value?.headers, { "x-next-meta": "ok" });
  const seg = hit.value.segmentData;
  assert.ok(seg instanceof Map);
  assert.equal(text(seg.get("/_tree")), "seg-tree-data");
  assert.equal(text(seg.get("/docs/__PAGE__")), "seg-page-data");
});

void test("APP_ROUTE bodies survive the R2 round trip as Buffers (bug: came back as {type,data} objects)", async () => {
  const r2 = fakeR2();
  g.__nextdeployEnv = { ASSETS: r2.bucket };
  const handler = new CloudflareCacheHandler({ assetVersion: "v1" });
  const body = new TextEncoder().encode('{"ok":true}');
  await handler.set("/api/data", { kind: "APP_ROUTE", body, status: 200, headers: {} }, {});
  resetLocalCacheForTests();
  const hit = await handler.get("/api/data", { kind: "APP_ROUTE" });
  assert.ok(isNodeBuffer(hit?.value?.body));
  assert.equal(text(hit?.value?.body), '{"ok":true}');
});

void test("APP_ROUTE bodies stored by older versions as {type:'Buffer',data} revive", async () => {
  const legacy = JSON.stringify({
    value: { kind: "APP_ROUTE", body: { type: "Buffer", data: [104, 105] }, status: 200, headers: {} },
    lastModified: 1,
    tags: [],
  });
  const r2 = fakeR2([["_nextdeploy/cache/v1/api/old.json", legacy]]);
  g.__nextdeployEnv = { ASSETS: r2.bucket };
  const handler = new CloudflareCacheHandler({ assetVersion: "v1" });
  const hit = await handler.get("/api/old", { kind: "APP_ROUTE" });
  assert.equal(text(hit?.value?.body), "hi");
});

void test("APP_ROUTE bodies stored as a numeric-key object (Uint8Array through JSON) revive", async () => {
  // How /robots.txt was stored in production: it came back as "[object Object]".
  const legacy = JSON.stringify({
    value: { kind: "APP_ROUTE", body: { 0: 104, 1: 105 }, status: 200, headers: {} },
    lastModified: 1,
    tags: [],
  });
  const r2 = fakeR2([["_nextdeploy/cache/v1/robots.txt.json", legacy]]);
  g.__nextdeployEnv = { ASSETS: r2.bucket };
  const handler = new CloudflareCacheHandler({ assetVersion: "v1" });
  const hit = await handler.get("/robots.txt", { kind: "APP_ROUTE" });
  assert.ok(isNodeBuffer(hit?.value?.body));
  assert.equal(text(hit?.value?.body), "hi");
});

void test("an APP_ROUTE entry whose body cannot be revived is a miss, not '[object Object]'", async () => {
  const broken = JSON.stringify({
    value: { kind: "APP_ROUTE", body: { unexpected: true }, status: 200, headers: {} },
    lastModified: 1,
    tags: [],
  });
  const r2 = fakeR2([["_nextdeploy/cache/v1/api/broken.json", broken]]);
  g.__nextdeployEnv = { ASSETS: r2.bucket };
  const handler = new CloudflareCacheHandler({ assetVersion: "v1" });
  assert.equal(await handler.get("/api/broken", { kind: "APP_ROUTE" }), null);
});

void test("APP_PAGE rscData and segmentData round-trip; legacy {} segmentData is dropped", async () => {
  const r2 = fakeR2();
  g.__nextdeployEnv = { ASSETS: r2.bucket };
  const handler = new CloudflareCacheHandler({ assetVersion: "v1" });
  const enc = new TextEncoder();
  await handler.set("/docs", {
    kind: "APP_PAGE",
    html: "<h1>Docs</h1>",
    rscData: enc.encode("flight-payload"),
    segmentData: new Map([
      ["/_tree", enc.encode("tree-payload")],
      ["/_index", enc.encode("index-payload")],
    ]),
  });
  resetLocalCacheForTests();
  const hit = await handler.get("/docs", { kind: "APP_PAGE" });
  assert.ok(isNodeBuffer(hit?.value?.rscData));
  assert.equal(text(hit?.value?.rscData), "flight-payload");
  const seg = hit?.value?.segmentData;
  assert.ok(seg instanceof Map);
  assert.ok(isNodeBuffer(seg.get("/_tree")));
  assert.equal(text(seg.get("/_index")), "index-payload");

  r2.store.set(
    "_nextdeploy/cache/v1/legacy-docs.json",
    JSON.stringify({ value: { kind: "APP_PAGE", html: "<h1>Legacy</h1>", segmentData: {} }, lastModified: 1, tags: [] }),
  );
  const legacyHit = await handler.get("/legacy-docs", { kind: "APP_PAGE" });
  assert.equal(legacyHit?.value?.html, "<h1>Legacy</h1>");
  assert.equal(legacyHit.value.segmentData, undefined);
});

void test("L1 evicts least-recently-used entries past 256 and tolerates circular values", async () => {
  const restore = quietConsoleError();
  try {
    g.__nextdeployEnv = { ASSETS: fakeR2().bucket };
    const handler = new CloudflareCacheHandler({ assetVersion: "v1" });
    g.__nextdeployEnv = {};
    for (let i = 0; i < 270; i++) {
      await handler.set(`/k/${String(i)}`, { n: i });
    }
    assert.equal(await handler.get("/k/0"), null);
    assert.equal((await handler.get("/k/269"))?.value?.["n"], 269);
    assert.ok(localCacheStatsForTests().l1Entries <= 256);

    // Circular values cannot go to R2 but still serve from L1.
    g.__nextdeployEnv = { ASSETS: fakeR2().bucket };
    /** @type {Record<string, unknown>} */
    const circular = { name: "loop" };
    circular["self"] = circular;
    await handler.set("/circular", circular);
    assert.equal((await handler.get("/circular"))?.value?.["name"], "loop");
  } finally {
    restore();
  }
});

void test("L1 holds at most 16 MiB of FETCH bodies (bug: only html/rscData were counted)", async () => {
  g.__nextdeployEnv = {};
  const handler = new CloudflareCacheHandler({ assetVersion: "v1" });
  const big = "x".repeat(512 * 1024); // ~1 MiB as UTF-16
  for (let i = 0; i < 40; i++) {
    await handler.set(`f${String(i)}`, { kind: "FETCH", data: { body: big + String(i), headers: {}, url: "u" } }, {});
  }
  const stats = localCacheStatsForTests();
  assert.ok(stats.l1Bytes <= 16 * 1024 * 1024, `l1Bytes=${String(stats.l1Bytes)}`);
  assert.ok(stats.l1Entries < 40);
  assert.ok(await handler.get("f39", { kind: "FETCH" }));
  assert.equal(await handler.get("f0", { kind: "FETCH" }), null);
});

void test("the local tag map stays bounded and an evicted tag never resurrects a stale hit", async (t) => {
  t.mock.timers.enable({ apis: ["Date"], now: 1_000 });
  g.__nextdeployEnv = { ASSETS: fakeR2().bucket };
  const handler = new CloudflareCacheHandler({ assetVersion: "v1" });
  await handler.set("/tagged", { kind: "FETCH", data: { body: "old" } }, { tags: ["t0"] });
  await handler.set("/untagged", { kind: "FETCH", data: { body: "ok" } }, {});
  t.mock.timers.setTime(2_000);
  // t0 is revalidated first, so it is the first one dropped from the map.
  await handler.revalidateTag("t0");
  for (let i = 1; i <= 5000; i++) {
    await handler.revalidateTag(`t${String(i)}`);
  }
  assert.ok(localCacheStatsForTests().localTags <= 4096);
  // The R2 copy of /tagged predates the dropped t0 revalidation: still a miss.
  assert.equal(await handler.get("/tagged", { kind: "FETCH" }), null);
  assert.ok(await handler.get("/untagged", { kind: "FETCH" }));
});

void test("interleaved requests from two users keep their entries and tags apart", async (t) => {
  t.mock.timers.enable({ apis: ["Date"], now: 1_000 });
  const r2 = fakeR2();
  g.__nextdeployEnv = { ASSETS: r2.bucket };
  const userA = new CloudflareCacheHandler({ assetVersion: "v1" });
  const userB = new CloudflareCacheHandler({ assetVersion: "v1" });
  await Promise.all([
    userA.set("/a", { kind: "FETCH", data: { body: "A" } }, { tags: ["a"] }),
    userB.set("/b", { kind: "FETCH", data: { body: "B" } }, { tags: ["b"] }),
    userA.get("/b", { kind: "FETCH" }),
    userB.get("/a", { kind: "FETCH" }),
  ]);
  t.mock.timers.setTime(2_000);
  const [, bHit] = await Promise.all([userA.revalidateTag("a"), userB.get("/b", { kind: "FETCH" })]);
  assert.deepEqual(bHit?.value?.["data"], { body: "B" });
  assert.equal(await userB.get("/a", { kind: "FETCH" }), null);
  assert.deepEqual((await userA.get("/b", { kind: "FETCH" }))?.value?.["data"], { body: "B" });
});

void test("a fresh isolate sees revalidations through KV, not through module state", async (t) => {
  t.mock.timers.enable({ apis: ["Date"], now: 1_000 });
  const r2 = fakeR2();
  const { kv, store: kvStore } = fakeKV();
  g.__nextdeployEnv = { ASSETS: r2.bucket, NEXTCOMPILE_CACHE: kv };

  const isolate1 = new CloudflareCacheHandler({ assetVersion: "v1" });
  await isolate1.set("/kept", { kind: "FETCH", data: { body: "k" } }, { tags: ["keep"] });
  await isolate1.set("/gone", { kind: "FETCH", data: { body: "g" } }, { tags: ["drop"] });
  t.mock.timers.setTime(2_000);
  await isolate1.revalidateTag("drop");
  assert.equal(kvStore.get("tag:drop"), "2000");

  const fresh = await freshIsolate("kv");
  assert.equal(fresh.localCacheStatsForTests().l1Entries, 0);
  const isolate2 = new fresh.CloudflareCacheHandler({ assetVersion: "v1" });
  assert.ok(await isolate2.get("/kept", { kind: "FETCH" }));
  assert.equal(await isolate2.get("/gone", { kind: "FETCH" }), null);
  assert.equal(fresh.localCacheStatsForTests().localTags, 1);
});

void test("an unavailable KV reads as 'not revalidated' and revalidateTag still succeeds", async () => {
  const kv = {
    get: () => Promise.reject(new Error("kv down")),
    put: () => Promise.reject(new Error("kv down")),
  };
  g.__nextdeployEnv = { NEXTCOMPILE_CACHE: kv };
  const handler = new CloudflareCacheHandler({ assetVersion: "v1" });
  await handler.set("/x", { kind: "FETCH", data: {} }, { tags: ["t"] });
  assert.ok(await handler.get("/x", { kind: "FETCH" }));
  await handler.revalidateTag("other");
});

void test("revalidateTag writes KV through waitUntil when a worker ctx is active", async (t) => {
  t.mock.timers.enable({ apis: ["Date"], now: 7_000 });
  const { kv, store } = fakeKV();
  const { ctx, flush } = fakeCtx();
  g.__nextdeployEnv = { NEXTCOMPILE_CACHE: kv };
  g.__nextdeployWorkerCtxALS = { getStore: () => ctx };
  const handler = new CloudflareCacheHandler({ assetVersion: "v1" });
  await handler.revalidateTag(["", "posts"]);
  await flush();
  assert.equal(store.get("tag:posts"), "7000");
  assert.equal(store.has("tag:"), false);
});

void test("Next 16 cacheControl is stored and returned, except for fetch entries", async () => {
  const r2 = fakeR2();
  g.__nextdeployEnv = { ASSETS: r2.bucket };
  const handler = new CloudflareCacheHandler({ assetVersion: "v1" });
  const cacheControl = { revalidate: 60, expire: 3600 };
  await handler.set("/isr", { kind: "APP_PAGE", html: "x" }, { cacheControl });
  await handler.set("fetch", { kind: "FETCH", data: {} }, { cacheControl, fetchCache: true });
  resetLocalCacheForTests();
  assert.deepEqual((await handler.get("/isr", { kind: "APP_PAGE" }))?.cacheControl, cacheControl);
  const fetchHit = await handler.get("fetch", { kind: "FETCH" });
  assert.ok(fetchHit);
  assert.equal("cacheControl" in fetchHit, false);
});

void test("R2 put and serialize failures are logged, never thrown", async () => {
  const restore = quietConsoleError();
  try {
    g.__nextdeployEnv = { ASSETS: { get: () => Promise.resolve(null), put: () => Promise.reject(new Error("r2 down")) } };
    const handler = new CloudflareCacheHandler({ assetVersion: "v1" });
    await handler.set("/a", { kind: "FETCH", data: {} });
    await handler.set("/big", { kind: "FETCH", data: { n: 1n } });
    assert.ok(await handler.get("/a", { kind: "FETCH" }));
    assert.ok(await handler.get("/big", { kind: "FETCH" }));
  } finally {
    restore();
  }
});

void test("without ASSETS a miss is null and nothing is persisted", async () => {
  g.__nextdeployEnv = undefined;
  const handler = new CloudflareCacheHandler();
  assert.equal(await handler.get("/nothing"), null);
  await handler.set("/n", null);
  assert.equal((await handler.get("/n"))?.value, null);
});
