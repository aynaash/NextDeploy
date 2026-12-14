// @ts-check
// Behaviour tests for the nextserver Worker driver (dispatchNextServer and its
// globals). The VFS, HTTP bridge, cache handler and builtin registry have
// their own *.test.mjs files next to this one.
// Run with: node --test shared/nextcompile/runtime_src/nextserver/nextserver.test.mjs

import { test, beforeEach } from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { fileURLToPath } from "node:url";

import { resetLocalCacheForTests, CloudflareCacheHandler } from "./cf_cache_handler.mjs";
import { loadBuiltinModule } from "./builtin_registry.mjs";
import { runGuard, resetRateLimitState } from "../guard.mjs";
import {
  ensureProcessCompat,
  installNextServerGlobals,
  dispatchNextServer,
  resetNextServerHandlerForTests,
} from "./nextserver_driver.mjs";

/** @typedef {import("./http_bridge.mjs").NodeRequestHandler} NodeRequestHandler */
/** @typedef {import("./nextserver_driver.mjs").CreateServer} CreateServer */
/** @typedef {import("./nextserver_driver.mjs").GuardFn} GuardFn */
/** @typedef {import("./nextserver_driver.mjs").DispatchOptions} DispatchOptions */

/**
 * @type {typeof globalThis & {
 *   __nextdeployVFS?: unknown,
 *   __nextdeployLoadModule?: unknown,
 *   __nextdeployLoadBuiltin?: unknown,
 *   __nextdeployAssetVersion?: unknown,
 *   __nextdeployCacheHandler?: unknown,
 *   __nextdeployEnv?: unknown,
 *   __nextdeployWorkerCtx?: unknown,
 * }}
 */
const g = globalThis;

const CF_CONTEXT = Symbol.for("__cloudflare-context__");
const CACHE_HANDLERS = Symbol.for("@next/cache-handlers");

/**
 * @param {unknown} v
 * @returns {v is Record<string, unknown>}
 */
function isRecord(v) {
  return typeof v === "object" && v !== null;
}

/** A Worker ctx whose waitUntil promises are collected. */
function workerCtx() {
  /** @type {Promise<unknown>[]} */
  const pending = [];
  return {
    pending,
    /** @param {Promise<unknown>} p */
    waitUntil(p) {
      pending.push(p);
    },
  };
}

/**
 * An R2 binding serving fixed text objects.
 *
 * @param {Record<string, string>} objects
 */
function fakeAssets(objects) {
  return {
    /** @param {string} k */
    get(k) {
      const body = Object.prototype.hasOwnProperty.call(objects, k) ? objects[k] : undefined;
      if (body === undefined) return Promise.resolve(null);
      return Promise.resolve({
        body,
        text: () => Promise.resolve(body),
        arrayBuffer: () => Promise.resolve(new TextEncoder().encode(body).buffer),
        writeHttpMetadata() {
          // The fake carries no stored HTTP metadata.
        },
        httpMetadata: {},
        size: new TextEncoder().encode(body).byteLength,
        etag: "e",
        httpEtag: '"e"',
      });
    },
  };
}

/**
 * A createServer whose request handler records the URLs it served.
 *
 * @param {NodeRequestHandler} [handler]
 */
function fakeServer(handler) {
  /** @type {string[]} */
  const hits = [];
  /** @type {NodeRequestHandler} */
  const defaultHandler = (req, res) => {
    res.statusCode = 200;
    res.setHeader("content-type", "text/html");
    res.end(`server:${req.url}`);
  };
  /** @type {CreateServer} */
  const createServer = () =>
    Promise.resolve({
      getRequestHandler: () => (req, res) => {
        hits.push(req.url);
        return (handler ?? defaultHandler)(req, res);
      },
    });
  return { hits, createServer };
}

/**
 * Read a process.env value (process is typed `any` by the merged globals).
 *
 * @param {string} key
 * @returns {unknown}
 */
function processEnvVar(key) {
  /** @type {unknown} */
  const proc = Reflect.get(globalThis, "process");
  assert.ok(typeof proc === "object" && proc !== null);
  /** @type {unknown} */
  const env = Reflect.get(proc, "env");
  assert.ok(typeof env === "object" && env !== null);
  /** @type {unknown} */
  const value = Reflect.get(env, key);
  return value;
}

/**
 * Call `obj[name](...args)` with `obj` as `this`.
 *
 * @param {unknown} obj
 * @param {string} name
 * @param {...unknown} args
 * @returns {unknown}
 */
function callMember(obj, name, ...args) {
  assert.ok((typeof obj === "object" || typeof obj === "function") && obj !== null);
  /** @type {unknown} */
  const fn = Reflect.get(obj, name);
  assert.equal(typeof fn, "function", name);
  return Reflect.apply(/** @type {(...a: unknown[]) => unknown} */ (fn), obj, args);
}

/** Silence console.error for tests that trigger logged failures on purpose. */
function quietConsoleError() {
  const original = console.error;
  console.error = () => undefined;
  return () => {
    console.error = original;
  };
}

beforeEach(() => {
  resetLocalCacheForTests();
  resetNextServerHandlerForTests();
  installNextServerGlobals({ vfs: { files: {}, dirs: {} }, assetVersion: "v1" });
});

/**
 * manifest.json exactly as Go's BuildManifest emits it: the golden that
 * shared/nextcompile/manifest_golden_test.go pins. Reading the real shape
 * keeps a renamed field (isr.pathTags vs Go's isr.tags) from passing here.
 *
 * @returns {{ isr: { tags: Record<string, string[]>, intervals: Record<string, number> } }}
 */
function goldenManifest() {
  const path = fileURLToPath(new URL("../../testdata/manifest.golden.json", import.meta.url).href);
  /** @type {unknown} */
  const parsed = JSON.parse(readFileSync(path, "utf8"));
  return /** @type {{ isr: { tags: Record<string, string[]>, intervals: Record<string, number> } }} */ (parsed);
}

