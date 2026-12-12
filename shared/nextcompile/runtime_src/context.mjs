// @ts-check
// Per-request context propagation via AsyncLocalStorage.
//
// Next 15 moved cookies() / headers() / draftMode() to async — they now
// return Promises, but the *values* they resolve to are still scoped to
// the request that's being handled. ALS is the standard primitive for
// request-scoped state on the Node runtime; Cloudflare Workers provides
// it through Node compat (`nodejs_compat`, built in from 2026-08-04).
//
// Contract enforced here:
//   - Every page / api / action / middleware handler must run inside
//     runWithContext(ctx, fn). The dispatcher does this unconditionally
//     on every invocation — individual handlers never call it.
//   - cookies() / headers() / draftMode() throw if called outside a
//     request scope. Better to surface "you called this at module top
//     level" loudly than to silently return stale values.
//
// The Request / URL / env are captured at the top of fetch() so the
// accessors don't have to thread them through every call.
//
// Module state and isolation: one workerd isolate serves many users'
// requests concurrently, and module state outlives every request. The only
// module-level request data here is `cfContextFallback`, and it is never
// written from inside a request scope (see the setter below), so one
// request can never read another request's Cloudflare context.

import { AsyncLocalStorage } from "node:async_hooks";

/**
 * The Worker's `env` argument: wrangler bindings (KV, R2, D1, queues) and
 * vars/secrets. Its keys are per-app, so every consumer narrows the value it
 * reads instead of trusting a shape here.
 *
 * @typedef {Record<string, unknown>} WorkerEnv
 */

/**
 * The part of the Worker `ExecutionContext` the runtime relies on. Typed
 * structurally so tests can pass a plain `{ waitUntil() {} }` fake; the real
 * workerd `ExecutionContext` satisfies it.
 *
 * @typedef {object} WorkerCtx
 * @property {(promise: Promise<unknown>) => void} waitUntil
 *   Keeps the isolate alive until `promise` settles, after the Response is sent.
 */

/**
 * Request-scoped state every page / api / action / middleware handler runs
 * with. Built by createRequestContext and activated by runWithContext.
 *
 * @typedef {object} RequestContext
 * @property {Request} request  The incoming request.
 * @property {WorkerEnv} env  The Worker env bindings.
 * @property {URL} url  Parsed `request.url`.
 * @property {import("./route_match.mjs").RouteParams} params  Dynamic route params.
 * @property {{ enabled: boolean }} draft  Draft mode flag: on when the request's __prerender_bypass
 *   cookie equals the build's previewModeId; mutated by draftMode().enable()/disable().
 * @property {Headers} responseHeaders  Response headers the dispatcher merges into the final Response.
 * @property {string[]} setCookies  Set-Cookie values added via cookies().set(), applied on response build.
 * @property {string[]} revalidatedPaths  Paths passed to revalidatePath() during this request.
 * @property {string[]} revalidatedTags  Tags passed to revalidateTag() during this request.
 * @property {WorkerCtx | null} workerCtx  Provides waitUntil for after(); null outside a real Worker.
 */

/**
 * The value `@opennextjs/cloudflare`'s `getCloudflareContext()` reads from
 * `globalThis[Symbol.for("__cloudflare-context__")]`.
 *
 * @typedef {object} CloudflareContext
 * @property {WorkerEnv} env
 * @property {WorkerCtx | undefined} ctx
 * @property {unknown} cf  `request.cf` (geo, colo, TLS data); undefined off Cloudflare.
 */

/**
 * Input to runWithCloudflareContext. Every field may be missing: callers pass
 * what the Worker's fetch() received.
 *
 * @typedef {object} CloudflareContextInput
 * @property {WorkerEnv | undefined} [env]
 * @property {WorkerCtx | null | undefined} [ctx]
 * @property {unknown} [cf]
 */

/** @type {AsyncLocalStorage<RequestContext>} */
const als = new AsyncLocalStorage();
const CLOUDFLARE_CONTEXT_SYMBOL = Symbol.for("__cloudflare-context__");
/** @type {AsyncLocalStorage<CloudflareContext>} */
const cfContextALS = new AsyncLocalStorage();

/**
 * Set while an unstable_cache function runs (see runInCacheScope).
 * @type {AsyncLocalStorage<true>}
 */
