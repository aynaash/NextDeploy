// @ts-check
// The legacy engine against what Next's own server answers, round 7 of the
// review: the image optimizer and the middleware, malformed escapes,
// regenerated pages' status, non-ASCII routes and duplicate cookies. Each
// test names the finding it covers.
import { test } from "node:test";
import assert from "node:assert/strict";

import { dispatch } from "./dispatcher.mjs";
import { runGuard } from "./guard.mjs";
import { cookies } from "./context.mjs";
import { NextRequest } from "./next_shims/server.mjs";

/** @typedef {import("./dispatcher.mjs").DispatchTables} DispatchTables */

/** @returns {{ waitUntil: (p: Promise<unknown>) => void, pending: Promise<unknown>[] }} */
function fakeCtx() {
  /** @type {Promise<unknown>[]} */
  const pending = [];
  return { pending, waitUntil: (p) => void pending.push(p) };
}

/**
 * Run a request and wait for everything it left to waitUntil.
 * @param {string} path
 * @param {Record<string, unknown>} env
 * @param {DispatchTables} t
 * @param {RequestInit} [init]
 */
async function send(path, env, t, init) {
  const ctx = fakeCtx();
  const res = await dispatch(new Request("https://app.test" + path, init), env, ctx, t);
  const body = await res.text();
  await Promise.all(ctx.pending);
  return { status: res.status, headers: res.headers, body };
}

/**
 * @param {Partial<DispatchTables>} [over]
 * @returns {DispatchTables}
 */
function tables(over = {}) {
  return { manifest: { routes: { ssg: {}, isr: {} }, isr: {} }, staticTable: {}, dynamicTable: [], ...over };
}

/**
 * A compiled middleware module whose adapter returns what fn builds, or
 * next() when fn returns nothing; every request it sees is recorded.
 * @param {(request: Request) => Response | undefined} fn
 * @returns {{ ref: import("./dispatcher.mjs").MiddlewareRef, seen: Request[] }}
 */
function middleware(fn) {
  /** @type {Request[]} */
  const seen = [];
  const ref = {
    load: () =>
      Promise.resolve({
        /** @param {{ request: { url: string, method: string, headers: Record<string, string> } }} params */
        default: (params) => {
          const request = new Request(params.request.url, { method: params.request.method, headers: params.request.headers });
          seen.push(request);
          return Promise.resolve({ response: fn(request) ?? new Response(null, { headers: { "x-middleware-next": "1" } }) });
        },
      }),
  };
  return { ref, seen };
}

/**
 * A page module whose default export answers with fn's response.
 * @param {() => Response | Promise<Response>} fn
 * @returns {import("./dispatcher.mjs").RouteEntry}
 */
function page(fn) {
  return { kind: "page", load: () => Promise.resolve({ default: fn }) };
}

/**
 * @param {string} body
 * @returns {import("./dispatcher.mjs").RouteEntry}
 */
function api(body) {
  return { kind: "api", load: () => Promise.resolve({ GET: () => new Response(body) }) };
}

/**
 * @typedef {{ body: string, contentType?: string, customMetadata?: Record<string, string>, uploaded?: Date | null }} StoredObject
 */

/**
 * An R2 bucket over a Map (etag = body), keeping httpMetadata.contentType.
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
        customMetadata: hit.customMetadata ?? {},
        uploaded: hit.uploaded === undefined ? new Date() : hit.uploaded,
        /** @param {Headers} h */
        writeHttpMetadata: (h) => {
          if (hit.contentType) h.set("content-type", hit.contentType);
        },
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
     * @param {{ httpMetadata?: { contentType?: string }, customMetadata?: Record<string, string>, onlyIf?: { etagMatches?: string, etagDoesNotMatch?: string } }} opts
     */
    put(key, bytes, opts) {
      const want = opts.onlyIf?.etagMatches;
      if (want !== undefined && store.get(key)?.body !== want) return Promise.resolve(null);
      if (opts.onlyIf?.etagDoesNotMatch === "*" && store.has(key)) return Promise.resolve(null);
      const body = new TextDecoder().decode(bytes);
      /** @type {StoredObject} */
      const obj = { body, customMetadata: opts.customMetadata ?? {} };
      if (opts.httpMetadata?.contentType) obj.contentType = opts.httpMetadata.contentType;
      store.set(key, obj);
      return Promise.resolve({ key, etag: body });
    },
  };
  return /** @type {R2Bucket} */ (/** @type {unknown} */ (bucket));
}