void test("installNextServerGlobals publishes the VFS, loaders and CacheHandler on globalThis", () => {
  const vfs = { files: { "package.json": "{}" }, dirs: { "": ["package.json"] } };
  /** @param {string} spec */
  const loadServerModule = (spec) => `mod:${spec}`;
  installNextServerGlobals({ vfs, loadServerModule, assetVersion: "abc" });
  assert.equal(g.__nextdeployVFS, vfs);
  assert.equal(g.__nextdeployLoadModule, loadServerModule);
  assert.equal(g.__nextdeployLoadBuiltin, loadBuiltinModule);
  assert.equal(g.__nextdeployAssetVersion, "abc");
  assert.equal(g.__nextdeployCacheHandler, CloudflareCacheHandler);
  /** @type {unknown} */
  const handlers = Reflect.get(globalThis, CACHE_HANDLERS);
  assert.ok(typeof handlers === "object" && handlers !== null);
  assert.equal(Reflect.get(handlers, "FetchCache"), CloudflareCacheHandler);

  installNextServerGlobals({});
  assert.deepEqual(g.__nextdeployVFS, { files: {}, dirs: {} });
  assert.equal(g.__nextdeployAssetVersion, "");
  assert.equal(typeof g.__nextdeployLoadModule, "function");
});

void test("installNextServerGlobals keeps cache handlers another module already registered", () => {
  const custom = function CustomFetchCache() {
    // Stands in for another module's handler class.
  };
  Reflect.set(globalThis, CACHE_HANDLERS, { FetchCache: custom });
  try {
    installNextServerGlobals({});
    /** @type {unknown} */
    const handlers = Reflect.get(globalThis, CACHE_HANDLERS);
    assert.ok(typeof handlers === "object" && handlers !== null);
    assert.equal(Reflect.get(handlers, "FetchCache"), custom);
    assert.equal(Reflect.get(handlers, "Default"), CloudflareCacheHandler);
  } finally {
    Reflect.deleteProperty(globalThis, CACHE_HANDLERS);
  }
});

void test("static assets come straight from R2; dynamic routes go to NextNodeServer; Next's 404 for a root file is final", async () => {
  const env = {
    ASSETS: fakeAssets({
      "_next/static/chunks/app.js": "console.log('static')",
      "_nextdeploy/releases/v1/robots.txt": "User-agent: *",
    }),
  };
  const manifest = { assetVersion: "v1", publicFiles: ["robots.txt"] };
  const { hits, createServer } = fakeServer((req, res) => {
    if (req.url === "/robots.txt") {
      res.statusCode = 404;
      res.end("not found");
      return;
    }
    res.end(`rendered:${req.url}`);
  });

  const staticRes = await dispatchNextServer(
    new Request("https://app.example.com/_next/static/chunks/app.js"),
    env,
    workerCtx(),
    { manifest, createServer },
  );
  assert.equal(staticRes.status, 200);
  assert.equal(await staticRes.text(), "console.log('static')");
  assert.deepEqual(hits, []);

  const pageRes = await dispatchNextServer(new Request("https://app.example.com/docs/intro"), env, workerCtx(), {
    manifest,
    createServer,
  });
  assert.equal(await pageRes.text(), "rendered:/docs/intro");
  assert.deepEqual(hits, ["/docs/intro"]);

  // public/ files are Next's to answer (public_files.test.mjs): a 404 from
  // it, a middleware denial say, is never retried as an R2 file.
  const robotsRes = await dispatchNextServer(new Request("https://app.example.com/robots.txt"), env, workerCtx(), {
    manifest,
    createServer,
  });
  assert.equal(robotsRes.status, 404);
  assert.equal(await robotsRes.text(), "not found");
  assert.deepEqual(hits, ["/docs/intro", "/robots.txt"]);
});

void test("pure SSG is served from R2 while RSC Flight, ISR, tagged and timed routes go through NextNodeServer", async () => {
  const env = {
    ASSETS: fakeAssets({
      "_nextdeploy/releases/v1/docs/advanced/nextcompile.html": "<h1>Pre-rendered SSG Doc</h1>",
      "_nextdeploy/releases/v1/blog/fresh.html": "<h1>Fresh ISR</h1>",
      "_nextdeploy/releases/v1/tagged.html": "<h1>Tagged</h1>",
      "_nextdeploy/releases/v1/timed.html": "<h1>Timed</h1>",
    }),
  };
  const manifest = {
    assetVersion: "v1",
    routes: {
      ssg: {
        "/docs/advanced/nextcompile": "/docs/advanced/nextcompile.html",
        "/tagged": "/tagged.html",
        "/timed": "/timed.html",
      },
      isr: { "/blog/fresh": "/blog/fresh.html" },
    },
    // The ISR maps exactly as Go emits them (tags: tag -> paths, intervals:
    // path -> seconds): "/tagged" carries the posts tag, "/timed" revalidates.
    isr: goldenManifest().isr,
  };
  const { hits, createServer } = fakeServer();
  /** @param {Request} request */
  const dispatch = (request) => dispatchNextServer(request, env, workerCtx(), { manifest, createServer, ssgFastPath: true });

  const ssgRes = await dispatch(new Request("https://app.example.com/docs/advanced/nextcompile"));
  assert.equal(await ssgRes.text(), "<h1>Pre-rendered SSG Doc</h1>");
  assert.deepEqual(hits, []);

  const rscRes = await dispatch(new Request("https://app.example.com/docs/advanced/nextcompile", { headers: { rsc: "1" } }));
  assert.equal(await rscRes.text(), "server:/docs/advanced/nextcompile");

  // ?_rsc= alone is Next's cache-busting key, not an RSC request (Next decides
  // by the RSC header): a kept link is a document request and gets the HTML.
  const keptLink = await dispatch(new Request("https://app.example.com/docs/advanced/nextcompile?_rsc=x"));
  assert.equal(await keptLink.text(), "<h1>Pre-rendered SSG Doc</h1>");

  const isrRes = await dispatch(new Request("https://app.example.com/blog/fresh"));
  assert.equal(await isrRes.text(), "server:/blog/fresh");

  const taggedRes = await dispatch(new Request("https://app.example.com/tagged"));
  assert.equal(await taggedRes.text(), "server:/tagged");

  const timedRes = await dispatch(new Request("https://app.example.com/timed"));
  assert.equal(await timedRes.text(), "server:/timed");

  const postRes = await dispatch(new Request("https://app.example.com/docs/advanced/nextcompile", { method: "POST" }));
  assert.equal(await postRes.text(), "server:/docs/advanced/nextcompile");
  assert.equal(hits.length, 5);
});

