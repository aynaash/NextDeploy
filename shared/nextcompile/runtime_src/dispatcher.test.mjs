// @ts-check
// Behaviour tests for the legacy-engine request dispatcher. Network, R2, KV
// and the Worker ctx are fakes; every assertion is on the Response.
import { test } from "node:test";
import assert from "node:assert/strict";

import { dispatch } from "./dispatcher.mjs";
import { NextResponse } from "./next_shims/server.mjs";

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

void test("middleware can short-circuit or hand back a rewritten request", async () => {
  const staticTable = {
    "/a": entry({ GET: () => new Response("a") }),
    "/b": entry({ GET: () => new Response("b") }),
  };
  const stop = tables({
    staticTable,
    middlewareRef: { load: () => Promise.resolve({ default: () => new Response("mw", { status: 401 }) }) },
  });
  assert.equal((await dispatch(req("/a"), {}, fakeCtx(), stop)).status, 401);

  const rewrite = tables({
    staticTable,
    middlewareRef: {
      load: () =>
        Promise.resolve({
          /** @param {Request} r */
          middleware: (r) => ({ request: new Request(r.url, { headers: { "x-rewritten": "1" } }) }),
        }),
    },
  });
  // The request object is replaced; routing still uses the original path.
  assert.equal(await (await dispatch(req("/a"), {}, fakeCtx(), rewrite)).text(), "a");

  const junk = tables({
    staticTable,
    middlewareRef: { load: () => Promise.resolve({ default: () => ({ request: "not a request" }) }) },
  });
  assert.equal(await (await dispatch(req("/b"), {}, fakeCtx(), junk)).text(), "b");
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
    proxyRef: {
      load: () =>
        Promise.resolve({
          proxy: () => {
            proxyRuns++;
          },
        }),
    },
    middlewareRef: {
      load: () =>
        Promise.resolve({
          default: () => {
            mwRuns++;
          },
        }),
    },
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
    proxyRef: {
      load: () =>
        Promise.resolve({
          default: () => {
            proxyRuns++;
          },
        }),
    },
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
  const bucket = {
    /** @param {string} key */
    get(key) {
      const hit = store.get(key);
      if (!hit) return Promise.resolve(null);
      return Promise.resolve({ body: hit.body, customMetadata: hit.customMetadata, writeHttpMetadata: () => undefined });
    },
    /**
     * @param {string} key
     * @param {ArrayBuffer} bytes
     * @param {{ customMetadata?: Record<string, string> }} opts
     */
    put(key, bytes, opts) {
      store.set(key, { body: new TextDecoder().decode(bytes), ...(opts.customMetadata ? { customMetadata: opts.customMetadata } : {}) });
      return Promise.resolve(null);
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

void test("an expired ISR page re-renders and is written back to R2", async () => {
  const store = new Map([["news.html", { body: "old", customMetadata: { revalidatedAt: "1" } }]]);
  const ctx = fakeCtx();
  const t = tables({
    manifest: { routes: { ssg: {}, isr: { "/news": "/news.html" } }, isr: { intervals: { "/news": 60 } } },
    staticTable: { "/news": entry({ default: () => "<p>fresh</p>" }, "page") },
  });
  const res = await dispatch(req("/news"), { ASSETS: fakeR2(store) }, ctx, t);
  assert.equal(await res.text(), "<p>fresh</p>");
  await Promise.all(ctx.pending);
  assert.equal(store.get("news.html")?.body, "<p>fresh</p>");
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

/**
 * @param {(r: Request) => unknown} fn
 * @returns {import("./dispatcher.mjs").MiddlewareRef}
 */
function mwRef(fn) {
  return { load: () => Promise.resolve({ default: fn }) };
}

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
