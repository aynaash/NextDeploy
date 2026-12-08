// @ts-check
// The legacy dispatcher against Next's REAL compiled Node-runtime middleware:
// the proxy.ts of a Next 16.0.10 build (nextdeployfrontend), compiled to
// .next/server/middleware.js plus its chunks, in
// shared/nextcompile/testdata/fixtures/next16-node-middleware. The proxy chunk
// is trimmed to the modules a request evaluates; the next/* files it requires
// are Next 16.0.10's own, except the two the Worker bundle aliases to
// next_shims/async_storages.mjs (esbuild.go legacyShimAliases) and a stand-in
// for the 1 MB app-page-turbo runtime (see that file).
//
// Bug (1): the dispatcher called the module's default export as
// default(request, event), but Next's compiled middleware exports the adapter
// wrapper, which takes ({ request: { url, headers, method, nextConfig, … } })
// and returns { response, waitUntil }. Reading opts.request.url off a Request
// threw, so every request the matcher selected was a 500.
import { test, mock } from "node:test";
import assert from "node:assert/strict";
import { registerHooks } from "node:module";
import { AsyncLocalStorage } from "node:async_hooks";

import { dispatch } from "./dispatcher.mjs";

const fixture = new URL("../testdata/fixtures/next16-node-middleware/", import.meta.url);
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

// The matcher Next 16.0.10 wrote for this proxy into functions-config-manifest.json.
const REAL_MATCHER =
  "^(?:\\/(_next\\/data\\/[^/]{1,}))?(?:\\/((?!_next\\/static|_next\\/image|favicon.ico).*))(\\.json)?[\\/#\\?]?$";

/**
 * @param {Partial<import("./dispatcher.mjs").Manifest>} [manifest]
 * @returns {DispatchTables}
 */
function tablesWithRealProxy(manifest = {}) {
  return {
    manifest: { routes: {}, isr: {}, middleware: { matchers: [{ pattern: REAL_MATCHER }] }, ...manifest },
    staticTable: {
      "/page": {
        kind: "page",
        load: () =>
          Promise.resolve({
            /** @param {Request} r */
            default: (r) => new Response(`<p>page ${r.method} ${r.headers.get("cookie") ?? ""}</p>`, { headers: { "content-type": "text/html" } }),
          }),
      },
      "/api/echo": {
        kind: "api",
        load: () => Promise.resolve({ POST: async (/** @type {Request} */ r) => new Response(await r.text()) }),
      },
    },
    dynamicTable: [],
    middlewareRef: { compiled: ".next/server/middleware.js", load: loadRealMiddleware },
  };
}

/** @returns {{ waitUntil: (p: Promise<unknown>) => void, pending: Promise<unknown>[] }} */
function fakeCtx() {
  /** @type {Promise<unknown>[]} */
  const pending = [];
  return { pending, waitUntil: (p) => void pending.push(p) };
}

void test("Next's compiled proxy runs: NextResponse.next() reaches the page with the proxy's header", async () => {
  const ctx = fakeCtx();
  const res = await dispatch(
    new Request("https://app.test/page", { headers: { cookie: "a=1" } }),
    {},
    ctx,
    tablesWithRealProxy(),
  );
  assert.equal(res.status, 200);
  assert.equal(await res.text(), "<p>page GET a=1</p>");
  // The real proxy: `NextResponse.next(); headers.set("x-powered-by", "nextdeploy-frontend")`.
  assert.equal(res.headers.get("x-powered-by"), "nextdeploy-frontend");
  assert.equal(res.headers.get("x-middleware-next"), null, "Next's control header stays internal");
  await Promise.all(ctx.pending);
});

void test("Next's compiled proxy under basePath, and a POST body still reaches the handler", async () => {
  const t = tablesWithRealProxy({ basePath: "/docs", middleware: { matchers: [{ pattern: "^/docs" + REAL_MATCHER.slice(1) }] } });
  const page = await dispatch(new Request("https://app.test/docs/page"), {}, fakeCtx(), t);
  assert.equal(page.status, 200);
  assert.equal(page.headers.get("x-powered-by"), "nextdeploy-frontend");
  const post = await dispatch(new Request("https://app.test/docs/api/echo", { method: "POST", body: "payload" }), {}, fakeCtx(), t);
  assert.equal(await post.text(), "payload");
  assert.equal(post.headers.get("x-powered-by"), "nextdeploy-frontend");
});

void test("a path the real matcher excludes never loads the proxy", async () => {
  let loads = 0;
  const t = tablesWithRealProxy();
  t.middlewareRef = { load: () => { loads++; return loadRealMiddleware(); } };
  const res = await dispatch(new Request("https://app.test/_next/static/x.js"), {}, fakeCtx(), t);
  assert.equal(res.status, 404);
  assert.equal(loads, 0);
});

// An Edge-runtime webpack middleware.js only pushes onto self._ENTRIES and
// exports nothing callable. Skipping it would serve every page without the
// app's auth checks, so the request fails closed.
void test("a middleware module with nothing callable fails closed with a 500 and a clear log", async () => {
  const error = mock.method(console, "error", () => undefined);
  try {
    const t = tablesWithRealProxy();
    t.middlewareRef = { compiled: ".next/server/middleware.js", load: () => Promise.resolve({ default: {} }) };
    const res = await dispatch(new Request("https://app.test/page"), {}, fakeCtx(), t);
    assert.equal(res.status, 500);
    assert.notEqual(await res.text(), "<p>page GET </p>");
    const logged = error.mock.calls.map((c) => c.arguments.map(String).join(" ")).join("\n");
    assert.match(logged, /\.next\/server\/middleware\.js exports no callable middleware/);
    assert.match(logged, /_ENTRIES/);
  } finally {
    error.mock.restore();
  }
});
