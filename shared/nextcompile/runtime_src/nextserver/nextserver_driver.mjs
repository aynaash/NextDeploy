// @ts-check
// Worker request driver for NextDeploy's `nextserver` engine.
//
// Runs Next.js's own NextNodeServer inside Cloudflare Workers while keeping
// NextDeploy's fast edge paths ahead of it:
//   1. Edge protection guard (guard.mjs: IP rules, KV rate limit, HMAC auth)
//   2. Content-hashed assets (/_next/static/*) straight from R2
//   3. /_next/image optimization (image.mjs: R2 + env.IMAGES / cf.image / Wasm)
//   4. Full NextNodeServer request handler via streaming HTTP bridge
//      (App Router, Pages Router, Turbopack, RSC, Suspense, PPR, Server Actions,
//      Middleware/Proxy, API routes, error.tsx, not-found.tsx, ISR via CacheHandler)
//
// public/ files (/robots.txt, /favicon.ico) are served where Next serves
// them: after middleware / proxy and next.config redirects / rewrites, and
// before dynamic routes. The manifest's public files are listed in the VFS
// public/ folder (router-server's filesystem phase finds them there) and
// their bytes are read from R2 (mountPublicFiles). Only when the build found
// nothing ahead of that phase are they answered before Next boots.

import { AsyncLocalStorage } from "node:async_hooks";
import {
  serveStaticFromR2,
  serveSSGFromR2,
  serveRootPublicFromR2,
  isListedPublicFile,
  isPublicDotfile,
  servablePublicFiles,
  versionedKey,
} from "../serve.mjs";
import { handleImageRequest } from "../image.mjs";
import { withBasePath } from "../guard.mjs";
import { serverError } from "../errors.mjs";
import { runWithCloudflareContext } from "../context.mjs";
import { installNodeStreamRequestBodies, invokeNodeHandler } from "./http_bridge.mjs";
import { CloudflareCacheHandler, markPageRevalidated, prerenderRevalidated } from "./cf_cache_handler.mjs";
import { loadBuiltinModule } from "./builtin_registry.mjs";
import { mountRemoteFiles } from "./vfs_fs_shim.mjs";
import { serveStatic } from "./serve_static.mjs";
import { getRawBody } from "./raw_body.mjs";
import { runEdgeFunction } from "./edge_sandbox.mjs";
import { withConfigHeaders } from "./config_headers.mjs";

// The Worker entry answers the internal-trigger 403 itself, with the same
// next.config headers() Next would add.
export { withConfigHeaders };

/** @typedef {import("./http_bridge.mjs").NodeRequestHandler} NodeRequestHandler */
/** @typedef {import("./vfs_fs_shim.mjs").VirtualFS} VirtualFS */

/**
 * The NextNodeServer surface the driver uses.
 *
 * @typedef {{
 *   prepare?: (() => unknown) | undefined,
 *   getRequestHandler: () => NodeRequestHandler,
 *   revalidate?: ((args: unknown) => unknown) | undefined,
 * }} NextServerLike
 */

/** @typedef {(opts: { CacheHandler: typeof CloudflareCacheHandler }) => Promise<NextServerLike>} CreateServer */

/**
 * The generated entry's manifest.json: what serve.mjs / image.mjs read, plus
 * the basePath and ISR maps the driver routes on. `isr` is Go's ManifestISR
 * (shared/nextcompile/manifest.go): `tags` is tag -> paths, `intervals` is
 * path -> revalidate seconds.
 *
 * @typedef {import("../image.mjs").ImageManifest & {
 *   basePath?: string,
 *   cacheVersion?: string,
 *   i18n?: import("../guard.mjs").GuardI18n | null,
 *   previewModeId?: string,
 *   generatedAt?: string,
 *   prerenderedAt?: string,
 *   isr?: { tags?: Record<string, unknown>, intervals?: Record<string, unknown> },
 *   middleware?: unknown,
 *   proxy?: unknown,
 *   features?: { middleware?: boolean, proxy?: boolean },
 * }} DriverManifest
 */

