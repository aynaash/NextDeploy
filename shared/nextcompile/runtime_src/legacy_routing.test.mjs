// @ts-check
// The legacy engine's routing layer around middleware, public files and the
// prerendered-page cache, against what Next's own server does for the same
// request. Each test names the review finding it covers (round 6).
import { test, mock } from "node:test";
import assert from "node:assert/strict";

import { dispatch } from "./dispatcher.mjs";
import { sourceToRegex } from "./middleware_match.mjs";
import { revalidatePath } from "./cache.mjs";

/** @typedef {import("./dispatcher.mjs").DispatchTables} DispatchTables */
/** @typedef {import("./dispatcher.mjs").CompiledModule} CompiledModule */

/** @returns {{ waitUntil: (p: Promise<unknown>) => void, pending: Promise<unknown>[] }} */
function fakeCtx() {
  /** @type {Promise<unknown>[]} */
  const pending = [];
  return { pending, waitUntil: (p) => void pending.push(p) };
}

/**
 * A page that prints what reached it.
 * @param {string} name
 * @returns {import("./dispatcher.mjs").RouteEntry}
 */
function page(name) {
  return {
    kind: "page",
    load: () =>
      Promise.resolve({
        /** @param {Request} r */
        default: (r) =>
          new Response(`${name} ${new URL(r.url).pathname}${new URL(r.url).search} cookie=${r.headers.get("cookie") ?? ""}`, {
            headers: { "content-type": "text/html" },
          }),
      }),
  };
}

/**
 * @param {Partial<DispatchTables>} [over]
 * @returns {DispatchTables}
 */
function tables(over = {}) {
  return { manifest: { routes: { ssg: {}, isr: {} }, isr: {} }, staticTable: {}, dynamicTable: [], ...over };
}

/**
 * A compiled middleware module whose adapter (Next's default export) returns
 * the response fn builds, or next() when fn returns nothing.
 * @param {(params: { request: { url: string, method: string, headers: Record<string, string>, body?: ReadableStream<Uint8Array> } }) => Response | undefined | Promise<Response | undefined>} fn
 * @returns {import("./dispatcher.mjs").MiddlewareRef}
 */
function adapterRef(fn) {
  return {
    load: () =>
      Promise.resolve({
        /** @param {{ request: { url: string, method: string, headers: Record<string, string> } }} params */
        default: async (params) => ({
          response: (await fn(params)) ?? new Response(null, { headers: { "x-middleware-next": "1" } }),
        }),
      }),
  };
}

/** @returns {import("./dispatcher.mjs").MiddlewareRef} a proxy that denies everything it runs for */
function denyAll() {
  return adapterRef(() => new Response("DENIED", { status: 401 }));
}

/**
 * @typedef {{ body: string, customMetadata?: Record<string, string> }} StoredObject
 */

/**
 * An R2 bucket over a Map (etag = body).
 * @param {Map<string, StoredObject>} store
 * @returns {R2Bucket}
 */
function fakeR2(store) {
  const bucket = {
    /** @param {string} key */
    get(key) {
      const hit = store.get(key);
      if (!hit) return Promise.resolve(null);
      return Promise.resolve({
        body: hit.body,
        size: hit.body.length,
        httpEtag: `"${String(hit.body.length)}"`,
        customMetadata: hit.customMetadata,
        writeHttpMetadata: () => undefined,
      });
    },
    /** @param {string} key */
    head(key) {
      const hit = store.get(key);
      return Promise.resolve(hit ? { etag: hit.body, customMetadata: hit.customMetadata ?? {} } : null);
    },
    /**
     * @param {string} key
     * @param {ArrayBuffer} bytes
     * @param {{ customMetadata?: Record<string, string>, onlyIf?: { etagMatches?: string, etagDoesNotMatch?: string } }} opts
     */
    put(key, bytes, opts) {
      const want = opts.onlyIf?.etagMatches;
      if (want !== undefined && store.get(key)?.body !== want) return Promise.resolve(null);
      if (opts.onlyIf?.etagDoesNotMatch === "*" && store.has(key)) return Promise.resolve(null);
      const body = new TextDecoder().decode(bytes);
      store.set(key, { body, ...(opts.customMetadata ? { customMetadata: opts.customMetadata } : {}) });
      return Promise.resolve({ key, etag: body });
    },
  };
  return /** @type {R2Bucket} */ (/** @type {unknown} */ (bucket));
}

