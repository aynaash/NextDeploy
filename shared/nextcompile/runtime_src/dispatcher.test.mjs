// @ts-check
// Behaviour tests for the legacy-engine request dispatcher. Network, R2, KV
// and the Worker ctx are fakes; every assertion is on the Response.
import { test, mock } from "node:test";
import assert from "node:assert/strict";

import { dispatch } from "./dispatcher.mjs";
import { NextRequest, NextResponse } from "./next_shims/server.mjs";
import { draftMode } from "./context.mjs";
import { revalidatePath } from "./cache.mjs";

// @cloudflare/workers-types declares `process` as any, so read the real
// Node process.env through a typed view.
const procEnv = /** @type {{ process: { env: Record<string, string | undefined> } }} */ (
  /** @type {unknown} */ (globalThis)
).process.env;

/** @typedef {import("./dispatcher.mjs").DispatchTables} DispatchTables */
/** @typedef {import("./dispatcher.mjs").WorkerEnv} WorkerEnv */
/** @typedef {import("./dispatcher.mjs").CompiledModule} CompiledModule */
/** @typedef {import("./dispatcher.mjs").DynamicRouteEntry} DynamicRouteEntry */

/** @returns {{ waitUntil: (p: Promise<unknown>) => void, pending: Promise<unknown>[] }} */
function fakeCtx() {
  /** @type {Promise<unknown>[]} */
  const pending = [];
  return {
    pending,
    waitUntil(p) {
      pending.push(p);
    },
  };
}

/**
 * @param {CompiledModule} mod
 * @param {string} [kind]
 */
function entry(mod, kind = "api") {
  return { kind, load: () => Promise.resolve(mod) };
}

/**
 * @param {Partial<DispatchTables>} [over]
 * @returns {DispatchTables}
 */
function tables(over = {}) {
  return { manifest: { routes: { ssg: {}, isr: {} }, isr: {} }, staticTable: {}, dynamicTable: [], ...over };
}

/**
 * @param {string} path
 * @param {RequestInit} [init]
 */
function req(path, init) {
  return new Request("https://app.test" + path, init);
}

/**
 * What Next's server passes a compiled middleware's adapter (next-server.js
 * runMiddleware).
 * @typedef {{ request: { url: string, method: string, headers: Record<string, string>,
 *   nextConfig: { basePath?: string }, waitUntil: (p: Promise<unknown>) => void } }} AdapterParams
 */

/**
 * A compiled middleware module the way Next emits one: its default export is
 * the adapter, which builds the request from the params, runs the user's
 * function and returns { response, waitUntil } (no return value: next()).
 * @param {(r: Request, params: AdapterParams) => unknown} fn
 * @returns {import("./dispatcher.mjs").MiddlewareRef}
 */
function mwRef(fn) {
  return {
    load: () =>
      Promise.resolve({
        /** @param {AdapterParams} params */
        default: async (params) => {
          const { url, method, headers } = params.request;
          const response = /** @type {Response | undefined} */ (await fn(new Request(url, { method, headers }), params));
          return { response: response ?? NextResponse.next(), waitUntil: Promise.resolve() };
        },
      }),
  };
}

void test("static API route: method handler, HEAD via GET, 405 otherwise", async () => {
  const t = tables({
    staticTable: {
      "/api/x": entry({ GET: () => Response.json({ ok: true }) }),
    },
  });
  const get = await dispatch(req("/api/x"), {}, fakeCtx(), t);
  assert.equal(get.status, 200);
  assert.deepEqual(await get.json(), { ok: true });
  const head = await dispatch(req("/api/x", { method: "HEAD" }), {}, fakeCtx(), t);
  assert.equal(head.status, 200);
  const post = await dispatch(req("/api/x", { method: "POST" }), {}, fakeCtx(), t);
  assert.equal(post.status, 405);
});

void test("App Router routeModule.userland handlers are found", async () => {
  const t = tables({
    staticTable: { "/api/u": entry({ routeModule: { userland: { POST: () => new Response("u") } } }) },
  });
  const res = await dispatch(req("/api/u", { method: "POST" }), {}, fakeCtx(), t);
  assert.equal(await res.text(), "u");
});

void test("handler return values are coerced to Responses", async () => {
  const t = tables({
    staticTable: {
      "/s": entry({ default: () => "<p>hi</p>" }),
      "/j": entry({ default: () => ({ a: 1 }) }),
      "/n": entry({ default: () => undefined }),
    },
  });
  const s = await dispatch(req("/s"), {}, fakeCtx(), t);
  assert.equal(s.headers.get("content-type"), "text/html; charset=utf-8");
  assert.equal(await s.text(), "<p>hi</p>");
  const j = await dispatch(req("/j"), {}, fakeCtx(), t);
  assert.deepEqual(await j.json(), { a: 1 });
  const n = await dispatch(req("/n"), {}, fakeCtx(), t);
  assert.equal(n.status, 204);
});

void test("dynamic routes match through the trie with params as a promise and as values", async () => {
  /** @type {unknown} */
  let seen;
  /** @type {DynamicRouteEntry} */
  const blog = {
    route: "/blog/[slug]",
    paramNames: ["slug"],
    kind: "api",
    load: () =>
      Promise.resolve({
        /**
         * @param {Request} _r
         * @param {{ params: Promise<Record<string, string>> & Record<string, string> }} ctx
         */
        GET: async (_r, ctx) => {
          seen = { sync: ctx.params["slug"], awaited: (await ctx.params)["slug"] };
          return new Response("ok");
        },
      }),
  };
  const res = await dispatch(req("/blog/hello%20there"), {}, fakeCtx(), tables({ dynamicTable: [blog] }));
  assert.equal(res.status, 200);
  assert.deepEqual(seen, { sync: "hello there", awaited: "hello there" });
});

void test("basePath is stripped before routing", async () => {
  const t = tables({
    manifest: { basePath: "/docs", routes: {}, isr: {} },
    staticTable: { "/": entry({ GET: () => new Response("root") }), "/a": entry({ GET: () => new Response("a") }) },
  });
  assert.equal(await (await dispatch(req("/docs"), {}, fakeCtx(), t)).text(), "root");
  assert.equal(await (await dispatch(req("/docs/a"), {}, fakeCtx(), t)).text(), "a");
  assert.equal((await dispatch(req("/docsa"), {}, fakeCtx(), t)).status, 404);
});

void test("unknown paths and unknown entry kinds are 404", async () => {
  const t = tables({ staticTable: { "/weird": entry({}, "mystery") } });
  assert.equal((await dispatch(req("/nope"), {}, fakeCtx(), t)).status, 404);
  assert.equal((await dispatch(req("/weird"), {}, fakeCtx(), t)).status, 404);
});

void test("a legacy page without a default export is a 500 with guidance", async () => {
  const t = tables({ staticTable: { "/p": entry({}, "page") } });
  const res = await dispatch(req("/p"), {}, fakeCtx(), t);
  assert.equal(res.status, 500);
});

void test("a throwing handler becomes a generic, uncached 500", async () => {
  const t = tables({
    staticTable: {
      "/boom": entry({
        GET: () => {
          throw new TypeError("secret detail");
        },
      }),
    },
  });
  const original = console.error;
  console.error = () => undefined;
  try {
    const res = await dispatch(req("/boom"), {}, fakeCtx(), t);
    assert.equal(res.status, 500);
    assert.equal(res.headers.get("cache-control"), "no-store");
    assert.ok(!(await res.text()).includes("secret detail"));
  } finally {
    console.error = original;
  }
});

void test("the guard runs first and its Response short-circuits routing", async () => {
  let loaded = false;
  const t = tables({
    staticTable: {
      "/x": {
        kind: "api",
        load: () => {
          loaded = true;
          return Promise.resolve({});
        },
      },
    },
    protection: { publicPaths: [] },
    guard: () => Promise.resolve(new Response("no", { status: 403 })),
  });
  const res = await dispatch(req("/x"), {}, fakeCtx(), t);
  assert.equal(res.status, 403);
  assert.equal(loaded, false);
});

void test("the guard is handed the manifest basePath with the protection config", async () => {
  /** @type {unknown[]} */
  const seen = [];
  const t = tables({
    staticTable: { "/x": entry({ GET: () => new Response("ok") }) },
    protection: { publicPaths: ["/login"] },
    guard: (_r, _e, _c, cfg) => {
      seen.push(cfg);
      return Promise.resolve(null);
    },
  });
  t.manifest = { ...t.manifest, basePath: "/docs" };
  await dispatch(req("/docs/x"), {}, fakeCtx(), t);
  assert.deepEqual(seen, [{ publicPaths: ["/login"], basePath: "/docs" }]);
});

void test("internal triggers and a null protection config skip the guard", async () => {
  let calls = 0;
  const guard = () => {
    calls++;
    return Promise.resolve(new Response("no", { status: 403 }));
  };
  const staticTable = { "/api/cron": entry({ POST: () => new Response("ran") }) };
  const post = { method: "POST" };
  const trig = tables({ staticTable, guard, protection: { publicPaths: [] }, internalTrigger: true });
  assert.equal(await (await dispatch(req("/api/cron", post), {}, fakeCtx(), trig)).text(), "ran");
  const off = tables({ staticTable, guard, protection: null });
  assert.equal(await (await dispatch(req("/api/cron", post), {}, fakeCtx(), off)).text(), "ran");
  assert.equal(calls, 0);
});

void test("middleware is called like Next's server calls it, and can short-circuit", async () => {
  const staticTable = {
    "/a": entry({ GET: () => new Response("a") }),
  };
  /** @type {AdapterParams[]} */
  const seen = [];
  const stop = tables({
    manifest: { basePath: "", routes: {}, isr: {} },
    staticTable,
    middlewareRef: mwRef((_r, params) => {
      seen.push(params);
      return new Response("mw", { status: 401 });
    }),
  });
  assert.equal((await dispatch(req("/a", { headers: { "x-k": "v" } }), {}, fakeCtx(), stop)).status, 401);
  const [params] = seen;
  assert.equal(params?.request.url, "https://app.test/a");
  assert.equal(params.request.method, "GET");
  assert.equal(params.request.headers["x-k"], "v", "headers go in as Node's plain object");
  assert.deepEqual(params.request.nextConfig, { basePath: "", i18n: null, trailingSlash: false });
  assert.equal(typeof params.request.waitUntil, "function");

  // The adapter's waitUntil promise is kept alive past the response.
  const ctx = fakeCtx();
  let waited = false;
  const lingering = tables({
    staticTable,
    middlewareRef: {
      load: () =>
        Promise.resolve({
          default: () => ({ response: NextResponse.next(), waitUntil: Promise.resolve().then(() => { waited = true; }) }),
        }),
    },
  });
  assert.equal(await (await dispatch(req("/a"), {}, ctx, lingering)).text(), "a");
  await Promise.all(ctx.pending);
  assert.equal(waited, true);
});

void test("middleware that hands back no { response } fails closed", async () => {
  const error = mock.method(console, "error", () => undefined);
  try {
    const junk = tables({
      staticTable: { "/b": entry({ GET: () => new Response("b") }) },
      middlewareRef: { load: () => Promise.resolve({ default: () => ({ request: "not a request" }) }) },
    });
    assert.equal((await dispatch(req("/b"), {}, fakeCtx(), junk)).status, 500);
    assert.equal(error.mock.callCount(), 1);
  } finally {
    error.mock.restore();
  }
});

void test("middleware matchers gate it; a declared proxy without matchers runs everywhere", async () => {
  let proxyRuns = 0;
  let mwRuns = 0;
  const t = tables({
    manifest: {
      routes: {},
      isr: {},
      middleware: { matchers: [{ pathname: "/admin/*" }] },
      proxy: { matchers: null },
    },
    staticTable: { "/home": entry({ GET: () => new Response("home") }) },
    proxyRef: mwRef(() => {
      proxyRuns++;
    }),
    middlewareRef: mwRef(() => {
      mwRuns++;
    }),
  });
  const res = await dispatch(req("/home"), {}, fakeCtx(), t);
  assert.equal(await res.text(), "home");
  // Before, the proxy borrowed middleware's "/admin/*" matcher and was skipped.
  assert.equal(proxyRuns, 1);
  assert.equal(mwRuns, 0);
});

void test("without a proxy block the proxy falls back to middleware matchers", async () => {
  let proxyRuns = 0;
  const t = tables({
    manifest: { routes: {}, isr: {}, middleware: { matchers: [{ pathname: "/admin/*" }] } },
    proxyRef: mwRef(() => {
      proxyRuns++;
    }),
  });
  await dispatch(req("/home"), {}, fakeCtx(), t);
  assert.equal(proxyRuns, 0);
  await dispatch(req("/admin/x"), {}, fakeCtx(), t);
  assert.equal(proxyRuns, 1);
});

void test("string bindings are mirrored into process.env; bindings exposed on globalThis", async () => {
  const kv = { get: () => null };
  const env = { DISPATCH_TEST_SECRET: "s3", DISPATCH_TEST_KV: kv };
  /** @type {unknown[]} */
  const seen = [];
  const t = tables({
    staticTable: {
      "/e": entry({
        GET: () => {
          const g = /** @type {{ __nextdeployEnv?: unknown }} */ (/** @type {unknown} */ (globalThis));
          seen.push(procEnv["DISPATCH_TEST_SECRET"], procEnv["DISPATCH_TEST_KV"], g.__nextdeployEnv);
          return new Response("ok");
        },
      }),
    },
  });
  try {
    await dispatch(req("/e"), env, fakeCtx(), t);
    assert.deepEqual(seen, ["s3", undefined, env]);
  } finally {
    delete procEnv["DISPATCH_TEST_SECRET"];
  }
});