/** @typedef {import("../context.mjs").WorkerCtx} WorkerContext */

/** @typedef {(request: Request, env: Record<string, unknown>, ctx: WorkerContext | null | undefined, protection: import("../guard.mjs").ProtectionConfig | null | undefined) => Promise<Response | null | undefined>} GuardFn */

/**
 * @typedef {object} DispatchOptions
 * @property {DriverManifest} manifest
 * @property {GuardFn | undefined} [guard]
 * @property {import("../guard.mjs").ProtectionConfig | null | undefined} [protection]
 * @property {CreateServer} createServer
 * @property {boolean | undefined} [internalTrigger] cron / queue requests skip the guard
 * @property {boolean | undefined} [ssgFastPath] the build found nothing in Next's
 *   router layer (middleware, proxy, next.config headers / redirects / rewrites,
 *   i18n) that a pure SSG page served straight from R2 would skip. Off unless
 *   the build says so (vfs.mjs `ssgFastPath`).
 * @property {readonly string[] | undefined} [ssgFastPathExclude] prerendered
 *   routes whose HTML is not the whole 200 answer (PPR shells, error pages),
 *   always left to Next (vfs.mjs `ssgFastPathExclude`).
 * @property {boolean | undefined} [localRequestURL] keep Next's initURL on the
 *   hostname and port Next was started with (localhost:443) instead of the
 *   request's own origin. The entry sets it when next.config has
 *   skipProxyUrlNormalize: middleware then sees initURL, and Next would treat
 *   a rewrite built from its public request.url as an external proxy.
 */

/**
 * @type {typeof globalThis & {
 *   __nextdeployVFS?: VirtualFS | undefined,
 *   __nextdeployLoadModule?: ((spec: string) => unknown) | undefined,
 *   __nextdeployLoadBuiltin?: ((spec: unknown) => unknown) | undefined,
 *   __nextdeployAssetVersion?: string | undefined,
 *   __nextdeployCacheVersion?: string | undefined,
 *   __nextdeployCacheHandler?: typeof CloudflareCacheHandler | undefined,
 *   __nextdeployServeStatic?: typeof serveStatic | undefined,
 *   __nextdeployRawBody?: typeof getRawBody | undefined,
 *   __nextdeployEdgeSandbox?: typeof runEdgeFunction | undefined,
 *   __nextdeployEnv?: Record<string, unknown> | undefined,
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
/** Where Next looks for the platform's request context (`waitUntil`). */
const NEXT_REQUEST_CONTEXT = Symbol.for("@next/request-context");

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

// Next's router-server context (Symbol.for("@next/router-server-methods"),
// one record per project dir). Pages res.revalidate calls its `revalidate`
// (api-resolver internalRevalidate); router-server fills it in `next start`,
// but nothing does when NextNodeServer runs alone, as here, so
// res.revalidate threw "missing internal router-server-methods".
const ROUTER_SERVER_METHODS = Symbol.for("@next/router-server-methods");
// Marks the hooked table, so a second install does not wrap it again.
const ROUTER_SERVER_HOOKED = Symbol("nextdeploy.revalidateHooked");
/** @type {NextServerLike | null} the booted server, for the revalidate hook */
let bootedServer = null;
/** basePath of the deploy, for the revalidate hook's urlPath */
let hookBasePath = "";
/** @type {WeakSet<object>} */
const markingRevalidates = new WeakSet();

/**
 * NextNodeServer.revalidate, for the router-server context.
 *
 * @param {unknown} args
 * @returns {unknown}
 */
function serverRevalidate(args) {
  const server = bootedServer;
  if (typeof server?.revalidate !== "function") {
    throw new Error("Invariant: res.revalidate before the Next server booted");
  }
  return server.revalidate(args);
}

/**
 * A revalidate that first records the page's on-demand revalidation, so the
 * SSG fast path stops serving its build-time HTML. Recorded before Next
 * renders: a failed render then costs a needless render later, never a page
 * left stale.
 *
 * @param {(args: unknown) => unknown} inner
 * @returns {(args: unknown) => Promise<unknown>}
 */
