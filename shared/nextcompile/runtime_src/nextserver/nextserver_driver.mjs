// @ts-check
// Worker request driver for NextDeploy's `nextserver` engine.
//
// Runs Next.js's own NextNodeServer inside Cloudflare Workers while keeping
// NextDeploy's fast edge paths ahead of it:
//   1. Edge protection guard (guard.mjs: IP rules, KV rate limit, HMAC auth)
//   2. Static assets (/_next/static/* and /public/*) straight from R2
//   3. /_next/image optimization (image.mjs: R2 + env.IMAGES / cf.image / Wasm)
//   4. Full NextNodeServer request handler via streaming HTTP bridge
//      (App Router, Pages Router, Turbopack, RSC, Suspense, PPR, Server Actions,
//      Middleware/Proxy, API routes, error.tsx, not-found.tsx, ISR via CacheHandler)
//   5. Root public/* fallback from R2 on 404 (e.g. /robots.txt, /favicon.ico)

import { AsyncLocalStorage } from "node:async_hooks";
import { serveStaticFromR2, serveSSGFromR2, serveRootPublicFromR2 } from "../serve.mjs";
import { handleImageRequest } from "../image.mjs";
import { serverError } from "../errors.mjs";
import { runWithCloudflareContext } from "../context.mjs";
import { invokeNodeHandler } from "./http_bridge.mjs";
import { CloudflareCacheHandler } from "./cf_cache_handler.mjs";
import { loadBuiltinModule } from "./builtin_registry.mjs";

/** @typedef {import("./http_bridge.mjs").NodeRequestHandler} NodeRequestHandler */
/** @typedef {import("./vfs_fs_shim.mjs").VirtualFS} VirtualFS */

/**
 * The NextNodeServer surface the driver uses.
 *
 * @typedef {{ prepare?: (() => unknown) | undefined, getRequestHandler: () => NodeRequestHandler }} NextServerLike
 */

/** @typedef {(opts: { CacheHandler: typeof CloudflareCacheHandler }) => Promise<NextServerLike>} CreateServer */

/**
 * The manifest.json fields the driver reads (the rest is passed through to
 * serve.mjs / image.mjs).
 *
 * @typedef {{
 *   assetVersion?: string | undefined,
 *   basePath?: string | undefined,
 *   routes?: { ssg?: Record<string, string> | undefined, isr?: Record<string, unknown> | undefined } | undefined,
 *   isr?: { pathTags?: Record<string, unknown> | undefined } | undefined,
 *   [field: string]: unknown,
 * }} DriverManifest
 */

/** @typedef {{ waitUntil: (p: Promise<unknown>) => void, passThroughOnException?: () => void }} WorkerContext */

/** @typedef {(request: Request, env: Record<string, unknown>, ctx: WorkerContext | null | undefined, protection: unknown) => Promise<Response | null | undefined>} GuardFn */

/**
 * @typedef {object} DispatchOptions
 * @property {DriverManifest | null | undefined} manifest
 * @property {GuardFn | undefined} [guard]
 * @property {unknown} [protection]
 * @property {CreateServer} createServer
 * @property {boolean | undefined} [internalTrigger] cron / queue requests skip the guard
 */

/**
 * @type {typeof globalThis & {
 *   __nextdeployVFS?: VirtualFS | undefined,
 *   __nextdeployLoadModule?: ((spec: string) => unknown) | undefined,
 *   __nextdeployLoadBuiltin?: ((spec: unknown) => unknown) | undefined,
 *   __nextdeployAssetVersion?: string | undefined,
 *   __nextdeployCacheHandler?: typeof CloudflareCacheHandler | undefined,
 *   __nextdeployEnv?: Record<string, unknown> | undefined,
 *   __nextdeployWorkerCtx?: WorkerContext | null | undefined,
 *   __nextdeployWorkerCtxALS?: AsyncLocalStorage<WorkerContext | null> | undefined,
 * }}
 */
const g = globalThis;

/**
 * The NextNodeServer request handler, created once per isolate on the first
 * request that needs it (never at module scope: workerd forbids I/O there).
 *
 * @type {Promise<NodeRequestHandler> | null}
 */
