// @ts-check
// Behaviour tests for the nextserver Worker driver (dispatchNextServer and its
// globals). The VFS, HTTP bridge, cache handler and builtin registry have
// their own *.test.mjs files next to this one.
// Run with: node --test shared/nextcompile/runtime_src/nextserver/nextserver.test.mjs

import { test, beforeEach } from "node:test";
import assert from "node:assert/strict";

import { resetLocalCacheForTests, CloudflareCacheHandler } from "./cf_cache_handler.mjs";
import { loadBuiltinModule } from "./builtin_registry.mjs";
import {
  ensureProcessCompat,
  installNextServerGlobals,
  dispatchNextServer,
  resetNextServerHandlerForTests,
} from "./nextserver_driver.mjs";

/** @typedef {import("./http_bridge.mjs").NodeRequestHandler} NodeRequestHandler */
/** @typedef {import("./nextserver_driver.mjs").CreateServer} CreateServer */
/** @typedef {import("./nextserver_driver.mjs").GuardFn} GuardFn */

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

void test("static assets come straight from R2; dynamic routes go to NextNodeServer; root files fall back to R2 on 404", async () => {
  const env = {
    ASSETS: fakeAssets({
      "_next/static/chunks/app.js": "console.log('static')",
      "_nextdeploy/releases/v1/robots.txt": "User-agent: *",
    }),
  };
  const manifest = { assetVersion: "v1" };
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

  const robotsRes = await dispatchNextServer(new Request("https://app.example.com/robots.txt"), env, workerCtx(), {
    manifest,
    createServer,
  });
  assert.equal(robotsRes.status, 200);
  assert.equal(await robotsRes.text(), "User-agent: *");
});

void test("pure SSG is served from R2 while RSC Flight, ISR and tagged routes go through NextNodeServer", async () => {
  const env = {
    ASSETS: fakeAssets({
      "_nextdeploy/releases/v1/docs/advanced/nextcompile.html": "<h1>Pre-rendered SSG Doc</h1>",
      "_nextdeploy/releases/v1/blog/fresh.html": "<h1>Fresh ISR</h1>",
      "_nextdeploy/releases/v1/tagged.html": "<h1>Tagged</h1>",
    }),
  };
  const manifest = {
    assetVersion: "v1",
    routes: {
      ssg: {
        "/docs/advanced/nextcompile": "/docs/advanced/nextcompile.html",
        "/tagged": "/tagged.html",
      },
      isr: { "/blog/fresh": "/blog/fresh.html" },
    },
    isr: { pathTags: { "/tagged": ["posts"] } },
  };
  const { hits, createServer } = fakeServer();
  /** @param {Request} request */
  const dispatch = (request) => dispatchNextServer(request, env, workerCtx(), { manifest, createServer });

  const ssgRes = await dispatch(new Request("https://app.example.com/docs/advanced/nextcompile"));
  assert.equal(await ssgRes.text(), "<h1>Pre-rendered SSG Doc</h1>");
  assert.deepEqual(hits, []);

  const rscRes = await dispatch(new Request("https://app.example.com/docs/advanced/nextcompile", { headers: { rsc: "1" } }));
  assert.equal(await rscRes.text(), "server:/docs/advanced/nextcompile");

  const flightQuery = await dispatch(new Request("https://app.example.com/docs/advanced/nextcompile?_rsc=x"));
  assert.equal(await flightQuery.text(), "server:/docs/advanced/nextcompile?_rsc=x");

  const isrRes = await dispatch(new Request("https://app.example.com/blog/fresh"));
  assert.equal(await isrRes.text(), "server:/blog/fresh");

  const taggedRes = await dispatch(new Request("https://app.example.com/tagged"));
  assert.equal(await taggedRes.text(), "server:/tagged");

  const postRes = await dispatch(new Request("https://app.example.com/docs/advanced/nextcompile", { method: "POST" }));
  assert.equal(await postRes.text(), "server:/docs/advanced/nextcompile");
  assert.equal(hits.length, 5);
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
  const opts = { manifest: {}, guard, protection: { enabled: true }, createServer };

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
  assert.equal(g.__nextdeployWorkerCtx, ctx);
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