const cacheScopeALS = new AsyncLocalStorage();

/**
 * Run fn as the body of an unstable_cache entry. Its result is shared by
 * every visitor, so cookies() and headers() reject inside it, as in Next:
 * otherwise the first visitor's cookies would be cached and served to the
 * next one.
 *
 * @template T
 * @param {() => T} fn
 * @returns {T}
 */
export function runInCacheScope(fn) {
  return cacheScopeALS.run(true, fn);
}
/**
 * What the global getter returns outside any request scope: a value that was
 * on the global before we installed the getter, or one assigned outside a
 * request (startup code). Never written from inside a request scope.
 *
 * @type {unknown}
 */
let cfContextFallback = undefined;
/**
 * Values assigned to the global from inside a request scope, keyed by that
 * request's store, so the assignment is visible to that request only and is
 * collected with it.
 *
 * @type {WeakMap<CloudflareContext, unknown>}
 */
const cfContextOverrides = new WeakMap();
let cfContextGetterInstalled = false;

function ensureCloudflareContextGetter() {
  if (cfContextGetterInstalled) return;
  cfContextGetterInstalled = true;

  const existing = Object.getOwnPropertyDescriptor(globalThis, CLOUDFLARE_CONTEXT_SYMBOL);
  if (existing && (existing.get !== undefined || existing.configurable === false)) {
    return;
  }
  if (existing && "value" in existing) {
    cfContextFallback = existing.value;
  }

  Object.defineProperty(globalThis, CLOUDFLARE_CONTEXT_SYMBOL, {
    configurable: true,
    enumerable: false,
    get() {
      const store = cfContextALS.getStore();
      if (store === undefined) return cfContextFallback;
      return cfContextOverrides.has(store) ? cfContextOverrides.get(store) : store;
    },
    /** @param {unknown} val */
    set(val) {
      const store = cfContextALS.getStore();
      if (store === undefined) {
        cfContextFallback = val;
      } else {
        // Inside a request: scope the write to this request. Writing the
        // shared fallback here would hand this request's ctx/cf to any later
        // code that reads the global outside a request scope.
        cfContextOverrides.set(store, val);
      }
    },
  });
}

/**
 * Populate `@opennextjs/cloudflare`'s `globalThis[Symbol.for("__cloudflare-context__")]`
 * per request via AsyncLocalStorage so `getCloudflareContext()` sees live
 * `{ env, ctx, cf }` bindings without cross-request leakage.
 *
 * @template T
 * @param {CloudflareContextInput | null | undefined} cfCtx
 * @param {() => T} fn
 * @returns {T}
 */
export function runWithCloudflareContext(cfCtx, fn) {
  ensureCloudflareContextGetter();
  /** @type {CloudflareContext} */
  const store = {
    env: cfCtx?.env ?? {},
    ctx: cfCtx?.ctx ?? undefined,
    cf: cfCtx?.cf ?? undefined,
  };
  return cfContextALS.run(store, fn);
}

/**
 * Run fn with the given RequestContext active for the duration. Any
 * awaited work inside fn, and any transitively-awaited work, will see
 * the context via getContext(). This is the single primitive that lets
 * cookies() / headers() work from deep in a page render.
 *
 * @template T
 * @param {RequestContext} ctx
 * @param {() => T} fn
 * @returns {T}
 */
export function runWithContext(ctx, fn) {
  ensureCloudflareContextGetter();
  /** @type {CloudflareContext} */
  const cfStore = {
    env: ctx.env,
    ctx: ctx.workerCtx ?? undefined,
    cf: ctx.request.cf ?? undefined,
  };
  return cfContextALS.run(cfStore, () => als.run(ctx, fn));
}

/**
 * Access the active RequestContext. Throws if called outside runWithContext —
 * this prevents accidental module-top-level usage that would otherwise
 * silently leak state between requests.
 *
 * @returns {RequestContext}
 * @throws {Error} outside a request scope.
 */
export function getContext() {
  const ctx = als.getStore();
  if (!ctx) {
    throw new Error(
      "nextcompile: cookies/headers/draftMode called outside a request scope. " +
        "This usually means the call is at module top level — move it inside " +
        "an async handler or server component.",
    );
  }
  return ctx;
}