// --- #1: /_next/image goes back through the middleware --------------------------

const PNG = "\x89PNG\r\n\x1a\n secret-bytes";

/** @returns {Map<string, StoredObject>} */
function imageStore() {
  return new Map([
    ["private/secret.png", { body: PNG, contentType: "image/png" }],
    ["public/ok.png", { body: "\x89PNG\r\n\x1a\n ok-bytes", contentType: "image/png" }],
  ]);
}

/**
 * @param {import("./dispatcher.mjs").MiddlewareRef} ref
 * @param {Record<string, unknown>} images
 * @returns {DispatchTables}
 */
function imageTables(ref, images) {
  return tables({
    manifest: {
      routes: {},
      isr: {},
      publicFiles: ["private/secret.png", "public/ok.png"],
      images,
      middleware: { matchers: [{ pathname: "/private/:path*" }] },
    },
    middlewareRef: ref,
  });
}

// Next fetches a local image through its own router (fetchInternalImage), the
// middleware included, with none of the visitor's headers; the optimizer read
// R2 directly, so a file middleware refused was served through
// /_next/image?url=.
void test("#1 /_next/image refuses a local image the app's middleware refuses, on every optimizer path", async () => {
  for (const images of [{ unoptimized: true }, {}]) {
    const mw = middleware(() => new Response("login required", { status: 401 }));
    const env = { ASSETS: fakeR2(imageStore()) };
    const direct = await send("/private/secret.png", env, imageTables(mw.ref, images));
    assert.equal(direct.status, 401);
    const viaImage = await send("/_next/image?url=%2Fprivate%2Fsecret.png&w=64&q=75", env, imageTables(mw.ref, images), {
      headers: { cookie: "session=visitor", authorization: "Bearer visitor" },
    });
    assert.equal(viaImage.status, 400, JSON.stringify(images));
    assert.equal(viaImage.body, "The requested resource isn't a valid image.");
    assert.doesNotMatch(viaImage.body, /secret-bytes/);
    // The source was judged as Next judges it: a bare GET, no visitor headers.
    const probe = mw.seen.at(-1);
    assert.ok(probe);
    assert.equal(new URL(probe.url).pathname, "/private/secret.png");
    assert.equal(probe.method, "GET");
    assert.equal(probe.headers.get("cookie"), null);
    assert.equal(probe.headers.get("authorization"), null);
  }
});

void test("#1 /_next/image serves a local image the middleware lets through, and loads where it rewrites to", async () => {
  const allow = middleware(() => undefined);
  const env = { ASSETS: fakeR2(imageStore()) };
  const ok = await send("/_next/image?url=%2Fprivate%2Fsecret.png&w=64&q=75", env, imageTables(allow.ref, { unoptimized: true }));
  assert.equal(ok.status, 200);
  assert.equal(ok.headers.get("content-type"), "image/png");
  assert.match(ok.body, /secret-bytes/);

  const rewrite = middleware(() => new Response(null, { headers: { "x-middleware-rewrite": "https://app.test/public/ok.png" } }));
  const rewritten = await send("/_next/image?url=%2Fprivate%2Fsecret.png&w=64&q=75", env, imageTables(rewrite.ref, {}));
  assert.equal(rewritten.status, 200);
  assert.match(rewritten.body, /ok-bytes/);

  const offsite = middleware(() => new Response(null, { headers: { "x-middleware-rewrite": "https://elsewhere.test/x.png" } }));
  const refused = await send("/_next/image?url=%2Fprivate%2Fsecret.png&w=64&q=75", env, imageTables(offsite.ref, {}));
  assert.equal(refused.status, 400, "a rewrite to another origin is never fetched for a local source");

  // A source path with a malformed escape is refused before the middleware
  // runs (Next's matcher throws DecodeError for it).
  const strict = middleware(() => undefined);
  const malformed = await send("/_next/image?url=%2Fprivate%2F%25zz.png&w=64&q=75", env, imageTables(strict.ref, {}));
  assert.equal(malformed.status, 400);
  assert.equal(strict.seen.length, 0);

  // A source no matcher names never runs the middleware.
  const deny = middleware(() => new Response("no", { status: 401 }));
  const other = await send("/_next/image?url=%2Fpublic%2Fok.png&w=64&q=75", env, imageTables(deny.ref, {}));
  assert.equal(other.status, 200);
  assert.equal(deny.seen.length, 0);
});