void test("the guard is handed the manifest basePath with the protection config", async () => {
  /** @type {unknown[]} */
  const seen = [];
  /** @type {GuardFn} */
  const guard = (_request, _env, _ctx, protection) => {
    seen.push(protection);
    return Promise.resolve(null);
  };
  const { createServer } = fakeServer();
  const protection = { publicPaths: ["/login"] };
  await dispatchNextServer(new Request("https://app.example.com/docs/x"), {}, workerCtx(), {
    manifest: { basePath: "/docs" },
    guard,
    protection,
    createServer,
  });
  await dispatchNextServer(new Request("https://app.example.com/x"), {}, workerCtx(), { manifest: {}, guard, protection, createServer });
  assert.deepEqual(seen, [{ publicPaths: ["/login"], basePath: "/docs" }, protection]);
  assert.equal(seen[1], protection);
});

void test("the SSG fast path is off unless the build allows it, and always off with middleware or proxy (bug: skipped them)", async () => {
  const env = { ASSETS: fakeAssets({ "_nextdeploy/releases/v1/dashboard.html": "<h1>Static dashboard</h1>" }) };
  const base = { assetVersion: "v1", routes: { ssg: { "/dashboard": "/dashboard.html" }, isr: {} }, isr: {} };
  /** @type {[string, Record<string, unknown>, boolean | undefined][]} */
  const throughNext = [
    // No flag from the build: next.config headers/redirects/rewrites may apply.
    ["no build flag", base, undefined],
    ["build says no", base, false],
    ["middleware.ts", { ...base, middleware: { path: "middleware.ts" } }, true],
    ["proxy.ts", { ...base, proxy: { path: "proxy.ts" } }, true],
    ["features.middleware", { ...base, features: { middleware: true } }, true],
    ["features.proxy", { ...base, features: { proxy: true } }, true],
  ];
  for (const [name, manifest, ssgFastPath] of throughNext) {
    resetNextServerHandlerForTests();
    const { hits, createServer } = fakeServer();
    const res = await dispatchNextServer(new Request("https://app.example.com/dashboard"), env, workerCtx(), {
      manifest,
      createServer,
      ...(ssgFastPath === undefined ? {} : { ssgFastPath }),
    });
    assert.equal(await res.text(), "server:/dashboard", name);
    assert.deepEqual(hits, ["/dashboard"], name);
  }

  resetNextServerHandlerForTests();
  const { hits, createServer } = fakeServer();
  const fast = await dispatchNextServer(new Request("https://app.example.com/dashboard"), env, workerCtx(), {
    manifest: base,
    createServer,
    ssgFastPath: true,
  });
  assert.equal(await fast.text(), "<h1>Static dashboard</h1>");
  assert.deepEqual(hits, []);
});

void test("the SSG fast path leaves draft mode, slash variants, paths outside basePath and excluded routes to Next", async () => {
  const env = {
    ASSETS: fakeAssets({
      "_nextdeploy/releases/v1/dashboard.html": "<h1>Static dashboard</h1>",
      "_nextdeploy/releases/v1/shell.html": "<h1>PPR shell</h1>",
      "_nextdeploy/releases/v1/_not-found.html": "<h1>Not found</h1>",
    }),
  };
  const routes = {
    ssg: { "/dashboard": "/dashboard.html", "/shell": "/shell.html", "/_not-found": "/_not-found.html" },
    isr: {},
  };
  /** @type {[string, string, Record<string, unknown>, Record<string, string>?][]} */
  const throughNext = [
    // Draft mode renders the draft, never the published HTML.
    ["draft mode cookie", "https://app.example.com/dashboard", { assetVersion: "v1", routes, isr: {} }, { cookie: "a=1; __prerender_bypass=abc" }],
    // Next 308s "/dashboard/" to "/dashboard"; a 200 here duplicates the page.
    ["trailing slash", "https://app.example.com/dashboard/", { assetVersion: "v1", routes, isr: {} }],
    // Outside the basePath Next answers 404, never the page.
    ["outside basePath", "https://app.example.com/dashboard", { assetVersion: "v1", basePath: "/docs", routes, isr: {} }],
    ["basePath with slash", "https://app.example.com/docs/dashboard/", { assetVersion: "v1", basePath: "/docs", routes, isr: {} }],
    // PPR shell and error page: their HTML is not the whole 200 answer.
    ["PPR shell", "https://app.example.com/shell", { assetVersion: "v1", routes, isr: {} }],
    ["error page", "https://app.example.com/_not-found", { assetVersion: "v1", routes, isr: {} }],
  ];
  for (const [name, href, manifest, headers] of throughNext) {
    resetNextServerHandlerForTests();
    const { hits, createServer } = fakeServer();
    const res = await dispatchNextServer(new Request(href, { headers: headers ?? {} }), env, workerCtx(), {
      manifest,
      createServer,
      ssgFastPath: true,
      ssgFastPathExclude: ["/_not-found", "/shell"],
    });
    await res.text();
    assert.equal(hits.length, 1, name);
  }

  resetNextServerHandlerForTests();
  const { hits, createServer } = fakeServer();
  const inside = await dispatchNextServer(new Request("https://app.example.com/docs/dashboard"), env, workerCtx(), {
    manifest: { assetVersion: "v1", basePath: "/docs", routes, isr: {} },
    createServer,
    ssgFastPath: true,
    ssgFastPathExclude: ["/shell"],
  });
  assert.equal(await inside.text(), "<h1>Static dashboard</h1>");
  assert.deepEqual(hits, []);
});

void test("a static page revalidated on demand goes through Next afterwards (bug: build-time HTML forever)", async () => {
  const env = { ASSETS: fakeAssets({ "_nextdeploy/releases/v1/index.html": "<h1>Build-time home</h1>" }) };
  const manifest = { assetVersion: "v1", routes: { ssg: { "/": "/index.html" }, isr: {} }, isr: {} };
  const { hits, createServer } = fakeServer();
  /** @param {Request} request */
  const dispatch = (request) => dispatchNextServer(request, env, workerCtx(), { manifest, createServer, ssgFastPath: true });

  assert.equal(await (await dispatch(new Request("https://app.example.com/"))).text(), "<h1>Build-time home</h1>");
  // What a server action's revalidatePath("/") hands the CacheHandler.
  await new CloudflareCacheHandler().revalidateTag(["_N_T_/", "_N_T_/index"]);
  assert.equal(await (await dispatch(new Request("https://app.example.com/"))).text(), "server:/");
  assert.deepEqual(hits, ["/"]);
});

