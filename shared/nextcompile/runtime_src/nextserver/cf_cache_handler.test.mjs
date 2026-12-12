// @ts-check
// Behaviour tests for the Cloudflare-backed Next.js CacheHandler.
// Run with: node --test shared/nextcompile/runtime_src/nextserver/cf_cache_handler.test.mjs
//
// Time is controlled with node:test's Date mock, never with sleeps.

import { test, beforeEach, mock } from "node:test";
import assert from "node:assert/strict";

import {
  CloudflareCacheHandler,
  resetLocalCacheForTests,
  localCacheStatsForTests,
  prerenderRevalidated,
  markPageRevalidated,
} from "./cf_cache_handler.mjs";

/** @typedef {import("./cf_cache_handler.mjs").R2ObjectLike} R2ObjectLike */

/**
 * @type {typeof globalThis & {
 *   __nextdeployEnv?: unknown,
 *   __nextdeployWorkerCtx?: unknown,
 *   __nextdeployWorkerCtxALS?: unknown,
 *   __nextdeployVFS?: unknown,
 *   __nextdeployAssetVersion?: string | undefined,
 *   __nextdeployCacheVersion?: string | undefined,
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
  /** @type {Map<string, unknown>} */
  const putOptions = new Map();
  const kv = {
    /** @param {string} k */
    get(k) {
      return Promise.resolve(store.get(k) ?? null);
    },
    /**
     * @param {string} k
     * @param {string} v
     * @param {unknown} [options]
     */
    put(k, v, options) {
      store.set(k, v);
      putOptions.set(k, options);
      return Promise.resolve();
    },
  };
  return { store, kv, putOptions };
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
  g.__nextdeployAssetVersion = undefined;
  g.__nextdeployCacheVersion = undefined;
  mock.timers.reset();
});

