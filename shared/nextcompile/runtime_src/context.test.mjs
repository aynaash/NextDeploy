// @ts-check
// Tests for per-request context, the Next 15 async accessors, after(), and the
// @opennextjs/cloudflare compatibility symbol.
// Run with: node --test shared/nextcompile/runtime_src/context.test.mjs
import { test } from "node:test";
import assert from "node:assert/strict";

import {
  runWithContext,
  runWithCloudflareContext,
  createRequestContext,
  getContext,
  cookies,
  headers,
  draftMode,
  after,
  parseCookieHeader,
  setPreviewModeId,
} from "./context.mjs";
import { dispatch } from "./dispatcher.mjs";

/** @typedef {import("./context.mjs").RequestContext} RequestContext */
/** @typedef {import("./context.mjs").WorkerCtx} WorkerCtx */

const CF_CONTEXT_SYMBOL = Symbol.for("__cloudflare-context__");

/** @returns {unknown} the current value of the global symbol. */
function readCfGlobal() {
  /** @type {unknown} */
  const v = Reflect.get(globalThis, CF_CONTEXT_SYMBOL);
  return v;
}

/** @param {unknown} v */
function writeCfGlobal(v) {
  Reflect.set(globalThis, CF_CONTEXT_SYMBOL, v);
}

/**
 * @param {unknown} v
 * @returns {Record<string, unknown>}
 */
function asRecord(v) {
  assert.ok(typeof v === "object" && v !== null, `expected an object, got ${String(v)}`);
  return /** @type {Record<string, unknown>} */ (v);
}

/** The global symbol's value, asserted to be an object. */
function cfGlobal() {
  return asRecord(readCfGlobal());
}

/**
 * A fake ExecutionContext that records what it is handed.
 *
 * @returns {WorkerCtx & { pending: Promise<unknown>[] }}
 */