void test("Pages res.revalidate works without router-server and turns the fast path off (bug: threw, and only an overwrite counted)", async () => {
  /** @type {Map<string, string>} */
  const kvStore = new Map();
  const kv = {
    /** @param {string} k */
    get: (k) => Promise.resolve(kvStore.get(k) ?? null),
    /**
     * @param {string} k
     * @param {string} v
     */
    put: (k, v) => {
      kvStore.set(k, v);
      return Promise.resolve();
    },
  };
  const env = { ASSETS: fakeAssets({ "_nextdeploy/releases/v1/about.html": "<h1>Build-time about</h1>" }), NEXTCOMPILE_CACHE: kv };
  const manifest = { assetVersion: "v1", basePath: "/app", routes: { ssg: { "/about": "/about.html" }, isr: {} }, isr: {} };
  /** @type {unknown[]} */
  const revalidated = [];
  // What NextNodeServer creates on its first request (next-server.js
  // handleRequest), then what a Pages API route reads as internalRevalidate.
  const routerMethods = Symbol.for("@next/router-server-methods");
  /** @type {NodeRequestHandler} */
  const handler = async (req, res) => {
    /** @type {unknown} */
    const table = Reflect.get(globalThis, routerMethods);
    assert.ok(isRecord(table));
    table[""] ??= { render404: () => undefined };
    const record = table[""];
    assert.ok(isRecord(record));
    if (req.url === "/app/api/revalidate") {
      const internalRevalidate = record["revalidate"];
      assert.equal(typeof internalRevalidate, "function");
      await /** @type {(a: unknown) => Promise<unknown>} */ (internalRevalidate)({ urlPath: "/app/about?x=1", headers: {}, opts: {} });
    }
    res.statusCode = 200;
    res.end(`server:${req.url}`);
  };
  /** @type {CreateServer} */
  const createServer = () =>
    Promise.resolve({
      getRequestHandler: () => handler,
      /** @param {unknown} args */
      revalidate: (args) => {
        revalidated.push(args);
        return Promise.resolve();
      },
    });
  /** @param {Request} request */
  const dispatch = (request) => dispatchNextServer(request, env, workerCtx(), { manifest, createServer, ssgFastPath: true });

  assert.equal(await (await dispatch(new Request("https://app.example.com/app/about"))).text(), "<h1>Build-time about</h1>");
  assert.equal(await (await dispatch(new Request("https://app.example.com/app/api/revalidate"))).text(), "server:/app/api/revalidate");
  // Next's own revalidate ran, and the page is marked for this deploy.
  assert.deepEqual(revalidated, [{ urlPath: "/app/about?x=1", headers: {}, opts: {} }]);
  assert.ok(kvStore.has("rv:v1:/about"));
  assert.equal(await (await dispatch(new Request("https://app.example.com/app/about"))).text(), "server:/app/about");
  // Another isolate (no local memory) reads the marker from KV.
  resetLocalCacheForTests();
  assert.equal(await (await dispatch(new Request("https://app.example.com/app/about"))).text(), "server:/app/about");
});

void test("the revalidate hook wraps Next's own revalidate once, skips non-records, and needs a booted server", async () => {
  const routerMethods = Symbol.for("@next/router-server-methods");
  /** @type {unknown[]} */
  const calls = [];
  // A table Next (or router-server) filled before the driver installed.
  const own = {
    /**
     * @this {unknown}
     * @param {unknown} args
     */
    revalidate(args) {
      calls.push([this === own, args]);
      return Promise.resolve("own");
    },
  };
  Reflect.set(globalThis, routerMethods, { app: own, broken: null });
  installNextServerGlobals({ vfs: { files: {}, dirs: {} }, assetVersion: "v1" });
  // Installing again does not wrap twice.
  installNextServerGlobals({ vfs: { files: {}, dirs: {} }, assetVersion: "v1" });
  /** @type {unknown} */
  const table = Reflect.get(globalThis, routerMethods);
  assert.ok(isRecord(table));
  /** @returns {(a: unknown) => Promise<unknown>} */
  const ownRevalidate = () => /** @type {(a: unknown) => Promise<unknown>} */ (Reflect.get(own, "revalidate"));
  const hooked = ownRevalidate();
  table["app"] = own;
  assert.equal(ownRevalidate(), hooked);
  // Next's own revalidate still runs, on its record; an args without a
  // urlPath marks nothing.
  assert.equal(await hooked({ opts: {} }), "own");
  assert.equal(await hooked("/not-args"), "own");
  assert.deepEqual(calls, [
    [true, { opts: {} }],
    [true, "/not-args"],
  ]);
  table["count"] = 3;
  assert.equal(table["count"], 3);

  // A record without one gets NextNodeServer's, which needs the server.
  /** @type {Record<string, unknown>} */
  const bare = {};
  table["bare"] = bare;
  const revalidate = bare["revalidate"];
  assert.equal(typeof revalidate, "function");
  await assert.rejects(
    async () => {
      await /** @type {(a: unknown) => Promise<unknown>} */ (revalidate)({ urlPath: "/x" });
    },
    { message: /before the Next server booted/ },
  );
  Reflect.deleteProperty(globalThis, routerMethods);
  installNextServerGlobals({ vfs: { files: {}, dirs: {} }, assetVersion: "v1" });
});

void test("a revalidation over HTTP (x-prerender-revalidate) marks the page only with Next's own secret", async () => {
  /** @type {Map<string, string>} */
  const kvStore = new Map();
  const kv = {
    /** @param {string} k */
    get: (k) => Promise.resolve(kvStore.get(k) ?? null),
    /**
     * @param {string} k
     * @param {string} v
     */
    put: (k, v) => {
      kvStore.set(k, v);
      return Promise.resolve();
    },
  };
  const env = { ASSETS: fakeAssets({ "_nextdeploy/releases/v1/about.html": "<h1>Build-time about</h1>" }), NEXTCOMPILE_CACHE: kv };
  const manifest = { assetVersion: "v1", previewModeId: "secret", routes: { ssg: { "/about": "/about.html" }, isr: {} }, isr: {} };
  const { createServer } = fakeServer();
  /** @param {Request} request */
  const dispatch = (request) => dispatchNextServer(request, env, workerCtx(), { manifest, createServer, ssgFastPath: true });

  await dispatch(new Request("https://app.example.com/about", { method: "HEAD", headers: { "x-prerender-revalidate": "guess" } }));
  assert.equal(kvStore.size, 0);
  assert.equal(await (await dispatch(new Request("https://app.example.com/about"))).text(), "<h1>Build-time about</h1>");
  await dispatch(new Request("https://app.example.com/about", { method: "HEAD", headers: { "x-prerender-revalidate": "secret" } }));
  assert.ok(kvStore.has("rv:v1:/about"));
  assert.equal(await (await dispatch(new Request("https://app.example.com/about"))).text(), "server:/about");
});