/**
 * Build the RequestContext a dispatcher hands to runWithContext. Keeps
 * the construction shape in one place so handlers that need to extend
 * context (e.g. action dispatch) don't drift.
 *
 * @param {Request} request
 * @param {WorkerEnv} env
 * @param {URL} url
 * @param {import("./route_match.mjs").RouteParams | null | undefined} params
 * @param {WorkerCtx | null | undefined} ctx  The Worker ExecutionContext.
 * @returns {RequestContext}
 */
export function createRequestContext(request, env, url, params, ctx) {
  return {
    request,
    env,
    url,
    params: params ?? {},
    draft: { enabled: isDraftRequest(request) },
    responseHeaders: new Headers(),
    setCookies: [],
    revalidatedPaths: [],
    revalidatedTags: [],
    // workerCtx provides waitUntil — required by after(). Passing it here
    // (instead of fishing it out globally) keeps the primitive testable.
    workerCtx: ctx ?? null,
  };
}

// ── Draft mode ───────────────────────────────────────────────────────────────
//
// Next turns draft mode on for a request whose __prerender_bypass cookie
// equals the build's previewModeId (prerender-manifest.json), a per-build
// secret that only the server knows. A fixed value such as "1" would let any
// visitor set the cookie and read unpublished drafts.

const DRAFT_COOKIE = "__prerender_bypass";

// The deployment's previewModeId (manifest.json). One isolate runs one
// deployment, so this is set once per request from the same manifest and
// never carries request data.
let previewModeId = "";

/**
 * Set the build's draft-mode secret. The dispatcher calls this with
 * manifest.previewModeId before it builds any request context.
 *
 * @param {string | null | undefined} id
 */
export function setPreviewModeId(id) {
  previewModeId = typeof id === "string" ? id : "";
}

/**
 * Whether this request carries the build's draft-mode cookie. Always false
 * when the build has no previewModeId.
 *
 * @param {Request} request
 * @returns {boolean}
 */
export function isDraftRequest(request) {
  if (!previewModeId) return false;
  return parseCookieHeader(request.headers.get("cookie")).get(DRAFT_COOKIE) === previewModeId;
}

/**
 * @param {unknown} err
 */
function logAfterError(err) {
  console.error("after() threw:", err);
}

/**
 * @param {unknown} value
 * @returns {value is PromiseLike<unknown>}
 */
function isThenable(value) {
  return (
    (typeof value === "object" || typeof value === "function") &&
    value !== null &&
    "then" in value &&
    typeof value.then === "function"
  );
}

/**
 * Next 14.2+: `after(task)` queues work to run post-response. On Cloudflare
 * Workers this hooks into ctx.waitUntil so the runtime keeps the isolate
 * alive until the task settles, even after the Response has been sent to
 * the client.
 *
 * task is a function (which may return a Promise) or a Promise, matching
 * Next's signature. Errors are swallowed (matching Next's semantics —
 * after() is fire-and-forget) but logged to console so operators can see
 * them in Workers tail logs. The only throws are Next's own: a task that is
 * neither a function nor a Promise, and a call outside a request scope.
 *
 * @param {(() => unknown) | PromiseLike<unknown>} task
 * @returns {void}
 */
export function after(task) {
  /** @type {() => unknown} */
  let run;
  if (typeof task === "function") {
    run = task;
  } else if (isThenable(task)) {
    run = () => task;
  } else {
    throw new TypeError("after() expects a function or a Promise argument");
  }
  const ctx = getContext();
  const pending = Promise.resolve().then(run).catch(logAfterError);
  const workerCtx = ctx.workerCtx;
  if (!workerCtx) {
    // No waitUntil (tests, or weird invocation path): the task still runs as
    // a best effort. The promise may be dropped if the request ends before
    // it settles, which is the same failure mode Next exhibits when after()
    // is called outside an HTTP request.
    return;
  }
  try {
    workerCtx.waitUntil(pending);
  } catch (err) {
    // waitUntil can refuse (e.g. called after the request's IoContext is
    // gone). The task is already running; never throw into the caller.
    logAfterError(err);
  }
}

// ── Next.js public async APIs ────────────────────────────────────────────────
//
// These mirror the Next 15 signatures. Next's compiled page code imports
// from "next/headers"; esbuild's --alias flag (set by the adapter build
// step) redirects those imports to this module so the calls wire through
// our ALS instead of Next's private runtime.