void test("cookies set through the request context are merged into the response", async () => {
  const { cookies } = await import("./context.mjs");
  const t = tables({
    staticTable: {
      "/c": entry({
        GET: async () => {
          const jar = /** @type {{ set: (n: string, v: string) => void }} */ (await cookies());
          jar.set("a", "1");
          return new Response("c", { status: 201, headers: { "x-own": "1" } });
        },
      }),
    },
  });
  const res = await dispatch(req("/c"), {}, fakeCtx(), t);
  assert.equal(res.status, 201);
  assert.equal(res.headers.get("x-own"), "1");
  assert.match(res.headers.get("set-cookie") ?? "", /^a=1/);
});

/**
 * @param {Map<string, { body: string, customMetadata?: Record<string, string> }>} store
 * @returns {R2Bucket}
 */
function fakeR2(store) {
  // The etag is the body: enough for R2's onlyIf.etagMatches semantics here.
  const bucket = {
    /** @param {string} key */
    get(key) {
      const hit = store.get(key);
      if (!hit) return Promise.resolve(null);
      return Promise.resolve({ body: hit.body, customMetadata: hit.customMetadata, writeHttpMetadata: () => undefined });
    },
    /** @param {string} key */
    head(key) {
      const hit = store.get(key);
      return Promise.resolve(hit ? { etag: hit.body, customMetadata: hit.customMetadata ?? {} } : null);
    },
    /**
     * Like R2: null when the onlyIf condition fails, the object otherwise.
     * @param {string} key
     * @param {ArrayBuffer} bytes
     * @param {{ customMetadata?: Record<string, string>, onlyIf?: { etagMatches?: string, etagDoesNotMatch?: string } }} opts
     */
    put(key, bytes, opts) {
      const want = opts.onlyIf?.etagMatches;
      if (want !== undefined && store.get(key)?.body !== want) return Promise.resolve(null);
      // etagDoesNotMatch "*": create only, null when any object exists.
      if (opts.onlyIf?.etagDoesNotMatch === "*" && store.has(key)) return Promise.resolve(null);
      // Like R2: customMetadata keys and values over 2048 bytes fail the put.
      const metaBytes = Object.entries(opts.customMetadata ?? {}).reduce((n, [k, v]) => n + new TextEncoder().encode(k + v).byteLength, 0);
      if (metaBytes > 2048) return Promise.reject(new Error("customMetadata over 2048 bytes"));
      const body = new TextDecoder().decode(bytes);
      store.set(key, { body, ...(opts.customMetadata ? { customMetadata: opts.customMetadata } : {}) });
      return Promise.resolve({ key, etag: body });
    },
  };
  return /** @type {R2Bucket} */ (/** @type {unknown} */ (bucket));
}

void test("SSG pages are served from R2 without invoking the route", async () => {
  const store = new Map([["about.html", { body: "<h1>about</h1>" }]]);
  const t = tables({
    manifest: { routes: { ssg: { "/about": "/about.html" }, isr: {} }, isr: {} },
    staticTable: {
      "/about": {
        kind: "page",
        load: () => Promise.reject(new Error("must not render")),
      },
    },
  });
  const res = await dispatch(req("/about"), { ASSETS: fakeR2(store) }, fakeCtx(), t);
  assert.equal(await res.text(), "<h1>about</h1>");
});

// Bug (7): an ISR page past its revalidate window was re-rendered inline on
// every request until a write-back landed, so a burst of traffic rendered it
// once per request (thundering herd). Like Next's stale-while-revalidate, the
// stale HTML is served and ONE background re-render per path per isolate
// (ctx.waitUntil) writes the fresh page back.
void test("an expired ISR page is served stale while one background re-render writes it back", async () => {
  const store = new Map([["news.html", { body: "old", customMetadata: { revalidatedAt: "1" } }]]);
  let renders = 0;
  /** @type {(v?: unknown) => void} */
  let release = () => undefined;
  const gate = new Promise((r) => {
    release = r;
  });
  /** @type {(string | null)[]} */
  const seenCookies = [];
  const t = tables({
    manifest: { routes: { ssg: {}, isr: { "/news": "/news.html" } }, isr: { intervals: { "/news": 60 } } },
    staticTable: {
      "/news": entry({
        /** @param {Request} r */
        default: async (r) => {
          renders += 1;
          seenCookies.push(r.headers.get("cookie"));
          await gate;
          return "<p>fresh</p>";
        },
      }, "page"),
    },
  });
  const env = { ASSETS: fakeR2(store) };
  const ctxs = [fakeCtx(), fakeCtx(), fakeCtx()];
  // Released on a timer so an inline render (the bug) cannot deadlock the test.
  setTimeout(release, 20);
  const bodies = await Promise.all(
    ctxs.map(async (c) => (await dispatch(req("/news", { headers: { cookie: "session=private" } }), env, c, t)).text()),
  );
  assert.deepEqual(bodies, ["old", "old", "old"], "every request gets the stale page at once");
  await Promise.all(ctxs.flatMap((c) => c.pending));
  assert.equal(renders, 1, "one background re-render for the burst, not one per request");
  assert.deepEqual(seenCookies, [null], "the shared re-render never sees a visitor's cookies");
  assert.equal(store.get("news.html")?.body, "<p>fresh</p>");
  assert.equal(await (await dispatch(req("/news"), env, fakeCtx(), t)).text(), "<p>fresh</p>");
  assert.equal(renders, 1);
});

// Reviewer repros (round 8, J and N): a regenerated redirect was stored with
// the absolute Location of whichever origin triggered the re-render
// (http://app.workers.dev/about), then served to every visitor of the real
// domain; Next sends and stores the relative "/about". And a Location past
// R2's 2 KB customMetadata cap made every write-back put fail, so the page
// was re-rendered on every request and never stored.
void test("a regenerated redirect is stored with Next's relative Location, whatever origin triggered it (bug: workers.dev Location served to everyone)", async () => {
  const long = "/search?q=" + "x".repeat(3000);
  /** @type {Map<string, { body: string, customMetadata?: Record<string, string> }>} */
  const store = new Map([
    ["r.html", { body: "old", customMetadata: { revalidatedAt: "1" } }],
    ["away.html", { body: "old", customMetadata: { revalidatedAt: "1" } }],
    ["long.html", { body: "old", customMetadata: { revalidatedAt: "1" } }],
    ["odd.html", { body: "old", customMetadata: { revalidatedAt: "1" } }],
  ]);
  let renders = 0;
  /** @param {string} target */
  const redirectingTo = (target) =>
    entry({
      /** @param {Request} r */
      default: (r) => {
        renders++;
        return new Response(null, { status: 307, headers: { location: new URL(target, r.url).href } });
      },
    }, "page");
  const t = tables({
    manifest: {
      routes: { ssg: {}, isr: { "/r": "/r.html", "/away": "/away.html", "/long": "/long.html", "/odd": "/odd.html" } },
      isr: { intervals: { "/r": 60, "/away": 60, "/long": 60, "/odd": 60 } },
    },
    staticTable: {
      "/r": redirectingTo("/about"),
      "/away": redirectingTo("https://pay.example/c"),
      "/long": redirectingTo(long),
      // A Location no URL parser takes is stored as given.
      "/odd": entry({ default: () => new Response(null, { status: 308, headers: { location: "https://[odd" } }) }, "page"),
    },
  });
  const env = { ASSETS: fakeR2(store) };
  for (const path of ["/r", "/away", "/long", "/odd"]) {
    const c = fakeCtx();
    await (await dispatch(new Request("http://app.workers.dev" + path), env, c, t)).text();
    await Promise.all(c.pending);
  }
  assert.equal(store.get("r.html")?.customMetadata?.["location"], "/about");
  assert.equal(store.get("away.html")?.customMetadata?.["location"], "https://pay.example/c");
  assert.equal(store.get("long.html")?.customMetadata?.["location"], undefined);
  assert.equal(store.get("long.html")?.customMetadata?.["locationInBody"], "1");
  assert.equal(store.get("odd.html")?.customMetadata?.["location"], "https://[odd");
  assert.equal(renders, 3);

  /** @type {[string, string][]} */
  const served = [["/r", "/about"], ["/away", "https://pay.example/c"], ["/long", long]];
  for (const [path, want] of served) {
    const res = await dispatch(new Request("https://app.example.com" + path), env, fakeCtx(), t);
    assert.equal(res.status, 307, path);
    assert.equal(res.headers.get("location"), want, path);
    assert.equal(await res.text(), "", path);
  }
  assert.equal(renders, 3, "the stored redirects answer; nothing re-renders");
});

// Reviewer repro (round 8 follow-up, 2): a same-origin Location whose path
// starts with "//" (or a backslash a URL parser turns into one) was stored as
// "//evil.com/x", which every browser reads as another origin.
void test("a regenerated same-origin redirect to a //-path keeps its absolute URL (bug: stored protocol-relative //evil.com/x)", async () => {
  /** @type {Map<string, { body: string, customMetadata?: Record<string, string> }>} */
  const store = new Map([
    ["dbl.html", { body: "old", customMetadata: { revalidatedAt: "1" } }],
    ["bs.html", { body: "old", customMetadata: { revalidatedAt: "1" } }],
    ["mid.html", { body: "old", customMetadata: { revalidatedAt: "1" } }],
  ]);
  /** @param {string} location */
  const to = (location) => entry({ default: () => new Response(null, { status: 307, headers: { location } }) }, "page");
  const t = tables({
    manifest: {
      routes: { ssg: {}, isr: { "/dbl": "/dbl.html", "/bs": "/bs.html", "/mid": "/mid.html" } },
      isr: { intervals: { "/dbl": 60, "/bs": 60, "/mid": 60 } },
    },
    staticTable: {
      "/dbl": to("http://app.workers.dev//evil.com/x"),
      "/bs": to("http://app.workers.dev/\\evil.com/x"),
      "/mid": to("http://app.workers.dev/a\\b?q=\\"),
    },
  });
  const env = { ASSETS: fakeR2(store) };
  for (const path of ["/dbl", "/bs", "/mid"]) {
    const c = fakeCtx();
    await (await dispatch(new Request("http://app.workers.dev" + path), env, c, t)).text();
    await Promise.all(c.pending);
  }
  assert.equal(store.get("dbl.html")?.customMetadata?.["location"], "http://app.workers.dev//evil.com/x");
  assert.equal(store.get("bs.html")?.customMetadata?.["location"], "http://app.workers.dev/\\evil.com/x");
  assert.equal(store.get("mid.html")?.customMetadata?.["location"], "http://app.workers.dev/a\\b?q=\\");
});

void test("a failed background re-render is logged and the next request tries again", async () => {
  const error = mock.method(console, "error", () => undefined);
  try {
    const store = new Map([["flaky.html", { body: "old", customMetadata: { revalidatedAt: "1" } }]]);
    let renders = 0;
    const t = tables({
      manifest: { routes: { ssg: {}, isr: { "/flaky": "/flaky.html" } }, isr: { intervals: { "/flaky": 60 } } },
      staticTable: {
        "/flaky": entry({
          default: () => {
            renders += 1;
            if (renders === 1) throw new Error("db down");
            return "<p>fresh</p>";
          },
        }, "page"),
      },
    });
    const env = { ASSETS: fakeR2(store) };
    const ctx = fakeCtx();
    assert.equal(await (await dispatch(req("/flaky"), env, ctx, t)).text(), "old");
    await Promise.all(ctx.pending);
    assert.ok(error.mock.callCount() >= 1);
    const ctx2 = fakeCtx();
    assert.equal(await (await dispatch(req("/flaky"), env, ctx2, t)).text(), "old");
    await Promise.all(ctx2.pending);
    assert.equal(renders, 2);
    assert.equal(store.get("flaky.html")?.body, "<p>fresh</p>");
  } finally {
    error.mock.restore();
  }
});

void test("a revalidatePath that lands during an ISR re-render survives the write-back", async () => {
  mock.timers.enable({ apis: ["Date"], now: 5_000_000 });
  try {
    const store = new Map([["race.html", { body: "old", customMetadata: { revalidatedAt: "1" } }]]);
    let renders = 0;
    const t = tables({
      manifest: { routes: { ssg: {}, isr: { "/race": "/race.html" } }, isr: { intervals: { "/race": 60 } } },
      staticTable: {
        "/race": entry({
          default: async () => {
            renders += 1;
            mock.timers.tick(10);
            if (renders === 1) await revalidatePath("/race"); // e.g. a webhook mid-render
            return `<p>v${String(renders)}</p>`;
          },
        }, "page"),
      },
    });
    const env = { ASSETS: fakeR2(store) };
    const ctx = fakeCtx();
    await (await dispatch(req("/race"), env, ctx, t)).text();
    await Promise.all(ctx.pending);
    mock.timers.tick(10);
    const ctx2 = fakeCtx();
    assert.equal(await (await dispatch(req("/race"), env, ctx2, t)).text(), "<p>v2</p>", "the newer revalidation must force a re-render");
    await Promise.all(ctx2.pending);
  } finally {
    mock.timers.reset();
  }
});

void test("ISR write-back skips responses that set cookies", async () => {
  const store = new Map([["me.html", { body: "old", customMetadata: { revalidatedAt: "1" } }]]);
  const ctx = fakeCtx();
  const t = tables({
    manifest: { routes: { ssg: {}, isr: { "/me": "/me.html" } }, isr: { intervals: { "/me": 60 } } },
    staticTable: {
      "/me": entry({ default: () => new Response("<p>you</p>", { headers: { "content-type": "text/html", "set-cookie": "s=1" } }) }, "page"),
    },
  });
  await dispatch(req("/me"), { ASSETS: fakeR2(store) }, ctx, t);
  await Promise.all(ctx.pending);
  assert.equal(store.get("me.html")?.body, "old");
});