// --- #2: a malformed escape is a 400 before guard, middleware and routing ---

// The guard and the middleware matchers decode the whole path and, when that
// throws, judge only the raw spelling; routing decoded each segment and left a
// bad one raw. "/%61dmin/x/%zz" passed both and reached "/[team]/[...rest]"
// as team "admin". Next's matcher throws DecodeError: 400.
void test("#2 a path with an invalid percent-escape is a 400, never routed past the guard or middleware", async () => {
  let loads = 0;
  const mw = middleware(() => new Response("blocked by middleware", { status: 401 }));
  const dynamicTable = [
    {
      route: "/[team]/[...rest]",
      paramNames: ["team", "rest"],
      kind: "api",
      load: () => {
        loads++;
        return Promise.resolve({ GET: () => new Response("served") });
      },
    },
  ];
  const middlewareOnly = tables({
    manifest: { routes: {}, isr: {}, middleware: { matchers: [{ pathname: "/admin/:path*" }] } },
    dynamicTable,
    middlewareRef: mw.ref,
  });
  const withGuard = tables({
    ...middlewareOnly,
    guard: runGuard,
    protection: { publicPaths: [], auth: { protectedPaths: ["/admin/*"], cookieName: "s", secretEnv: "S", loginPath: "/login" } },
  });
  for (const t of [withGuard, middlewareOnly]) {
    assert.equal((await send("/%61dmin/x", { S: "k" }, t)).status, 401);
    for (const path of ["/%61dmin/x/%zz", "/%61dmin/x%", "/%E0%A4%A"]) {
      const res = await send(path, { S: "k" }, t);
      assert.equal(res.status, 400, path);
      assert.equal(res.body, "Bad Request", path);
    }
  }
  assert.equal(loads, 0, "no malformed path reached a route");
});

void test("#2 an image source with an invalid escape is refused without running the middleware", async () => {
  const mw = middleware(() => undefined);
  const env = { ASSETS: fakeR2(imageStore()) };
  const res = await send("/_next/image?url=%2Fprivate%2Fx%25zz.png&w=64&q=75", env, imageTables(mw.ref, {}));
  assert.equal(res.status, 400);
  assert.equal(mw.seen.length, 0);
});

void test("#2 a middleware rewrite to a path routing cannot decode is a 400", async () => {
  const mw = middleware(() => new Response(null, { headers: { "x-middleware-rewrite": "https://app.test/t/%zz" } }));
  const t = tables({
    dynamicTable: [{ route: "/t/[x]", paramNames: ["x"], kind: "api", load: () => Promise.resolve({ GET: () => new Response("served") }) }],
    middlewareRef: mw.ref,
  });
  assert.equal((await send("/start", {}, t)).status, 400);
});

// --- #3: the build's initialStatus applies to the build's file only -----------

// The build-time 404 (or 307) was applied to the regenerated copy too, so a
// page that revalidated to real content stayed a 404 forever.
void test("#3 a page prerendered as a 404 is served 200 once it regenerates to real content", async () => {
  for (const cacheVersion of ["v1/b", undefined]) {
    const old = new Date(Date.now() - 3_600_000);
    const store = new Map([["_nextdeploy/releases/v1/p.html", { body: "<html>built: not found</html>", contentType: "text/html", uploaded: old }]]);
    const t = tables({
      manifest: {
        assetVersion: "v1",
        ...(cacheVersion ? { cacheVersion } : {}),
        routes: {
          isr: { "/p": "/p.html" },
          initialStatus: { "/p": 404 },
          initialHeaders: { "/p": { "x-nextjs-prerender": "1", "x-nextjs-stale-time": "300" } },
        },
        isr: { intervals: { "/p": 1 } },
      },
      staticTable: { "/p": page(() => new Response("<html>product now exists</html>", { headers: { "content-type": "text/html" } })) },
    });
    const env = { ASSETS: fakeR2(store) };
    const first = await send("/p", env, t);
    assert.equal(first.status, 404, "the build's file keeps its initialStatus");
    assert.equal(first.headers.get("x-nextjs-prerender"), "1");
    const second = await send("/p", env, t);
    assert.equal(second.status, 200, `regenerated copy, cacheVersion ${String(cacheVersion)}`);
    assert.equal(second.body, "<html>product now exists</html>");
    assert.equal(second.headers.get("x-nextjs-prerender"), null);
  }
});