let cachedHandlerPromise = null;
/** @type {AsyncLocalStorage<WorkerContext | null>} */
const workerCtxALS = new AsyncLocalStorage();

/**
 * @param {unknown} v
 * @returns {v is Record<string, unknown>}
 */
function isRecord(v) {
  return typeof v === "object" && v !== null;
}

/**
 * @param {Record<string, unknown>} proc
 * @param {string} key
 * @param {unknown} value
 */
function setProcessProp(proc, key, value) {
  try {
    proc[key] = value;
  } catch {
    try {
      Object.defineProperty(proc, key, {
        value,
        configurable: true,
        writable: true,
      });
    } catch {
      // Non-configurable in this runtime — leave as-is.
    }
  }
}

/** @returns {number} milliseconds from a monotonic-ish clock */
function nowMs() {
  return typeof performance !== "undefined" ? performance.now() : Date.now();
}

function hrtimeBigint() {
  return BigInt(Math.floor(nowMs() * 1e6));
}

/**
 * @param {Record<string, unknown>} p
 * @param {string} method
 */
function callReturnsType(p, method) {
  const fn = p[method];
  if (typeof fn !== "function") return undefined;
  try {
    /** @type {unknown} */
    const out = Reflect.apply(fn, p, []);
    return typeof out;
  } catch {
    return undefined;
  }
}

/**
 * Polyfill Node `process` properties that Cloudflare `workerd`'s
 * `nodejs_compat_v2` omits or leaves as throwing unenv stubs (such as
 * `process.listeners`, `process.on`, `process.cwd`, `process.uptime`,
 * `process.hrtime`, `process.stdout`, `process.stderr`).
 *
 * @param {unknown} [proc]
 * @returns {Record<string, unknown>}
 */
export function ensureProcessCompat(proc = globalThis.process) {
  /** @type {Record<string, unknown>} */
  let p;
  if (isRecord(proc)) {
    p = proc;
  } else {
    p = { env: {} };
    Reflect.set(globalThis, "process", p);
  }
  if (!isRecord(p["env"])) {
    setProcessProp(p, "env", {});
  }
  if (typeof p["listeners"] !== "function") {
    setProcessProp(p, "listeners", () => []);
  }
  const chainMethods = [
    "on",
    "once",
    "off",
    "addListener",
    "removeListener",
    "removeAllListeners",
    "prependListener",
    "prependOnceListener",
  ];
  for (const m of chainMethods) {
    if (typeof p[m] !== "function") {
      setProcessProp(p, m, () => p);
    }
  }
  if (typeof p["emit"] !== "function") {
    setProcessProp(p, "emit", () => false);
  }
  if (typeof p["emitWarning"] !== "function") {
    setProcessProp(p, "emitWarning", () => undefined);
  }
  if (callReturnsType(p, "cwd") !== "string") {
    setProcessProp(p, "cwd", () => "/");
  }
  if (callReturnsType(p, "uptime") !== "number") {
    setProcessProp(p, "uptime", () => 0);
  }
  const existingHrtime = p["hrtime"];
  if (typeof existingHrtime !== "function") {
    /**
     * @param {unknown} [prev]
     * @returns {[number, number]}
     */
    const hrtime = (prev) => {
      const ms = nowMs();
      const sec = Math.floor(ms / 1000);
      const ns = Math.floor((ms % 1000) * 1e6);
      if (Array.isArray(prev)) {
        let dSec = sec - Number(prev[0]);
        let dNs = ns - Number(prev[1]);
        if (dNs < 0) {
          dSec -= 1;
          dNs += 1e9;
        }
        return [dSec, dNs];
      }
      return [sec, ns];
    };
    hrtime.bigint = hrtimeBigint;
    setProcessProp(p, "hrtime", hrtime);
  } else if (!("bigint" in existingHrtime) || typeof existingHrtime.bigint !== "function") {
    // Fails quietly (returns false) when hrtime is non-extensible.
    Reflect.set(existingHrtime, "bigint", hrtimeBigint);
  }
  if (!p["stdout"]) {
    setProcessProp(p, "stdout", { isTTY: false, write: () => true });
  }
  if (!p["stderr"]) {
    setProcessProp(p, "stderr", { isTTY: false, write: () => true });
  }
  if (!Array.isArray(p["argv"])) {
    setProcessProp(p, "argv", ["node"]);
  }
  if (!isRecord(p["versions"])) {
    setProcessProp(p, "versions", { node: "22.0.0" });
  }
  if (typeof p["version"] !== "string") {
    setProcessProp(p, "version", "v22.0.0");
  }
  if (typeof p["platform"] !== "string") {
    setProcessProp(p, "platform", "linux");
  }
  return p;
}

