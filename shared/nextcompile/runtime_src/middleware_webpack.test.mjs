// @ts-check
// The legacy dispatcher against Next's REAL webpack-compiled Node-runtime
// middleware. The legacy engine only ever runs webpack builds, so this is the
// middleware it actually meets in production: proxy.ts of a Next 16.0.10 app
// built with `next build --webpack`, compiled to .next/server/middleware.js
// plus its webpack-runtime.js, in
// shared/nextcompile/testdata/fixtures/next16-webpack-middleware (proxy.js
// there is the source; each path exercises one middleware behaviour). The
// next/* files it requires are Next 16.0.10's own, except the two the Worker
// bundle aliases to next_shims/async_storages.mjs (esbuild.go
// legacyShimAliases) and a stand-in for the 500 kB app-page runtime (see that
// file).
import { test, mock } from "node:test";
import assert from "node:assert/strict";
import { registerHooks } from "node:module";
import { AsyncLocalStorage } from "node:async_hooks";

import { dispatch } from "./dispatcher.mjs";
import { sourceToRegex } from "./middleware_match.mjs";

const fixture = new URL("../testdata/fixtures/next16-webpack-middleware/", import.meta.url);
const asyncStoragesShim = new URL("./next_shims/async_storages.mjs", import.meta.url).href;
const SHIMMED = new Set([
  "next/dist/server/app-render/work-async-storage.external.js",
  "next/dist/server/app-render/after-task-async-storage.external.js",
]);

registerHooks({
  resolve(specifier, context, nextResolve) {
    if (SHIMMED.has(specifier)) return { url: asyncStoragesShim, shortCircuit: true };
    if (specifier.startsWith("next/")) {
      const file = specifier.endsWith(".js") ? specifier : `${specifier}/index.js`;
      return { url: new URL(file, fixture).href, shortCircuit: true };
    }
    return nextResolve(specifier, context);
  },
});

// What the Worker banner (cloudflare adapter shims.go) installs; Next's
// async-local-storage.js reads it at module load.
const g = /** @type {{ AsyncLocalStorage?: unknown }} */ (globalThis);
g.AsyncLocalStorage ??= AsyncLocalStorage;

/** @typedef {import("./dispatcher.mjs").DispatchTables} DispatchTables */
/** @typedef {import("./dispatcher.mjs").CompiledModule} CompiledModule */

/** @returns {Promise<CompiledModule>} the module namespace import() gives the Worker bundle */
function loadRealMiddleware() {
  const href = new URL("server/middleware.js", fixture).href;
  return /** @type {Promise<CompiledModule>} */ (import(href));
}

// The matcher Next 16.0.10 wrote for this proxy ("/:path*") into
// functions-config-manifest.json.
const REAL_MATCHER =
  "^(?:\\/(_next\\/data\\/[^/]{1,}))?(?:\\/((?:[^\\/#\\?]+?)(?:\\/(?:[^\\/#\\?]+?))*))?(\\.json)?[\\/#\\?]?$";

/**
 * A page that prints what reached it.
 * @param {string} name
 * @returns {import("./dispatcher.mjs").RouteEntry}
 */
function echoPage(name) {
  return {
    kind: "page",
    load: () =>
      Promise.resolve({
        /** @param {Request} r */
        default: (r) =>
          new Response(
            `${name} ${new URL(r.url).pathname} cookie=${r.headers.get("cookie") ?? ""} ` +
              `x-from-mw=${r.headers.get("x-from-mw") ?? ""} x-injected=${r.headers.get("x-injected") ?? ""}`,
            { headers: { "content-type": "text/html" } },
          ),
      }),
  };
}

/**
 * @param {Partial<import("./dispatcher.mjs").Manifest>} [manifest]
 * @returns {DispatchTables}
 */
function tablesWithRealProxy(manifest = {}) {
  return {
    manifest: { routes: {}, isr: {}, middleware: { matchers: [{ pattern: REAL_MATCHER }] }, ...manifest },
    staticTable: {
      "/page": echoPage("page"),
      "/other": echoPage("other"),
      "/admin": echoPage("SECRET admin"),
      "/admin/settings": echoPage("SECRET settings"),
      "/mw/next-cookie": echoPage("next-cookie"),
      "/mw/headers-cookies": echoPage("headers-cookies"),
      "/mw/request-headers": echoPage("request-headers"),
      "/api/echo": {
        kind: "api",
        load: () => Promise.resolve({ POST: async (/** @type {Request} */ r) => new Response(await r.text()) }),
      },
    },
    dynamicTable: [
      {
        route: "/admin/[...rest]",
        paramNames: ["rest"],
        kind: "page",
        load: () => Promise.resolve({ default: () => new Response("SECRET catch-all", { headers: { "content-type": "text/html" } }) }),
      },
    ],
    middlewareRef: { compiled: ".next/server/middleware.js", load: loadRealMiddleware },
  };
}

/** @returns {{ waitUntil: (p: Promise<unknown>) => void, pending: Promise<unknown>[] }} */
function fakeCtx() {
  /** @type {Promise<unknown>[]} */
  const pending = [];
  return { pending, waitUntil: (p) => void pending.push(p) };
}