/**
 * The active RequestContext as a Promise: rejects (rather than throws) outside
 * a request scope, the same way the async Next 15 accessors fail.
 *
 * @returns {Promise<RequestContext>}
 */
function contextPromise() {
  return new Promise((resolve) => {
    resolve(getContext());
  });
}

/**
 * contextPromise for a per-visitor accessor: also rejects inside an
 * unstable_cache function, whose result every visitor shares.
 *
 * @param {string} name  The accessor, for the error message.
 * @returns {Promise<RequestContext>}
 */
function visitorContextPromise(name) {
  if (cacheScopeALS.getStore()) {
    return Promise.reject(
      new Error(
        `nextcompile: ${name}() was called inside a function cached with unstable_cache(). ` +
          "The cached result is shared by every visitor, so it cannot depend on this one. " +
          `Call ${name}() outside the cached function and pass the value in as an argument.`,
      ),
    );
  }
  return contextPromise();
}

/**
 * Next 15: async. Returns a RequestCookies-like object for reading the
 * incoming Cookie header, and a ResponseCookies-like API for setting
 * cookies on the response.
 *
 * @returns {Promise<RequestCookiesImpl>}
 */
export function cookies() {
  return visitorContextPromise("cookies").then((ctx) => new RequestCookiesImpl(ctx));
}

/**
 * Next 15: async. Returns a read-only Headers view of the incoming
 * request headers. Mutation methods throw — matching Next's semantics,
 * which warn then no-op in dev and throw in prod.
 *
 * @returns {Promise<ReadonlyHeadersImpl>}
 */
export function headers() {
  return visitorContextPromise("headers").then((ctx) => new ReadonlyHeadersImpl(ctx.request.headers));
}

/**
 * @typedef {object} DraftMode
 * @property {boolean} isEnabled
 * @property {() => void} enable
 * @property {() => void} disable
 */

/**
 * Next 15: async. Returns a DraftMode handle with enable()/disable()/isEnabled.
 * enable() sets the __prerender_bypass cookie to the build's previewModeId,
 * with the attributes Next uses in production (SameSite=None so a CMS can
 * preview the site in an iframe); the dispatcher applies it on response build.
 *
 * @returns {Promise<DraftMode>}
 */
export function draftMode() {
  return contextPromise().then((ctx) => ({
    get isEnabled() {
      return ctx.draft.enabled;
    },
    enable() {
      if (!previewModeId) {
        throw new Error(
          "draftMode().enable(): this build has no previewModeId (prerender-manifest.json), " +
            "so a draft-mode cookie could not be verified. Rebuild and redeploy.",
        );
      }
      ctx.draft.enabled = true;
      ctx.setCookies.push(`${DRAFT_COOKIE}=${previewModeId}; Path=/; HttpOnly; SameSite=None; Secure`);
    },
    disable() {
      ctx.draft.enabled = false;
      ctx.setCookies.push(`${DRAFT_COOKIE}=; Path=/; HttpOnly; SameSite=None; Secure; Max-Age=0`);
    },
  }));
}

// ── Cookie parsing ───────────────────────────────────────────────────────────

/**
 * decodeURIComponent that never throws: a malformed escape (`%zz`, a lone
 * `%`) comes from the client, so it must not crash the render. The raw
 * text is returned instead, like Next's own cookie parser.
 *
 * @param {string} s
 * @returns {string}
 */
function safeDecode(s) {
  try {
    return decodeURIComponent(s);
  } catch {
    return s;
  }
}

/**
 * Parse a Cookie request header into name → value exactly as Next's
 * RequestCookies does (@edge-runtime/cookies parseCookie), which is what a
 * compiled middleware.ts reads: pieces split on "; ", the LAST occurrence of
 * a name wins, a piece without "=" is that name with the value "true", the
 * name is taken as written and the value percent-decoded, and a value with a
 * malformed escape is skipped (an earlier one of that name stays). Values may
 * contain "=" (base64, JWTs). First-wins let `s=attacker; s=victim` pass a
 * middleware that checked s=victim while cookies() handed the page
 * "attacker".
 *
 * @param {string | null | undefined} header
 * @returns {Map<string, string>}
 */