/**
 * Install the build-time Virtual Filesystem and static server-chunk loader on
 * globalThis before NextNodeServer boots.
 *
 * @param {{
 *   vfs?: VirtualFS | null | undefined,
 *   loadServerModule?: ((spec: string) => unknown) | null | undefined,
 *   assetVersion?: string | null | undefined,
 * }} options
 */
export function installNextServerGlobals({ vfs, loadServerModule, assetVersion }) {
  ensureProcessCompat();
  g.__nextdeployVFS = vfs ?? { files: {}, dirs: {} };
  g.__nextdeployLoadModule = loadServerModule ?? (() => undefined);
  g.__nextdeployLoadBuiltin = loadBuiltinModule;
  g.__nextdeployAssetVersion = assetVersion ?? "";
  g.__nextdeployCacheHandler = CloudflareCacheHandler;
  // IncrementalCache (ISR, fetch cache) reads `FetchCache` from
  // Symbol.for("@next/cache-handlers") when no cacheHandler is configured, so
  // every per-route IncrementalCache uses CloudflareCacheHandler instead of
  // FileSystemCache. Next's "use cache" handlers read `DefaultCache` /
  // `RemoteCache` (a different interface), not the `Default` / `Remote` keys
  // set here, which Next 16 ignores.
  const cacheHandlersSym = Symbol.for("@next/cache-handlers");
  /** @type {unknown} */
  const existing = Reflect.get(globalThis, cacheHandlersSym);
  if (!isRecord(existing)) {
    Reflect.set(globalThis, cacheHandlersSym, {
      FetchCache: CloudflareCacheHandler,
      Default: CloudflareCacheHandler,
      Remote: CloudflareCacheHandler,
    });
  } else {
    existing["FetchCache"] ??= CloudflareCacheHandler;
    existing["Default"] ??= CloudflareCacheHandler;
    existing["Remote"] ??= CloudflareCacheHandler;
  }
}

/**
 * Reset the cached handler (for unit tests).
 */
export function resetNextServerHandlerForTests() {
  cachedHandlerPromise = null;
}

/**
 * @param {CreateServer} createServer
 * @returns {Promise<NodeRequestHandler>}
 */
function getOrCreateRequestHandler(createServer) {
  cachedHandlerPromise ??= (async () => {
    const server = await createServer({ CacheHandler: CloudflareCacheHandler });
    if (typeof server.prepare === "function") {
      await server.prepare();
    }
    return server.getRequestHandler();
  })().catch((/** @type {unknown} */ err) => {
    // A failed boot is retried by the next request instead of cached.
    cachedHandlerPromise = null;
    throw err;
  });
  return cachedHandlerPromise;
}

/**
 * Next-compiled code reads configuration from process.env; Workers deliver
 * vars and secrets as the `env` argument instead.
 *
 * @param {Record<string, unknown> | null | undefined} env
 */
function pushEnvIntoProcess(env) {
  const proc = ensureProcessEnv();
  proc["NODE_ENV"] = "production";
  if (!env) return;
  for (const key of Object.keys(env)) {
    const val = env[key];
    if (typeof val === "string") {
      proc[key] = val;
    }
  }
}

/** @returns {Record<string, unknown>} process.env, created when missing */
function ensureProcessEnv() {
  /** @type {unknown} */
  let proc = Reflect.get(globalThis, "process");
  if (!isRecord(proc)) {
    proc = { env: {} };
    Reflect.set(globalThis, "process", proc);
  }
  const procRecord = /** @type {Record<string, unknown>} */ (proc);
  if (!isRecord(procRecord["env"])) {
    procRecord["env"] = {};
  }
  return /** @type {Record<string, unknown>} */ (procRecord["env"]);
}