void test("a failing cache-index init is a 500 response, retried on the next request", async () => {
  const fresh = await import(new URL("./dispatcher.mjs?isolate=init", import.meta.url).href).then(
    (/** @type {typeof import("./dispatcher.mjs")} */ m) => m,
  );
  let fail = true;
  const manifest = {
    routes: {},
    get isr() {
      if (fail) throw new RangeError("bad manifest");
      return {};
    },
  };
  const t = tables({ manifest, staticTable: { "/": entry({ GET: () => new Response("up") }) } });
  const original = console.error;
  console.error = () => undefined;
  try {
    const first = await fresh.dispatch(req("/"), {}, fakeCtx(), t);
    assert.equal(first.status, 500);
  } finally {
    console.error = original;
  }
  fail = false;
  assert.equal(await (await fresh.dispatch(req("/"), {}, fakeCtx(), t)).text(), "up");
});

// --- middleware continue / rewrite contract (NextResponse.next / rewrite) ------


void test("NextResponse.next() continues to the page and its headers reach the response", async () => {
  const t = tables({
    staticTable: {
      "/page": entry({ default: () => new Response("<p>page</p>", { headers: { "content-type": "text/html", "x-both": "page" } }) }, "page"),
    },
    middlewareRef: mwRef(() => {
      const res = NextResponse.next({ headers: { "x-from-mw": "1", "x-both": "mw" } });
      res.headers.append("set-cookie", "mw=1; Path=/");
      return res;
    }),
  });
  const res = await dispatch(req("/page"), {}, fakeCtx(), t);
  // Before: the empty next() marker response was served as a blank 200.
  assert.equal(await res.text(), "<p>page</p>");
  assert.equal(res.headers.get("x-from-mw"), "1");
  assert.equal(res.headers.get("x-both"), "page"); // the page's own header wins
  assert.equal(res.headers.get("x-middleware-next"), null); // control header stays internal
  assert.deepEqual(res.headers.getSetCookie(), ["mw=1; Path=/"]);
});

void test("NextResponse.next() headers also reach a 404", async () => {
  const t = tables({ middlewareRef: mwRef(() => NextResponse.next({ headers: { "x-from-mw": "1" } })) });
  const res = await dispatch(req("/missing"), {}, fakeCtx(), t);
  assert.equal(res.status, 404);
  assert.equal(res.headers.get("x-from-mw"), "1");
});

void test("next() request header overrides reach the handler", async () => {
  /** @type {(string | null)[]} */
  const seen = [];
  const t = tables({
    staticTable: {
      "/api/h": entry({
        /** @param {Request} r */
        GET: (r) => {
          seen.push(r.headers.get("x-user"), r.headers.get("cookie"));
          return new Response("ok");
        },
      }),
    },
    middlewareRef: mwRef(
      () =>
        new Response(null, {
          headers: {
            "x-middleware-next": "1",
            "x-middleware-override-headers": "x-user",
            "x-middleware-request-x-user": "alice",
          },
        }),
    ),
  });
  await dispatch(req("/api/h", { headers: { cookie: "a=1" } }), {}, fakeCtx(), t);
  // Next replaces the request headers with exactly the overridden set.
  assert.deepEqual(seen, ["alice", null]);
});

void test("NextResponse.rewrite() to a same-origin path routes to the target", async () => {
  /** @type {string[]} */
  const seen = [];
  const t = tables({
    staticTable: {
      "/from": entry({ GET: () => new Response("from") }),
      "/to": entry({
        /** @param {Request} r */
        GET: (r) => {
          seen.push(new URL(r.url).search);
          return new Response("to");
        },
      }),
    },
    middlewareRef: mwRef((r) => NextResponse.rewrite(new URL("/to?x=1", r.url), { headers: { "x-rw": "1" } })),
  });
  const res = await dispatch(req("/from"), {}, fakeCtx(), t);
  assert.equal(await res.text(), "to");
  assert.equal(res.headers.get("x-rw"), "1");
  assert.equal(res.headers.get("x-middleware-rewrite"), null);
  assert.deepEqual(seen, ["?x=1"]);
});

void test("a rewrite under basePath routes by the path without basePath", async () => {
  const t = tables({
    manifest: { basePath: "/b", routes: {}, isr: {} },
    staticTable: { "/to": entry({ GET: () => new Response("to") }) },
    middlewareRef: mwRef((r) => NextResponse.rewrite(new URL("/b/to", r.url))),
  });
  assert.equal(await (await dispatch(req("/b/from"), {}, fakeCtx(), t)).text(), "to");
});

void test("a rewrite to another origin is proxied", async () => {
  const realFetch = globalThis.fetch;
  /** @type {string[]} */
  const fetched = [];
  globalThis.fetch = (input) => {
    fetched.push(input instanceof Request ? input.url : String(input));
    return Promise.resolve(new Response("upstream", { headers: { "x-up": "1" } }));
  };
  try {
    const t = tables({ middlewareRef: mwRef(() => NextResponse.rewrite("https://upstream.test/a?b=1", { headers: { "x-rw": "1" } })) });
    const res = await dispatch(req("/x"), {}, fakeCtx(), t);
    assert.equal(await res.text(), "upstream");
    assert.equal(res.headers.get("x-up"), "1");
    assert.equal(res.headers.get("x-rw"), "1");
    assert.deepEqual(fetched, ["https://upstream.test/a?b=1"]);
  } finally {
    globalThis.fetch = realFetch;
  }
});

void test("a redirect or plain Response from middleware is still final", async () => {
  const staticTable = { "/p": entry({ GET: () => new Response("page") }) };
  const redirect = tables({ staticTable, middlewareRef: mwRef(() => NextResponse.redirect("https://app.test/login")) });
  const r1 = await dispatch(req("/p"), {}, fakeCtx(), redirect);
  assert.equal(r1.status, 307);
  assert.equal(r1.headers.get("location"), "https://app.test/login");
  const plain = tables({ staticTable, middlewareRef: mwRef(() => new Response("blocked", { status: 200 })) });
  assert.equal(await (await dispatch(req("/p"), {}, fakeCtx(), plain)).text(), "blocked");
});

void test("proxy next() then middleware: both run and headers accumulate", async () => {
  const t = tables({
    staticTable: { "/p": entry({ GET: () => new Response("page") }) },
    proxyRef: mwRef(() => NextResponse.next({ headers: { "x-proxy": "1" } })),
    middlewareRef: mwRef(() => NextResponse.next({ headers: { "x-mw": "1" } })),
  });
  const res = await dispatch(req("/p"), {}, fakeCtx(), t);
  assert.equal(await res.text(), "page");
  assert.equal(res.headers.get("x-proxy"), "1");
  assert.equal(res.headers.get("x-mw"), "1");
});

// --- Server Actions after middleware (S6) and no-JS forms (L4) --------------

/**
 * A page module whose webpack require resolves action "act1" to `fn`.
 * @param {(...args: unknown[]) => unknown} fn
 * @returns {Pick<DispatchTables, "actionManifest" | "actionLoaders">}
 */
function actionTables(fn) {
  const entry = { module: "app/page", export: "42", runtime: "node" };
  return {
    actionManifest: { actions: { act1: entry, [FORM_ACTION_ID]: entry } },
    actionLoaders: {
      "app/page": () => Promise.resolve({ __next_app__: { require: () => ({ act1: fn, [FORM_ACTION_ID]: fn }) } }),
    },
  };
}

// No-JS forms name real, 42-character Next action ids: Next refuses others.
const FORM_ACTION_ID = "7f" + "0".repeat(38) + "aa";

/**
 * @param {string} path
 * @param {BodyInit} body
 * @param {Record<string, string>} [headers]
 */
function actionPost(path, body, headers = {}) {
  return req(path, { method: "POST", body, headers: { origin: "https://app.test", ...headers } });
}

// Reviewer repro (round 8 follow-up, 4): an app with no Server Actions ran
// the CSRF check and read a multipart POST's body, then answered 400 / 403.
// Next's action-handler answers first from hasServerActions, with
// x-nextjs-action-not-found: 16.0-16.3 404 "Server action not found.",
// 16.4+ 409 "Server Action unavailable." (400 for an id that cannot be one).
void test("a possible Server Action to an app with none is Next's per-version answer, before CSRF and the body (bug: 400/403 after reading it)", async () => {
  /** @type {string[]} */
  const rendered = [];
  /** @param {string | undefined} nextVersion */
  const appTables = (nextVersion) =>
    tables({
      manifest: { routes: { ssg: {}, isr: {} }, isr: {}, ...(nextVersion ? { nextVersion } : {}) },
      staticTable: {
        "/signup": entry({ default: () => { rendered.push("page"); return "<p>form</p>"; } }, "page"),
        "/api/hook": entry({ POST: () => new Response("handler") }),
      },
      actionManifest: null,
    });
  /** @type {Request[]} */
  const sent = [];
  /**
   * @param {string} path
   * @param {Record<string, string>} headers
   */
  const post = (path, headers) => {
    const body = "--b\r\nContent-Disposition: form-data; name=\"x\"\r\n\r\n1\r\n--b--\r\n";
    const r = req(path, { method: "POST", body, headers: { "content-type": "multipart/form-data; boundary=b", ...headers } });
    sent.push(r);
    return r;
  };

  /** @type {[string | undefined, Record<string, string>, number, string][]} */
  const cases = [
    ["16.0.10", { origin: "https://evil.example" }, 404, "Server action not found."],
    ["16.3.8", { origin: "https://app.test" }, 404, "Server action not found."],
    ["16.4.6", { origin: "https://evil.example" }, 409, "Server Action unavailable."],
    ["16.4.6", { "next-action": FORM_ACTION_ID }, 409, "Server Action unavailable."],
    ["16.4.6", { "next-action": "short" }, 400, "Invalid Server Action request."],
    ["16.0.10", { "next-action": "short" }, 404, "Server action not found."],
    [undefined, {}, 409, "Server Action unavailable."],
    ["^16.0.10", {}, 409, "Server Action unavailable."],
  ];
  for (const [version, headers, status, text] of cases) {
    const res = await dispatch(post("/signup", headers), {}, fakeCtx(), appTables(version));
    const label = `${String(version)} ${JSON.stringify(headers)}`;
    assert.equal(res.status, status, label);
    assert.equal(res.headers.get("x-nextjs-action-not-found"), "1", label);
    assert.equal(res.headers.get("content-type"), "text/plain", label);
    assert.equal(await res.text(), text, label);
  }
  assert.ok(sent.every((r) => !r.bodyUsed), "the body is never read");
  assert.deepEqual(rendered, []);

  // A route handler still gets its POST; a URL-encoded POST is no action.
  const hook = await dispatch(post("/api/hook", {}), {}, fakeCtx(), appTables("16.4.6"));
  assert.equal(await hook.text(), "handler");
  const encoded = await dispatch(req("/signup", { method: "POST", body: "a=1", headers: { "content-type": "application/x-www-form-urlencoded", "next-action": FORM_ACTION_ID } }), {}, fakeCtx(), appTables("16.4.6"));
  assert.notEqual(encoded.headers.get("x-nextjs-action-not-found"), "1");
});

void test("Server Actions run after middleware, so middleware auth guards them", async () => {
  let ran = 0;
  const t = tables({
    ...actionTables(() => {
      ran++;
      return "done";
    }),
    staticTable: { "/dashboard": entry({ default: () => "<p>dash</p>" }, "page") },
    middlewareRef: mwRef(() => new Response("login first", { status: 401 })),
  });
  const res = await dispatch(actionPost("/dashboard", "[]", { "next-action": "act1", "content-type": "text/plain" }), {}, fakeCtx(), t);
  assert.equal(res.status, 401);
  assert.equal(ran, 0, "the action must not run when middleware answers");
});

void test("an action that passes middleware runs and keeps middleware headers", async () => {
  const t = tables({
    ...actionTables(() => ({ ok: true })),
    middlewareRef: mwRef(() => NextResponse.next({ headers: { "x-mw": "1" } })),
  });
  const res = await dispatch(actionPost("/form", "[]", { "next-action": "act1", "content-type": "text/plain" }), {}, fakeCtx(), t);
  assert.equal(res.status, 200);
  assert.equal(res.headers.get("x-mw"), "1");
});

// Next's router runs the middleware before its filesystem check, which is
// where /_next/image is answered (resolve-routes: "middleware" precedes
// "check_fs"): a matcher that names /_next/image answers it.
void test("/_next/image runs after a middleware whose matcher names it, as in Next", async () => {
  let mw = 0;
  const deny = mwRef(() => {
    mw++;
    return new Response("mw", { status: 401 });
  });
  const everywhere = tables({ middlewareRef: deny });
  const res = await dispatch(req("/_next/image"), {}, fakeCtx(), everywhere);
  assert.equal(res.status, 401);
  assert.equal(mw, 1);
  const elsewhere = tables({
    manifest: { routes: {}, isr: {}, middleware: { matchers: [{ pathname: "/admin/:path*" }] } },
    middlewareRef: deny,
  });
  const image = await dispatch(req("/_next/image"), {}, fakeCtx(), elsewhere);
  assert.equal(image.status, 400); // missing ?url=, from the image handler
  assert.equal(mw, 1, "a matcher that does not name /_next/image skips it");
});