// --- #4: a revalidation that renders a 404 or a redirect is stored ------------

// Only 200s were written back: a deleted page kept its stale HTML forever
// and was rendered again on every request.
void test("#4 an ISR page that now 404s is stored as a 404 and not rendered on every request", async () => {
  const old = new Date(Date.now() - 3_600_000);
  /** @type {Map<string, StoredObject>} */
  const store = new Map([["_nextdeploy/releases/v1/p.html", { body: "<html>product (since deleted)</html>", contentType: "text/html", uploaded: old }]]);
  let renders = 0;
  const t = tables({
    manifest: { assetVersion: "v1", cacheVersion: "v1/b", routes: { isr: { "/p": "/p.html" } }, isr: { intervals: { "/p": 60 } } },
    staticTable: {
      "/p": page(() => {
        renders++;
        return new Response("<h1>Not Found</h1>", { status: 404, headers: { "content-type": "text/html" } });
      }),
    },
  });
  const env = { ASSETS: fakeR2(store) };
  const stale = await send("/p", env, t);
  assert.equal(stale.status, 200, "the expired page is served stale while it revalidates");
  for (let i = 0; i < 3; i++) {
    const res = await send("/p", env, t);
    assert.equal(res.status, 404, `request ${String(i + 2)}`);
    assert.equal(res.body, "<h1>Not Found</h1>");
  }
  assert.equal(renders, 1);
  const { status } = store.get("_nextdeploy/releases/v1/b/p.html")?.customMetadata ?? {};
  assert.equal(status, "404");
});

void test("#4 an ISR page that now redirects is stored with its status and Location", async () => {
  const old = new Date(Date.now() - 3_600_000);
  const store = new Map([["_nextdeploy/releases/v1/p.html", { body: "<html>old</html>", contentType: "text/html", uploaded: old }]]);
  let renders = 0;
  const t = tables({
    manifest: { assetVersion: "v1", cacheVersion: "v1/b", routes: { isr: { "/p": "/p.html" } }, isr: { intervals: { "/p": 60 } } },
    staticTable: {
      "/p": page(() => {
        renders++;
        return new Response(null, { status: 307, headers: { location: "/moved" } });
      }),
    },
  });
  const env = { ASSETS: fakeR2(store) };
  await send("/p", env, t);
  for (let i = 0; i < 2; i++) {
    const res = await send("/p", env, t);
    assert.equal(res.status, 307);
    assert.equal(res.headers.get("location"), "/moved");
  }
  assert.equal(renders, 1);
});

void test("#4 a 404 without a content type is stored and served as HTML", async () => {
  const old = new Date(Date.now() - 3_600_000);
  /** @type {Map<string, StoredObject>} */
  const store = new Map([["_nextdeploy/releases/v1/p.html", { body: "<html>old</html>", contentType: "text/html", uploaded: old }]]);
  const t = tables({
    manifest: { assetVersion: "v1", cacheVersion: "v1/b", routes: { isr: { "/p": "/p.html" } }, isr: { intervals: { "/p": 60 } } },
    staticTable: { "/p": page(() => new Response(null, { status: 404 })) },
  });
  const env = { ASSETS: fakeR2(store) };
  await send("/p", env, t);
  const res = await send("/p", env, t);
  assert.equal(res.status, 404);
  assert.equal(res.headers.get("content-type"), "text/html; charset=utf-8");
});