/**
 * @param {string} pathname
 * @param {string | undefined} basePath
 */
function stripBasePath(pathname, basePath) {
  if (!basePath) return pathname;
  if (pathname === basePath) return "/";
  if (pathname.startsWith(basePath + "/")) return pathname.slice(basePath.length);
  return pathname;
}

/**
 * Main fetch dispatcher for the `nextserver` Worker engine.
 *
 * @param {Request} request
 * @param {Record<string, unknown>} env
 * @param {WorkerContext | null | undefined} ctx
 * @param {DispatchOptions} opts
 * @returns {Promise<Response>}
 */
export async function dispatchNextServer(request, env, ctx, opts) {
  const { manifest, guard, protection, createServer } = opts;

  g.__nextdeployEnv = env;
  g.__nextdeployWorkerCtx = ctx ?? null;
  g.__nextdeployWorkerCtxALS = workerCtxALS;
  g.__nextdeployAssetVersion = manifest?.assetVersion ?? "";
  pushEnvIntoProcess(env);

  /** @returns {Promise<Response>} */
  const run = async () => {
    const url = new URL(request.url);
    const pathname = stripBasePath(url.pathname, manifest?.basePath);

    try {
      // 1. Edge protection runs ahead of everything (IP / rate-limit / auth),
      //    except internal Cloudflare triggers (scheduled cron / queue batches).
      if (!opts.internalTrigger && guard && protection) {
        const blocked = await guard(request, env, ctx, protection);
        if (blocked) return blocked;
      }

      // 2. /_next/image handled natively at the edge (R2 + IMAGES / cf.image / Wasm).
      if (pathname === "/_next/image") {
        return await handleImageRequest(request, env, manifest);
      }

      // 3. Static assets (/_next/static/* and /public/*) served straight from R2.
      if (pathname.startsWith("/_next/static/") || pathname.startsWith("/public/")) {
        const staticRes = await serveStaticFromR2(env, pathname, manifest, request);
        if (staticRes) return staticRes;
      }

      // 3b. Pure static SSG HTML (never ISR or tagged routes) served straight
      //     from R2. ISR / tagged routes MUST pass through NextNodeServer ->
      //     CloudflareCacheHandler so on-demand revalidatePath / revalidateTag
      //     and stale-while-revalidate regeneration are never bypassed.
      const isRSCFlightReq = request.headers.has("rsc") || url.searchParams.has("_rsc");
      const isISRRoute = Boolean(manifest?.routes?.isr?.[pathname]);
      const pathTags = manifest?.isr?.pathTags?.[pathname];
      const hasISRTags = Array.isArray(pathTags) && pathTags.length > 0;
      if (request.method === "GET" && env["ASSETS"] && !isRSCFlightReq && !isISRRoute && !hasISRTags) {
        const ssgTarget = manifest?.routes?.ssg?.[pathname];
        if (ssgTarget) {
          const ssgRes = await serveSSGFromR2(env, ssgTarget, manifest);
          if (ssgRes) return ssgRes;
        }
      }

      // 4. Delegate dynamic / SSR / RSC / API / Action / Middleware / ISR traffic
      //    to Next.js's real NextNodeServer via our streaming HTTP bridge.
      const requestHandler = await getOrCreateRequestHandler(createServer);
      const response = await invokeNodeHandler(requestHandler, request, ctx);

      // 5. If NextNodeServer returned 404 for a dotted root file (/robots.txt,
      //    /favicon.ico, etc.), check R2 public assets before returning 404.
      if (response.status === 404 && request.method === "GET") {
        const publicRoot = await serveRootPublicFromR2(env, pathname, manifest, request);
        if (publicRoot) return publicRoot;
      }

      return response;
    } catch (err) {
      return serverError(err);
    }
  };

  return await runWithCloudflareContext({ env, ctx: ctx ?? undefined, cf: request.cf }, () =>
    workerCtxALS.run(ctx ?? null, run),
  );
}