void test("a no-JS form POST carrying $ACTION_ID_ runs the action, then renders the page (200), as Next", async () => {
  /** @type {unknown[]} */
  const got = [];
  const t = tables({
    ...actionTables((...args) => {
      got.push(...args);
      return undefined;
    }),
    staticTable: { "/signup": entry({ default: () => "<p>form</p>" }, "page") },
  });
  const form = new FormData();
  form.set(`$ACTION_ID_${FORM_ACTION_ID}`, "");
  form.set("email", "a@b.c");
  const res = await dispatch(actionPost("/signup?ref=x", form), {}, fakeCtx(), t);
  assert.equal(res.status, 200);
  assert.match(await res.text(), /<p>form<\/p>/);
  assert.equal(got.length, 1);
  const fd = got[0];
  assert.ok(fd instanceof FormData, "a form action receives FormData, like Next");
  assert.equal(fd.get("email"), "a@b.c");
  assert.equal(fd.has(`$ACTION_ID_${FORM_ACTION_ID}`), false);
});

void test("a no-JS form action behind a middleware rewrite renders the rewritten page", async () => {
  const t = tables({
    ...actionTables(() => undefined),
    staticTable: { "/internal/signup": entry({ default: () => "<p>form</p>" }, "page") },
    middlewareRef: mwRef((/** @type {Request} */ r) => NextResponse.rewrite(new URL("/internal/signup", r.url))),
  });
  const form = new FormData();
  form.set(`$ACTION_ID_${FORM_ACTION_ID}`, "");
  const res = await dispatch(actionPost("/signup?ref=x", form), {}, fakeCtx(), t);
  assert.equal(res.status, 200);
  assert.match(await res.text(), /<p>form<\/p>/);
});

void test("a no-JS form action that calls notFound() answers with the app's not-found page (404)", async () => {
  const t = tables({
    ...actionTables(() => {
      throw Object.assign(new Error("NEXT_HTTP_ERROR_FALLBACK;404"), { digest: "NEXT_HTTP_ERROR_FALLBACK;404" });
    }),
    staticTable: {
      "/signup": entry({ default: () => "<p>form</p>" }, "page"),
      "/_not-found": entry({ default: () => "<p>nothing here</p>" }, "page"),
    },
  });
  const form = new FormData();
  form.set(`$ACTION_ID_${FORM_ACTION_ID}`, "");
  const res = await dispatch(actionPost("/signup", form), {}, fakeCtx(), t);
  assert.equal(res.status, 404);
  assert.match(await res.text(), /nothing here/);
});

// Round 8 (G): Next runs a no-JS form action only inside an App Router
// page's render; a path no page matches is its 404 and the action never runs.
void test("a no-JS form action on a path with no page is Next's 404 and never runs", async () => {
  let ran = 0;
  const t = tables({
    ...actionTables(() => {
      ran++;
    }),
  });
  const form = new FormData();
  form.set(`$ACTION_ID_${FORM_ACTION_ID}`, "");
  const res = await dispatch(actionPost("/nowhere?x=1", form), {}, fakeCtx(), t);
  assert.equal(res.status, 404);
  assert.equal(ran, 0);
});

void test("a fetch action on a dynamic route gets that route's client manifest", async () => {
  /** @type {unknown[]} */
  const seen = [];
  const clientModules = { "app/b.js#": { id: "3", chunks: [], name: "" } };
  const t = tables({
    actionManifest: { actions: { act1: { module: "app/page", export: "42", runtime: "node" } } },
    actionLoaders: {
      "app/page": () =>
        Promise.resolve({
          __next_app__: { require: () => ({ act1: () => 1 }) },
          renderToReadableStream: (/** @type {unknown} */ model, /** @type {unknown} */ cm) => {
            seen.push(cm);
            return new Response(`0:${JSON.stringify(model)}\n`).body;
          },
        }),
    },
    dynamicTable: [
      {
        route: "/blog/[slug]",
        paramNames: ["slug"],
        kind: "page",
        load: () => Promise.resolve({ default: () => "<p>post</p>" }),
        loadClientManifest: () => Promise.resolve({ clientModules }),
      },
    ],
  });
  const res = await dispatch(actionPost("/blog/hi", "[]", { "next-action": "act1", "content-type": "text/plain" }), {}, fakeCtx(), t);
  assert.equal(res.status, 200);
  assert.deepEqual(seen, [clientModules]);
});

void test("a plain form POST without an action id still reaches the page", async () => {
  const t = tables({
    ...actionTables(() => assert.fail("no action expected")),
    staticTable: { "/contact": entry({ POST: () => new Response("page post") }) },
  });
  const form = new FormData();
  form.set("name", "x");
  const res = await dispatch(actionPost("/contact", form), {}, fakeCtx(), t);
  assert.equal(await res.text(), "page post");
});

// --- trailing slash (L5) ------------------------------------------------------

void test("a trailing slash 308s to the canonical path, keeping the query", async () => {
  const t = tables({ staticTable: { "/about": entry({ GET: () => new Response("about") }) } });
  const res = await dispatch(req("/about/?x=1"), {}, fakeCtx(), t);
  assert.equal(res.status, 308);
  assert.equal(res.headers.get("location"), "https://app.test/about?x=1");
  assert.equal(await (await dispatch(req("/about"), {}, fakeCtx(), t)).text(), "about");
  assert.equal(await (await dispatch(req("/"), {}, fakeCtx(), tables({ staticTable: { "/": entry({ GET: () => new Response("home") }) } }))).text(), "home");
});

void test("a trailing slash never routes a static page to a dynamic sibling", async () => {
  /** @type {DynamicRouteEntry} */
  const slug = { route: "/[slug]", paramNames: ["slug"], kind: "api", load: () => Promise.resolve({ GET: () => new Response("dyn") }) };
  const t = tables({
    manifest: { routes: { ssg: {}, isr: {} }, isr: {}, skipTrailingSlashRedirect: true },
    staticTable: { "/about": entry({ GET: () => new Response("static") }) },
    dynamicTable: [slug],
  });
  assert.equal(await (await dispatch(req("/about/"), {}, fakeCtx(), t)).text(), "static");
});

void test("trailingSlash: true makes /x/ canonical and redirects /x, but not files", async () => {
  const t = tables({
    manifest: { routes: { ssg: {}, isr: {} }, isr: {}, trailingSlash: true },
    staticTable: { "/about": entry({ GET: () => new Response("about") }) },
  });
  const res = await dispatch(req("/about"), {}, fakeCtx(), t);
  assert.equal(res.status, 308);
  assert.equal(res.headers.get("location"), "https://app.test/about/");
  assert.equal(await (await dispatch(req("/about/"), {}, fakeCtx(), t)).text(), "about");
  const file = await dispatch(req("/robots.txt"), {}, fakeCtx(), t);
  assert.notEqual(file.status, 308);
});

void test("the trailing-slash redirect keeps basePath", async () => {
  const t = tables({
    manifest: { routes: { ssg: {}, isr: {} }, isr: {}, basePath: "/docs" },
    staticTable: { "/about": entry({ GET: () => new Response("about") }) },
  });
  const res = await dispatch(req("/docs/about/"), {}, fakeCtx(), t);
  assert.equal(res.status, 308);
  assert.equal(res.headers.get("location"), "https://app.test/docs/about");
});

// --- cached HTML only for document GETs (L12), HEAD via GET ----------------------

void test("SSG HTML is served only to GET and HEAD; other methods reach the route", async () => {
  const store = new Map([["about.html", { body: "<h1>about</h1>" }]]);
  const t = tables({
    manifest: { routes: { ssg: { "/about": "/about.html" }, isr: {} }, isr: {} },
    staticTable: { "/about": entry({ GET: () => new Response("rendered"), POST: () => new Response("posted"), PUT: () => new Response("put") }) },
  });
  const env = { ASSETS: fakeR2(store) };
  assert.equal(await (await dispatch(req("/about", { method: "POST" }), env, fakeCtx(), t)).text(), "posted");
  assert.equal(await (await dispatch(req("/about", { method: "PUT" }), env, fakeCtx(), t)).text(), "put");
  const head = await dispatch(req("/about", { method: "HEAD" }), env, fakeCtx(), t);
  assert.equal(head.status, 200);
  assert.equal(await (await dispatch(req("/about"), env, fakeCtx(), t)).text(), "<h1>about</h1>");
});

void test("HEAD prefers the GET handler over a default export", async () => {
  const t = tables({
    staticTable: { "/api/h": entry({ GET: () => new Response("get"), default: () => new Response("default", { status: 418 }) }) },
  });
  const res = await dispatch(req("/api/h", { method: "HEAD" }), {}, fakeCtx(), t);
  assert.equal(res.status, 200);
});

void test("route handler params cannot be hijacked by thenable-protocol names", async () => {
  /** @type {unknown} */
  let seen;
  /** @type {DynamicRouteEntry} */
  const r = {
    route: "/x/[then]",
    paramNames: ["then"],
    kind: "api",
    load: () =>
      Promise.resolve({
        /**
         * @param {Request} _r
         * @param {{ params: Promise<Record<string, string>> }} ctx
         */
        GET: async (_r, ctx) => {
          // React's use() calls .then itself; native await would hide a clobbered one.
          seen = { thenType: typeof ctx.params.then, awaited: await ctx.params };
          return new Response("ok");
        },
      }),
  };
  const res = await dispatch(req("/x/1"), {}, fakeCtx(), tables({ dynamicTable: [r] }));
  assert.equal(res.status, 200);
  assert.deepEqual(seen, { thenType: "function", awaited: { then: "1" } });
});

// --- draft mode (L8) ----------------------------------------------------------------

void test("draft mode: the build's previewModeId cookie bypasses SSG; anything else does not", async () => {
  const store = new Map([["post.html", { body: "<h1>published</h1>" }]]);
  /** @type {boolean[]} */
  const seen = [];
  const t = tables({
    manifest: { routes: { ssg: { "/post": "/post.html" }, isr: {} }, isr: {}, previewModeId: "secret-id" },
    staticTable: {
      "/post": entry(
        {
          default: async () => {
            seen.push((await draftMode()).isEnabled);
            return "<h1>draft</h1>";
          },
        },
        "page",
      ),
    },
  });
  const env = { ASSETS: fakeR2(store) };
  const on = await dispatch(req("/post", { headers: { cookie: "__prerender_bypass=secret-id" } }), env, fakeCtx(), t);
  assert.equal(await on.text(), "<h1>draft</h1>");
  assert.deepEqual(seen, [true]);
  const forged = await dispatch(req("/post", { headers: { cookie: "__prerender_bypass=1" } }), env, fakeCtx(), t);
  assert.equal(await forged.text(), "<h1>published</h1>");
});

void test("draftMode().enable() sets the previewModeId cookie; without one it refuses", async () => {
  const withId = tables({
    manifest: { routes: { ssg: {}, isr: {} }, isr: {}, previewModeId: "secret-id" },
    staticTable: {
      "/api/draft": entry({
        GET: async () => {
          (await draftMode()).enable();
          return new Response("on");
        },
      }),
    },
  });
  const res = await dispatch(req("/api/draft"), {}, fakeCtx(), withId);
  assert.match(res.headers.get("set-cookie") ?? "", /^__prerender_bypass=secret-id; Path=\/; HttpOnly; SameSite=None; Secure/);

  const noId = tables({ staticTable: withId.staticTable });
  const res2 = await dispatch(req("/api/draft"), {}, fakeCtx(), noId);
  assert.equal(res2.status, 500);
  assert.equal(res2.headers.get("set-cookie"), null);
});

// --- round 2: SSG revalidation, RSC requests, basePath ---------------------------

void test("a revalidated SSG page re-renders, is written back to R2, and stays fresh afterwards", async () => {
  mock.timers.enable({ apis: ["Date"], now: 9_000_000 });
  try {
    const store = new Map([["pricing.html", { body: "<p>build-time</p>" }]]);
    let renders = 0;
    const t = tables({
      manifest: { routes: { ssg: { "/pricing": "/pricing.html" }, isr: {} }, isr: {} },
      staticTable: { "/pricing": entry({ default: () => { renders += 1; return `<p>v${String(renders)}</p>`; } }, "page") },
    });
    const env = { ASSETS: fakeR2(store) };
    // The first request indexes the manifest's pre-rendered paths.
    assert.equal(await (await dispatch(req("/pricing"), env, fakeCtx(), t)).text(), "<p>build-time</p>");
    await revalidatePath("/pricing");
    // Nobody asks for the page for two days: the revalidation must not lapse.
    mock.timers.tick(2 * 24 * 60 * 60 * 1000);
    const ctx = fakeCtx();
    assert.equal(await (await dispatch(req("/pricing"), env, ctx, t)).text(), "<p>v1</p>");
    await Promise.all(ctx.pending);
    assert.equal(store.get("pricing.html")?.body, "<p>v1</p>", "the re-render must replace the build-time HTML in R2");
    mock.timers.tick(10);
    assert.equal(await (await dispatch(req("/pricing"), env, fakeCtx(), t)).text(), "<p>v1</p>");
    assert.equal(renders, 1, "after the write-back the page is served from R2 again");
  } finally {
    mock.timers.reset();
  }
});

void test("an RSC request for a pre-rendered page is rendered, never answered with the cached HTML", async () => {
  const store = new Map([["docs-rsc.html", { body: "<h1>html</h1>" }]]);
  const ctx = fakeCtx();
  const t = tables({
    manifest: { routes: { ssg: { "/docs-rsc": "/docs-rsc.html" }, isr: {} }, isr: {} },
    staticTable: { "/docs-rsc": entry({ default: () => new Response("flight", { headers: { "content-type": "text/x-component" } }) }, "page") },
  });
  const env = { ASSETS: fakeR2(store) };
  assert.equal(await (await dispatch(req("/docs-rsc", { headers: { rsc: "1" } }), env, ctx, t)).text(), "flight");
  await Promise.all(ctx.pending);
  assert.equal(store.get("docs-rsc.html")?.body, "<h1>html</h1>", "an RSC render must never be written over the HTML");
  assert.equal(await (await dispatch(req("/docs-rsc"), env, fakeCtx(), t)).text(), "<h1>html</h1>");
});