// --- #1: repeated slashes, and every other spelling the router normalizes ---

void test("#1 a path with repeated slashes 308s to the collapsed path before middleware runs", async () => {
  let loads = 0;
  const t = tables({
    manifest: { routes: {}, isr: {}, middleware: { matchers: [{ pattern: sourceToRegex("/admin/:path*", "") ?? "" }] } },
    staticTable: { "/admin": page("SECRET") },
    middlewareRef: {
      load: () => {
        loads++;
        return denyAll().load();
      },
    },
  });
  /** @type {[string, string][]} */
  const cases = [
    ["/admin//", "https://app.test/admin/"],
    ["/admin//x?q=1&r=%2F%2F", "https://app.test/admin/x?q=1&r=%2F%2F"],
    ["//admin", "https://app.test/admin"],
    ["/a///b//c", "https://app.test/a/b/c"],
  ];
  for (const [path, location] of cases) {
    const res = await dispatch(new Request("https://app.test" + path), {}, fakeCtx(), t);
    assert.equal(res.status, 308, path);
    assert.equal(res.headers.get("location"), location, path);
  }
  assert.equal(loads, 0, "the redirect comes before middleware");
});

void test("#1 the repeated-slash redirect keeps basePath, and internal triggers are never redirected", async () => {
  const t = tables({ manifest: { routes: {}, isr: {}, basePath: "/docs" }, staticTable: { "/api/cron": page("cron") } });
  const res = await dispatch(new Request("https://app.test/docs//admin//x"), {}, fakeCtx(), t);
  assert.equal(res.status, 308);
  assert.equal(res.headers.get("location"), "https://app.test/docs/admin/x");

  // A trigger is never a browser: no 308 for it to follow (the run would fail).
  const cron = await dispatch(new Request("http://localhost/docs//api/cron"), {}, fakeCtx(), { ...t, internalTrigger: true });
  assert.notEqual(cron.status, 308);
});

// The public-file server decodes the path to find the R2 key; the matcher
// tested the raw, still-encoded path. "/%70rivate/report.pdf" and
// "/private%2Freport.pdf" are both served as private/report.pdf, so the
// "/private/:path*" proxy must run for them as it does for the plain path.
void test("#1 encoded spellings of a protected public file still run the proxy", async () => {
  const store = new Map([["private/report.pdf", { body: "SECRET PDF" }]]);
  const t = tables({
    manifest: {
      routes: {},
      isr: {},
      publicFiles: ["private/report.pdf"],
      middleware: { matchers: [{ pattern: sourceToRegex("/private/:path*", "") ?? "" }] },
    },
    middlewareRef: denyAll(),
  });
  for (const path of ["/private/report.pdf", "/%70rivate/report.pdf", "/private%2Freport.pdf", "/%70rivate%2freport.pdf"]) {
    const res = await dispatch(new Request("https://app.test" + path), { ASSETS: fakeR2(store) }, fakeCtx(), t);
    assert.equal(res.status, 401, path);
    assert.equal(await res.text(), "DENIED", path);
  }
});

void test("#1 a matcher still matches only what it names: unrelated encoded paths skip the proxy", async () => {
  const t = tables({
    manifest: { routes: {}, isr: {}, middleware: { matchers: [{ pattern: sourceToRegex("/private/:path*", "") ?? "" }] } },
    staticTable: { "/public": page("public") },
    middlewareRef: denyAll(),
  });
  const res = await dispatch(new Request("https://app.test/public"), {}, fakeCtx(), t);
  assert.equal(res.status, 200);
  const odd = await dispatch(new Request("https://app.test/%E0%A4%A"), {}, fakeCtx(), t);
  assert.equal(odd.status, 400, "a malformed escape is Next's 400, before the proxy runs");
});

// --- #2: x-middleware-* never reaches the client --------------------------------

void test("#2 a final middleware response loses every x-middleware-* header", async () => {
  const t = tables({
    staticTable: { "/p": page("p") },
    middlewareRef: adapterRef(
      () =>
        new Response("no", {
          status: 403,
          headers: {
            "x-middleware-set-cookie": "session=SECRET; HttpOnly",
            "x-middleware-request-authorization": "Bearer internal",
            "x-middleware-override-headers": "authorization",
            "x-app": "kept",
          },
        }),
    ),
  });
  const res = await dispatch(new Request("https://app.test/p"), {}, fakeCtx(), t);
  assert.equal(res.status, 403);
  assert.equal(await res.text(), "no");
  assert.deepEqual([...res.headers.keys()].filter((k) => k.startsWith("x-middleware-")), []);
  assert.equal(res.headers.get("x-app"), "kept");
});