void test("set persists to R2 in the background and get reads it back after L1 is gone", async () => {
  const r2 = fakeR2();
  const { ctx, flush } = fakeCtx();
  g.__nextdeployEnv = { ASSETS: r2.bucket };
  g.__nextdeployWorkerCtxALS = { getStore: () => ctx };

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

// Next writes a prerendered route handler (force-static, or with
// revalidate: robots.txt, sitemap.xml, icon.png, …) as server/app/<route>.body
// plus <route>.meta, and its FileSystemCache answers APP_ROUTE lookups from
// them, so next start serves the build's output (x-nextjs-cache: HIT). The
// handler had no prerender for APP_ROUTE, so every such route ran again on
// the first request of each deploy.

const ROBOTS_HASH = "b31ae3d9";
const ROBOTS_KEY = `/route-cache/APP_ROUTE/${ROBOTS_HASH}/$/robots.txt`;
const ROBOTS_META = JSON.stringify({
  status: 200,
  headers: {
    "cache-control": "public, max-age=3600, s-maxage=3600",
    "content-type": "text/plain; charset=utf-8",
    "x-next-cache-tags": "_N_T_/layout,_N_T_/robots.txt/layout,_N_T_/robots.txt/route,_N_T_/robots.txt",
  },
  routeCache: { key: ROBOTS_KEY, owner: { kind: "APP_ROUTE", sourceRoute: "/robots.txt/route" }, isFallback: false },
});

/**
 * A build with robots.txt (text) and icon.png (bytes) prerendered.
 * @param {Record<string, string>} [extraFiles]
 */
function routeBuild(extraFiles = {}) {
  g.__nextdeployVFS = {
    files: {
      ".next/server/app/robots.txt.meta": ROBOTS_META,
      ".next/server/app/icon.png.meta": JSON.stringify({ status: 200, headers: { "content-type": "image/png" } }),
      ...extraFiles,
    },
    dirs: {},
  };
  const r2 = fakeR2([
    ["_nextdeploy/releases/v1/robots.txt.body", { body: "User-Agent: *\nAllow: /\n", uploaded: new Date(5_000) }],
    ["_nextdeploy/releases/v1/icon.png.body", { body: new Uint8Array([0x89, 0x50, 0x4e, 0x47, 0xff, 0x00]), uploaded: new Date(5_000) }],
  ]);
  g.__nextdeployEnv = { ASSETS: r2.bucket };
  return r2;
}

void test("a prerendered route handler is served from the build's .body and .meta (bug: re-ran on every deploy)", async () => {
  routeBuild();
  const handler = new CloudflareCacheHandler({ assetVersion: "v1" });
  const hit = await handler.get(ROBOTS_KEY, { kind: "APP_ROUTE", isFallback: false });
  assert.equal(hit?.value?.kind, "APP_ROUTE");
  assert.ok(isNodeBuffer(hit.value.body));
  assert.equal(text(hit.value.body), "User-Agent: *\nAllow: /\n");
  assert.equal(hit.value["status"], 200);
  const meta = /** @type {unknown} */ (JSON.parse(ROBOTS_META));
  assert.ok(isRecord(meta));
  assert.deepEqual(hit.value.headers, meta["headers"]);
  assert.equal(hit.lastModified, 5_000);

  // Bytes stay bytes, and the Next 16.0 path key finds it too.
  const icon = await handler.get("/icon.png", { kind: "APP_ROUTE" });
  const iconBody = icon?.value?.body;
  assert.ok(isNodeBuffer(iconBody) && iconBody instanceof Uint8Array);
  assert.deepEqual([...iconBody], [0x89, 0x50, 0x4e, 0x47, 0xff, 0x00]);
});

void test("a prerendered route handler: no .body, no .meta, another owner's key or another kind is a miss", async () => {
  routeBuild();
  const handler = new CloudflareCacheHandler({ assetVersion: "v1" });
  assert.equal(await handler.get("/api/data", { kind: "APP_ROUTE" }), null);
  // Next reads the .meta with the body; without it there is no entry.
  g.__nextdeployVFS = { files: {}, dirs: {} };
  assert.equal(await handler.get(ROBOTS_KEY, { kind: "APP_ROUTE" }), null);
  routeBuild();
  // Next only takes a build seed whose .meta names this very key.
  assert.equal(await handler.get(`/route-cache/APP_ROUTE/ffff0000/$/robots.txt`, { kind: "APP_ROUTE" }), null);
  // A page lookup never gets a route handler's body.
  assert.equal(await handler.get(`/route-cache/APP_PAGE/${ROBOTS_HASH}/$/robots.txt`, { kind: "APP_PAGE" }), null);
  assert.equal(await handler.get(ROBOTS_KEY, { kind: "APP_ROUTE", fetchCache: true }), null);
});

void test("a prerendered route handler: the index route, an empty body, revalidatedAt and a .meta without headers", async (t) => {
  t.mock.timers.enable({ apis: ["Date"], now: 42_000 });
  g.__nextdeployVFS = {
    files: {
      ".next/server/app/index.meta": JSON.stringify({ status: 204 }),
      ".next/server/app/feed.xml.meta": JSON.stringify({ headers: { "content-type": "text/xml" } }),
      ".next/server/app/nobody.meta": "{}",
    },
    dirs: {},
  };
  const r2 = fakeR2([
    ["_nextdeploy/releases/v1/index.body", { body: "", customMetadata: { revalidatedAt: "7000" } }],
    ["_nextdeploy/releases/v1/feed.xml.body", { body: "<rss/>" }],
  ]);
  g.__nextdeployEnv = { ASSETS: r2.bucket };
  const handler = new CloudflareCacheHandler({ assetVersion: "v1" });
  const index = await handler.get(`/route-cache/APP_ROUTE/${ROBOTS_HASH}/$/`, { kind: "APP_ROUTE" });
  assert.equal(index?.value?.["status"], 204);
  assert.deepEqual(index.value.headers, {});
  assert.equal(index.lastModified, 7_000);
  const feed = await handler.get("/feed.xml", { kind: "APP_ROUTE" });
  assert.equal(feed?.lastModified, 42_000);
  assert.equal(text(feed.value?.body), "<rss/>");
  // A .meta but no body in R2: no prerender.
  assert.equal(await handler.get("/nobody", { kind: "APP_ROUTE" }), null);
});

void test("a prerendered route handler whose tags were revalidated after upload is a miss; a regenerated entry wins", async (t) => {
  t.mock.timers.enable({ apis: ["Date"], now: 10_000 });
  const r2 = routeBuild();
  g.__nextdeployEnv = { ASSETS: r2.bucket };
  const handler = new CloudflareCacheHandler({ assetVersion: "v1" });
  assert.ok(await handler.get(ROBOTS_KEY, { kind: "APP_ROUTE" }));
  resetLocalCacheForTests();
  await handler.revalidateTag("_N_T_/robots.txt");
  assert.equal(await handler.get(ROBOTS_KEY, { kind: "APP_ROUTE" }), null);
  // Next regenerates the handler and stores it: that copy answers now.
  t.mock.timers.setTime(11_000);
  await handler.set(ROBOTS_KEY, { kind: "APP_ROUTE", body: new TextEncoder().encode("fresh"), status: 200, headers: {} }, {});
  resetLocalCacheForTests();
  const fresh = await handler.get(ROBOTS_KEY, { kind: "APP_ROUTE" });
  assert.equal(text(fresh?.value?.body), "fresh");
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

void test("a failed KV tag read is logged and misses only entries older than the grace window (bug: KV quota spent re-rendered every request)", async (t) => {
  t.mock.timers.enable({ apis: ["Date"], now: 1_000_000 });
  /** @type {unknown[][]} */
  const logged = [];
  const original = console.error;
  console.error = (...args) => {
    logged.push(args);
  };
  try {
    let gets = 0;
    const kv = {
      get: () => {
        gets++;
        return Promise.reject(new Error("kv down"));
      },
      put: () => Promise.reject(new Error("kv down")),
    };
    g.__nextdeployEnv = { NEXTCOMPILE_CACHE: kv };
    const handler = new CloudflareCacheHandler({ assetVersion: "v1" });
    await handler.set("/x", { kind: "FETCH", data: {} }, { tags: ["t"] });
    // A young entry is served while KV is down: failing every tagged read
    // would turn an outage into a re-render (and an R2 write) per request.
    assert.ok(await handler.get("/x", { kind: "FETCH" }));
    assert.ok(logged.some((args) => String(args[0]).includes("KV marker read FAILED")));
    // The failed read is memoized: no KV call per request under a spent quota.
    assert.ok(await handler.get("/x", { kind: "FETCH" }));
    assert.equal(gets, 1);
    // Older than the window: KV may hold a revalidation we cannot see, so it
    // misses (Next re-renders once, and the new entry is young again).
    t.mock.timers.setTime(1_000_000 + 5 * 60_000 + 1);
    assert.equal(await handler.get("/x", { kind: "FETCH" }), null);
    assert.equal(gets, 2);
    // A failed read is not remembered as a revalidation.
    assert.equal(localCacheStatsForTests().localTags, 0);
    // An untagged entry never needs KV.
    await handler.set("/plain", { kind: "FETCH", data: {} });
    assert.ok(await handler.get("/plain", { kind: "FETCH" }));
    await handler.revalidateTag("other");
  } finally {
    console.error = original;
  }
});

void test("KV marker reads are memoized per isolate for a few seconds, bounded", async (t) => {
  t.mock.timers.enable({ apis: ["Date"], now: 50_000 });
  const { kv, store } = fakeKV();
  let reads = 0;
  const countingKV = {
    /** @param {string} k */
    get(k) {
      reads++;
      return kv.get(k);
    },
    /**
     * @param {string} k
     * @param {string} v
     */
    put(k, v) {
      return kv.put(k, v);
    },
  };
  g.__nextdeployEnv = { NEXTCOMPILE_CACHE: countingKV };
  const handler = new CloudflareCacheHandler({ assetVersion: "v1" });
  const softTags = ["_N_T_/layout", "_N_T_/blog/layout", "_N_T_/blog"];
  await handler.set("a", { kind: "FETCH", data: {} }, { tags: ["posts"] });
  await handler.set("b", { kind: "FETCH", data: {} }, { tags: ["posts"] });

  assert.ok(await handler.get("a", { kind: "FETCH", softTags }));
  assert.ok(await handler.get("b", { kind: "FETCH", softTags }));
  // Another request in the same isolate, a second later: no new reads.
  t.mock.timers.setTime(51_000);
  assert.ok(await handler.get("a", { kind: "FETCH", softTags }));
  // 4 distinct tags, each read once.
  assert.equal(reads, 4);

  // A revalidation from another isolate is seen once the memo is stale.
  store.set("tag:posts", String(Date.now() + 1));
  t.mock.timers.setTime(56_000);
  assert.equal(await handler.get("a", { kind: "FETCH", softTags }), null);
  assert.equal(reads, 8);

  // This isolate's own revalidation is seen at once, memo or not.
  await handler.set("c", { kind: "FETCH", data: {} }, { tags: ["fresh"] });
  assert.ok(await handler.get("c", { kind: "FETCH" }));
  t.mock.timers.setTime(57_000);
  await handler.revalidateTag("fresh");
  assert.equal(await handler.get("c", { kind: "FETCH" }), null);

  // The memo is bounded.
  for (let i = 0; i < 1500; i++) await prerenderRevalidated(`/p${String(i)}`, { NEXTCOMPILE_CACHE: countingKV });
  assert.ok(localCacheStatsForTests().markerReads <= 1024);
});

void test("APP_PAGE rscData or segment bytes that cannot be revived are a miss (bug: reached Next as objects)", async () => {
  const r2 = fakeR2([
    [
      "_nextdeploy/cache/v1/bad-rsc.json",
      JSON.stringify({ value: { kind: "APP_PAGE", html: "x", rscData: { unexpected: true } }, lastModified: 1, tags: [] }),
    ],
    [
      "_nextdeploy/cache/v1/bad-seg.json",
      JSON.stringify({
        value: { kind: "APP_PAGE", html: "x", segmentData: { __ndType: "Map", entries: [["/_tree", { unexpected: true }]] } },
        lastModified: 1,
        tags: [],
      }),
    ],
  ]);
  g.__nextdeployEnv = { ASSETS: r2.bucket };
  const handler = new CloudflareCacheHandler({ assetVersion: "v1" });
  assert.equal(await handler.get("/bad-rsc", { kind: "APP_PAGE" }), null);
  assert.equal(await handler.get("/bad-seg", { kind: "APP_PAGE" }), null);
});

void test("an empty byte field stored as {} (empty Uint8Array through JSON) revives as empty bytes", async () => {
  const r2 = fakeR2([
    [
      "_nextdeploy/cache/v1/empty.json",
      JSON.stringify({ value: { kind: "APP_PAGE", html: "x", rscData: {} }, lastModified: 1, tags: [] }),
    ],
    [
      "_nextdeploy/cache/v1/api/empty.json",
      JSON.stringify({ value: { kind: "APP_ROUTE", body: {}, status: 204, headers: {} }, lastModified: 1, tags: [] }),
    ],
  ]);
  g.__nextdeployEnv = { ASSETS: r2.bucket };
  const handler = new CloudflareCacheHandler({ assetVersion: "v1" });
  const page = await handler.get("/empty", { kind: "APP_PAGE" });
  assert.ok(isNodeBuffer(page?.value?.rscData));
  assert.equal(text(page?.value?.rscData), "");
  const route = await handler.get("/api/empty", { kind: "APP_ROUTE" });
  assert.ok(isNodeBuffer(route?.value?.body));
  assert.equal(text(route?.value?.body), "");
});

void test("without a request context a write is awaited, never handed to another request's ctx", async () => {
  const r2 = fakeR2();
  const { kv, store } = fakeKV();
  /** @type {Promise<unknown>[]} */
  const otherRequest = [];
  g.__nextdeployEnv = { ASSETS: r2.bucket, NEXTCOMPILE_CACHE: kv };
  // The last request's ctx, as the driver used to leave it on globalThis.
  g.__nextdeployWorkerCtx = {
    /** @param {Promise<unknown>} p */
    waitUntil(p) {
      otherRequest.push(p);
    },
  };
  g.__nextdeployWorkerCtxALS = { getStore: () => null };
  const handler = new CloudflareCacheHandler({ assetVersion: "v1" });
  await handler.set("/orphan", { kind: "FETCH", data: {} });
  await handler.revalidateTag("posts");
  assert.equal(otherRequest.length, 0);
  assert.ok(r2.store.has("_nextdeploy/cache/v1/orphan.json"));
  assert.ok(store.has("tag:posts"));
});

void test("prerenderRevalidated checks the page's .meta cache tags, else its path-derived tags", async (t) => {
  t.mock.timers.enable({ apis: ["Date"], now: 100_000 });
  g.__nextdeployVFS = {
    files: {
      ".next/server/app/blog/hello.meta": JSON.stringify({
        headers: { "x-next-cache-tags": "_N_T_/layout,_N_T_/blog/layout,_N_T_/blog/[slug]/layout,_N_T_/blog/[slug]/page,_N_T_/blog/hello" },
      }),
    },
    dirs: {},
  };
  const { kv, store } = fakeKV();
  g.__nextdeployEnv = { NEXTCOMPILE_CACHE: kv };
  const handler = new CloudflareCacheHandler({ assetVersion: "v1" });
  const env = { NEXTCOMPILE_CACHE: kv };

  assert.equal(await prerenderRevalidated("/blog/hello", env), false);
  await handler.revalidateTag("_N_T_/blog/[slug]/page");
  assert.equal(await prerenderRevalidated("/blog/hello", env), true);

  // No .meta: the tags Next derives from the path (layouts, page, path).
  // (Another isolate's writes: past the few-second read memo.)
  assert.equal(await prerenderRevalidated("/docs/intro", env), false);
  store.set("tag:_N_T_/docs/layout", String(Date.now()));
  t.mock.timers.setTime(110_000);
  assert.equal(await prerenderRevalidated("/docs/intro", env), true);
  assert.equal(await prerenderRevalidated("/", env), false);
  store.set("tag:_N_T_/index", String(Date.now()));
  t.mock.timers.setTime(120_000);
  assert.equal(await prerenderRevalidated("/", env), true);
});

void test("tag markers are shared by every deploy and never expire (bug: a rollback forgot newer revalidations)", async (t) => {
  t.mock.timers.enable({ apis: ["Date"], now: 5_000 });
  const { kv, store, putOptions } = fakeKV();
  const env = { NEXTCOMPILE_CACHE: kv };
  g.__nextdeployEnv = env;
  // v1 is live and caches a tagged entry.
  g.__nextdeployAssetVersion = "v1";
  await new CloudflareCacheHandler().set("/posts", { kind: "FETCH", data: {} }, { tags: ["posts"] });
  // v2 goes live and revalidates the tag.
  t.mock.timers.setTime(10_000);
  g.__nextdeployAssetVersion = "v2";
  const v2 = await freshIsolate("deploy-v2");
  await new v2.CloudflareCacheHandler().revalidateTag("posts");
  assert.equal(store.get("tag:posts"), "10000");
  // No expirationTtl: an expired tag marker would bring stale entries back.
  assert.equal(putOptions.get("tag:posts"), undefined);

  // Rolled back to v1 a week later: its older entry is stale, and its
  // build-time HTML (built at 1 s) too.
  t.mock.timers.setTime(10_000 + 7 * 24 * 60 * 60 * 1000);
  g.__nextdeployAssetVersion = "v1";
  const rolledBack = await freshIsolate("rollback-v1");
  assert.equal(await new rolledBack.CloudflareCacheHandler().get("/posts", { kind: "FETCH" }), null);
  store.set("tag:_N_T_/about", "10000");
  assert.equal(await rolledBack.prerenderRevalidated("/about", env, 1_000), true);

  // A deploy built after the revalidation has it in its HTML already.
  g.__nextdeployAssetVersion = "v3";
  assert.equal(await (await freshIsolate("deploy-v3")).prerenderRevalidated("/about", env, 20_000), false);
});

void test("a Pages res.revalidate marks the page for its deploy, for good (bug: a 30-day TTL brought the stale HTML back)", async (t) => {
  t.mock.timers.enable({ apis: ["Date"], now: 1_000 });
  const r2 = fakeR2();
  const { kv, store, putOptions } = fakeKV();
  const env = { ASSETS: r2.bucket, NEXTCOMPILE_CACHE: kv };
  g.__nextdeployEnv = env;
  g.__nextdeployAssetVersion = "v1";
  const handler = new CloudflareCacheHandler();
  /** @type {import("./cf_cache_handler.mjs").CacheValue} */
  const page = { kind: "PAGES", html: "<h1>new</h1>", pageData: {}, headers: {}, status: 200 };

  // Two cold renders of one page (concurrent requests, or a fallback page)
  // are not a revalidation: the R2 HTML stays good (bug: the second set saw
  // the first one's entry and turned the fast path off for the deploy).
  await handler.set("/about", page);
  await handler.set("/about", page);
  assert.equal(await prerenderRevalidated("/about", env), false);

  // Next's revalidate hook: marked whether or not an entry existed.
  await markPageRevalidated("/about/");
  assert.equal(await prerenderRevalidated("/about", env), true);
  assert.equal(store.get("rv:v1:/about"), "1000");
  // No expirationTtl. A marker that expires while its deploy is live hands
  // the page back to the fast path, which serves the build-time HTML the
  // revalidation replaced: a page nobody opened for 30 days went stale.
  assert.equal(putOptions.get("rv:v1:/about"), undefined);
  // Another isolate reads it from KV.
  assert.equal(await (await freshIsolate("pages-read")).prerenderRevalidated("/about", env), true);
  await markPageRevalidated("");
  assert.equal(store.has("rv:v1:/"), true);

  // Months later, unread all that time: still marked, and reads write nothing.
  t.mock.timers.setTime(1_000 + 90 * 24 * 60 * 60 * 1000);
  const writes = putOptions.size;
  const later = await freshIsolate("pages-later");
  assert.equal(await later.prerenderRevalidated("/about", env), true);
  assert.equal(putOptions.size, writes);
  assert.equal(store.get("rv:v1:/about"), "1000");

  // The next deploy prerendered the page again: its HTML is current.
  g.__nextdeployAssetVersion = "v2";
  assert.equal(await (await freshIsolate("pages-v2")).prerenderRevalidated("/about", env), false);
});

void test("page revalidation markers fail towards Next: failed reads and writes, no KV", async () => {
  const restore = quietConsoleError();
  try {
    let kvFails = false;
    const kv = {
      get: () => (kvFails ? Promise.reject(new Error("kv down")) : Promise.resolve(null)),
      put: () => (kvFails ? Promise.reject(new Error("kv down")) : Promise.resolve()),
    };
    const env = { NEXTCOMPILE_CACHE: kv };
    g.__nextdeployEnv = env;
    assert.equal(await prerenderRevalidated("/fresh", env), false);

    // A failed write still marks this isolate.
    kvFails = true;
    await markPageRevalidated("/unknown");
    assert.equal(await prerenderRevalidated("/unknown", env), true);
    // A failed KV read could hide a marker: never the R2 HTML.
    assert.equal(await prerenderRevalidated("/elsewhere", env), true);
    // ...tag markers included, even with no page marker to find.
    resetLocalCacheForTests();
    let pageReads = 0;
    const tagsDown = {
      /** @param {string} k */
      get: (k) => (k.startsWith("rv:") ? (pageReads++, Promise.resolve(null)) : Promise.reject(new Error("kv down"))),
      put: () => Promise.resolve(),
    };
    assert.equal(await prerenderRevalidated("/tagged", { NEXTCOMPILE_CACHE: tagsDown }, Date.now()), true);
    assert.equal(pageReads, 1);

    // No KV: only this isolate's own marks count.
    g.__nextdeployEnv = {};
    resetLocalCacheForTests();
    assert.equal(await prerenderRevalidated("/solo", {}), false);
    await markPageRevalidated("/solo");
    assert.equal(await prerenderRevalidated("/solo", {}), true);
  } finally {
    restore();
  }
});

void test("page marks stay bounded in the isolate", async () => {
  g.__nextdeployEnv = {};
  for (let i = 0; i < 4100; i++) await markPageRevalidated(`/p${String(i)}`, {});
  // The oldest marks were dropped from memory (KV holds the durable copy).
  assert.equal(await prerenderRevalidated("/p0", {}), false);
  assert.equal(await prerenderRevalidated("/p4099", {}), true);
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

// ── Pages Router getStaticProps prerenders ───────────────────────────────────
// Fixtures are a real `next build` (16.4.6) of pages/blog/[slug].js with
// getStaticPaths [{ slug: "x" }] and a getStaticProps that reads
// content/x.md from disk: server/pages/blog/x.{html,json,meta}. Next 16.4
// asks for "/route-cache/PAGES/<hash>/$/blog/x", 16.0 for "/blog/x"; both
// FileSystemCache versions answer with the HTML plus the .json as pageData.
// The handler answered null, so Next re-ran getStaticProps on the Worker,
// where content/x.md does not exist (500).

const GSP_HASH = "ceb8399bd1100580b7f43c3a39c05fd664d59a4db5ad3a1419f23db6790244b3";
const GSP_JSON = '{"pageProps":{"body":"hello from build-time markdown\\n"},"__N_SSG":true}';
const GSP_META = JSON.stringify({
  routeCache: {
    key: `/route-cache/PAGES/${GSP_HASH}/$/blog/x`,
    owner: { kind: "PAGES", sourceRoute: "/blog/[slug]" },
    isFallback: false,
  },
});
const GSP_HTML = '<!DOCTYPE html><html><head></head><body><div id="__next"><p>hello from build-time markdown\n</p></div></body></html>';

/** @param {Record<string, string>} [extra] */
function gspBuild(extra = {}) {
  g.__nextdeployVFS = {
    files: { ".next/server/pages/blog/x.json": GSP_JSON, ".next/server/pages/blog/x.meta": GSP_META, ...extra },
    dirs: {},
  };
  const r2 = fakeR2([["_nextdeploy/releases/v1/blog/x.html", { body: GSP_HTML, uploaded: new Date(5_000) }]]);
  g.__nextdeployEnv = { ASSETS: r2.bucket };
  return r2;
}

void test("Pages getStaticProps prerender: Next 16.4 route-cache key gets the HTML and the build's props (bug: re-ran getStaticProps)", async () => {
  gspBuild();
  const handler = new CloudflareCacheHandler({ assetVersion: "v1" });
  const hit = await handler.get(`/route-cache/PAGES/${GSP_HASH}/$/blog/x`, { kind: "PAGES", isFallback: false });
  assert.equal(hit?.value?.kind, "PAGES");
  assert.equal(hit.value.html, GSP_HTML);
  assert.deepEqual(hit.value["pageData"], JSON.parse(GSP_JSON));
  assert.equal(hit.lastModified, 5_000);
});

void test("Pages getStaticProps prerender: the Next 16.0 path key gets it too, with no .meta", async () => {
  gspBuild();
  g.__nextdeployVFS = { files: { ".next/server/pages/blog/x.json": GSP_JSON }, dirs: {} };
  const handler = new CloudflareCacheHandler({ assetVersion: "v1" });
  const hit = await handler.get("/blog/x", { kind: "PAGES" });
  assert.equal(hit?.value?.kind, "PAGES");
  assert.equal(hit.value.html, GSP_HTML);
  assert.deepEqual(hit.value["pageData"], JSON.parse(GSP_JSON));
  assert.equal(hit.value.headers, undefined);
  // Before Next 15 the kind came as kindHint.
  resetLocalCacheForTests();
  assert.equal((await handler.get("/blog/x", { kindHint: "pages" }))?.value?.kind, "PAGES");
});

void test("Pages prerender: a monorepo app's VFS keys and the index route are found", async () => {
  g.__nextdeployVFS = { files: { "apps/web/.next/server/pages/index.json": '{"pageProps":{"home":true}}' }, dirs: {} };
  const r2 = fakeR2([["_nextdeploy/releases/v1/index.html", { body: "<h1>Home</h1>" }]]);
  g.__nextdeployEnv = { ASSETS: r2.bucket };
  const handler = new CloudflareCacheHandler({ assetVersion: "v1" });
  const hit = await handler.get(`/route-cache/PAGES/${GSP_HASH}/$/`, { kind: "PAGES" });
  assert.deepEqual(hit?.value?.["pageData"], { pageProps: { home: true } });
});

void test("Pages prerender: no props file, no HTML, or another kind is a miss", async () => {
  gspBuild();
  const handler = new CloudflareCacheHandler({ assetVersion: "v1" });
  // A getServerSideProps / not-prerendered route has no .json.
  assert.equal(await handler.get("/blog/y", { kind: "PAGES" }), null);
  // Props without HTML in R2 (not uploaded): Next renders.
  g.__nextdeployVFS = { files: { ".next/server/pages/blog/z.json": GSP_JSON }, dirs: {} };
  assert.equal(await handler.get("/blog/z", { kind: "PAGES" }), null);
  gspBuild();
  assert.equal(await handler.get(`/route-cache/PAGES/${GSP_HASH}/$/blog/x`, { kind: "APP_PAGE" }), null);
  assert.equal(await handler.get(`/route-cache/APP_PAGE/${GSP_HASH}/$/blog/x`, { kind: "PAGES" }), null);
  assert.equal(await handler.get("/blog/x", { kind: "PAGES", fetchCache: true }), null);
  // Unparseable props: a miss, never a throw.
  g.__nextdeployVFS = { files: { ".next/server/pages/blog/x.json": "{" }, dirs: {} };
  assert.equal(await handler.get("/blog/x", { kind: "PAGES" }), null);
});

void test("Pages prerender: a fallback shell has no props", async () => {
  g.__nextdeployVFS = { files: {}, dirs: {} };
  const r2 = fakeR2([["_nextdeploy/releases/v1/blog/[slug].html", { body: "<p>loading</p>" }]]);
  g.__nextdeployEnv = { ASSETS: r2.bucket };
  const handler = new CloudflareCacheHandler({ assetVersion: "v1" });
  const hit = await handler.get("/blog/[slug]", { kind: "PAGES", isFallback: true });
  assert.deepEqual(hit?.value?.["pageData"], {});
});

void test("Pages prerender: .meta headers and status are kept, and a revalidated tag outdates it", async (t) => {
  t.mock.timers.enable({ apis: ["Date"], now: 10_000 });
  gspBuild({
    ".next/server/pages/blog/x.meta": JSON.stringify({ headers: { "x-next-cache-tags": "posts" }, status: 200 }),
  });
  const handler = new CloudflareCacheHandler({ assetVersion: "v1" });
  const hit = await handler.get("/blog/x", { kind: "PAGES" });
  assert.deepEqual(hit?.value?.headers, { "x-next-cache-tags": "posts" });
  assert.equal(hit.value["status"], 200);
  await handler.revalidateTag("posts");
  assert.equal(await handler.get("/blog/x", { kind: "PAGES" }), null);
  // A soft tag Next passes (the path) outdates it too.
  resetLocalCacheForTests();
  await handler.revalidateTag("_N_T_/blog/x");
  assert.equal(await handler.get("/blog/x", { kind: "PAGES", softTags: ["_N_T_/blog/x"] }), null);
});

// ── Cache scope: one build's server code ────────────────────────────────────
// The cache prefix and the rv: page markers hung off assetVersion, which
// fingerprints only the mutable R2 assets: a server-only deploy kept it and
// read the old code's entries. manifest.cacheVersion adds a BUILD_ID hash.

void test("entries are scoped to the build's cacheVersion, so a server-only deploy starts cold (bug: read the old code's renders)", async () => {
  const r2 = fakeR2([["_nextdeploy/releases/v1/blog.html", { body: "<h1>build-time</h1>" }]]);
  g.__nextdeployEnv = { ASSETS: r2.bucket };
  g.__nextdeployAssetVersion = "v1";
  g.__nextdeployCacheVersion = "v1/build-a";
  const oldCode = new CloudflareCacheHandler();
  await oldCode.set("/blog", { kind: "APP_PAGE", html: "<h1>old code</h1>" }, {});
  assert.ok(r2.store.has("_nextdeploy/cache/v1/build-a/blog.json"));

  resetLocalCacheForTests();
  g.__nextdeployCacheVersion = "v1/build-b";
  const newCode = new CloudflareCacheHandler();
  const hit = await newCode.get("/blog", { kind: "APP_PAGE" });
  // The new build's own prerender, never the old code's entry.
  assert.equal(hit?.value?.html, "<h1>build-time</h1>");

  resetLocalCacheForTests();
  g.__nextdeployCacheVersion = "v1/build-a";
  assert.equal((await new CloudflareCacheHandler().get("/blog", { kind: "APP_PAGE" }))?.value?.html, "<h1>old code</h1>");
});

void test("without a cacheVersion the assetVersion scopes the cache, as before", async () => {
  const r2 = fakeR2();
  g.__nextdeployEnv = { ASSETS: r2.bucket };
  g.__nextdeployAssetVersion = "v1";
  await new CloudflareCacheHandler().set("/a", { kind: "APP_PAGE", html: "a" }, {});
  await new CloudflareCacheHandler({ cacheVersion: "v1/x" }).set("/b", { kind: "APP_PAGE", html: "b" }, {});
  assert.deepEqual([...r2.store.keys()].sort(), ["_nextdeploy/cache/v1/a.json", "_nextdeploy/cache/v1/x/b.json"]);
});

void test("page revalidation markers are scoped to the cacheVersion", async () => {
  const kv = fakeKV();
  g.__nextdeployEnv = { NEXTCOMPILE_CACHE: kv.kv };
  g.__nextdeployAssetVersion = "v1";
  g.__nextdeployCacheVersion = "v1/build-a";
  await markPageRevalidated("/about");
  assert.deepEqual([...kv.store.keys()], ["rv:v1/build-a:/about"]);
  resetLocalCacheForTests();
  g.__nextdeployCacheVersion = "v1/build-b";
  assert.equal(await prerenderRevalidated("/about", { NEXTCOMPILE_CACHE: kv.kv }), false);
});

void test("a failed revalidateTag KV write is logged, not swallowed", async (t) => {
  const errors = t.mock.method(console, "error", () => undefined);
  g.__nextdeployEnv = { NEXTCOMPILE_CACHE: { get: () => Promise.resolve(null), put: () => Promise.reject(new Error("kv quota")) } };
  const handler = new CloudflareCacheHandler({ assetVersion: "v1" });
  await handler.revalidateTag("posts");
  // Other isolates and locations learn of the revalidation only from KV.
  assert.ok(
    errors.mock.calls.some((call) => {
      const args = /** @type {unknown[]} */ (call.arguments);
      return String(args[0]).includes("KV tag revalidation write failed") && args.includes("posts");
    }),
    "the failed marker write must be logged with its tag",
  );
});