/**
 * Dispatch and follow same-origin redirects the way a browser does, up to 5.
 * @param {string} url
 * @param {DispatchTables} t
 * @returns {Promise<{ res: Response, hops: string[] }>}
 */
async function follow(url, t) {
  /** @type {string[]} */
  const hops = [];
  let res = await dispatch(new Request(url), {}, fakeCtx(), t);
  while ([307, 308].includes(res.status) && hops.length < 5) {
    const location = res.headers.get("location") ?? "";
    hops.push(location);
    res = await dispatch(new Request(new URL(location, url)), {}, fakeCtx(), t);
  }
  return { res, hops };
}

/**
 * The response headers whose name starts with x-middleware-.
 * @param {Response} res
 * @returns {string[]}
 */
function internalHeaders(res) {
  return [...res.headers.keys()].filter((k) => k.startsWith("x-middleware-"));
}

void test("webpack proxy: NextResponse.next() reaches the page with the proxy's header", async () => {
  const ctx = fakeCtx();
  const res = await dispatch(new Request("https://app.test/page", { headers: { cookie: "a=1" } }), {}, ctx, tablesWithRealProxy());
  assert.equal(res.status, 200);
  assert.match(await res.text(), /^page \/page cookie=a=1 /);
  assert.equal(res.headers.get("x-powered-by"), "nextdeploy-webpack");
  assert.deepEqual(internalHeaders(res), []);
  await Promise.all(ctx.pending);
});

void test("webpack proxy under basePath, and a POST body still reaches the handler", async () => {
  const t = tablesWithRealProxy({ basePath: "/docs", middleware: { matchers: [{ pattern: "^/docs" + REAL_MATCHER.slice(1) }] } });
  const page = await dispatch(new Request("https://app.test/docs/page"), {}, fakeCtx(), t);
  assert.equal(page.status, 200);
  assert.equal(page.headers.get("x-powered-by"), "nextdeploy-webpack");
  const post = await dispatch(new Request("https://app.test/docs/api/echo", { method: "POST", body: "payload" }), {}, fakeCtx(), t);
  assert.equal(await post.text(), "payload");
  assert.equal(post.headers.get("x-powered-by"), "nextdeploy-webpack");
});

void test("webpack proxy: a path the matcher excludes never loads the proxy", async () => {
  let loads = 0;
  const t = tablesWithRealProxy({ middleware: { matchers: [{ pattern: sourceToRegex("/mw/:path*", "") ?? "" }] } });
  t.middlewareRef = {
    load: () => {
      loads++;
      return loadRealMiddleware();
    },
  };
  const res = await dispatch(new Request("https://app.test/page"), {}, fakeCtx(), t);
  assert.equal(res.status, 200);
  assert.equal(loads, 0);
});

// Round 6 #1. Next's base-server 308s any URL with "//" (or "\") in its path
// to the collapsed spelling before middleware runs. The legacy router routed
// "/admin//" as "/admin" while the "/admin/:path*" matcher saw "/admin//" and
// did not match: the proxy's auth check was skipped and the page served.
void test("webpack proxy: repeated slashes never route around the matcher", async () => {
  const pattern = sourceToRegex("/admin/:path*", "") ?? "";
  for (const trailingSlash of [false, true]) {
    const t = tablesWithRealProxy({ trailingSlash, middleware: { matchers: [{ pattern }] } });
    for (const path of ["/admin//", "/admin/settings///", "/admin//x", "//admin", "/admin///settings"]) {
      const first = await dispatch(new Request(`https://app.test${path}?q=1`), {}, fakeCtx(), t);
      assert.equal(first.status, 308, `${path} (trailingSlash ${String(trailingSlash)})`);
      assert.doesNotMatch(first.headers.get("location") ?? "", /\/\/(?!app\.test)/, `${path} redirects to a collapsed path`);
      assert.match(first.headers.get("location") ?? "", /\?q=1$/, "the query is kept");
      const { res } = await follow(`https://app.test${path}`, t);
      assert.equal(res.status, 401, `${path} (trailingSlash ${String(trailingSlash)}) must reach the proxy`);
      assert.equal(await res.text(), "DENIED");
    }
  }
});

// Round 6 #2. NextResponse.redirect() / NextResponse.json() with cookies are
// final answers whose x-middleware-set-cookie copy of the cookies was sent to
// the browser: an HttpOnly cookie readable in a response header.
void test("webpack proxy: final responses carry no x-middleware-* header and split cookies", async () => {
  const redirect = await dispatch(new Request("https://app.test/mw/redirect"), {}, fakeCtx(), tablesWithRealProxy());
  assert.equal(redirect.status, 307);
  assert.equal(redirect.headers.get("location"), "https://app.test/page");
  assert.deepEqual(internalHeaders(redirect), []);
  assert.deepEqual(redirect.headers.getSetCookie(), ["session=SECRET; Path=/; HttpOnly", "theme=dark; Path=/"]);

  const json = await dispatch(new Request("https://app.test/mw/json"), {}, fakeCtx(), tablesWithRealProxy());
  assert.equal(json.status, 401);
  assert.deepEqual(await json.json(), { ok: false });
  assert.deepEqual(internalHeaders(json), []);
  assert.deepEqual(json.headers.getSetCookie(), ["t=x; Path=/; HttpOnly"]);
});