function markingRevalidate(inner) {
  /** @param {unknown} args */
  const wrapped = async (args) => {
    const urlPath = isRecord(args) ? args["urlPath"] : undefined;
    if (typeof urlPath === "string" && urlPath.startsWith("/")) {
      const pathname = new URL(urlPath, "http://n").pathname;
      await markPageRevalidated(stripBasePath(pathname, hookBasePath));
    }
    return await inner(args);
  };
  markingRevalidates.add(wrapped);
  return wrapped;
}

/**
 * Give a router-server context record a revalidate that marks the page
 * (wrapping Next's own when it has one).
 *
 * @param {unknown} record
 */
function hookContextRecord(record) {
  if (!isRecord(record)) return;
  const current = record["revalidate"];
  if (typeof current === "function" && markingRevalidates.has(current)) return;
  record["revalidate"] = markingRevalidate(
    typeof current === "function" ? (/** @type {unknown} */ args) => /** @type {unknown} */ (Reflect.apply(current, record, [args])) : serverRevalidate,
  );
}

/**
 * Install the revalidate hook: NextNodeServer creates its context record on
 * its first request (and Next may replace it), so the table hooks every
 * record as it is assigned.
 */
function installRevalidateHook() {
  /** @type {unknown} */
  const existing = Reflect.get(globalThis, ROUTER_SERVER_METHODS);
  if (isRecord(existing) && Reflect.get(existing, ROUTER_SERVER_HOOKED) === true) return;
  /** @type {Record<string | symbol, unknown>} */
  const table = isRecord(existing) ? existing : {};
  for (const record of Object.values(table)) hookContextRecord(record);
  Reflect.set(
    globalThis,
    ROUTER_SERVER_METHODS,
    new Proxy(table, {
      get(target, key, receiver) {
        return key === ROUTER_SERVER_HOOKED ? true : Reflect.get(target, key, receiver);
      },
      set(target, key, value, receiver) {
        hookContextRecord(value);
        return Reflect.set(target, key, value, receiver);
      },
    }),
  );
}
/**
 * Install the build-time Virtual Filesystem and static server-chunk loader on
 * globalThis before NextNodeServer boots.
 *
 * @param {{
 *   vfs?: VirtualFS | null | undefined,
 *   loadServerModule?: ((spec: string) => unknown) | null | undefined,
 *   assetVersion?: string | null | undefined,
 *   cacheVersion?: string | null | undefined,
 * }} options
 */
export function installNextServerGlobals({ vfs, loadServerModule, assetVersion, cacheVersion }) {
  ensureProcessCompat();
  // Before Next's modules load: NextRequest extends the global Request, and
  // Next passes it the Node request stream as the body (issue #180).
  installNodeStreamRequestBodies();
  g.__nextdeployVFS = vfs ?? { files: {}, dirs: {} };
  g.__nextdeployLoadModule = loadServerModule ?? (() => undefined);
  g.__nextdeployLoadBuiltin = loadBuiltinModule;
  g.__nextdeployAssetVersion = assetVersion ?? "";
  // Empty: the cache handler falls back to assetVersion.
  g.__nextdeployCacheVersion = cacheVersion ?? "";
  g.__nextdeployCacheHandler = CloudflareCacheHandler;
  // The bundle's next/dist/server/serve-static.js shim calls this: router-server
  // answers public/ files with it, reading their bytes through the VFS.
  g.__nextdeployServeStatic = serveStatic;
  // The bundle's next/dist/compiled/raw-body shim calls this: the Pages Router
  // API runtime reads every pages/api request body with it.
  g.__nextdeployRawBody = getRawBody;
  // The bundle's next/dist/server/web/sandbox shim calls this: NextNodeServer
  // runs Edge-runtime middleware (and edge routes) through it.
  g.__nextdeployEdgeSandbox = runEdgeFunction;
  installRevalidateHook();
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
  // Next's getWaitUntil() (base-server.js, after/builtin-request-context.js)
  // asks the platform for a request context through this symbol. Without one
  // it falls back to an internal awaiter that is only drained when the
  // server closes, so after() callbacks, a route's pending revalidation
  // writes and ISR background regeneration were never tied to the Worker's
  // ctx.waitUntil, and workerd could cut them off when the response ended.
  // Outside a request get() returns undefined and Next keeps its fallback.
  Reflect.set(globalThis, NEXT_REQUEST_CONTEXT, {
    get() {
      const ctx = workerCtxALS.getStore();
      if (!ctx) return undefined;
      return {
        /** @param {Promise<unknown>} promise */
        waitUntil(promise) {
          ctx.waitUntil(promise);
        },
      };
    },
  });
}