void test("?_rsc= without the RSC header is a document request and gets the cached HTML, as in Next", async () => {
  let renders = 0;
  const t = tables({
    manifest: { routes: { ssg: { "/docs-rsc": "/docs-rsc.html" }, isr: {} }, isr: {} },
    staticTable: { "/docs-rsc": entry({ default: () => { renders++; return "<h1>rendered</h1>"; } }, "page") },
  });
  const env = { ASSETS: fakeR2(new Map([["docs-rsc.html", { body: "<h1>html</h1>" }]])) };
  // A shared or bookmarked link that kept the cache-busting key.
  assert.equal(await (await dispatch(req("/docs-rsc?_rsc=abc"), env, fakeCtx(), t)).text(), "<h1>html</h1>");
  assert.equal(renders, 0);
});

void test("with basePath, a path outside it is a 404 like Next, even when the app has that route", async () => {
  const t = tables({
    manifest: { basePath: "/docs", routes: {}, isr: {} },
    staticTable: { "/admin": entry({ GET: () => new Response("admin") }), "/": entry({ GET: () => new Response("root") }) },
  });
  assert.equal((await dispatch(req("/admin"), {}, fakeCtx(), t)).status, 404);
  assert.equal((await dispatch(req("/_next/static/x.js"), {}, fakeCtx(), t)).status, 404);
  assert.equal(await (await dispatch(req("/docs/admin"), {}, fakeCtx(), t)).text(), "admin");
  assert.equal(await (await dispatch(req("/docs"), {}, fakeCtx(), t)).text(), "root");
  // A middleware rewrite out of basePath lands outside the app too.
  const rw = tables({
    manifest: { basePath: "/docs", routes: {}, isr: {} },
    staticTable: { "/admin": entry({ GET: () => new Response("admin") }) },
    middlewareRef: mwRef((r) => NextResponse.rewrite(new URL("/admin", r.url))),
  });
  assert.equal((await dispatch(req("/docs/x"), {}, fakeCtx(), rw)).status, 404);
});

void test("the trailing-slash redirect never adds basePath to a path that lacked it", async () => {
  const t = tables({
    manifest: { routes: { ssg: {}, isr: {} }, isr: {}, basePath: "/docs" },
    staticTable: { "/about": entry({ GET: () => new Response("about") }) },
  });
  const res = await dispatch(req("/about/"), {}, fakeCtx(), t);
  assert.equal(res.status, 404);
  assert.equal(res.headers.get("location"), null);
});

void test("the basePath root follows Next's trailing-slash rules", async () => {
  const off = tables({
    manifest: { routes: { ssg: {}, isr: {} }, isr: {}, basePath: "/docs" },
    staticTable: { "/": entry({ GET: () => new Response("root") }) },
  });
  const slash = await dispatch(req("/docs/?q=1"), {}, fakeCtx(), off);
  assert.equal(slash.status, 308);
  assert.equal(slash.headers.get("location"), "https://app.test/docs?q=1");
  const on = tables({
    manifest: { routes: { ssg: {}, isr: {} }, isr: {}, basePath: "/docs", trailingSlash: true },
    staticTable: { "/": entry({ GET: () => new Response("root") }) },
  });
  const bare = await dispatch(req("/docs?q=1"), {}, fakeCtx(), on);
  assert.equal(bare.status, 308);
  assert.equal(bare.headers.get("location"), "https://app.test/docs/?q=1");
  assert.equal(await (await dispatch(req("/docs/"), {}, fakeCtx(), on)).text(), "root");
});

void test("trailingSlash: true redirects exactly the paths Next's two rules match", async () => {
  const t = tables({
    manifest: { routes: { ssg: {}, isr: {} }, isr: {}, trailingSlash: true },
    staticTable: { "/a.b-c": entry({ GET: () => new Response("odd") }), "/x.txt": entry({ GET: () => new Response("txt") }) },
  });
  // "a.b-c" is neither a file (no \.\w+ ending) nor a dot-free segment: no rule, no redirect.
  assert.equal(await (await dispatch(req("/a.b-c/"), {}, fakeCtx(), t)).text(), "odd");
  assert.equal(await (await dispatch(req("/a.b-c"), {}, fakeCtx(), t)).text(), "odd");
  const file = await dispatch(req("/x.txt/"), {}, fakeCtx(), t);
  assert.equal(file.status, 308);
  assert.equal(file.headers.get("location"), "https://app.test/x.txt");
  const wk = await dispatch(req("/.well-known/thing"), {}, fakeCtx(), t);
  assert.notEqual(wk.status, 308);
});

// ── Round 3: matchers, route-handler control flow, OPTIONS ─────────────────

void test("middleware with Next's documented matcher runs under basePath (bug: silently skipped)", async () => {
  let runs = 0;
  const t = tables({
    manifest: { basePath: "/docs", routes: {}, isr: {}, middleware: { matchers: [{ pathname: "/dashboard/:path*" }] } },
    staticTable: { "/dashboard/x": entry({ GET: () => new Response("page") }), "/home": entry({ GET: () => new Response("home") }) },
    middlewareRef: mwRef(() => {
      runs++;
      return new Response("login", { status: 401 });
    }),
  });
  const blocked = await dispatch(req("/docs/dashboard/x"), {}, fakeCtx(), t);
  assert.equal(blocked.status, 401);
  assert.equal(runs, 1);
  const open = await dispatch(req("/docs/home"), {}, fakeCtx(), t);
  assert.equal(await open.text(), "home");
  assert.equal(runs, 1);
});

/**
 * A thrown Next control-flow error, as next/navigation builds it.
 * @param {string} digest
 * @returns {Error & { digest: string }}
 */
function controlFlow(digest) {
  return Object.assign(new Error(digest), { digest });
}

void test("redirect()/notFound()/forbidden()/unauthorized() in a route handler map like Next (bug: 500)", async () => {
  const t = tables({
    staticTable: {
      "/api/r": entry({
        GET: async () => {
          const { cookies } = await import("./context.mjs");
          (await cookies()).set("seen", "1");
          throw controlFlow("NEXT_REDIRECT;replace;/login?next=a;b;308;");
        },
      }),
      "/api/nf": entry({ GET: () => { throw controlFlow("NEXT_HTTP_ERROR_FALLBACK;404"); } }),
      "/api/old-nf": entry({ GET: () => { throw controlFlow("NEXT_NOT_FOUND"); } }),
      "/api/forbid": entry({ GET: () => { throw controlFlow("NEXT_HTTP_ERROR_FALLBACK;403"); } }),
      "/api/unauth": entry({ GET: () => { throw controlFlow("NEXT_HTTP_ERROR_FALLBACK;401"); } }),
      "/api/boom": entry({ GET: () => { throw new Error("real failure"); } }),
    },
  });
  const r = await dispatch(req("/api/r"), {}, fakeCtx(), t);
  assert.equal(r.status, 308);
  assert.equal(r.headers.get("location"), "/login?next=a;b");
  assert.match(r.headers.getSetCookie().join("\n"), /seen=1/);
  assert.equal((await dispatch(req("/api/nf"), {}, fakeCtx(), t)).status, 404);
  assert.equal((await dispatch(req("/api/old-nf"), {}, fakeCtx(), t)).status, 404);
  assert.equal((await dispatch(req("/api/forbid"), {}, fakeCtx(), t)).status, 403);
  assert.equal((await dispatch(req("/api/unauth"), {}, fakeCtx(), t)).status, 401);
  const errSpy = mock.method(console, "error", () => undefined);
  try {
    assert.equal((await dispatch(req("/api/boom"), {}, fakeCtx(), t)).status, 500);
  } finally {
    errSpy.mock.restore();
  }
});

void test("redirect()/notFound() in a legacy default-export page map like Next (bug: 500)", async () => {
  const t = tables({
    staticTable: {
      "/p": entry({ default: () => { throw controlFlow("NEXT_REDIRECT;push;/elsewhere;307;"); } }, "page"),
      "/q": entry({ default: () => { throw controlFlow("NEXT_HTTP_ERROR_FALLBACK;404"); } }, "page"),
    },
  });
  const p = await dispatch(req("/p"), {}, fakeCtx(), t);
  assert.equal(p.status, 307);
  assert.equal(p.headers.get("location"), "/elsewhere");
  assert.equal((await dispatch(req("/q"), {}, fakeCtx(), t)).status, 404);
});

void test("OPTIONS without an OPTIONS export is auto-implemented with Allow, as Next does (bug: 405)", async () => {
  const t = tables({
    staticTable: {
      "/api/x": entry({ GET: () => new Response("g"), POST: () => new Response("p") }),
      "/api/own": entry({ OPTIONS: () => new Response("mine", { status: 200 }) }),
      "/api/pages": entry({ default: () => new Response("any method") }),
    },
  });
  const res = await dispatch(req("/api/x", { method: "OPTIONS" }), {}, fakeCtx(), t);
  assert.equal(res.status, 204);
  assert.equal(res.headers.get("allow"), "GET, HEAD, OPTIONS, POST");
  assert.equal(await (await dispatch(req("/api/own", { method: "OPTIONS" }), {}, fakeCtx(), t)).text(), "mine");
  // A Pages Router API route (default export) handles every method itself.
  assert.equal(await (await dispatch(req("/api/pages", { method: "OPTIONS" }), {}, fakeCtx(), t)).text(), "any method");
  // Other missing methods still 405.
  assert.equal((await dispatch(req("/api/x", { method: "DELETE" }), {}, fakeCtx(), t)).status, 405);
});

void test("a slow re-render never overwrites a newer write-back (bug: last put won)", async () => {
  mock.timers.enable({ apis: ["Date"], now: 20_000_000 });
  try {
    /** @type {Map<string, { body: string, customMetadata?: Record<string, string> }>} */
    const store = new Map([["slow.html", { body: "<p>build</p>" }]]);
    let renders = 0;
    /** @type {() => void} */
    let releaseSlow = () => undefined;
    const slowGate = new Promise((resolve) => { releaseSlow = () => { resolve(undefined); }; });
    /** @type {() => void} */
    let slowStarted = () => undefined;
    const started = new Promise((resolve) => { slowStarted = () => { resolve(undefined); }; });
    const t = tables({
      manifest: { routes: { ssg: { "/slow": "/slow.html" }, isr: {} }, isr: {} },
      staticTable: {
        "/slow": entry({
          default: async () => {
            renders += 1;
            const n = renders;
            if (n === 1) {
              slowStarted();
              await slowGate; // R1 read its data first, then stalls
            }
            return `<p>r${String(n)}</p>`;
          },
        }, "page"),
      },
    });
    const env = { ASSETS: fakeR2(store) };
    await (await dispatch(req("/slow"), env, fakeCtx(), t)).text(); // index the manifest
    await revalidatePath("/slow");
    mock.timers.tick(10);
    const ctx1 = fakeCtx();
    const r1 = dispatch(req("/slow"), env, ctx1, t);
    await started;
    mock.timers.tick(10);
    const ctx2 = fakeCtx();
    assert.equal(await (await dispatch(req("/slow"), env, ctx2, t)).text(), "<p>r2</p>");
    await Promise.all(ctx2.pending);
    assert.equal(store.get("slow.html")?.body, "<p>r2</p>");
    releaseSlow();
    assert.equal(await (await r1).text(), "<p>r1</p>");
    await Promise.all(ctx1.pending);
    assert.equal(store.get("slow.html")?.body, "<p>r2</p>", "the older render overwrote the newer one");
    assert.equal(store.get("slow.html")?.customMetadata?.["renderStartedAt"], String(20_000_020));
  } finally {
    mock.timers.reset();
  }
});

void test("the write-back retries when another write lands between its check and its put", async () => {
  mock.timers.enable({ apis: ["Date"], now: 30_000_000 });
  try {
    /** @type {Map<string, { body: string, customMetadata?: Record<string, string> }>} */
    const store = new Map([["cas.html", { body: "<p>build</p>" }]]);
    const bucket = fakeR2(store);
    const realPut = bucket.put.bind(bucket);
    let interfered = false;
    const env = {
      ASSETS: /** @type {R2Bucket} */ (/** @type {unknown} */ ({
        get: bucket.get.bind(bucket),
        head: bucket.head.bind(bucket),
        /** @type {R2Bucket["put"]} */
        put: (key, value, opts) => {
          if (!interfered) {
            interfered = true; // an older render squeezes in after our head()
            store.set(key, { body: "<p>older</p>", customMetadata: { renderStartedAt: "1" } });
          }
          return realPut(key, value, opts);
        },
      })),
    };
    const t = tables({
      manifest: { routes: { ssg: { "/cas": "/cas.html" }, isr: {} }, isr: {} },
      staticTable: { "/cas": entry({ default: () => "<p>new</p>" }, "page") },
    });
    await (await dispatch(req("/cas"), env, fakeCtx(), t)).text();
    await revalidatePath("/cas");
    mock.timers.tick(10);
    const ctx = fakeCtx();
    await (await dispatch(req("/cas"), env, ctx, t)).text();
    await Promise.all(ctx.pending);
    assert.equal(store.get("cas.html")?.body, "<p>new</p>");
  } finally {
    mock.timers.reset();
  }
});

void test("a KV outage while checking a cached page serves the R2 HTML, never a 500", async () => {
  const error = mock.method(console, "error", () => undefined);
  try {
    const store = new Map([["kvdown.html", { body: "<h1>cached</h1>" }]]);
    const kv = {
      get: () => Promise.reject(new Error("KV down")),
      put: () => Promise.resolve(),
      delete: () => Promise.resolve(),
    };
    const t = tables({
      manifest: { routes: { ssg: { "/kvdown": "/kvdown.html" }, isr: {} }, isr: {} },
      staticTable: { "/kvdown": entry({ default: () => { throw new Error("must not render"); } }, "page") },
    });
    const res = await dispatch(req("/kvdown"), { ASSETS: fakeR2(store), NEXTCOMPILE_CACHE: kv }, fakeCtx(), t);
    assert.equal(res.status, 200);
    assert.equal(await res.text(), "<h1>cached</h1>");
    assert.ok(error.mock.callCount() >= 1, "the KV failure must be logged");
  } finally {
    error.mock.restore();
  }
});