void test("the fast path ignores tag revalidations older than the prerender (shared tag markers)", async () => {
  /** @type {Map<string, string>} */
  const kvStore = new Map([["tag:_N_T_/about", String(Date.parse("2026-01-01T00:05:00Z"))]]);
  const kv = {
    /** @param {string} k */
    get: (k) => Promise.resolve(kvStore.get(k) ?? null),
    put: () => Promise.resolve(),
  };
  const env = { ASSETS: fakeAssets({ "_nextdeploy/releases/v1/about.html": "<h1>Build-time about</h1>" }), NEXTCOMPILE_CACHE: kv };
  const { createServer } = fakeServer();
  /**
   * @param {Record<string, string>} times  manifest generatedAt / prerenderedAt
   * @returns {Promise<string>}
   */
  const body = async (times) => {
    resetLocalCacheForTests();
    const manifest = {
      assetVersion: "v1",
      ...times,
      routes: { ssg: { "/about": "/about.html" }, isr: {} },
      isr: {},
    };
    const res = await dispatchNextServer(new Request("https://app.example.com/about"), env, workerCtx(), { manifest, createServer, ssgFastPath: true });
    return await res.text();
  };
  // Rendered after the revalidation: its HTML has it.
  assert.equal(await body({ prerenderedAt: "2026-01-01T00:10:00Z" }), "<h1>Build-time about</h1>");
  // Rendered before it, or render time unknown: Next answers.
  assert.equal(await body({ prerenderedAt: "2026-01-01T00:00:00Z" }), "server:/about");
  assert.equal(await body({}), "server:/about");
  // The compile time is not the render time (bug: a tag revalidated on the
  // old deploy while the new one was building was taken as already in the
  // new HTML, and the stale prerender was served).
  assert.equal(await body({ generatedAt: "2026-01-01T00:10:00Z", prerenderedAt: "2026-01-01T00:00:00Z" }), "server:/about");
  assert.equal(await body({ generatedAt: "2026-01-01T00:10:00Z" }), "server:/about");
});

void test("Next's request context hands after()/revalidation work to this request's waitUntil (bug: never wired)", async () => {
  const REQUEST_CONTEXT = Symbol.for("@next/request-context");
  installNextServerGlobals({});
  const ctx = workerCtx();
  const background = Promise.resolve("after() ran");
  /** @type {unknown} */
  let seen;
  const { createServer } = fakeServer((_req, res) => {
    /** @type {unknown} */
    const holder = Reflect.get(globalThis, REQUEST_CONTEXT);
    assert.ok(typeof holder === "object" && holder !== null);
    /** @type {unknown} */
    const got = callMember(holder, "get");
    assert.ok(typeof got === "object" && got !== null);
    seen = got;
    callMember(got, "waitUntil", background);
    res.end("ok");
  });
  const res = await dispatchNextServer(new Request("https://app.example.com/"), {}, ctx, { manifest: {}, createServer });
  assert.equal(await res.text(), "ok");
  assert.ok(seen);
  assert.ok(ctx.pending.includes(background));
  // Outside a request there is no context, so Next falls back to its own awaiter.
  assert.equal(callMember(Reflect.get(globalThis, REQUEST_CONTEXT), "get"), undefined);
});

void test("the guard runs first and can block, but internal triggers skip it", async () => {
  /** @type {string[]} */
  const guarded = [];
  /** @type {GuardFn} */
  const guard = (request) => {
    guarded.push(new URL(request.url).pathname);
    return Promise.resolve(new Response("blocked", { status: 403 }));
  };
  const { hits, createServer } = fakeServer();
  const opts = { manifest: {}, guard, protection: { publicPaths: ["/login"] }, createServer };

  const blocked = await dispatchNextServer(new Request("https://app.example.com/x"), {}, workerCtx(), opts);
  assert.equal(blocked.status, 403);
  assert.deepEqual(hits, []);

  const internal = await dispatchNextServer(new Request("https://app.example.com/api/cron"), {}, workerCtx(), {
    ...opts,
    internalTrigger: true,
  });
  assert.equal(internal.status, 200);
  assert.deepEqual(guarded, ["/x"]);

  const noProtection = await dispatchNextServer(new Request("https://app.example.com/y"), {}, workerCtx(), {
    ...opts,
    protection: undefined,
  });
  assert.equal(noProtection.status, 200);
});

// Next's router applies next.config headers() to every request it routes,
// static files and errors included. /_next/static from R2, /_next/image and
// the guard's answers never reach it, so they lacked them (a CSP, say).
void test("responses answered before Next carry next.config headers() (bug: no CSP on static, image and guard answers)", async () => {
  const csp = "frame-src 'self' https://www.youtube.com;";
  installNextServerGlobals({
    vfs: {
      files: {
        ".next/routes-manifest.json": JSON.stringify({
          version: 3,
          basePath: "",
          caseSensitive: false,
          headers: [
            {
              source: "/:path*",
              headers: [{ key: "Content-Security-Policy", value: csp }],
              regex: "^(?:/((?:[^/]+?)(?:/(?:[^/]+?))*))?(?:/)?$",
            },
            {
              source: "/_next/static/:file*",
              headers: [{ key: "X-Static", value: "yes" }],
              regex: "^/_next/static(?:/((?:[^/]+?)(?:/(?:[^/]+?))*))?(?:/)?$",
            },
          ],
        }),
      },
      dirs: {},
    },
    assetVersion: "v1",
  });
  const env = { ASSETS: fakeAssets({ "_next/static/chunks/app.js": "console.log('static')" }) };
  const { createServer } = fakeServer();
  /** @type {GuardFn} */
  const guard = (request) =>
    Promise.resolve(new URL(request.url).pathname === "/admin" ? new Response(null, { status: 302, headers: { location: "/login" } }) : null);
  const opts = { manifest: { assetVersion: "v1" }, guard, protection: { publicPaths: ["/login"] }, createServer };

  const staticRes = await dispatchNextServer(new Request("https://app.example.com/_next/static/chunks/app.js"), env, workerCtx(), opts);
  assert.equal(staticRes.status, 200);
  assert.equal(staticRes.headers.get("content-security-policy"), csp);
  assert.equal(staticRes.headers.get("x-static"), "yes");
  assert.equal(await staticRes.text(), "console.log('static')");

  const imageError = await dispatchNextServer(new Request("https://app.example.com/_next/image?w=64&q=75"), env, workerCtx(), opts);
  assert.equal(imageError.status, 400);
  assert.equal(imageError.headers.get("content-security-policy"), csp);
  assert.equal(imageError.headers.get("x-static"), null);

  const guarded = await dispatchNextServer(new Request("https://app.example.com/admin"), env, workerCtx(), opts);
  assert.equal(guarded.status, 302);
  assert.equal(guarded.headers.get("location"), "/login");
  assert.equal(guarded.headers.get("content-security-policy"), csp);
});