// --- #3: the request body is not buffered for middleware ------------------------

void test("#3 the body copy handed to middleware is released once the adapter returns", async () => {
  /** @type {ReadableStream<Uint8Array> | undefined} */
  let stashed;
  const chunk = new Uint8Array(1 << 20);
  let sent = 0;
  const body = new ReadableStream({
    pull(c) {
      if (sent++ >= 32) c.close();
      else c.enqueue(chunk.slice());
    },
  });
  const t = tables({
    staticTable: {
      "/api/up": {
        kind: "api",
        load: () =>
          Promise.resolve({
            POST: async (/** @type {Request} */ r) => {
              let n = 0;
              for await (const c of /** @type {ReadableStream<Uint8Array>} */ (r.body)) n += c.length;
              return new Response(String(n));
            },
          }),
      },
    },
    // Like Next's NextRequest, the middleware keeps a reference to the body
    // it was given without reading it.
    middlewareRef: adapterRef((params) => {
      stashed = params.request.body;
      return undefined;
    }),
  });
  /** @type {RequestInit & { duplex: "half" }} */
  const init = { method: "POST", body, duplex: "half" };
  const res = await dispatch(new Request("https://app.test/api/up", init), {}, fakeCtx(), t);
  assert.equal(await res.text(), String(32 << 20), "the route still reads the whole body");
  assert.ok(stashed, "middleware got a body");
  // Before: the unread middleware branch of the tee held every chunk the
  // route read (32 MB here, 300 MB for a 300 MB upload).
  let retained = 0;
  for await (const c of stashed) retained += c.length;
  assert.equal(retained, 0, "nothing is buffered for the middleware's copy");
});

void test("#3 a body-less request gives middleware no body and is never cloned", async () => {
  /** @type {unknown[]} */
  const bodies = [];
  const t = tables({
    staticTable: { "/api/x": { kind: "api", load: () => Promise.resolve({ DELETE: () => new Response("gone") }) } },
    middlewareRef: adapterRef((params) => {
      bodies.push(params.request.body);
      return undefined;
    }),
  });
  const clone = mock.method(Request.prototype, "clone");
  try {
    const res = await dispatch(new Request("https://app.test/api/x", { method: "DELETE" }), {}, fakeCtx(), t);
    assert.equal(await res.text(), "gone");
  } finally {
    clone.mock.restore();
  }
  assert.deepEqual(bodies, [undefined]);
  assert.equal(clone.mock.callCount(), 0);
});

// --- #4a: compound Set-Cookie on a final response ------------------------------

void test("#4 a comma-joined Set-Cookie on a final middleware response is split like Next's splitCookiesString", async () => {
  const t = tables({
    middlewareRef: adapterRef(() => {
      const res = new Response(null, { status: 307, headers: { location: "https://app.test/login" } });
      res.headers.set("set-cookie", "a=1; Path=/, b=2; Expires=Thu, 01 Jan 1970 00:00:00 GMT; HttpOnly,c=3");
      return res;
    }),
  });
  const res = await dispatch(new Request("https://app.test/x"), {}, fakeCtx(), t);
  assert.equal(res.status, 307);
  assert.deepEqual(res.headers.getSetCookie(), ["a=1; Path=/", "b=2; Expires=Thu, 01 Jan 1970 00:00:00 GMT; HttpOnly", "c=3"]);
});

// --- #5: stale write-back renders only the canonical page ---------------------------

void test("#5 a stale ISR page is re-rendered from a bare GET: the visitor's query and cookies never reach R2", async () => {
  const store = new Map([["blog-r6.html", { body: "<p>build</p>", customMetadata: { revalidatedAt: String(Date.now()) } }]]);
  const t = tables({
    manifest: { routes: { ssg: {}, isr: { "/blog-r6": "/blog-r6.html" } }, isr: { intervals: { "/blog-r6": 3600 } } },
    staticTable: { "/blog-r6": page("blog") },
  });
  // The first request loads the manifest's cache index; then the page goes stale.
  const fresh = await dispatch(new Request("https://app.test/blog-r6"), { ASSETS: fakeR2(store) }, fakeCtx(), t);
  assert.equal(await fresh.text(), "<p>build</p>");
  await revalidatePath("/blog-r6");
  const ctx = fakeCtx();
  const visitor = await dispatch(
    new Request("https://app.test/blog-r6?evil=%3Cscript%3E", { headers: { cookie: "session=alice-secret" } }),
    { ASSETS: fakeR2(store) },
    ctx,
    t,
  );
  const seen = await visitor.text();
  await Promise.all(ctx.pending);
  const persisted = store.get("blog-r6.html")?.body ?? "";
  assert.equal(persisted, "blog /blog-r6 cookie=", "the persisted page is the bare render");
  assert.doesNotMatch(persisted, /evil|alice/);
  assert.doesNotMatch(seen, /alice/, "the visitor is served the page everyone gets");
});