/**
 * User code can throw anything; typed as Error only so lint accepts the throw.
 * @param {unknown} value
 * @returns {Error}
 */
function notAnError(value) {
  return /** @type {Error} */ (value);
}

void test("control flow: string throws, bare errors and Next 14 digests map; anything else stays a 500", async () => {
  const errSpy = mock.method(console, "error", () => undefined);
  try {
    const t = tables({
      staticTable: {
        "/api/s": entry({ GET: () => { throw notAnError("NEXT_REDIRECT;push;/s;307;"); } }),
        "/api/m": entry({ GET: () => { throw new Error("NEXT_NOT_FOUND"); } }),
        "/api/d": entry({ GET: () => { throw Object.assign(new Error("x"), { digest: "NEXT_NOT_FOUND" }); } }),
        "/api/n": entry({ GET: () => { throw notAnError(null); } }),
        "/api/o": entry({ GET: () => { throw notAnError({ digest: 42 }); } }),
      },
    });
    const s = await dispatch(req("/api/s"), {}, fakeCtx(), t);
    assert.equal(s.status, 307);
    assert.equal(s.headers.get("location"), "/s");
    assert.equal((await dispatch(req("/api/m"), {}, fakeCtx(), t)).status, 404);
    assert.equal((await dispatch(req("/api/d"), {}, fakeCtx(), t)).status, 404);
    assert.equal((await dispatch(req("/api/n"), {}, fakeCtx(), t)).status, 500);
    assert.equal((await dispatch(req("/api/o"), {}, fakeCtx(), t)).status, 500);
  } finally {
    errSpy.mock.restore();
  }
});

void test("auto OPTIONS lists methods from routeModule.userland and leaves HEAD out without GET", async () => {
  const t = tables({
    staticTable: {
      "/api/u": entry({ routeModule: { userland: { POST: () => new Response("p"), HEAD: () => new Response(null) } } }),
      "/api/post": entry({ POST: () => new Response("p") }),
    },
  });
  const u = await dispatch(req("/api/u", { method: "OPTIONS" }), {}, fakeCtx(), t);
  assert.equal(u.status, 204);
  assert.equal(u.headers.get("allow"), "HEAD, OPTIONS, POST");
  const p = await dispatch(req("/api/post", { method: "OPTIONS" }), {}, fakeCtx(), t);
  assert.equal(p.headers.get("allow"), "OPTIONS, POST");
});

void test("write-back: a missing R2 file is created; a page that keeps changing is given up on", async () => {
  const warn = mock.method(console, "warn", () => undefined);
  mock.timers.enable({ apis: ["Date"], now: 40_000_000 });
  try {
    /** @type {Map<string, { body: string, customMetadata?: Record<string, string> }>} */
    const store = new Map([["gone.html", { body: "<p>build</p>" }]]);
    const bucket = fakeR2(store);
    const t = tables({
      manifest: { routes: { ssg: { "/gone": "/gone.html", "/busy": "/busy.html" }, isr: {} }, isr: {} },
      staticTable: { "/gone": entry({ default: () => "<p>new</p>" }, "page"), "/busy": entry({ default: () => "<p>mine</p>" }, "page") },
    });
    const env = { ASSETS: bucket };
    await (await dispatch(req("/gone"), env, fakeCtx(), t)).text();
    await revalidatePath("/gone");
    store.delete("gone.html"); // deleted between the stale check and the write
    mock.timers.tick(10);
    const ctx = fakeCtx();
    await (await dispatch(req("/gone"), env, ctx, t)).text();
    await Promise.all(ctx.pending);
    assert.equal(store.get("gone.html")?.body, "<p>new</p>");

    store.set("busy.html", { body: "<p>build</p>" });
    const busy = {
      get: bucket.get.bind(bucket),
      head: bucket.head.bind(bucket),
      put: () => Promise.resolve(null), // every conditional put loses
    };
    const busyEnv = { ASSETS: /** @type {R2Bucket} */ (/** @type {unknown} */ (busy)) };
    await revalidatePath("/busy");
    const ctx2 = fakeCtx();
    assert.equal(await (await dispatch(req("/busy"), busyEnv, ctx2, t)).text(), "<p>mine</p>");
    await Promise.all(ctx2.pending);
    assert.equal(warn.mock.callCount(), 1);
    assert.equal(await (await dispatch(req("/busy"), busyEnv, fakeCtx(), t)).text(), "<p>mine</p>", "still stale: the marker was kept");
  } finally {
    mock.timers.reset();
    warn.mock.restore();
  }
});

void test("a revalidated ISR page re-renders and clears its KV marker after the write-back", async () => {
  /** @type {Map<string, string>} */
  const kvStore = new Map();
  const kv = {
    /** @param {string} k */
    get: (k) => Promise.resolve(kvStore.get(k) ?? null),
    /** @param {string} k @param {string} v */
    put: (k, v) => { kvStore.set(k, v); return Promise.resolve(); },
    /** @param {string} k */
    delete: (k) => { kvStore.delete(k); return Promise.resolve(); },
  };
  /** @type {Map<string, { body: string, customMetadata?: Record<string, string> }>} */
  const store = new Map([["isr-kv.html", { body: "<p>old</p>", customMetadata: { revalidatedAt: String(Date.now()) } }]]);
  const t = tables({
    manifest: { routes: { ssg: {}, isr: { "/isr-kv": "/isr-kv.html" } }, isr: { intervals: { "/isr-kv": 3600 } } },
    staticTable: { "/isr-kv": entry({ default: () => "<p>new</p>" }, "page") },
  });
  const env = { ASSETS: fakeR2(store), NEXTCOMPILE_CACHE: kv };
  assert.equal(await (await dispatch(req("/isr-kv"), env, fakeCtx(), t)).text(), "<p>old</p>");
  kvStore.set("rev:/isr-kv", "1:other-isolate");
  const ctx = fakeCtx();
  assert.equal(await (await dispatch(req("/isr-kv"), env, ctx, t)).text(), "<p>new</p>");
  await Promise.all(ctx.pending);
  assert.equal(kvStore.has("rev:/isr-kv"), false);
  assert.equal(store.get("isr-kv.html")?.body, "<p>new</p>");
});

void test("a KV sweep marker re-renders each cached page once, then serves it from R2 again", async () => {
  /** @type {Map<string, string>} */
  const kvStore = new Map();
  const kv = {
    /** @param {string} k */
    get: (k) => Promise.resolve(kvStore.get(k) ?? null),
    /** @param {string} k @param {string} v */
    put: (k, v) => { kvStore.set(k, v); return Promise.resolve(); },
    /** @param {string} k */
    delete: (k) => { kvStore.delete(k); return Promise.resolve(); },
  };
  /** @type {Map<string, { body: string, customMetadata?: Record<string, string> }>} */
  const store = new Map([
    ["swept.html", { body: "<p>old</p>" }],
    ["other.html", { body: "<p>other old</p>" }],
  ]);
  let renders = 0;
  const t = tables({
    manifest: {
      prerenderedAt: new Date(Date.now() - 60_000).toISOString(),
      routes: { ssg: { "/swept": "/swept.html", "/other": "/other.html" }, isr: {} },
      isr: {},
    },
    staticTable: {
      "/swept": entry({ default: () => { renders++; return "<p>new</p>"; } }, "page"),
      "/other": entry({ default: () => "<p>other new</p>" }, "page"),
    },
  });
  const env = { ASSETS: fakeR2(store), NEXTCOMPILE_CACHE: kv };
  assert.equal(await (await dispatch(req("/swept"), env, fakeCtx(), t)).text(), "<p>old</p>");
  // Another isolate ran revalidatePath("/", "layout") over many pages.
  kvStore.set("rev:*", `${String(Date.now())}:sweep`);
  const ctx = fakeCtx();
  assert.equal(await (await dispatch(req("/swept"), env, ctx, t)).text(), "<p>new</p>");
  await Promise.all(ctx.pending);
  assert.match(kvStore.get("rev:/swept") ?? "", /^cleared:\d+$/);
  assert.ok(kvStore.has("rev:*"), "the shared sweep marker stays for the other pages");
  assert.equal(await (await dispatch(req("/swept"), env, fakeCtx(), t)).text(), "<p>new</p>");
  assert.equal(renders, 1, "served from R2 after the one re-render");
  assert.equal(await (await dispatch(req("/other"), env, fakeCtx(), t)).text(), "<p>other new</p>");
});

// The build's HTML was rendered at prerenderedAt; the compile (generatedAt)
// came later. A sweep in between is not in the HTML (bug: judged against
// generatedAt, it was taken as already applied and the old page was served).
void test("a KV sweep after the prerender but before the compile still re-renders", async () => {
  const sweptAt = Date.now() - 30_000;
  /**
   * The page served by a fresh deploy whose manifest carries these times,
   * with one sweep in KV at sweptAt.
   * @param {Record<string, string>} times
   */
  const served = async (times) => {
    /** @type {Map<string, string>} */
    const kvStore = new Map([["rev:*", `${String(sweptAt)}:sweep`]]);
    const kv = {
      /** @param {string} k */
      get: (k) => Promise.resolve(kvStore.get(k) ?? null),
      /** @param {string} k @param {string} v */
      put: (k, v) => { kvStore.set(k, v); return Promise.resolve(); },
      /** @param {string} k */
      delete: (k) => { kvStore.delete(k); return Promise.resolve(); },
    };
    const t = tables({
      manifest: { ...times, routes: { ssg: { "/page": "/page.html" }, isr: {} }, isr: {} },
      staticTable: { "/page": entry({ default: () => "<p>new</p>" }, "page") },
    });
    const env = { ASSETS: fakeR2(new Map([["page.html", { body: "<p>old</p>" }]])), NEXTCOMPILE_CACHE: kv };
    return await (await dispatch(req("/page"), env, fakeCtx(), t)).text();
  };
  const before = new Date(sweptAt - 60_000).toISOString();
  const after = new Date(sweptAt + 10_000).toISOString();
  assert.equal(await served({ prerenderedAt: before, generatedAt: after }), "<p>new</p>");
  // Render time unknown: the sweep applies.
  assert.equal(await served({ generatedAt: after }), "<p>new</p>");
  // Rendered after the sweep: the HTML has it.
  assert.equal(await served({ prerenderedAt: after }), "<p>old</p>");
});

void test("i18n: a compiled matcher runs the middleware on a default-locale path", async () => {
  let runs = 0;
  const t = tables({
    manifest: {
      routes: {},
      isr: {},
      i18n: { defaultLocale: "en" },
      middleware: { matchers: [{ pattern: "^(?:\\/((?!_next\\/)[^/.]{1,}))(?:\\/account)[\\/#\\?]?$" }] },
    },
    staticTable: { "/account": entry({ GET: () => new Response("acct") }) },
    middlewareRef: mwRef(() => {
      runs++;
    }),
  });
  await dispatch(req("/account"), {}, fakeCtx(), t);
  assert.equal(runs, 1);
});

// Next serves public/ at the root only; "/public/<x>" was a second, unguarded
// path to the R2 object of "/<x>".
void test("the legacy engine does not serve public files under a /public/ prefix (bug: guard bypass)", async () => {
  const store = new Map([["admin/report.pdf", { body: "SECRET" }]]);
  const env = { ASSETS: fakeR2(store) };
  for (const path of ["/public/admin/report.pdf", "/public/%61dmin/report.pdf"]) {
    const res = await dispatch(req(path), env, fakeCtx(), tables());
    assert.equal(res.status, 404, path);
    assert.notEqual(await res.text(), "SECRET", path);
  }
});

// Bug (6): when the page's R2 file was missing, the write-back put it with no
// condition, so an older render could replace a newer one written in between
// its head() and its put(). The create is conditional (etagDoesNotMatch "*");
// a lost race re-checks and keeps the newer render.
void test("write-back: creating a missing R2 file never overwrites a newer render that got there first", async () => {
  mock.timers.enable({ apis: ["Date"], now: 50_000_000 });
  try {
    /** @type {Map<string, { body: string, customMetadata?: Record<string, string> }>} */
    const store = new Map([["race-create.html", { body: "<p>build</p>" }]]);
    const bucket = fakeR2(store);
    const realPut = bucket.put.bind(bucket);
    /** @type {unknown[]} */
    const conditions = [];
    let interfered = false;
    const env = {
      ASSETS: /** @type {R2Bucket} */ (/** @type {unknown} */ ({
        get: bucket.get.bind(bucket),
        head: bucket.head.bind(bucket),
        /** @type {R2Bucket["put"]} */
        put: (key, value, opts) => {
          conditions.push(opts?.onlyIf);
          if (!interfered) {
            interfered = true; // a render that started later lands after our head()
            store.set(key, { body: "<p>newer</p>", customMetadata: { renderStartedAt: String(Date.now() + 1000) } });
          }
          return realPut(key, value, opts);
        },
      })),
    };
    const t = tables({
      manifest: { routes: { ssg: { "/race-create": "/race-create.html" }, isr: {} }, isr: {} },
      staticTable: { "/race-create": entry({ default: () => "<p>older</p>" }, "page") },
    });
    await (await dispatch(req("/race-create"), env, fakeCtx(), t)).text();
    await revalidatePath("/race-create");
    store.delete("race-create.html");
    mock.timers.tick(10);
    const ctx = fakeCtx();
    await (await dispatch(req("/race-create"), env, ctx, t)).text();
    await Promise.all(ctx.pending);
    assert.deepEqual(conditions[0], { etagDoesNotMatch: "*" });
    assert.equal(store.get("race-create.html")?.body, "<p>newer</p>", "the older render overwrote the newer one");
  } finally {
    mock.timers.reset();
  }
});