function fakeWorkerCtx() {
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
 * A promise plus the function that resolves it.
 *
 * @returns {{ promise: Promise<void>, release: () => void }}
 */
function gate() {
  /** @type {() => void} */
  let release = () => undefined;
  const promise = /** @type {Promise<void>} */ (
    new Promise((resolve) => {
      release = () => {
        resolve(undefined);
      };
    })
  );
  return { promise, release };
}

/**
 * @param {string} url
 * @param {Record<string, string>} [hdrs]
 * @param {WorkerCtx | null} [workerCtx]
 * @returns {RequestContext}
 */
function makeCtx(url, hdrs = {}, workerCtx = null) {
  const req = new Request(url, { headers: hdrs });
  return createRequestContext(req, { NAME: url }, new URL(url), {}, workerCtx);
}

/**
 * Capture console.error calls for the duration of fn.
 *
 * @template T
 * @param {() => Promise<T>} fn
 * @returns {Promise<{ result: T, logged: unknown[][] }>}
 */
async function captureErrors(fn) {
  /** @type {unknown[][]} */
  const logged = [];
  const orig = console.error;
  console.error = (/** @type {unknown[]} */ ...args) => {
    logged.push(args);
  };
  try {
    const result = await fn();
    return { result, logged };
  } finally {
    console.error = orig;
  }
}

// ── @opennextjs/cloudflare symbol ────────────────────────────────────────────

void test("runWithContext populates Symbol.for('__cloudflare-context__') with env, ctx, cf", async () => {
  const dbBinding = { prepare: () => "ok" };
  const mediaBucket = { get: () => Promise.resolve(null) };
  const env = { DB: dbBinding, MEDIA: mediaBucket };
  const workerCtx = fakeWorkerCtx();
  const cf = { country: "US", city: "Austin" };
  const req = new Request("https://hersi.dev/api/blog/analytics");
  Object.defineProperty(req, "cf", { value: cf });

  const reqCtx = createRequestContext(req, env, new URL(req.url), {}, workerCtx);

  /** @type {Record<string, unknown> | undefined} */
  let seen;
  await runWithContext(reqCtx, async () => {
    await Promise.resolve();
    seen = cfGlobal();
  });

  assert.ok(seen);
  assert.equal(seen["env"], env);
  assert.equal(asRecord(seen["env"])["DB"], dbBinding);
  assert.equal(asRecord(seen["env"])["MEDIA"], mediaBucket);
  assert.equal(seen["ctx"], workerCtx);
  assert.equal(seen["cf"], cf);
  assert.equal(readCfGlobal(), undefined);
});

void test("concurrent requests maintain isolated @opennextjs/cloudflare contexts across awaits", async () => {
  const envA = { DB: "db-a" };
  const envB = { DB: "db-b" };
  const ctxA = fakeWorkerCtx();
  const ctxB = fakeWorkerCtx();
  const cfA = { colo: "ZAG" };
  const cfB = { colo: "FRA" };

  const gateA = gate();
  const gateB = gate();

  const pA = runWithCloudflareContext({ env: envA, ctx: ctxA, cf: cfA }, async () => {
    const before = cfGlobal();
    await gateA.promise;
    const afterGate = cfGlobal();
    gateB.release();
    return { before, afterGate };
  });

  const pB = runWithCloudflareContext({ env: envB, ctx: ctxB, cf: cfB }, async () => {
    const insideB = cfGlobal();
    gateA.release();
    await gateB.promise;
    const afterB = cfGlobal();
    return { insideB, afterB };
  });

  const [resA, resB] = await Promise.all([pA, pB]);
  assert.equal(resA.before["env"], envA);
  assert.equal(resA.afterGate["env"], envA);
  assert.equal(resA.afterGate["ctx"], ctxA);
  assert.equal(resA.afterGate["cf"], cfA);

  assert.equal(resB.insideB["env"], envB);
  assert.equal(resB.afterB["env"], envB);
  assert.equal(resB.afterB["ctx"], ctxB);
  assert.equal(resB.afterB["cf"], cfB);
});

void test("runWithCloudflareContext fills defaults for missing fields", () => {
  const seen = runWithCloudflareContext(null, () => cfGlobal());
  assert.deepEqual(seen, { env: {}, ctx: undefined, cf: undefined });
  const seenNullCtx = runWithCloudflareContext({ ctx: null }, () => cfGlobal());
  assert.equal(seenNullCtx["ctx"], undefined);
});

void test("external globalThis[Symbol.for('__cloudflare-context__')] fallback is preserved and restored", async () => {
  const fallback = { env: { FALLBACK: true }, ctx: undefined, cf: undefined };
  writeCfGlobal(fallback);
  try {
    assert.equal(readCfGlobal(), fallback);
    const reqEnv = { DB: "req-db" };
    await runWithCloudflareContext({ env: reqEnv, ctx: undefined, cf: undefined }, async () => {
      await Promise.resolve();
      assert.equal(cfGlobal()["env"], reqEnv);
    });
    assert.equal(readCfGlobal(), fallback);
  } finally {
    writeCfGlobal(undefined);
  }
});

// Bug: a write to the global from inside a request used to land in the
// module-level fallback, so code reading the global outside any request scope
// (a queue/scheduled handler, startup code) got that request's ctx and cf.
void test("a write to the global inside a request stays in that request", async () => {
  const gateA = gate();
  const gateB = gate();
  const valueA = { env: { WHO: "A" }, ctx: undefined, cf: { ip: "a-user" } };

  const pA = runWithCloudflareContext({ env: { WHO: "A-base" } }, async () => {
    writeCfGlobal(valueA);
    const own = readCfGlobal();
    gateB.release();
    await gateA.promise;
    return { own, later: readCfGlobal() };
  });
  const pB = runWithCloudflareContext({ env: { WHO: "B" } }, async () => {
    await gateB.promise;
    const seenByB = cfGlobal();
    gateA.release();
    return seenByB;
  });

  const [resA, seenByB] = await Promise.all([pA, pB]);
  assert.equal(resA.own, valueA, "the writer reads back its own write");
  assert.equal(resA.later, valueA, "the write survives awaits in the same request");
  assert.deepEqual(seenByB["env"], { WHO: "B" }, "a concurrent request never sees it");
  assert.equal(readCfGlobal(), undefined, "code outside any request never sees it");

  const fresh = runWithCloudflareContext({ env: { WHO: "C" } }, () => cfGlobal());
  assert.deepEqual(fresh["env"], { WHO: "C" }, "a later request never sees it");
});

void test("dispatch() exposes Symbol.for('__cloudflare-context__') during entry.load() and handler execution", async () => {
  const dbBinding = { prepare: () => "d1" };
  const env = { DB: dbBinding };
  const workerCtx = fakeWorkerCtx();
  const cf = { country: "KE" };
  const req = new Request("https://hersi.dev/api/blog/analytics");
  Object.defineProperty(req, "cf", { value: cf });

  /** @type {Record<string, unknown> | undefined} */
  let seenInLoad;
  /** @type {Record<string, unknown> | undefined} */
  let seenInHandler;

  const tables = {
    manifest: { routes: { ssg: {}, isr: {} }, isr: {} },
    staticTable: {
      "/api/blog/analytics": {
        kind: "api",
        load() {
          seenInLoad = cfGlobal();
          return Promise.resolve({
            GET() {
              seenInHandler = cfGlobal();
              return Response.json({ dbOk: asRecord(cfGlobal()["env"])["DB"] === dbBinding });
            },
          });
        },
      },
    },
    dynamicTable: [],
    middlewareRef: undefined,
    proxyRef: undefined,
    actionManifest: undefined,
    actionLoaders: undefined,
  };

  /** @type {unknown} */
  const res = await dispatch(req, env, workerCtx, tables);
  assert.ok(res instanceof Response);
  assert.equal(res.status, 200);
  assert.deepEqual(await res.json(), { dbOk: true });
  assert.ok(seenInLoad);
  assert.equal(asRecord(seenInLoad["env"])["DB"], dbBinding);
  assert.equal(seenInLoad["ctx"], workerCtx);
  assert.equal(seenInLoad["cf"], cf);
  assert.ok(seenInHandler);
  assert.equal(asRecord(seenInHandler["env"])["DB"], dbBinding);
  assert.equal(readCfGlobal(), undefined);
});

// ── RequestContext ───────────────────────────────────────────────────────────

void test("createRequestContext fills defaults", () => {
  const req = new Request("https://a.example/x");
  const ctx = createRequestContext(req, {}, new URL(req.url), undefined, undefined);
  assert.deepEqual(ctx.params, {});
  assert.equal(ctx.workerCtx, null);
  assert.deepEqual(ctx.draft, { enabled: false });
  assert.deepEqual(ctx.setCookies, []);
  assert.deepEqual(ctx.revalidatedPaths, []);
  assert.deepEqual(ctx.revalidatedTags, []);
  assert.equal([...ctx.responseHeaders.keys()].length, 0);
});

void test("getContext throws outside a request scope; the async accessors reject", async () => {
  assert.throws(() => getContext(), Error);
  await assert.rejects(cookies(), Error);
  await assert.rejects(headers(), Error);
  await assert.rejects(draftMode(), Error);
});

// Module state outlives requests and one isolate serves many users at once:
// every accessor must see its own request across interleaved awaits.
void test("interleaved requests each see their own context, cookies and headers", async () => {
  const gateA = gate();
  const gateB = gate();
  const ctxA = makeCtx("https://a.example/a", { cookie: "user=alice", "x-who": "A" });
  const ctxB = makeCtx("https://a.example/b", { cookie: "user=bob", "x-who": "B" });

  const pA = runWithContext(ctxA, async () => {
    (await cookies()).set("session", "a-secret");
    gateB.release();
    await gateA.promise;
    return {
      url: getContext().url.pathname,
      user: (await cookies()).get("user")?.value,
      session: (await cookies()).get("session")?.value,
      who: (await headers()).get("x-who"),
    };
  });
  const pB = runWithContext(ctxB, async () => {
    await gateB.promise;
    const seen = {
      url: getContext().url.pathname,
      user: (await cookies()).get("user")?.value,
      session: (await cookies()).get("session")?.value,
      who: (await headers()).get("x-who"),
    };
    gateA.release();
    return seen;
  });

  const [a, b] = await Promise.all([pA, pB]);
  assert.deepEqual(a, { url: "/a", user: "alice", session: "a-secret", who: "A" });
  assert.deepEqual(b, { url: "/b", user: "bob", session: undefined, who: "B" });
  assert.equal(ctxB.setCookies.length, 0, "A's Set-Cookie never lands on B's response");
});

// ── cookies() ────────────────────────────────────────────────────────────────

// Bug: decodeURIComponent threw URIError on a malformed escape from the
// client, so one bad Cookie header crashed every render that read cookies.
void test("cookies() survives a malformed %-escape in the Cookie header", async () => {
  // Like Next's RequestCookies: a value it cannot decode is dropped, and a
  // name is taken as written.
  const ctx = makeCtx("https://a.example/", { cookie: "bad=%zz; good=ok; %E0%A4%A=1; s=kept; s=%E0%A4%A" });
  const jar = await runWithContext(ctx, () => cookies());
  assert.equal(jar.get("bad"), undefined);
  assert.deepEqual(jar.get("good"), { name: "good", value: "ok" });
  assert.equal(jar.has("%E0%A4%A"), true);
  assert.deepEqual(jar.get("s"), { name: "s", value: "kept" }, "a malformed later value leaves the earlier one");
});

// Next's RequestCookies (what a compiled middleware.ts reads) keeps the LAST
// occurrence of a name; first-wins here let `s=attacker; s=victim` pass a
// middleware that checked s=victim while the page read "attacker".
void test("cookies() keeps '=' inside values, decodes, and keeps the last duplicate, as Next", async () => {
  const ctx = makeCtx("https://a.example/", { cookie: "jwt=a.b==; name=J%C3%B6rg; dup=1; dup=2; flag" });
  const jar = await runWithContext(ctx, () => cookies());
  assert.equal(jar.get("jwt")?.value, "a.b==");
  assert.equal(jar.get({ name: "name" })?.value, "Jörg");
  assert.equal(jar.get("dup")?.value, "2");
  assert.equal(jar.get("flag")?.value, "true", "a piece without '=' is that name with the value \"true\"");
  assert.equal(jar.get("missing"), undefined);
  assert.equal(jar.size, 4);
  assert.deepEqual(jar.getAll(), [
    { name: "jwt", value: "a.b==" },
    { name: "name", value: "Jörg" },
    { name: "dup", value: "2" },
    { name: "flag", value: "true" },
  ]);
  assert.deepEqual(jar.getAll("dup"), [{ name: "dup", value: "2" }]);
  assert.deepEqual(jar.getAll({ name: "missing" }), []);
});

void test("cookies() with no Cookie header is empty", async () => {
  const jar = await runWithContext(makeCtx("https://a.example/"), () => cookies());
  assert.deepEqual(jar.getAll(), []);
  assert.equal(jar.size, 0);
});

// Bug: set() cleared a cache and re-read the request header, so a read after
// a write still returned the old value, and a delete never hid the cookie.
void test("cookies() reads back this request's own set() and delete(), across handles", async () => {
  const ctx = makeCtx("https://a.example/", { cookie: "theme=light; gone=1" });
  await runWithContext(ctx, async () => {
    const jar = await cookies();
    jar.set("theme", "dark");
    jar.set("fresh", "new");
    jar.delete("gone");
    assert.equal(jar.get("theme")?.value, "dark");
    const other = await cookies();
    assert.equal(other.get("theme")?.value, "dark");
    assert.equal(other.get("fresh")?.value, "new");
    assert.equal(other.has("gone"), false);
    assert.equal(other.get("gone"), undefined);
  });
});

// Bug: set() added HttpOnly, Secure and SameSite=Lax nobody asked for and
// percent-encoded the name. Next's cookies().set() (@edge-runtime/cookies
// stringifyCookie) writes the name as given, only the attributes passed, and
// Path=/ by default; the expectations below are its output for the same calls.
void test("cookies().set() writes exactly Next's Set-Cookie: no implicit attributes", async () => {
  const ctx = makeCtx("https://a.example/");
  await runWithContext(ctx, async () => {
    (await cookies()).set("a b", "x;y");
  });
  assert.deepEqual(ctx.setCookies, ["a b=x%3By; Path=/"]);
});

void test("cookies().set() honours every option in Next's attribute order", async () => {
  const ctx = makeCtx("https://a.example/");
  const when = Date.UTC(2030, 0, 2, 3, 4, 5);
  await runWithContext(ctx, async () => {
    const jar = await cookies();
    jar.set("a", "1", {
      path: "/app",
      domain: "example.com",
      expires: new Date(when),
      httpOnly: false,
      secure: false,
      sameSite: "strict",
    });
    jar.set("b", "2", { expires: when, sameSite: true });
    jar.set({ name: "obj", value: "v", path: "/p", httpOnly: true, secure: true, sameSite: "lax", partitioned: true, priority: "high" });
    jar.set("m", "1", { maxAge: 0 });
    jar.set("p", "1", { path: "" });
  });
  assert.deepEqual(ctx.setCookies, [
    "a=1; Path=/app; Expires=Wed, 02 Jan 2030 03:04:05 GMT; Domain=example.com; SameSite=strict",
    "b=2; Path=/; Expires=Wed, 02 Jan 2030 03:04:05 GMT; SameSite=true",
    "obj=v; Path=/p; Secure; HttpOnly; SameSite=lax; Partitioned; Priority=high",
    "m=1; Path=/; Max-Age=0",
    "p=1",
  ]);
});

void test("cookies().set() with maxAge also writes the Expires Next derives from it", async () => {
  const ctx = makeCtx("https://a.example/");
  const before = Date.now();
  await runWithContext(ctx, async () => {
    (await cookies()).set("s", "1", { maxAge: 60 });
  });
  const [cookie = ""] = ctx.setCookies;
  const m = /^s=1; Path=\/; Expires=([^;]+); Max-Age=60$/.exec(cookie);
  assert.ok(m, cookie);
  const expires = Date.parse(m[1] ?? "");
  assert.ok(expires >= Math.floor(before / 1000) * 1000 + 59_000 && expires <= Date.now() + 61_000, cookie);
});

void test("cookies() reads a maxAge set back: Max-Age=0 hides the cookie, a positive one keeps it", async () => {
  const ctx = makeCtx("https://a.example/");
  await runWithContext(ctx, async () => {
    const jar = await cookies();
    jar.set("gone", "1", { maxAge: 0 });
    jar.set("kept", "2", { maxAge: 60 });
    const again = await cookies();
    assert.equal(again.get("gone"), undefined);
    assert.equal(again.get("kept")?.value, "2");
  });
});

// Bug: Next's object form `set({ name, value, ...options })` used to write a
// cookie literally named "%5Bobject%20Object%5D". delete() expires the cookie
// the way Next does (Expires=epoch), and a second set() of a name replaces the
// first instead of sending two Set-Cookie headers for it.
void test("cookies().set() and delete() accept Next's object form", async () => {
  const ctx = makeCtx("https://a.example/", { cookie: "plain=1" });
  await runWithContext(ctx, async () => {
    const jar = await cookies();
    const ret = jar.set({ name: "obj", value: "v", path: "/p", httpOnly: false });
    assert.equal(ret, jar, "set() returns the jar for chaining, like Next");
    jar.set({ name: "novalue" });
    jar.delete({ name: "obj", path: "/p" });
    jar.delete("plain");
    assert.equal(jar.has("plain"), false, "a deleted cookie is gone from the read view");
    assert.equal(jar.has("obj"), false);
  });
  assert.deepEqual(ctx.setCookies, [
    "obj=; Path=/p; Expires=Thu, 01 Jan 1970 00:00:00 GMT",
    "novalue=; Path=/",
    "plain=; Path=/; Expires=Thu, 01 Jan 1970 00:00:00 GMT",
  ]);
});

void test("cookies() reads back its own Set-Cookie even when the value is not valid percent-encoding", async () => {
  const ctx = makeCtx("https://a.example/", { cookie: "x=1" });
  ctx.setCookies.push("x=%zz; Path=/", "=nameless; Path=/");
  const jar = await runWithContext(ctx, () => cookies());
  assert.deepEqual(jar.get("x"), { name: "x", value: "%zz" });
  assert.equal(jar.size, 1);
});

void test("parseCookieHeader handles null, empty and nameless pieces", () => {
  assert.equal(parseCookieHeader(null).size, 0);
  assert.equal(parseCookieHeader("").size, 0);
  assert.deepEqual([...parseCookieHeader("=v; ;a=1")], [["", "v"], ["a", "1"]]);
  assert.deepEqual([...parseCookieHeader("=v; a=1")], [["", "v"], ["a", "1"]]);
});

// ── headers() ────────────────────────────────────────────────────────────────

void test("headers() is a read-only view of the request headers", async () => {
  const ctx = makeCtx("https://a.example/", { "x-a": "1", "x-b": "2" });
  const h = await runWithContext(ctx, () => headers());
  assert.equal(h.get("x-a"), "1");
  assert.equal(h.has("x-b"), true);
  assert.equal(h.get("missing"), null);
  assert.deepEqual([...h.keys()], ["x-a", "x-b"]);
  assert.deepEqual([...h.values()], ["1", "2"]);
  assert.deepEqual([...h.entries()], [["x-a", "1"], ["x-b", "2"]]);
  assert.deepEqual([...h], [["x-a", "1"], ["x-b", "2"]]);
  /** @type {string[]} */
  const seen = [];
  h.forEach((v, k) => {
    seen.push(`${k}=${v}`);
  });
  assert.deepEqual(seen, ["x-a=1", "x-b=2"]);
  assert.throws(() => h.set(), Error);
  assert.throws(() => h.append(), Error);
  assert.throws(() => h.delete(), Error);
  assert.equal(ctx.request.headers.get("x-a"), "1", "the request is unchanged");
});

// ── draftMode() ──────────────────────────────────────────────────────────────

void test("draftMode() flips the flag and queues the build's bypass cookie", async () => {
  setPreviewModeId("build-secret");
  try {
    const ctx = makeCtx("https://a.example/");
    await runWithContext(ctx, async () => {
      const dm = await draftMode();
      assert.equal(dm.isEnabled, false);
      dm.enable();
      assert.equal(dm.isEnabled, true);
      assert.equal(ctx.draft.enabled, true);
      dm.disable();
      assert.equal(dm.isEnabled, false);
    });
    assert.equal(ctx.setCookies.length, 2);
    assert.match(ctx.setCookies[0] ?? "", /^__prerender_bypass=build-secret; Path=\/; HttpOnly; SameSite=None; Secure$/);
    assert.match(ctx.setCookies[1] ?? "", /^__prerender_bypass=; .*Max-Age=0/);
  } finally {
    setPreviewModeId(undefined);
  }
});

void test("draft mode is on only when the cookie equals the build's previewModeId", () => {
  /** @param {string} cookie */
  const draftFor = (cookie) =>
    createRequestContext(new Request("https://a.example/", { headers: { cookie } }), {}, new URL("https://a.example/"), {}, null).draft.enabled;
  setPreviewModeId("build-secret");
  try {
    assert.equal(draftFor("__prerender_bypass=build-secret"), true);
    assert.equal(draftFor("__prerender_bypass=1"), false, "a forged value must not enable draft mode");
    assert.equal(draftFor(""), false);
  } finally {
    setPreviewModeId(undefined);
  }
  assert.equal(draftFor("__prerender_bypass="), false, "no secret: draft mode can never be on");
});

void test("draftMode().enable() throws when the build has no previewModeId", async () => {
  const ctx = makeCtx("https://a.example/");
  await runWithContext(ctx, async () => {
    const dm = await draftMode();
    assert.throws(() => {
      dm.enable();
    }, /previewModeId/);
  });
  assert.deepEqual(ctx.setCookies, []);
});

// ── after() ──────────────────────────────────────────────────────────────────

void test("after() hands waitUntil a promise that settles once the task ran, in the request's context", async () => {
  const workerCtx = fakeWorkerCtx();
  const ctx = makeCtx("https://a.example/after", {}, workerCtx);
  /** @type {string[]} */
  const ran = [];
  runWithContext(ctx, () => {
    after(async () => {
      await Promise.resolve();
      ran.push(getContext().url.pathname);
    });
  });
  assert.equal(workerCtx.pending.length, 1);
  await Promise.all(workerCtx.pending);
  assert.deepEqual(ran, ["/after"]);
});

void test("after() swallows and logs a throwing or rejecting task", async () => {
  const workerCtx = fakeWorkerCtx();
  const ctx = makeCtx("https://a.example/", {}, workerCtx);
  const { logged } = await captureErrors(async () => {
    runWithContext(ctx, () => {
      after(() => {
        throw new Error("sync boom");
      });
      after(() => Promise.reject(new Error("async boom")));
    });
    await Promise.all(workerCtx.pending);
  });
  assert.equal(logged.length, 2);
  assert.ok(logged.every((args) => args.some((a) => a instanceof Error)));
});

// Next's after() takes a Promise as well as a function; ours used to throw a
// TypeError for a Promise, failing the whole request.
void test("after() accepts a Promise", async () => {
  const workerCtx = fakeWorkerCtx();
  const ctx = makeCtx("https://a.example/", {}, workerCtx);
  let done = false;
  const task = Promise.resolve().then(() => {
    done = true;
  });
  runWithContext(ctx, () => {
    after(task);
  });
  assert.equal(workerCtx.pending.length, 1);
  await Promise.all(workerCtx.pending);
  assert.equal(done, true);
});

void test("after() rejects a non-function, non-Promise task, and calls outside a request", () => {
  const ctx = makeCtx("https://a.example/", {}, fakeWorkerCtx());
  runWithContext(ctx, () => {
    // Reflect.apply passes deliberately mistyped arguments the way untyped
    // app code would, without a type suppression.
    assert.throws(() => { Reflect.apply(after, undefined, ["nope"]); }, TypeError);
    assert.throws(() => { Reflect.apply(after, undefined, [{ then: 1 }]); }, TypeError);
  });
  assert.throws(() => { after(() => undefined); }, Error);
});

// waitUntil can throw (e.g. once the request's I/O context is gone). That
// used to propagate out of after() into the page render.
void test("after() never throws when waitUntil refuses, and the task still runs", async () => {
  let ran = false;
  const ctx = makeCtx("https://a.example/", {}, {
    waitUntil() {
      throw new TypeError("waitUntil refused");
    },
  });
  const { logged } = await captureErrors(async () => {
    runWithContext(ctx, () => {
      after(() => {
        ran = true;
      });
    });
    await new Promise((resolve) => {
      setImmediate(resolve);
    });
  });
  assert.equal(ran, true);
  assert.ok(logged.some((args) => args.some((a) => a instanceof TypeError)));
});

void test("after() without a workerCtx still runs the task", async () => {
  let ran = false;
  const ctx = makeCtx("https://a.example/");
  runWithContext(ctx, () => {
    after(() => {
      ran = true;
    });
  });
  await new Promise((resolve) => {
    setImmediate(resolve);
  });
  assert.equal(ran, true);
});

// ── eviction ─────────────────────────────────────────────────────────────────

/**
 * A second, independent instance of context.mjs (a query string makes it a
 * distinct module), standing in for the fresh module state an evicted
 * isolate starts with.
 *
 * @returns {Promise<typeof import("./context.mjs")>}
 */
function importFreshContext() {
  const spec = "./context.mjs?evicted";
  return import(spec);
}

// Cloudflare can evict an isolate at any time; the next request gets fresh
// module state. A fresh module instance must start clean and still isolate.
// This runs last: it swaps the global getter for the fresh instance's, then
// puts the original back.
void test("a fresh module instance starts with no context and isolates requests", async () => {
  const saved = Object.getOwnPropertyDescriptor(globalThis, CF_CONTEXT_SYMBOL);
  Reflect.deleteProperty(globalThis, CF_CONTEXT_SYMBOL);
  try {
    const fresh = await importFreshContext();
    assert.throws(() => fresh.getContext(), Error);
    assert.equal(readCfGlobal(), undefined);
    const ctx = makeCtx("https://a.example/fresh", { cookie: "k=v" });
    const seen = await fresh.runWithContext(ctx, async () => ({
      env: cfGlobal()["env"],
      cookie: (await fresh.cookies()).get("k")?.value,
    }));
    assert.deepEqual(seen, { env: ctx.env, cookie: "v" });
    assert.equal(readCfGlobal(), undefined);
  } finally {
    Reflect.deleteProperty(globalThis, CF_CONTEXT_SYMBOL);
    if (saved) Object.defineProperty(globalThis, CF_CONTEXT_SYMBOL, saved);
  }
});