export function parseCookieHeader(header) {
  /** @type {Map<string, string>} */
  const map = new Map();
  if (!header) return map;
  for (const piece of header.split(/; */)) {
    if (!piece) continue;
    const idx = piece.indexOf("=");
    if (idx < 0) {
      map.set(piece, "true");
      continue;
    }
    try {
      map.set(piece.slice(0, idx), decodeURIComponent(piece.slice(idx + 1)));
    } catch {
      // Next drops a value it cannot decode.
    }
  }
  return map;
}

/**
 * The cookie name a Set-Cookie value sets: the text before its first "=".
 *
 * @param {string} setCookie
 * @returns {string}
 */
function setCookieName(setCookie) {
  return setCookie.slice(0, setCookie.indexOf("="));
}

/**
 * Apply one Set-Cookie value we generated (see RequestCookiesImpl.set) to a
 * name → value view: one that expires the cookie (`Max-Age` <= 0, or an
 * `Expires` in the past, which is how Next's delete() writes it) deletes,
 * anything else sets.
 *
 * @param {Map<string, string>} map
 * @param {string} setCookie
 */
function applySetCookie(map, setCookie) {
  const [pair = "", ...attrs] = setCookie.split(/;\s*/);
  const idx = pair.indexOf("=");
  if (idx <= 0) return;
  const name = pair.slice(0, idx);
  const value = safeDecode(pair.slice(idx + 1));
  if (attrs.some(expiresCookie)) map.delete(name);
  else map.set(name, value);
}

/**
 * Whether one Set-Cookie attribute makes the browser drop the cookie.
 *
 * @param {string} attr
 * @returns {boolean}
 */
function expiresCookie(attr) {
  const maxAge = /^max-age=(.*)$/i.exec(attr);
  if (maxAge) return Number(maxAge[1]) <= 0;
  const expires = /^expires=(.*)$/i.exec(attr);
  return expires !== null && Date.parse(String(expires[1])) <= Date.now();
}

// ── Implementations ──────────────────────────────────────────────────────────

/**
 * The options cookies().set() takes (Next's ResponseCookie minus name/value).
 *
 * @typedef {object} CookieOptions
 * @property {string} [path]  Defaults to "/".
 * @property {string} [domain]
 * @property {number} [maxAge]  Seconds; a non-zero value also sets Expires, as in Next.
 * @property {Date | number} [expires]  Date or epoch milliseconds.
 * @property {boolean} [httpOnly]
 * @property {boolean} [secure]
 * @property {"lax" | "strict" | "none" | boolean} [sameSite]  Written as given.
 * @property {boolean} [partitioned]
 * @property {"low" | "medium" | "high"} [priority]
 */

/**
 * @typedef {CookieOptions & { name: string, value?: string }} CookieInit
 */

/**
 * @typedef {{ name: string, value: string }} Cookie
 */

/**
 * Serialize a cookie exactly as Next's cookies().set() does: Next's
 * normalizeCookie (a non-zero maxAge sets Expires, Path defaults to "/") then
 * @edge-runtime/cookies stringifyCookie (the name as given, the value
 * percent-encoded, only the attributes the caller passed, in its order).
 *
 * @param {string} name
 * @param {string | undefined} value
 * @param {CookieOptions} opts
 * @returns {string}
 */
function stringifyCookie(name, value, opts) {
  let expires = typeof opts.expires === "number" ? new Date(opts.expires) : opts.expires;
  if (opts.maxAge) expires = new Date(Date.now() + opts.maxAge * 1000);
  const path = opts.path ?? "/";
  const attrs = [
    path && `Path=${path}`,
    expires && `Expires=${expires.toUTCString()}`,
    typeof opts.maxAge === "number" && `Max-Age=${String(opts.maxAge)}`,
    opts.domain && `Domain=${opts.domain}`,
    opts.secure && "Secure",
    opts.httpOnly && "HttpOnly",
    opts.sameSite && `SameSite=${String(opts.sameSite)}`,
    opts.partitioned && "Partitioned",
    opts.priority && `Priority=${opts.priority}`,
  ].filter((a) => typeof a === "string" && a !== "");
  const pair = `${name}=${encodeURIComponent(value ?? "")}`;
  return attrs.length === 0 ? pair : `${pair}; ${attrs.join("; ")}`;
}