void test("basePath is stripped before routing static assets", async () => {
  const env = { ASSETS: fakeAssets({ "_next/static/a.js": "a" }) };
  const { hits, createServer } = fakeServer();
  const res = await dispatchNextServer(new Request("https://app.example.com/base/_next/static/a.js"), env, workerCtx(), {
    manifest: { basePath: "/base" },
    createServer,
  });
  assert.equal(await res.text(), "a");
  assert.deepEqual(hits, []);
});

void test("a failed server boot returns a 500 and is retried on the next request", async () => {
  const restore = quietConsoleError();
  try {
    let attempts = 0;
    /** @type {CreateServer} */
    const createServer = () => {
      attempts++;
      if (attempts === 1) return Promise.reject(new Error("boot failed"));
      return Promise.resolve({
        prepare: () => Promise.resolve(),
        getRequestHandler: () => (_req, res) => {
          res.end("up");
        },
      });
    };
    const first = await dispatchNextServer(new Request("https://app.example.com/"), {}, workerCtx(), {
      manifest: {},
      createServer,
    });
    assert.equal(first.status, 500);
    const second = await dispatchNextServer(new Request("https://app.example.com/"), {}, workerCtx(), {
      manifest: {},
      createServer,
    });
    assert.equal(await second.text(), "up");
    const third = await dispatchNextServer(new Request("https://app.example.com/"), {}, workerCtx(), {
      manifest: {},
      createServer,
    });
    assert.equal(await third.text(), "up");
    assert.equal(attempts, 2);
  } finally {
    restore();
  }
});

void test("string env vars reach process.env and the request's globals are set", async () => {
  const ctx = workerCtx();
  const env = { API_URL: "https://api.example.com", BINDING: { not: "a string" } };
  const { createServer } = fakeServer((_req, res) => {
    const apiUrl = processEnvVar("API_URL");
    res.end(typeof apiUrl === "string" ? apiUrl : "missing");
  });
  const res = await dispatchNextServer(new Request("https://app.example.com/"), env, ctx, {
    manifest: { assetVersion: "v9" },
    createServer,
  });
  assert.equal(await res.text(), "https://api.example.com");
  assert.equal(processEnvVar("NODE_ENV"), "production");
  assert.equal(processEnvVar("BINDING"), undefined);
  assert.equal(g.__nextdeployEnv, env);
  // The ctx is per request (AsyncLocalStorage), never a global another
  // request could pick up.
  assert.equal(g.__nextdeployWorkerCtx, undefined);
  assert.equal(g.__nextdeployAssetVersion, "v9");
  await Promise.all(ctx.pending);
});

void test("Symbol.for('__cloudflare-context__') holds this request's env, ctx and cf only during the request", async () => {
  const dbBinding = { prepare: () => "d1" };
  const env = { DB: dbBinding };
  const ctx = workerCtx();
  const cf = { country: "US" };
  const req = new Request("https://hersi.dev/api/blog/comments");
  Object.defineProperty(req, "cf", { value: cf });

  /** @type {unknown} */
  let seenInside;
  const { createServer } = fakeServer((_req, res) => {
    seenInside = Reflect.get(globalThis, CF_CONTEXT);
    res.end("ok");
  });
  const res = await dispatchNextServer(req, env, ctx, { manifest: { routes: { ssg: {}, isr: {} }, isr: {} }, createServer });
  assert.equal(await res.text(), "ok");
  assert.ok(typeof seenInside === "object" && seenInside !== null);
  assert.equal(Reflect.get(seenInside, "env"), env);
  assert.equal(Reflect.get(seenInside, "ctx"), ctx);
  assert.equal(Reflect.get(seenInside, "cf"), cf);
  assert.equal(Reflect.get(globalThis, CF_CONTEXT), undefined);
});

void test("ensureProcessCompat polyfills a minimal workerd process and replaces throwing unenv stubs", () => {
  /** @type {Record<string, unknown>} */
  const workerdLike = {
    env: {},
    cwd() {
      throw new Error("[unenv] process.cwd is not implemented yet!");
    },
    uptime() {
      throw new Error("[unenv] process.uptime is not implemented yet!");
    },
  };
  const p = ensureProcessCompat(workerdLike);
  assert.equal(p, workerdLike);
  /**
   * @param {string} name
   * @param {...unknown} args
   */
  const call = (name, ...args) => {
    const fn = p[name];
    assert.equal(typeof fn, "function", name);
    return Reflect.apply(/** @type {(...a: unknown[]) => unknown} */ (fn), p, args);
  };
  assert.deepEqual(call("listeners", "unhandledRejection"), []);
  assert.equal(call("on", "exit", () => undefined), p);
  assert.equal(call("emit", "x"), false);
  assert.equal(call("cwd"), "/");
  assert.equal(call("uptime"), 0);
  const first = call("hrtime");
  assert.ok(Array.isArray(first) && first.length === 2);
  const diff = call("hrtime", first);
  assert.ok(Array.isArray(diff));
  /** @type {unknown} */
  const dSec = Reflect.get(diff, 0);
  /** @type {unknown} */
  const dNs = Reflect.get(diff, 1);
  assert.ok(typeof dSec === "number" && dSec >= 0);
  assert.ok(typeof dNs === "number" && dNs >= 0 && dNs < 1e9);
  assert.equal(typeof callMember(p["hrtime"], "bigint"), "bigint");
  assert.deepEqual(p["argv"], ["node"]);
  assert.deepEqual(p["versions"], { node: "22.0.0" });
  assert.equal(p["version"], "v22.0.0");
  assert.equal(p["platform"], "linux");
  assert.equal(Reflect.get(/** @type {object} */ (p["stdout"]), "isTTY"), false);
});