/**
 * Reset the cached handler (for unit tests).
 */
export function resetNextServerHandlerForTests() {
  cachedHandlerPromise = null;
  bootedServer = null;
  publicFilesMountedOn = null;
}

/**
 * @param {CreateServer} createServer
 * @returns {Promise<NodeRequestHandler>}
 */
function getOrCreateRequestHandler(createServer) {
  cachedHandlerPromise ??= (async () => {
    const server = await createServer({ CacheHandler: CloudflareCacheHandler });
    bootedServer = server;
    installRevalidateHook();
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
 * An own string property of a route map (never an Object.prototype member,
 * so a path like "/constructor" cannot match).
 *
 * @param {Record<string, unknown> | undefined} map
 * @param {string} key
 * @returns {string | undefined}
 */
function ownString(map, key) {
  if (!map || !Object.hasOwn(map, key)) return undefined;
  const v = map[key];
  return typeof v === "string" && v !== "" ? v : undefined;
}

/**
 * Whether a request may take the pure-SSG fast path, before the per-page
 * revalidation check.
 *
 * @param {Request} request
 * @param {URL} url
 * @param {string} pathname basePath already stripped
 * @param {DispatchOptions} opts
 * @returns {boolean}
 */
function ssgFastPathAllowed(request, url, pathname, opts) {
  if (opts.ssgFastPath !== true) return false;
  const { manifest } = opts;
  if (opts.ssgFastPathExclude?.includes(pathname)) return false;
  // Draft mode renders the draft; the R2 HTML is the published page.
  if (/(?:^|;)\s*__prerender_bypass=/.test(request.headers.get("cookie") ?? "")) return false;
  // Next redirects "/about/" to "/about" (the build turns the fast path off
  // under trailingSlash), so only the exact spelling is the page.
  if (url.pathname !== "/" && url.pathname.endsWith("/")) return false;
  // Under a basePath only the app's own paths are pages; "/about" outside
  // it is a 404 from Next, not the page.
  const basePath = manifest.basePath;
  if (basePath && url.pathname !== basePath && !url.pathname.startsWith(basePath + "/")) return false;
  // middleware.ts / proxy.ts run in Next's router layer; the fast path would
  // skip them (an auth redirect, a rewrite, a header) for every static page.
  if (manifest.middleware || manifest.proxy) return false;
  if (manifest.features?.middleware === true || manifest.features?.proxy === true) return false;
  // RSC Flight requests want the payload, not the HTML. Next decides by the
  // RSC header; ?_rsc= alone is a cache-busting key on a document request.
  if (request.headers.has("rsc")) return false;
  if (manifest.routes?.isr && Object.hasOwn(manifest.routes.isr, pathname)) return false;
  return !isrPaths(manifest).has(pathname);
}

/** @type {WeakMap<object, ReadonlySet<string>>} */
const isrPathsByManifest = new WeakMap();

/**
 * The paths that carry ISR state: every path a tag points at, plus every path
 * with a revalidate interval. These must reach NextNodeServer so
 * revalidatePath / revalidateTag and stale-while-revalidate apply. Built once
 * per manifest object.
 *
 * @param {DriverManifest} manifest
 * @returns {ReadonlySet<string>}
 */
function isrPaths(manifest) {
  const cached = isrPathsByManifest.get(manifest);
  if (cached) return cached;
  /** @type {Set<string>} */
  const paths = new Set();
  const isr = manifest.isr;
  if (isRecord(isr?.tags)) {
    for (const tagged of Object.values(isr.tags)) {
      if (!Array.isArray(tagged)) continue;
      for (const path of /** @type {unknown[]} */ (tagged)) {
        if (typeof path === "string") paths.add(path);
      }
    }
  }
  if (isRecord(isr?.intervals)) {
    for (const path of Object.keys(isr.intervals)) paths.add(path);
  }
  isrPathsByManifest.set(manifest, paths);
  return paths;
}

/**
 * Whether nothing in Next's router layer runs ahead of its filesystem phase:
 * the build's ssgFastPath verdict (no middleware / proxy, no next.config
 * headers / redirects / rewrites, no i18n), and the manifest agrees there is
 * no middleware or proxy. Only then may a public/ file be answered from R2
 * without going through Next.
 *
 * @param {DispatchOptions} opts
 * @returns {boolean}
 */
function routerLayerSkippable(opts) {
  if (opts.ssgFastPath !== true) return false;
  const { manifest } = opts;
  if (manifest.middleware || manifest.proxy) return false;
  return manifest.features?.middleware !== true && manifest.features?.proxy !== true;
}

/**
 * Whether a public/ file may be answered before Next boots: GET / HEAD of a
 * listed file, when the build found nothing in Next's router layer that
 * runs ahead of its filesystem phase (opts.ssgFastPath) and the manifest
 * agrees there is no middleware or proxy.
 *
 * @param {Request} request
 * @param {URL} url
 * @param {string} pathname basePath already stripped
 * @param {DispatchOptions} opts
 * @returns {boolean}
 */
function publicFastPathAllowed(request, url, pathname, opts) {
  if (!routerLayerSkippable(opts)) return false;
  if (request.method !== "GET" && request.method !== "HEAD") return false;
  const { manifest } = opts;
  // Outside the basePath Next serves nothing.
  const basePath = manifest.basePath;
  if (basePath && !url.pathname.startsWith(basePath + "/")) return false;
  // A listed dotfile is Next's 404 page (send refuses it): Next answers it.
  return isListedPublicFile(pathname, manifest) && !isPublicDotfile(pathname);
}

/**
 * Run a same-origin URL through Next's router for the image optimizer, as
 * Next's fetchInternalImage does: a GET carrying none of the requester's
 * headers (Next 16.0 builds the mock request without headers, 16.4 with
 * `headers: {}`). An optimized image is cached and shared by every
 * requester, so it must never be rendered with one user's cookies.
 *
 * @param {URL} target
 * @param {DispatchOptions} opts
 * @param {WorkerContext | null | undefined} ctx
 * @returns {Promise<Response>}
 */
async function fetchInternal(target, opts, ctx) {
  mountPublicFiles(opts.manifest);
  const requestHandler = await getOrCreateRequestHandler(opts.createServer);
  return await invokeNodeHandler(requestHandler, new Request(target.href), ctx, { publicInitURL: !opts.localRequestURL });
}

/**
 * The R2 asset bucket, typed for serve.mjs.
 *
 * @param {Record<string, unknown>} env
 * @returns {import("../serve.mjs").AssetEnv}
 */
function asAssetEnv(env) {
  return /** @type {import("../serve.mjs").AssetEnv} */ (env);
}

/** The VFS the public folder was last listed in. @type {VirtualFS | null} */
let publicFilesMountedOn = null;

/**
 * List the manifest's public files in the VFS public/ folder, once per
 * installed VFS, before Next boots: router-server reads that folder at boot
 * (setupFsCheck) and answers a request for one of its files in its
 * filesystem phase with serveStatic, whose fs.stat / createReadStream the
 * VFS answers from R2.
 *
 * @param {DriverManifest} manifest
 */
function mountPublicFiles(manifest) {
  if (g.__nextdeployVFS && g.__nextdeployVFS === publicFilesMountedOn) return;
  const names = servablePublicFiles(manifest);
  if (names.length === 0) return;
  publicFilesMountedOn = mountRemoteFiles("public", names, publicFileSource(manifest));
}

/**
 * Reads a public/ file's VFS key ("public/robots.txt") from this build's R2
 * release folder through the request's env.ASSETS.
 *
 * @param {DriverManifest} manifest
 * @returns {import("./vfs_fs_shim.mjs").RemoteFileSource}
 */
function publicFileSource(manifest) {
  /** @param {string} vfsKey */
  const r2Key = (vfsKey) => versionedKey(vfsKey.slice("public/".length), manifest.assetVersion);
  // A dotfile ("public/.env") is listed so Next routes its path as the file,
  // and Next's send 404s it before reading; its bytes stay off R2 for any
  // other reader too (app code doing fs.readFile("public/.env")): ENOENT.
  /** @param {string} vfsKey */
  const bucket = (vfsKey) => (isPublicDotfile("/" + vfsKey) ? null : (asAssetEnv(g.__nextdeployEnv ?? {}).ASSETS ?? null));
  return {
    async stat(vfsKey) {
      const assets = bucket(vfsKey);
      if (!assets) return null;
      const key = r2Key(vfsKey);
      /** @type {import("../serve.mjs").AssetHead | import("../serve.mjs").AssetObject | null} */
      let obj;
      if (assets.head) {
        obj = await assets.head(key);
      } else {
        obj = await assets.get(key);
        const body = obj?.body;
        if (body instanceof ReadableStream) await body.cancel();
      }
      if (!obj || typeof obj.size !== "number") return null;
      return { size: obj.size, mtime: obj.uploaded instanceof Date ? obj.uploaded : undefined };
    },
    async open(vfsKey, range) {
      const assets = bucket(vfsKey);
      if (!assets) return null;
      const span = range ? { range: { offset: range.start, length: range.end - range.start + 1 } } : undefined;
      const obj = await assets.get(r2Key(vfsKey), span);
      const body = obj?.body;
      if (typeof body === "string" || body instanceof ReadableStream || body instanceof Uint8Array || body instanceof ArrayBuffer) {
        return body;
      }
      return null;
    },
  };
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
  // The request's ctx lives only in workerCtxALS: a global would belong to
  // whichever concurrent request set it last.
  g.__nextdeployWorkerCtxALS = workerCtxALS;
  g.__nextdeployAssetVersion = manifest.assetVersion ?? "";
  // The cache is scoped to this build's server code, not only its assets
  // (manifest.cacheVersion: assetVersion + a BUILD_ID hash).
  g.__nextdeployCacheVersion = manifest.cacheVersion ?? "";
  hookBasePath = manifest.basePath ?? "";
  pushEnvIntoProcess(env);

  /** @returns {Promise<Response>} */
  const run = async () => {
    const url = new URL(request.url);
    const pathname = stripBasePath(url.pathname, manifest.basePath);

    try {
      // 1. Edge protection runs ahead of everything (IP / rate-limit / auth),
      //    except internal Cloudflare triggers (scheduled cron / queue batches).
      if (!opts.internalTrigger && guard && protection) {
        // The guard judges the page path Next serves: under basePath, and
        // without an i18n locale prefix (guard.mjs requestRoutes).
        const blocked = await guard(request, env, ctx, withBasePath(protection, manifest.basePath, manifest.i18n));
        // Next would have added next.config headers() to the page's own
        // answer; the guard's answer carries them too.
        if (blocked) return withConfigHeaders(request, blocked);
      }

      // 2. /_next/image handled natively at the edge (R2 + IMAGES / cf.image / Wasm).
      //    A same-origin source that is not an R2 file (a route handler
      //    such as /api/avatar) is rendered by the app itself, not fetched
      //    from our own origin over the network.
      if (pathname === "/_next/image") {
        return withConfigHeaders(request, await handleImageRequest(request, env, manifest, {
          loadLocal: (target) => fetchInternal(target, opts, ctx),
          // Next loads a local image through its own router (middleware,
          // next.config redirects / rewrites, then public/): a public
          // source skips R2 unless nothing there runs first.
          publicViaApp: !routerLayerSkippable(opts),
        }));
      }

      // 3. Content-hashed assets (/_next/static/*) served straight from R2.
      //    There is no "/public/" alias: Next serves public/ at the root only,
      //    and a second path to the same R2 object is one the guard judges
      //    apart from the file's real path.
      if (pathname.startsWith("/_next/static/")) {
        const staticRes = await serveStaticFromR2(env, pathname, request);
        if (staticRes) return withConfigHeaders(request, staticRes);
      }

      // 3b. An on-demand revalidation that reached us over HTTP (Next's
      //     res.revalidate falls back to fetching its own host): the
      //     prerender's R2 HTML is stale from now on, so the fast path below
      //     skips it and Next re-renders. Only Next's own secret counts, or
      //     anyone could make every page skip the fast path and cost a KV
      //     write per request.
      const revalidateHeader = request.headers.get("x-prerender-revalidate");
      if (revalidateHeader && manifest.previewModeId && revalidateHeader === manifest.previewModeId) {
        await markPageRevalidated(pathname, env);
      }

      // 3c. Pure static SSG HTML (never ISR or tagged routes) served straight
      //     from R2. This skips Next's router layer, so it runs only when the
      //     build found nothing there for it to skip (opts.ssgFastPath: no
      //     middleware / proxy, no next.config headers / redirects / rewrites,
      //     no i18n) and the manifest agrees there is no middleware or proxy.
      //     ISR / tagged routes, and any page revalidated on demand since the
      //     deploy, MUST pass through NextNodeServer -> CloudflareCacheHandler
      //     so revalidatePath / revalidateTag and regeneration are never
      //     bypassed.
      const ssgTarget = ownString(manifest.routes?.ssg, pathname);
      if (ssgTarget && request.method === "GET" && env["ASSETS"] && ssgFastPathAllowed(request, url, pathname, opts)) {
        // prerenderedAt: a time no prerender of the build predates (absent
        // when the compile could not prove one: then every revalidation
        // counts). Never generatedAt, the compile time, which is later than
        // the render: a revalidation in between is not in the HTML.
        if (!(await prerenderRevalidated(pathname, env, Date.parse(manifest.prerenderedAt ?? "") || 0))) {
          const ssgRes = await serveSSGFromR2(env, ssgTarget, manifest);
          if (ssgRes) return ssgRes;
        }
      }

      // 3d. A public/ file, when nothing in Next's router layer runs before
      //     its filesystem phase (the build's ssgFastPath verdict: no
      //     middleware / proxy, no next.config headers / redirects /
      //     rewrites, no i18n): the same answer Next gives, without booting
      //     Next for it.
      if (publicFastPathAllowed(request, url, pathname, opts)) {
        const publicRes = await serveRootPublicFromR2(asAssetEnv(env), pathname, manifest, request);
        if (publicRes) return publicRes;
      }

      // 4. Delegate dynamic / SSR / RSC / API / Action / Middleware / ISR
      //    traffic, and public/ files, to Next.js's router-server via our
      //    streaming HTTP bridge. Next answers a public file after middleware
      //    and before dynamic routes, from the VFS public/ folder whose bytes
      //    are on R2. A 404 from Next is final: a middleware denial of a
      //    public file stays a denial.
      mountPublicFiles(manifest);
      const requestHandler = await getOrCreateRequestHandler(createServer);
      const response = await invokeNodeHandler(requestHandler, request, ctx, { publicInitURL: !opts.localRequestURL });

      return response;
    } catch (err) {
      return withConfigHeaders(request, serverError(err));
    }
  };

  return await runWithCloudflareContext({ env, ctx: ctx ?? undefined, cf: request.cf }, () =>
    workerCtxALS.run(ctx ?? null, run),
  );
}