// Bug (9): a prerendered route whose prerender-manifest initialStatus is not
// 200 (Next 16 prerenders /_not-found with initialStatus 404) was served from
// R2 as a 200.
void test("a prerendered page is served with its manifest initialStatus", async () => {
  const store = new Map([
    ["_not-found.html", { body: "<h1>404: This page could not be found.</h1>" }],
    ["isr-404.html", { body: "<h1>gone</h1>", customMetadata: { revalidatedAt: String(Date.now()) } }],
  ]);
  const t = tables({
    manifest: {
      routes: {
        ssg: { "/_not-found": "_not-found.html" },
        isr: { "/isr-404": "isr-404.html" },
        initialStatus: { "/_not-found": 404, "/isr-404": 404 },
      },
      isr: { intervals: { "/isr-404": 3600 } },
    },
    staticTable: { "/_not-found": entry({ default: () => { throw new Error("must not render"); } }, "page") },
  });
  const env = { ASSETS: fakeR2(store) };
  const res = await dispatch(req("/_not-found"), env, fakeCtx(), t);
  assert.equal(res.status, 404);
  assert.equal(await res.text(), "<h1>404: This page could not be found.</h1>");
  assert.equal(res.headers.get("content-type"), "text/html; charset=utf-8");
  const isr = await dispatch(req("/isr-404"), env, fakeCtx(), t);
  assert.equal(isr.status, 404);
  assert.equal(await isr.text(), "<h1>gone</h1>");
});

// Bug (2): scheduled() / queue() requests went through the trailing-slash
// redirect, so with trailingSlash: true a cron run got a 308 instead of the
// handler. Internal triggers are exempt; and under basePath they reach the
// route at the path the entry now builds (basePath + canonical spelling).
void test("cron and queue triggers reach their handler under basePath and either trailingSlash", async () => {
  /** @type {string[]} */
  const hits = [];
  const staticTable = {
    "/api/cron": entry({ POST: () => { hits.push("cron"); return new Response("ran"); } }),
    "/api/queue/jobs": entry({ POST: () => { hits.push("queue"); return Response.json({ ack: [] }); } }),
  };
  /** @param {string} path */
  const post = (path) => new Request("http://localhost" + path, { method: "POST", body: "{}" });
  for (const trailingSlash of [false, true]) {
    const t = tables({ manifest: { basePath: "/docs", trailingSlash, routes: {}, isr: {} }, staticTable, internalTrigger: true });
    const slash = trailingSlash ? "/" : "";
    const cron = await dispatch(post("/docs/api/cron" + slash), {}, fakeCtx(), t);
    assert.equal(cron.status, 200, `cron, trailingSlash ${String(trailingSlash)}`);
    const queue = await dispatch(post("/docs/api/queue/jobs" + slash), {}, fakeCtx(), t);
    assert.equal(queue.status, 200, `queue, trailingSlash ${String(trailingSlash)}`);
  }
  // A trigger is never 308ed, even for the other spelling.
  const t = tables({ manifest: { trailingSlash: true, routes: {}, isr: {} }, staticTable, internalTrigger: true });
  assert.equal((await dispatch(post("/api/cron"), {}, fakeCtx(), t)).status, 200);
  // Browser requests still get the redirect.
  const pub = tables({ manifest: { trailingSlash: true, routes: {}, isr: {} }, staticTable });
  assert.equal((await dispatch(post("/api/cron"), {}, fakeCtx(), pub)).status, 308);
  assert.deepEqual(hits, ["cron", "queue", "cron", "queue", "cron"]);
});

// Bug (3): route handlers got a plain Request, so `request.nextUrl` and
// `request.cookies` (Next's NextRequest API) were undefined and threw. Next's
// AppRouteRouteModule hands handlers a NextRequest built with the app's
// basePath / i18n / trailingSlash.
void test("route handlers get a NextRequest with a basePath-aware nextUrl and cookies", async () => {
  /** @type {unknown[]} */
  const seen = [];
  const t = tables({
    manifest: { basePath: "/docs", routes: {}, isr: {} },
    staticTable: {
      "/api/search": entry({
        /** @param {NextRequest} r */
        GET: (r) => {
          seen.push(r instanceof NextRequest, r.nextUrl.pathname, r.nextUrl.basePath, r.nextUrl.searchParams.get("q"), r.cookies.get("theme")?.value);
          return new Response("ok");
        },
      }),
    },
  });
  const res = await dispatch(req("/docs/api/search?q=hi", { headers: { cookie: "theme=dark" } }), {}, fakeCtx(), t);
  assert.equal(res.status, 200);
  assert.deepEqual(seen, [true, "/api/search", "/docs", "hi", "dark"]);
});

void test("a root public file is served from R2 when no route matches, only when the build lists it", async () => {
  const store = new Map([
    ["robots.txt", { body: "User-agent: *" }],
    ["secret.html", { body: "page output" }],
  ]);
  const t = tables({ manifest: { routes: { ssg: {}, isr: {} }, isr: {}, publicFiles: ["robots.txt"] } });
  const res = await dispatch(req("/robots.txt"), { ASSETS: fakeR2(store) }, fakeCtx(), t);
  assert.equal(res.status, 200);
  assert.equal(await res.text(), "User-agent: *");
  assert.equal((await dispatch(req("/secret.html"), { ASSETS: fakeR2(store) }, fakeCtx(), t)).status, 404);
});

void test("a manifest without routes and tables without a dynamic table still route", async () => {
  /** @type {DispatchTables} */
  const t = { manifest: { isr: {} }, staticTable: { "/s": entry({ GET: () => new Response("s") }) } };
  assert.equal(await (await dispatch(req("/s"), {}, fakeCtx(), t)).text(), "s");
  assert.equal((await dispatch(req("/nope"), {}, fakeCtx(), t)).status, 404);
});

void test("App Router routeModule.methods handlers are found when there is no userland", async () => {
  const t = tables({
    staticTable: { "/api/m": entry({ routeModule: { methods: { GET: () => new Response("m") } } }) },
  });
  assert.equal(await (await dispatch(req("/api/m"), {}, fakeCtx(), t)).text(), "m");
});

void test("middleware gets no body for a bodyless POST, and the route still runs", async () => {
  /** @type {AdapterParams[]} */
  const seen = [];
  const t = tables({
    staticTable: { "/p": entry({ POST: () => new Response("posted") }) },
    middlewareRef: mwRef((_r, params) => {
      seen.push(params);
      return undefined;
    }),
  });
  const res = await dispatch(req("/p", { method: "POST" }), {}, fakeCtx(), t);
  assert.equal(await res.text(), "posted");
  const [params] = seen;
  assert.ok(params, "the middleware ran");
  assert.equal(/** @type {{ body?: unknown }} */ (params.request).body, undefined);
});

void test("an ISR page with no revalidate interval in the manifest is served from R2", async () => {
  const store = new Map([["feed.html", { body: "<p>cached</p>", customMetadata: { revalidatedAt: String(Date.now()) } }]]);
  const t = tables({
    manifest: { routes: { ssg: {}, isr: { "/feed": "/feed.html" } }, isr: {} },
    staticTable: { "/feed": entry({ default: () => "<p>fresh</p>" }, "page") },
  });
  const ctx = fakeCtx();
  const res = await dispatch(req("/feed"), { ASSETS: fakeR2(store) }, ctx, t);
  assert.equal(res.status, 200);
  assert.equal(await res.text(), "<p>cached</p>");
  await Promise.all(ctx.pending);
});

void test("the guard is handed the manifest i18n locales with the protection config", async () => {
  /** @type {unknown[]} */
  const seen = [];
  const t = tables({
    staticTable: { "/x": entry({ GET: () => new Response("ok") }) },
    protection: { publicPaths: ["/login"] },
    guard: (_r, _e, _c, cfg) => {
      seen.push(cfg);
      return Promise.resolve(null);
    },
  });
  t.manifest = { ...t.manifest, i18n: { locales: ["en", "FR"], defaultLocale: "en" } };
  await dispatch(req("/fr/x"), {}, fakeCtx(), t);
  assert.deepEqual(seen, [{ publicPaths: ["/login"], locales: ["en", "fr"] }]);
});

// --- round 6 branches ----------------------------------------------------------

// Next's filesystem phase matches a public file for every method, then answers
// anything but GET / HEAD with 405 and Allow: GET, HEAD (router-server.ts).
// Here a POST skipped the public-file check: with no route it was served the
// file's bytes as a 200, and an app/[slug] route took it instead of the file.
void test("a POST to a listed public file is a 405 with Allow, as in Next (bug: served the file, or the dynamic route)", async () => {
  const store = new Map([["robots.txt", { body: "User-agent: *" }]]);
  /** @type {string[]} */
  const hits = [];
  const manifest = { routes: { ssg: {}, isr: {} }, isr: {}, publicFiles: ["robots.txt"] };
  const plain = tables({ manifest, middlewareRef: mwRef(() => NextResponse.next({ headers: { "x-mw": "1" } })) });
  const withSlug = tables({
    manifest,
    dynamicTable: [{ route: "/[slug]", paramNames: ["slug"], ...entry({ POST: () => { hits.push("slug"); return new Response("slug"); } }) }],
  });
  for (const t of [plain, withSlug]) {
    const res = await dispatch(req("/robots.txt", { method: "POST", body: "x" }), { ASSETS: fakeR2(store) }, fakeCtx(), t);
    assert.equal(res.status, 405);
    assert.equal(res.headers.get("allow"), "GET, HEAD");
    assert.notEqual(await res.text(), "User-agent: *");
  }
  assert.deepEqual(hits, [], "the dynamic route must not claim a public file's path");
  // The middleware's headers still reach the 405, and GET still gets the file.
  const post = await dispatch(req("/robots.txt", { method: "POST" }), { ASSETS: fakeR2(store) }, fakeCtx(), plain);
  assert.equal(post.headers.get("x-mw"), "1");
  const get = await dispatch(req("/robots.txt"), { ASSETS: fakeR2(store) }, fakeCtx(), plain);
  assert.equal(get.status, 200);
  assert.equal(await get.text(), "User-agent: *");
  assert.equal(get.headers.get("x-mw"), "1");
});

// Reviewer repro (round 8 follow-up, 3): dotfiles dropped out of the public
// listing, so "/.env" fell through to app/[slug] (200, slug ".env"). Next
// lists them, its send refuses them (404) and router-server renders the
// app's 404 page; the bytes are never read.
void test("a listed public dotfile is the app's 404 page, never a dynamic route or its bytes (bug: /.env answered by app/[slug])", async () => {
  /** @type {string[]} */
  const reads = [];
  const bucket = fakeR2(new Map([[".env", { body: "SECRET=1" }], ["dir/.htaccess", { body: "SECRET" }]]));
  const env = {
    ASSETS: /** @type {R2Bucket} */ (/** @type {unknown} */ ({
      /** @param {string} key */
      head: (key) => {
        reads.push(key);
        return bucket.head(key);
      },
      /** @param {string} key */
      get: (key) => {
        reads.push(key);
        return bucket.get(key);
      },
    })),
  };
  /** @type {string[]} */
  const slugs = [];
  const manifest = { routes: { ssg: {}, isr: {} }, isr: {}, publicFiles: [".env", "dir/.htaccess"] };
  const dynamicTable = [
    { route: "/[slug]", paramNames: ["slug"], ...entry({ GET: (/** @type {Request} */ r) => { slugs.push(r.method + " " + r.url); return new Response("slug"); }, POST: () => { slugs.push("slug"); return new Response("slug"); } }) },
    { route: "/dir/[slug]", paramNames: ["slug"], ...entry({ GET: () => { slugs.push("dir"); return new Response("slug"); } }) },
  ];
  const withPage = tables({ manifest, dynamicTable, staticTable: { "/_not-found": entry({ default: () => "<p>nothing here</p>" }, "page") } });
  for (const path of ["/.env", "/dir/.htaccess", "/%2Eenv"]) {
    const res = await dispatch(req(path), env, fakeCtx(), withPage);
    assert.equal(res.status, 404, path);
    assert.match(await res.text(), /nothing here/, path);
  }
  const head = await dispatch(req("/.env", { method: "HEAD" }), env, fakeCtx(), withPage);
  assert.equal(head.status, 404);
  assert.equal(await head.text(), "");
  // Without a not-found page: the plain 404. A POST is the file's 405.
  const bare = tables({ manifest, dynamicTable });
  assert.equal((await dispatch(req("/.env"), env, fakeCtx(), bare)).status, 404);
  assert.equal((await dispatch(req("/.env", { method: "POST", body: "x" }), env, fakeCtx(), bare)).status, 405);
  // Only a compiled not-found page is rendered: a prerender listing alone
  // would route "/_not-found" to app/[slug] when R2 lacks the HTML.
  const ssgOnly = tables({ manifest: { ...manifest, routes: { ssg: { "/_not-found": "_not-found.html" }, isr: {} } }, dynamicTable });
  const gone = await dispatch(req("/.env"), env, fakeCtx(), ssgOnly);
  assert.equal(gone.status, 404);
  assert.equal(await gone.text(), "Not Found");
  assert.deepEqual(slugs, []);
  assert.deepEqual(reads.filter((k) => k.includes(".env") || k.includes(".htaccess")), [], "never an R2 read of a dotfile");
});