void test("#3 a prerendered route renders when R2 has no copy of it, or there is no bucket", async () => {
  const t = tables({
    manifest: { routes: { ssg: { "/s": "/s.html" }, isr: { "/i": "/i.html" } }, isr: { intervals: { "/i": 60 } } },
    staticTable: { "/s": api("rendered s"), "/i": api("rendered i") },
  });
  for (const env of [{}, { ASSETS: fakeR2(new Map()) }]) {
    assert.equal((await send("/s", env, t)).body, "rendered s");
    assert.equal((await send("/i", env, t)).body, "rendered i");
  }
  // An object without an upload time and never written back is not expired.
  /** @type {Map<string, StoredObject>} */
  const store = new Map([["i.html", { body: "<p>i</p>", uploaded: null }]]);
  assert.equal((await send("/i", { ASSETS: fakeR2(store) }, t)).body, "<p>i</p>");
});

void test("#4 a revalidation that errors or sets a cookie keeps the previous copy", async () => {
  for (const response of [
    () => new Response("boom", { status: 500, headers: { "content-type": "text/html" } }),
    () => new Response("<p>x</p>", { headers: { "content-type": "text/html", "set-cookie": "a=1" } }),
    () => new Response(null, { status: 307 }),
  ]) {
    const old = new Date(Date.now() - 3_600_000);
    const store = new Map([["_nextdeploy/releases/v1/p.html", { body: "<html>old</html>", contentType: "text/html", uploaded: old }]]);
    const t = tables({
      manifest: { assetVersion: "v1", cacheVersion: "v1/b", routes: { isr: { "/p": "/p.html" } }, isr: { intervals: { "/p": 60 } } },
      staticTable: { "/p": page(response) },
    });
    const env = { ASSETS: fakeR2(store) };
    await send("/p", env, t);
    assert.equal(store.has("_nextdeploy/releases/v1/b/p.html"), false);
    assert.equal((await send("/p", env, t)).body, "<html>old</html>");
  }
});

// --- #5: non-ASCII and space routes are looked up decoded ---------------------

// The tables key routes by their decoded path; the lookup used the URL's
// percent-encoded pathname, so "/caf%C3%A9" fell to "/[slug]".
void test("#5 a static, SSG or dynamic route with non-ASCII or a space matches its encoded spelling", async () => {
  const store = new Map([["café-ssg.html", { body: "<p>prerendered café</p>", contentType: "text/html" }]]);
  const t = tables({
    manifest: { routes: { ssg: { "/café-ssg": "/café-ssg.html" }, isr: {} }, isr: {} },
    staticTable: { "/café": api("café page"), "/about us": api("about us"), "/café-ssg": api("must not render") },
    dynamicTable: [
      { route: "/menü/[item]", paramNames: ["item"], kind: "api", load: () => Promise.resolve({ GET: () => new Response("menu") }) },
      { route: "/[slug]", paramNames: ["slug"], kind: "api", load: () => Promise.resolve({ GET: () => new Response("dynamic slug") }) },
    ],
  });
  const env = { ASSETS: fakeR2(store) };
  assert.equal((await send("/caf%C3%A9", env, t)).body, "café page");
  assert.equal((await send("/about%20us", env, t)).body, "about us");
  assert.equal((await send("/caf%C3%A9-ssg", env, t)).body, "<p>prerendered café</p>");
  assert.equal((await send("/men%C3%BC/soup", env, t)).body, "menu");
  assert.equal((await send("/other", env, t)).body, "dynamic slug");
});

// --- #6: duplicate cookies: last wins, as Next's RequestCookies -----------------

void test("#6 middleware and the page read the same value of a duplicated cookie", async () => {
  const mw = middleware((request) => {
    const ok = new NextRequest(request.url, { headers: request.headers }).cookies.get("s")?.value === "victim";
    return ok ? undefined : new Response("denied", { status: 401 });
  });
  const t = tables({
    manifest: { routes: {}, isr: {}, middleware: { matchers: null } },
    middlewareRef: mw.ref,
    staticTable: {
      "/acct": {
        kind: "api",
        load: () => Promise.resolve({ GET: async () => new Response(`page sees s=${(await cookies()).get("s")?.value ?? ""}`) }),
      },
    },
  });
  const res = await send("/acct", {}, t, { headers: { cookie: "s=attacker; s=victim" } });
  assert.equal(res.status, 200);
  assert.equal(res.body, "page sees s=victim");
});