class RequestCookiesImpl {
  /** @param {RequestContext} ctx */
  constructor(ctx) {
    /** @private */
    this._ctx = ctx;
  }

  /**
   * The request's cookies with this request's own cookies().set()/delete()
   * calls applied on top, so a read after a write sees the write (Next's
   * behaviour). Derived from ctx.setCookies, which every cookies() handle
   * of this request shares.
   *
   * @private
   * @returns {Map<string, string>}
   */
  _view() {
    const map = parseCookieHeader(this._ctx.request.headers.get("cookie"));
    for (const sc of this._ctx.setCookies) applySetCookie(map, sc);
    return map;
  }

  get size() {
    return this._view().size;
  }

  /**
   * @param {string | { name: string }} nameOrCookie
   * @returns {Cookie | undefined}
   */
  get(nameOrCookie) {
    const name = typeof nameOrCookie === "string" ? nameOrCookie : nameOrCookie.name;
    const v = this._view().get(name);
    return v === undefined ? undefined : { name, value: v };
  }

  /**
   * @param {string} name
   * @returns {boolean}
   */
  has(name) {
    return this._view().has(name);
  }

  /**
   * @param {string | { name: string }} [nameOrCookie]  Omit for every cookie.
   * @returns {Cookie[]}
   */
  getAll(nameOrCookie) {
    const view = this._view();
    const name = typeof nameOrCookie === "object" ? nameOrCookie.name : nameOrCookie;
    if (!name) {
      return [...view].map(([n, value]) => ({ name: n, value }));
    }
    const v = view.get(name);
    return v === undefined ? [] : [{ name, value: v }];
  }

  /**
   * Next accepts both `set(name, value, options?)` and `set({ name, value, ...options })`.
   *
   * @param {string | CookieInit} nameOrInit
   * @param {string} [value]
   * @param {CookieOptions} [options]
   * @returns {this}
   */
  set(nameOrInit, value, options = {}) {
    /** @type {string} */
    let name;
    /** @type {CookieOptions} */
    let opts;
    if (typeof nameOrInit === "object") {
      const { name: n, value: v, ...rest } = nameOrInit;
      name = n;
      value = v;
      opts = rest;
    } else {
      name = nameOrInit;
      opts = options;
    }
    // One Set-Cookie per name, like Next's ResponseCookies map: setting a
    // name again replaces the earlier value in place.
    const cookie = stringifyCookie(name, value, opts);
    const jar = this._ctx.setCookies;
    const at = jar.findIndex((sc) => setCookieName(sc) === name);
    if (at < 0) jar.push(cookie);
    else jar[at] = cookie;
    return this;
  }

  /**
   * @param {string | CookieInit} nameOrInit
   * @param {CookieOptions} [options]
   * @returns {this}
   */
  delete(nameOrInit, options = {}) {
    // Next's ResponseCookies.delete: an empty value that expired at the epoch.
    const expired = new Date(0);
    if (typeof nameOrInit === "object") {
      const { name, ...rest } = nameOrInit;
      return this.set(name, "", { ...rest, expires: expired });
    }
    return this.set(nameOrInit, "", { ...options, expires: expired });
  }
}

const READONLY_HEADERS_MESSAGE =
  "headers() returns a read-only Headers. Set response headers on the Response object instead.";

class ReadonlyHeadersImpl {
  /** @param {Headers} h */
  constructor(h) {
    /** @private */
    this._h = h;
  }
  /** @param {string} name */
  get(name) {
    return this._h.get(name);
  }
  /** @param {string} name */
  has(name) {
    return this._h.has(name);
  }
  keys() {
    return this._h.keys();
  }
  values() {
    return this._h.values();
  }
  entries() {
    return this._h.entries();
  }
  /** @param {(value: string, key: string, parent: Headers) => void} cb */
  forEach(cb) {
    this._h.forEach(cb);
  }
  [Symbol.iterator]() {
    return this._h.entries();
  }
  // Mutation methods — match Next's runtime error.
  /** @returns {never} */
  append() {
    throw new Error(READONLY_HEADERS_MESSAGE);
  }
  /** @returns {never} */
  set() {
    throw new Error(READONLY_HEADERS_MESSAGE);
  }
  /** @returns {never} */
  delete() {
    throw new Error(READONLY_HEADERS_MESSAGE);
  }
}