void test("a listed public file missing from R2 falls through to the routes, then 404s", async () => {
  /** @type {string[]} */
  const reads = [];
  const bucket = fakeR2(new Map());
  const env = {
    ASSETS: /** @type {R2Bucket} */ (/** @type {unknown} */ ({
      head: bucket.head.bind(bucket),
      /** @param {string} key */
      get: (key) => {
        reads.push(key);
        return bucket.get(key);
      },
    })),
  };
  const manifest = { routes: { ssg: {}, isr: {} }, isr: {}, publicFiles: ["gone.txt"] };
  assert.equal((await dispatch(req("/gone.txt"), env, fakeCtx(), tables({ manifest }))).status, 404);
  assert.deepEqual(reads, ["gone.txt"], "one R2 read for the listed file, none after routing");
  const routed = tables({ manifest, dynamicTable: [{ route: "/[slug]", paramNames: ["slug"], ...entry({ GET: () => new Response("slug") }) }] });
  assert.equal(await (await dispatch(req("/gone.txt"), env, fakeCtx(), routed)).text(), "slug");
});

void test("a fetch action on a path no route matches runs without a dynamic table, with no client manifest", async () => {
  /** @type {unknown[]} */
  const seen = [];
  /** @type {DispatchTables} */
  const t = {
    manifest: { isr: {} },
    staticTable: {},
    actionManifest: { actions: { act1: { module: "app/page", export: "42", runtime: "node" } } },
    actionLoaders: {
      "app/page": () =>
        Promise.resolve({
          __next_app__: { require: () => ({ act1: () => 7 }) },
          renderToReadableStream: (/** @type {unknown} */ model, /** @type {unknown} */ cm) => {
            seen.push(cm);
            return new Response(`0:${JSON.stringify(model)}\n`).body;
          },
        }),
    },
  };
  const res = await dispatch(actionPost("/nowhere", "[]", { "next-action": "act1", "content-type": "text/plain" }), {}, fakeCtx(), t);
  assert.equal(res.status, 200);
  assert.deepEqual(seen, [{}]);
});

void test("i18n rewrites: locales fall back to defaultLocale; a bare locale under basePath is the basePath root", async () => {
  /** @type {Record<string, string>} */
  const targets = { "/docs/a": "/docs/en/other", "/docs/b": "/docs/en", "/docs/c": "/docs/fr/other" };
  /** @param {Partial<import("./dispatcher.mjs").Manifest>} i18n */
  const t = (i18n) =>
    tables({
      manifest: { basePath: "/docs", routes: {}, isr: {}, ...i18n },
      staticTable: {
        "/other": entry({ GET: () => new Response("other") }),
        "/": entry({ GET: () => new Response("home") }),
      },
      middlewareRef: mwRef((r) => NextResponse.rewrite(new URL(targets[new URL(r.url).pathname] ?? "/docs", r.url))),
    });
  // A manifest that names only the default locale still strips it.
  const onlyDefault = t({ i18n: { defaultLocale: "en" } });
  assert.equal(await (await dispatch(req("/docs/a"), {}, fakeCtx(), onlyDefault)).text(), "other");
  assert.equal(await (await dispatch(req("/docs/b"), {}, fakeCtx(), onlyDefault)).text(), "home");
  // "fr" is no locale of this app: its path is routed as is.
  assert.equal((await dispatch(req("/docs/c"), {}, fakeCtx(), onlyDefault)).status, 404);
  // Without i18n nothing is stripped: "/en/other" is not "/other".
  assert.equal((await dispatch(req("/docs/a"), {}, fakeCtx(), t({}))).status, 404);
});

void test("next() cookies without attributes reach the page's Cookie header", async () => {
  /** @type {(string | null)[]} */
  const seen = [];
  const t = tables({
    staticTable: {
      "/c": entry({
        /** @param {Request} r */
        GET: (r) => {
          seen.push(r.headers.get("cookie"));
          return new Response("c");
        },
      }),
    },
    // What Next's adapter sends for a raw `Set-Cookie: a=1` (no attributes)
    // next to a cookies().set() one.
    middlewareRef: mwRef(() => NextResponse.next({ headers: { "x-middleware-set-cookie": "a=1, b=2; Path=/" } })),
  });
  await dispatch(req("/c", { headers: { cookie: "a=0; z=9" } }), {}, fakeCtx(), t);
  assert.deepEqual(seen, ["a=1; z=9; b=2"]);
});

void test("ISR write-back skips a re-render that has no content-type", async () => {
  /** @type {string[]} */
  const puts = [];
  const store = new Map([["bin.html", { body: "old", customMetadata: { revalidatedAt: "1" } }]]);
  const bucket = fakeR2(store);
  const env = {
    ASSETS: /** @type {R2Bucket} */ (/** @type {unknown} */ ({
      get: bucket.get.bind(bucket),
      head: bucket.head.bind(bucket),
      /** @type {R2Bucket["put"]} */
      put: (key, value, opts) => {
        puts.push(key);
        return bucket.put(key, value, opts);
      },
    })),
  };
  const t = tables({
    manifest: { routes: { ssg: {}, isr: { "/bin": "/bin.html" } }, isr: { intervals: { "/bin": 60 } } },
    staticTable: { "/bin": entry({ default: () => new Response(new TextEncoder().encode("<p>bytes</p>")) }, "page") },
  });
  const ctx = fakeCtx();
  assert.equal(await (await dispatch(req("/bin"), env, ctx, t)).text(), "old");
  await Promise.all(ctx.pending);
  assert.deepEqual(puts, [], "a response that is not declared HTML is never written over the page");
  assert.equal(store.get("bin.html")?.body, "old");
});

void test("a failing ISR write-back is logged; the stale page is still served and R2 keeps it", async () => {
  const error = mock.method(console, "error", () => undefined);
  try {
    const store = new Map([["wb.html", { body: "old", customMetadata: { revalidatedAt: "1" } }]]);
    const bucket = fakeR2(store);
    const env = {
      ASSETS: /** @type {R2Bucket} */ (/** @type {unknown} */ ({
        get: bucket.get.bind(bucket),
        head: bucket.head.bind(bucket),
        put: () => Promise.reject(new Error("R2 unavailable")),
      })),
    };
    const t = tables({
      manifest: { routes: { ssg: {}, isr: { "/wb": "/wb.html" } }, isr: { intervals: { "/wb": 60 } } },
      staticTable: { "/wb": entry({ default: () => "<p>fresh</p>" }, "page") },
    });
    const ctx = fakeCtx();
    const res = await dispatch(req("/wb"), env, ctx, t);
    assert.equal(res.status, 200);
    assert.equal(await res.text(), "old");
    await Promise.all(ctx.pending);
    const logged = error.mock.calls.map((c) => c.arguments);
    assert.ok(
      logged.some(([msg, err]) => msg === "[nextcompile isr write-back failed]" && err instanceof Error && err.message === "R2 unavailable"),
      "the write-back failure is logged with its cause",
    );
    assert.equal(store.get("wb.html")?.body, "old");
  } finally {
    error.mock.restore();
  }
});

void test("a PPR page is rendered, never answered with its prerendered static shell", async () => {
  /** @type {string[]} */
  const reads = [];
  const bucket = fakeR2(new Map([["ppr.html", { body: "<p>shell</p>" }]]));
  const env = {
    ASSETS: /** @type {R2Bucket} */ (/** @type {unknown} */ ({
      head: bucket.head.bind(bucket),
      /** @param {string} key */
      get: (key) => {
        reads.push(key);
        return bucket.get(key);
      },
    })),
  };
  const t = tables({
    manifest: { routes: { ssg: { "/ppr": "/ppr.html" }, isr: {} }, isr: {} },
    staticTable: { "/ppr": { ...entry({ default: () => "<p>live</p>" }, "page"), ppr: true } },
  });
  const res = await dispatch(req("/ppr"), env, fakeCtx(), t);
  assert.equal(await res.text(), "<p>live</p>");
  assert.deepEqual(reads, [], "the shell is never read");
});

void test("an ISR page is read from the cacheVersion folder first, then from the build's own HTML", async () => {
  const now = String(Date.now());
  const store = new Map([
    ["_nextdeploy/releases/v1/cccc/fresh.html", { body: "<p>regenerated</p>", customMetadata: { revalidatedAt: now } }],
    ["_nextdeploy/releases/v1/fresh.html", { body: "<p>build fresh</p>", customMetadata: { revalidatedAt: now } }],
    ["_nextdeploy/releases/v1/only-build.html", { body: "<p>build</p>", customMetadata: { revalidatedAt: now } }],
  ]);
  const t = tables({
    manifest: {
      routes: { ssg: {}, isr: { "/fresh": "/fresh.html", "/only-build": "/only-build.html" } },
      isr: { intervals: { "/fresh": 3600, "/only-build": 3600 } },
      assetVersion: "v1",
      cacheVersion: "v1/cccc",
    },
    staticTable: {
      "/fresh": entry({ default: () => assert.fail("must not render") }, "page"),
      "/only-build": entry({ default: () => assert.fail("must not render") }, "page"),
    },
  });
  const env = { ASSETS: fakeR2(store) };
  assert.equal(await (await dispatch(req("/fresh"), env, fakeCtx(), t)).text(), "<p>regenerated</p>");
  assert.equal(await (await dispatch(req("/only-build"), env, fakeCtx(), t)).text(), "<p>build</p>");
});

// The shape Go writes (nextcore addInitialResponse, from a real Next 16.0.10
// webpack build: testdata/next-16.0.10-webpack-redirect): initialHeaders only
// beside a non-200 initialStatus, never x-next-cache-tags (Next strips it
// outside minimal mode), and nothing at all for a 200 page.
void test("prerendered pages are served with the initialStatus / initialHeaders Go records for them", async () => {
  const store = new Map([
    ["go.html", { body: "<p>redirecting</p>" }],
    ["_not-found.html", { body: "<h1>404</h1>" }],
    ["plain.html", { body: "<p>plain</p>" }],
  ]);
  const prerendered = { "x-nextjs-prerender": "1", "x-nextjs-stale-time": "300" };
  const t = tables({
    manifest: {
      routes: {
        ssg: { "/go": "go.html", "/_not-found": "_not-found.html", "/plain": "plain.html" },
        isr: {},
        initialStatus: { "/go": 307, "/_not-found": 404 },
        initialHeaders: { "/go": { location: "/", ...prerendered }, "/_not-found": prerendered },
      },
      isr: {},
    },
  });
  const env = { ASSETS: fakeR2(store) };
  const go = await dispatch(req("/go"), env, fakeCtx(), t);
  assert.equal(go.status, 307);
  assert.equal(go.headers.get("location"), "/");
  assert.equal(go.headers.get("x-nextjs-stale-time"), "300");
  const missing = await dispatch(req("/_not-found"), env, fakeCtx(), t);
  assert.equal(missing.status, 404);
  assert.equal(missing.headers.get("x-nextjs-prerender"), "1");
  assert.equal(await missing.text(), "<h1>404</h1>");
  const plain = await dispatch(req("/plain"), env, fakeCtx(), t);
  assert.equal(plain.status, 200);
  assert.equal(plain.headers.get("x-nextjs-prerender"), null);
  assert.equal(await plain.text(), "<p>plain</p>");
});

void test("an RSC page goes to the Server Components renderer: a client navigation gets its empty 204", async () => {
  let loads = 0;
  const t = tables({
    staticTable: {
      "/app": {
        kind: "page",
        usesRSC: true,
        load: () => {
          loads++;
          return Promise.resolve({ default: () => "<p>legacy path</p>" });
        },
      },
    },
  });
  const res = await dispatch(req("/app", { headers: { rsc: "1" } }), {}, fakeCtx(), t);
  assert.equal(res.status, 204);
  assert.equal(await res.text(), "");
  assert.equal(loads, 0, "no legacy default-export render");
});

void test("a middleware adapter that throws on a POST is a 500; its body copy is released and the route never runs", async () => {
  const error = mock.method(console, "error", () => undefined);
  try {
    /** @type {ReadableStream | undefined} */
    let copy;
    let ran = 0;
    const t = tables({
      staticTable: { "/p": entry({ POST: () => { ran++; return new Response("posted"); } }) },
      middlewareRef: {
        load: () =>
          Promise.resolve({
            /** @param {{ request: { body?: ReadableStream } }} params */
            default: (params) => {
              copy = params.request.body;
              throw new Error("adapter blew up");
            },
          }),
      },
    });
    const res = await dispatch(req("/p", { method: "POST", body: "payload" }), {}, fakeCtx(), t);
    assert.equal(res.status, 500);
    assert.equal(await res.text(), "Internal Server Error");
    assert.equal(ran, 0);
    assert.ok(copy, "the adapter was handed a body copy");
    assert.deepEqual(await copy.getReader().read(), { done: true, value: undefined }, "the copy is cancelled, not left buffering");
    assert.match(String(error.mock.calls[0]?.arguments[1]), /adapter blew up/);
  } finally {
    error.mock.restore();
  }
});

void test("response headers a handler sets through the request store are merged into its response", async () => {
  const { requestAsyncStorage } = await import("./next_shims/async_storages.mjs");
  const t = tables({
    staticTable: {
      "/h": entry({
        GET: () => {
          requestAsyncStorage.getStore()?.headers.set("x-from-store", "1");
          return new Response("h", { status: 202, headers: { "x-own": "1" } });
        },
      }),
    },
  });
  const res = await dispatch(req("/h"), {}, fakeCtx(), t);
  assert.equal(res.status, 202);
  assert.equal(res.headers.get("x-from-store"), "1");
  assert.equal(res.headers.get("x-own"), "1");
  assert.equal(res.headers.get("set-cookie"), null);
  assert.equal(await res.text(), "h");
});