void test("ensureProcessCompat keeps working methods and adds hrtime.bigint to an existing hrtime", () => {
  const hrtime = () => [1, 2];
  /** @type {Record<string, unknown>} */
  const proc = { env: { A: "1" }, cwd: () => "/srv", uptime: () => 5, hrtime, platform: "darwin" };
  ensureProcessCompat(proc);
  assert.deepEqual(proc["env"], { A: "1" });
  assert.equal(Reflect.apply(/** @type {() => unknown} */ (proc["cwd"]), proc, []), "/srv");
  assert.equal(proc["hrtime"], hrtime);
  assert.equal(typeof Reflect.get(hrtime, "bigint"), "function");
  assert.equal(proc["platform"], "darwin");
});

void test("ensureProcessCompat creates a process object when there is none", () => {
  /** @type {unknown} */
  const original = Reflect.get(globalThis, "process");
  try {
    const p = ensureProcessCompat(null);
    assert.equal(Reflect.get(globalThis, "process"), p);
    assert.equal(typeof p["cwd"], "function");
  } finally {
    Reflect.set(globalThis, "process", original);
  }
});

// Next serves public/ at the root only. The driver used to also serve
// "/public/<x>" from the R2 object of "/<x>", a second path to the same file
// that the edge guard judged on its own: "/public/admin/report.pdf" got past
// an "/admin/*" auth rule, and "/public/api/x" past an "/api/*" rate limit.
void test("a protected public file is not reachable under a /public/ prefix (bug: auth and rate-limit bypass)", async () => {
  resetRateLimitState();
  const env = { ASSETS: fakeAssets({ "admin/report.pdf": "SECRET", "api/data.json": "LIMITED" }) };
  /** @type {import("../guard.mjs").ProtectionConfig} */
  const protection = {
    version: 1,
    publicPaths: [],
    rateLimit: { binding: "LIMITER", requestsPerMinute: 1, paths: ["/api/*"] },
    auth: { secretEnv: "AUTH_SECRET_PUBLIC_ALIAS", cookieName: "session", loginPath: "/login", protectedPaths: ["/admin/*"] },
  };
  /** @type {GuardFn} */
  const guard = (request, e, ctx, cfg) =>
    runGuard(request, e, ctx, /** @type {import("../guard.mjs").ProtectionConfig} */ (cfg));
  const { createServer } = fakeServer((req, res) => {
    res.statusCode = 404;
    res.end(`next 404:${req.url}`);
  });
  /** @param {string} path */
  const get = (path) =>
    dispatchNextServer(new Request("https://app.example.com" + path), env, workerCtx(), {
      manifest: {},
      guard,
      protection,
      createServer,
    });

  // The real route is guarded.
  assert.equal((await get("/admin/report.pdf")).status, 401);
  for (const path of ["/public/admin/report.pdf", "/public/%61dmin/report.pdf", "/public/api/data.json"]) {
    const res = await get(path);
    const body = await res.text();
    assert.notEqual(body, "SECRET", path);
    assert.notEqual(body, "LIMITED", path);
    assert.equal(res.status, 404, path);
  }
});

void test("i18n: the guard judges a locale-prefixed path as the page Next renders (bug: /fr/admin and its data route skipped an /admin rule)", async () => {
  resetRateLimitState();
  const { hits, createServer } = fakeServer();
  const opts = {
    manifest: { i18n: { locales: ["en", "fr"], defaultLocale: "en" } },
    guard: runGuard,
    protection: {
      publicPaths: ["/_next/*", "/login"],
      auth: { secretEnv: "AUTH_SECRET", cookieName: "session", loginPath: "/login", protectedPaths: ["/admin", "/admin/*"] },
    },
    createServer,
  };
  for (const path of ["/admin", "/fr/admin", "/en/admin/settings", "/_next/data/BID/fr/admin.json"]) {
    const res = await dispatchNextServer(new Request(`https://app.example.com${path}`), { AUTH_SECRET: "s" }, workerCtx(), opts);
    assert.equal(res.status, 401, path);
  }
  assert.deepEqual(hits, []);
  const open = await dispatchNextServer(new Request("https://app.example.com/fr/blog"), { AUTH_SECRET: "s" }, workerCtx(), opts);
  assert.equal(open.status, 200);
});

/** A createServer whose Next answers 404 for everything, like a public/ file it cannot see. */
function notFoundServer() {
  return fakeServer((_req, res) => {
    res.statusCode = 404;
    res.end("not found");
  });
}

void test("an auto-static page's HTML is never served at /<page>.html past the guard (bug: /admin.html leaked the admin page)", async () => {
  resetRateLimitState();
  const env = {
    AUTH_SECRET: "s",
    ASSETS: fakeAssets({
      "_nextdeploy/releases/v1/admin.html": "<p>SECRET-ADMIN-STATIC</p>",
      "_nextdeploy/releases/v1/isr-tag-map.json": '{"tags":{"admin-reports":["/admin/reports"]}}',
      "_nextdeploy/releases/v1/robots.txt": "User-agent: *",
    }),
  };
  const { createServer } = notFoundServer();
  const opts = {
    manifest: { assetVersion: "v1", routes: { static: ["/", "/admin"], ssg: {}, isr: {} }, publicFiles: ["robots.txt"] },
    guard: runGuard,
    protection: {
      publicPaths: ["/_next/*"],
      auth: { secretEnv: "AUTH_SECRET", cookieName: "session", loginPath: "/login", protectedPaths: ["/admin", "/admin/*"] },
    },
    createServer,
  };
  for (const path of ["/admin.html", "/isr-tag-map.json"]) {
    const res = await dispatchNextServer(new Request(`https://app.example.com${path}`), env, workerCtx(), opts);
    assert.equal(res.status, 404, path);
    assert.equal(await res.text(), "not found", path);
  }
});