// --- #6: rewrites in an i18n app ------------------------------------------------------

void test("#6 an i18n rewrite target is routed without its locale prefix", async () => {
  /** @type {Record<string, string>} */
  const targets = { "/a": "/en/other", "/b": "/fr/other", "/c": "/FR/other", "/d": "/english/x", "/e": "/en" };
  const t = tables({
    manifest: { routes: {}, isr: {}, i18n: { defaultLocale: "en", locales: ["en", "fr"] } },
    staticTable: { "/other": page("other"), "/english/x": page("english"), "/": page("home") },
    middlewareRef: adapterRef((params) => {
      const path = new URL(params.request.url).pathname;
      const target = targets[path] ?? "/";
      return new Response(null, { headers: { "x-middleware-rewrite": "https://app.test" + target + "?k=v" } });
    }),
  });
  /** @type {Record<string, string>} */
  const want = { "/a": "other /other?k=v", "/b": "other /other?k=v", "/c": "other /other?k=v", "/d": "english /english/x?k=v", "/e": "home /?k=v" };
  for (const [from, body] of Object.entries(want)) {
    const res = await dispatch(new Request("https://app.test" + from), {}, fakeCtx(), t);
    assert.equal(res.status, 200, from);
    assert.equal(await res.text(), body + " cookie=", from);
  }
});

// --- #7: public files before dynamic routes ------------------------------------------

void test("#7 a public file wins over a dynamic route, as in Next's filesystem phase", async () => {
  const store = new Map([
    ["robots.txt", { body: "User-agent: *" }],
    ["CNAME", { body: "example.com" }],
  ]);
  const t = tables({
    manifest: { routes: { ssg: {}, isr: {} }, isr: {}, publicFiles: ["robots.txt", "CNAME"] },
    dynamicTable: [{ route: "/[slug]", paramNames: ["slug"], ...page("dynamic") }],
  });
  /** @type {[string, string][]} */
  const cases = [["/robots.txt", "User-agent: *"], ["/CNAME", "example.com"], ["/other", "dynamic /other cookie="]];
  for (const [path, body] of cases) {
    const res = await dispatch(new Request("https://app.test" + path), { ASSETS: fakeR2(store) }, fakeCtx(), t);
    assert.equal(res.status, 200, path);
    assert.equal(await res.text(), body, path);
  }
});

// --- #8: a prerendered redirect() page keeps its status and Location ---------------------

void test("#8 a prerendered page that redirected at build time is served with its status and Location", async () => {
  const store = new Map([["go.html", { body: "<meta http-equiv=refresh>" }]]);
  const t = tables({
    manifest: {
      routes: { ssg: { "/go": "/go.html" }, isr: {}, initialStatus: { "/go": 307 }, initialHeaders: { "/go": { location: "/" } } },
      isr: {},
    },
  });
  const res = await dispatch(new Request("https://app.test/go"), { ASSETS: fakeR2(store) }, fakeCtx(), t);
  assert.equal(res.status, 307);
  assert.equal(res.headers.get("location"), "/");
});

// --- #10: a hung background render does not wedge revalidation ----------------------------