// Round 6 #4a. cookies().set() in a proxy makes Next's adapter call
// headers.set("set-cookie", [..]), one comma-joined value; Next splits it
// (splitCookiesString) and so must the dispatcher, or the browser gets one
// mangled cookie.
void test("webpack proxy: cookies() set in the proxy reach the client as separate Set-Cookie headers", async () => {
  const res = await dispatch(
    new Request("https://app.test/mw/headers-cookies", { headers: { cookie: "z=9" } }),
    {},
    fakeCtx(),
    tablesWithRealProxy(),
  );
  assert.equal(res.status, 200);
  assert.deepEqual(res.headers.getSetCookie(), ["a=1; Path=/", "b=2; Path=/; HttpOnly"]);
  assert.match(await res.text(), /^headers-cookies \/mw\/headers-cookies cookie=z=9 /);
});

// Round 6 #4b. NextResponse.next() with cookies: Next merges them into the
// request the page renders (request-store mergeMiddlewareCookies) and copies
// the proxy's response headers onto that request too (resolve-routes).
void test("webpack proxy: next() cookies and headers are visible to the page, Expires commas intact", async () => {
  const res = await dispatch(
    new Request("https://app.test/mw/next-cookie", { headers: { cookie: "z=9; mw=old" } }),
    {},
    fakeCtx(),
    tablesWithRealProxy(),
  );
  assert.equal(res.status, 200);
  assert.equal(await res.text(), "next-cookie /mw/next-cookie cookie=z=9; mw=1; mw2=2 x-from-mw=yes x-injected=");
  assert.equal(res.headers.get("x-from-mw"), "yes");
  assert.deepEqual(res.headers.getSetCookie(), ["mw=1; Path=/", "mw2=2; Path=/; Expires=Thu, 01 Jan 1970 00:00:00 GMT; HttpOnly"]);
  assert.deepEqual(internalHeaders(res), []);
});

void test("webpack proxy: NextResponse.next({ request: { headers } }) reaches the page", async () => {
  const res = await dispatch(new Request("https://app.test/mw/request-headers"), {}, fakeCtx(), tablesWithRealProxy());
  assert.equal(res.status, 200);
  assert.match(await res.text(), /x-injected=from-proxy$/);
  assert.deepEqual(internalHeaders(res), []);
});

void test("webpack proxy: a rewrite lands on its target with the proxy's cookie", async () => {
  const res = await dispatch(new Request("https://app.test/mw/rewrite"), {}, fakeCtx(), tablesWithRealProxy());
  assert.equal(res.status, 200);
  assert.match(await res.text(), /^other \/other /);
  assert.deepEqual(res.headers.getSetCookie(), ["rw=1; Path=/"]);
  assert.deepEqual(internalHeaders(res), []);
});

// Round 6 #6. With i18n, Next's adapter rewrites to the locale-prefixed URL
// (NextURL forceLocale): "/other" comes back as "/en/other". The legacy
// router has no locale routing, so every rewrite 404ed.
void test("webpack proxy: a rewrite in an i18n app is routed without the locale prefix", async () => {
  const t = tablesWithRealProxy({ i18n: { defaultLocale: "en", locales: ["en", "fr"] } });
  const res = await dispatch(new Request("https://app.test/mw/rewrite"), {}, fakeCtx(), t);
  assert.equal(res.status, 200);
  assert.match(await res.text(), /^other \/other /);
});

void test("webpack proxy: a proxy that reads the body answers; one that ignores it leaves it to the route", async () => {
  const read = await dispatch(new Request("https://app.test/mw/read-body", { method: "POST", body: "12345" }), {}, fakeCtx(), tablesWithRealProxy());
  assert.equal(await read.text(), "middleware read 5");
  const echo = await dispatch(new Request("https://app.test/api/echo", { method: "POST", body: "abc" }), {}, fakeCtx(), tablesWithRealProxy());
  assert.equal(await echo.text(), "abc");
});

// Round 6 #12. The legacy engine's own refusal for a module it cannot call.
void test("webpack proxy: a middleware module with nothing callable fails closed with a 500", async () => {
  const error = mock.method(console, "error", () => undefined);
  try {
    const t = tablesWithRealProxy();
    t.middlewareRef = { compiled: ".next/server/middleware.js", load: () => Promise.resolve({ default: {} }) };
    const res = await dispatch(new Request("https://app.test/page"), {}, fakeCtx(), t);
    assert.equal(res.status, 500);
    const logged = error.mock.calls.map((c) => c.arguments.map(String).join(" ")).join("\n");
    assert.match(logged, /exports no callable middleware/);
  } finally {
    error.mock.restore();
  }
});