void test("the manifest's cacheVersion scopes page markers and the cache, so a server-only deploy is not served the old code's state", async () => {
  /** @type {Map<string, string>} */
  const kvStore = new Map();
  const kv = {
    /** @param {string} k */
    get: (k) => Promise.resolve(kvStore.get(k) ?? null),
    /**
     * @param {string} k
     * @param {string} v
     */
    put: (k, v) => {
      kvStore.set(k, v);
      return Promise.resolve();
    },
  };
  const env = { ASSETS: fakeAssets({ "_nextdeploy/releases/v1/about.html": "<h1>Build-time about</h1>" }), NEXTCOMPILE_CACHE: kv };
  const routes = { ssg: { "/about": "/about.html" }, isr: {} };
  const { createServer } = fakeServer();
  /**
   * @param {string} cacheVersion
   * @param {Request} request
   */
  const dispatch = (cacheVersion, request) =>
    dispatchNextServer(request, env, workerCtx(), {
      manifest: { assetVersion: "v1", cacheVersion, previewModeId: "secret", routes, isr: {} },
      createServer,
      ssgFastPath: true,
    });

  // A GET revalidation with Next's secret is Next's to answer, never the
  // fast path's build-time HTML (bug: served the stale R2 page, no marker).
  const reval = await dispatch("v1/build-a", new Request("https://app.example.com/about", { headers: { "x-prerender-revalidate": "secret" } }));
  assert.equal(await reval.text(), "server:/about");
  assert.deepEqual([...kvStore.keys()], ["rv:v1/build-a:/about"]);
  assert.equal(new CloudflareCacheHandler().cacheVersion, "v1/build-a");
  resetLocalCacheForTests();
  // The next build (same assets, new server code): its own prerender again.
  const fresh = await dispatch("v1/build-b", new Request("https://app.example.com/about"));
  assert.equal(await fresh.text(), "<h1>Build-time about</h1>");
  assert.equal(new CloudflareCacheHandler().cacheVersion, "v1/build-b");
});

/**
 * workerd's Request before compatibility date 2026-02-19
 * (fetch_iterable_type_support): a body that is not a BodyInit becomes a
 * string. Node's own Request takes any async iterable, so a test on it alone
 * passes with or without the fix.
 */
class WorkerdRequest extends Request {
  /**
   * @param {RequestInfo | URL} input
   * @param {RequestInit} [init]
   */
  constructor(input, init) {
    const body = /** @type {unknown} */ (init?.body);
    const isBodyInit = body == null || typeof body === "string" || body instanceof ReadableStream || body instanceof ArrayBuffer || ArrayBuffer.isView(body);
    // workerd stringifies the object as JS does: "[object Object]".
    super(input, isBodyInit ? init : { ...init, body: Object.prototype.toString.call(body) });
  }
}

/**
 * A server whose handler does what Next does for a route handler: record
 * initURL from the hostname and port it was started with (localhost:443),
 * build the route's Request as NextRequestAdapter.fromNodeNextRequest does
 * (body: the Node request stream) and answer with what the route sees.
 *
 * @type {CreateServer}
 */
function routeHandlerServer() {
  return Promise.resolve({
    getRequestHandler: () => async (req, res) => {
      const key = Symbol.for("NextInternalRequestMeta");
      /** @type {unknown} */
      const stored = Reflect.get(req, key);
      const meta = /** @type {Record<string, unknown>} */ (stored ?? {});
      meta["initURL"] = `https://localhost:443${req.url}`;
      Reflect.set(req, key, meta);
      class NextRequest extends Request {}
      const hasBody = req.method !== "GET" && req.method !== "HEAD";
      // duplex is in Node's RequestInit, not workers-types'.
      const init = /** @type {RequestInit} */ ({
        method: req.method,
        duplex: "half",
        ...(hasBody ? { body: /** @type {BodyInit} */ (/** @type {unknown} */ (req)) } : {}),
      });
      const request = new NextRequest(new URL(req.url, String(meta["initURL"])), init);
      const bytes = new Uint8Array(await request.arrayBuffer());
      res.setHeader("x-request-url", request.url);
      res.end(bytes);
    },
  });
}

void test("dispatchNextServer: a route handler reads the exact body on workerd's Request (#180)", async (t) => {
  const nodeRequest = globalThis.Request;
  t.after(() => {
    globalThis.Request = nodeRequest;
  });
  globalThis.Request = /** @type {typeof Request} */ (/** @type {unknown} */ (WorkerdRequest));
  installNextServerGlobals({ vfs: { files: {}, dirs: {} }, assetVersion: "v1" });
  const call = (/** @type {Request} */ request, /** @type {Partial<DispatchOptions>} */ extra = {}) =>
    dispatchNextServer(request, {}, workerCtx(), { manifest: {}, createServer: routeHandlerServer, ...extra });

  const json = JSON.stringify({ event: "payment.succeeded", amount: 4200, note: "ünïcödé" });
  const posted = await call(new nodeRequest("https://shop.example.com/api/echo", { method: "POST", body: json }));
  assert.equal(await posted.text(), json);

  const bytes = new Uint8Array(200 * 1024);
  for (let i = 0; i < bytes.length; i++) bytes[i] = (i * 7 + 3) % 256;
  const put = await call(new nodeRequest("https://shop.example.com/api/echo", { method: "PUT", body: bytes }));
  assert.deepEqual(new Uint8Array(await put.arrayBuffer()), bytes);

  const got = await call(new nodeRequest("https://shop.example.com/api/echo"));
  assert.equal((await got.arrayBuffer()).byteLength, 0);

  // The Worker entry's scheduled() trigger: a JSON POST to /api/cron.
  resetNextServerHandlerForTests();
  const cron = JSON.stringify({ cron: "*/5 * * * *", scheduledTime: 1765700000000 });
  const scheduled = await call(
    new nodeRequest("http://localhost/api/cron", { method: "POST", headers: { "content-type": "application/json" }, body: cron }),
    { internalTrigger: true },
  );
  assert.equal(await scheduled.text(), cron);
  assert.equal(scheduled.headers.get("x-request-url"), "http://localhost/api/cron");
});

void test("dispatchNextServer: a route handler's request.url is the URL the client asked for (#164)", async () => {
  const call = (/** @type {string} */ url, /** @type {Partial<DispatchOptions>} */ extra = {}) =>
    dispatchNextServer(new Request(url), {}, workerCtx(), { manifest: {}, createServer: routeHandlerServer, ...extra });
  const res = await call("https://shop.example.com/api/routes/redirect?a=1&b=%20");
  assert.equal(res.headers.get("x-request-url"), "https://shop.example.com/api/routes/redirect?a=1&b=%20");
  // A client's X-Forwarded-Host does not move it.
  const forged = await dispatchNextServer(
    new Request("https://shop.example.com/api/x", { headers: { "x-forwarded-host": "evil.example" } }),
    {},
    workerCtx(),
    { manifest: {}, createServer: routeHandlerServer },
  );
  assert.equal(forged.headers.get("x-request-url"), "https://shop.example.com/api/x");
  // skipProxyUrlNormalize: Next's own origin, as next start gives.
  resetNextServerHandlerForTests();
  const local = await call("https://shop.example.com/api/x", { localRequestURL: true });
  assert.equal(local.headers.get("x-request-url"), "https://localhost/api/x");
});