void test("#10 a background revalidation that never settles stops blocking new ones after a bound", async () => {
  mock.timers.enable({ apis: ["Date"], now: 1_000_000 });
  try {
    const store = new Map([["hang.html", { body: "old", customMetadata: { revalidatedAt: "1" } }]]);
    let renders = 0;
    const t = tables({
      manifest: { routes: { ssg: {}, isr: { "/hang": "/hang.html" } }, isr: { intervals: { "/hang": 1 } } },
      staticTable: {
        "/hang": {
          kind: "page",
          load: () =>
            Promise.resolve({
              default: () => {
                renders++;
                return new Promise(() => undefined); // never settles
              },
            }),
        },
      },
    });
    const env = { ASSETS: fakeR2(store) };
    assert.equal(await (await dispatch(new Request("https://app.test/hang"), env, fakeCtx(), t)).text(), "old");
    await new Promise((r) => setImmediate(r));
    assert.equal(await (await dispatch(new Request("https://app.test/hang"), env, fakeCtx(), t)).text(), "old");
    await new Promise((r) => setImmediate(r));
    assert.equal(renders, 1, "single-flight while the first render is young");
    mock.timers.tick(61_000);
    assert.equal(await (await dispatch(new Request("https://app.test/hang"), env, fakeCtx(), t)).text(), "old");
    await new Promise((r) => setImmediate(r));
    assert.equal(renders, 2, "a render older than the bound no longer blocks a new one");
  } finally {
    mock.timers.reset();
  }
});

// --- #11: cron / queue triggers skip user middleware -------------------------------------------

void test("#11 an internal cron trigger runs its handler without the app's middleware", async () => {
  let loads = 0;
  const t = tables({
    manifest: { routes: {}, isr: {}, middleware: { matchers: [{ pattern: sourceToRegex("/api/:path*", "") ?? "" }] } },
    staticTable: { "/api/cron": { kind: "api", load: () => Promise.resolve({ POST: () => new Response("ran") }) } },
    middlewareRef: {
      load: () => {
        loads++;
        return denyAll().load();
      },
    },
  });
  const cron = await dispatch(new Request("http://localhost/api/cron", { method: "POST", body: "{}" }), {}, fakeCtx(), {
    ...t,
    internalTrigger: true,
  });
  assert.equal(cron.status, 200);
  assert.equal(await cron.text(), "ran");
  assert.equal(loads, 0);
  const browser = await dispatch(new Request("https://app.test/api/cron", { method: "POST", body: "{}" }), {}, fakeCtx(), t);
  assert.equal(browser.status, 401, "a browser request to the same path still goes through the proxy");
});

// --- #13: regenerated HTML is scoped to the build's server code ------------------------------

// assetVersion fingerprints only the mutable R2 assets, so a server-only
// deploy keeps it. The write-back stored the regenerated page in the
// assetVersion release folder, where the next deploy (new server code, same
// assets) served the old code's render. It now goes under cacheVersion
// (Go: CacheVersionForBuild, assetVersion "/" a BUILD_ID hash); the build's
// own prerendered HTML is still read from the assetVersion folder.
void test("#13 a regenerated page is written and read under cacheVersion, never shared with another build", async () => {
  const store = new Map([["_nextdeploy/releases/v1/scoped.html", { body: "<p>build</p>", customMetadata: { revalidatedAt: String(Date.now()) } }]]);
  const manifest = (/** @type {string} */ cacheVersion) => ({
    routes: { ssg: { "/scoped": "/scoped.html" }, isr: {} },
    isr: {},
    assetVersion: "v1",
    cacheVersion,
  });
  const t = tables({ manifest: manifest("v1/aaaaaaaaaaaaaaaa"), staticTable: { "/scoped": page("regenerated") } });
  const env = { ASSETS: fakeR2(store) };
  assert.equal(await (await dispatch(new Request("https://app.test/scoped"), env, fakeCtx(), t)).text(), "<p>build</p>");
  await revalidatePath("/scoped");
  const ctx = fakeCtx();
  await (await dispatch(new Request("https://app.test/scoped"), env, ctx, t)).text();
  await Promise.all(ctx.pending);
  assert.equal(store.get("_nextdeploy/releases/v1/aaaaaaaaaaaaaaaa/scoped.html")?.body, "regenerated /scoped cookie=");
  assert.equal(store.get("_nextdeploy/releases/v1/scoped.html")?.body, "<p>build</p>", "the build's HTML is untouched");

  // The same build serves its regenerated page from then on...
  assert.equal(await (await dispatch(new Request("https://app.test/scoped"), env, fakeCtx(), t)).text(), "regenerated /scoped cookie=");
  // ...and a server-only redeploy (same assets, new BUILD_ID) starts from its own build HTML.
  const next = tables({ manifest: manifest("v1/bbbbbbbbbbbbbbbb"), staticTable: { "/scoped": page("new code") } });
  assert.equal(await (await dispatch(new Request("https://app.test/scoped"), env, fakeCtx(), next)).text(), "<p>build</p>");
});
