// Unit tests for the nextserver Worker runtime (VFS, HTTP bridge, CacheHandler, driver).
// Run with: node --test shared/nextcompile/runtime_src/nextserver/nextserver.test.mjs

import { test, beforeEach } from "node:test";
import assert from "node:assert/strict";

import fsShim, { normalizeVFSPath, readFileSync, existsSync, statSync, readdirSync, promises as fsPromises } from "./vfs_fs_shim.mjs";
import { invokeNodeHandler, createStreamingServerResponse } from "./http_bridge.mjs";
import { CloudflareCacheHandler, resetLocalCacheForTests } from "./cf_cache_handler.mjs";
import { loadBuiltinModule } from "./builtin_registry.mjs";
import {
  ensureProcessCompat,
  installNextServerGlobals,
  dispatchNextServer,
  resetNextServerHandlerForTests,
} from "./nextserver_driver.mjs";

beforeEach(() => {
  resetLocalCacheForTests();
  resetNextServerHandlerForTests();
  installNextServerGlobals({
    vfs: {
      files: {
        "package.json": '{"name":"demo"}',
        ".next/BUILD_ID": "build-turbo-1",
        ".next/routes-manifest.json": '{"version":3}',
      },
      dirs: {
        "": ["package.json", ".next"],
        ".next": ["BUILD_ID", "routes-manifest.json"],
      },
    },
    assetVersion: "v1",
  });
});

// ── VFS tests ────────────────────────────────────────────────────────────────

test("VFS reads inlined manifest files with relative, leading-slash, and mounted paths", async () => {
  assert.equal(normalizeVFSPath("/.next/BUILD_ID"), ".next/BUILD_ID");
  assert.equal(normalizeVFSPath("/var/task/.next/routes-manifest.json"), ".next/routes-manifest.json");
  assert.equal(existsSync(".next/BUILD_ID"), true);
  assert.equal(readFileSync("/.next/BUILD_ID", "utf8"), "build-turbo-1");
  assert.equal(await fsPromises.readFile("/.next/routes-manifest.json", "utf8"), '{"version":3}');
  assert.equal(statSync(".next/BUILD_ID").isFile(), true);
  assert.equal(statSync(".next").isDirectory(), true);
  assert.deepEqual(readdirSync(".next"), ["BUILD_ID", "routes-manifest.json"]);
});

test("VFS throws ENOENT for missing files", () => {
  assert.equal(existsSync(".next/does-not-exist.json"), false);
  assert.throws(
    () => fsShim.readFileSync(".next/does-not-exist.json", "utf8"),
    (err) => err.code === "ENOENT",
  );
});

// ── HTTP bridge tests ────────────────────────────────────────────────────────

test("http_bridge streams progressive chunks before handler finishes", async () => {
  let releaseSecondChunk;
  const secondChunkGate = new Promise((resolve) => {
    releaseSecondChunk = resolve;
  });

  const handler = async (req, res) => {
    assert.equal(req.method, "POST");
    assert.equal(req.url, "/api/echo?x=1");
    assert.equal(req.headers["x-test"], "yes");

    const bodyParts = [];
    for await (const chunk of req) bodyParts.push(chunk);
    const reqBody = Buffer.concat(bodyParts).toString("utf8");

    res.statusCode = 200;
    res.setHeader("content-type", "text/html; charset=utf-8");
    res.appendHeader("set-cookie", "a=1; Path=/");
    res.appendHeader("set-cookie", "b=2; Path=/");
    res.write(`<shell>${reqBody}</shell>`);
    await secondChunkGate;
    res.end("<resolved>done</resolved>");
  };

  const waitUntilPromises = [];
  const req = new Request("https://app.example.com/api/echo?x=1", {
    method: "POST",
    headers: { "x-test": "yes", "content-type": "text/plain" },
    body: "hello",
  });

  const response = await invokeNodeHandler(handler, req, {
    waitUntil: (p) => waitUntilPromises.push(p),
  });

  assert.equal(response.status, 200);
  const reader = response.body.getReader();
  const decoder = new TextDecoder();

  // First chunk MUST arrive before secondChunkGate resolves (true streaming!).
  const first = await reader.read();
  assert.equal(first.done, false);
  assert.equal(decoder.decode(first.value), "<shell>hello</shell>");

  releaseSecondChunk();
  const second = await reader.read();
  assert.equal(decoder.decode(second.value), "<resolved>done</resolved>");
  const end = await reader.read();
  assert.equal(end.done, true);
  await Promise.all(waitUntilPromises);
});

// ── CloudflareCacheHandler tests ─────────────────────────────────────────────

test("CloudflareCacheHandler persists to R2 and invalidates via revalidateTag", async () => {
  const r2Store = new Map();
  const kvStore = new Map();
  const waitUntilPromises = [];

  globalThis.__nextdeployEnv = {
    ASSETS: {
      get: async (k) => (r2Store.has(k) ? { body: r2Store.get(k), json: async () => JSON.parse(r2Store.get(k)) } : null),
      put: async (k, v) => {
        r2Store.set(k, v);
      },
    },
    NEXTCOMPILE_CACHE: {
      get: async (k) => kvStore.get(k) ?? null,
      put: async (k, v) => {
        kvStore.set(k, v);
      },
    },
  };
  globalThis.__nextdeployWorkerCtx = {
    waitUntil: (p) => waitUntilPromises.push(p),
  };

  const handler = new CloudflareCacheHandler({ assetVersion: "v1" });
  await handler.set("/blog", { kind: "APP_PAGE", html: "<h1>v1</h1>" }, { tags: ["posts"] });
  await Promise.all(waitUntilPromises);

  // Confirm persisted to R2 and readable even after clearing L1.
  resetLocalCacheForTests();
  const hit = await handler.get("/blog");
  assert.equal(hit?.value?.html, "<h1>v1</h1>");

  // Revalidate tag — subsequent get must miss.
  await new Promise((r) => setTimeout(r, 5));
  await handler.revalidateTag("posts");
  await Promise.all(waitUntilPromises);
  assert.equal(await handler.get("/blog"), null);
});

test("CloudflareCacheHandler loads build-time prerendered HTML and RSC payloads from R2 release assets", async () => {
  const releaseStore = new Map([
    ["_nextdeploy/releases/v1/docs/advanced/nextcompile.html", { body: "<h1>NextCompile</h1>" }],
    ["_nextdeploy/releases/v1/docs/advanced/nextcompile.rsc", { body: "0:[\"$\",\"h1\",null,{\"children\":\"NextCompile\"}]\n" }],
    ["_nextdeploy/releases/v1/_not-found.html", { body: "<h1>Not Found</h1>" }],
  ]);
  globalThis.__nextdeployEnv = {
    ASSETS: {
      get: async (k) => releaseStore.get(k) || null,
    },
  };
  const handler = new CloudflareCacheHandler({ assetVersion: "v1" });
  const hit = await handler.get("/docs/advanced/nextcompile", { kind: "APP_PAGE" });
  assert.equal(hit?.value?.kind, "APP_PAGE");
  assert.equal(hit?.value?.html, "<h1>NextCompile</h1>");
  assert.equal(hit?.value?.status, undefined);
  assert.ok(Buffer.isBuffer(hit?.value?.rscData));
  assert.equal(hit.value.rscData.toString("utf8"), "0:[\"$\",\"h1\",null,{\"children\":\"NextCompile\"}]\n");

  // /_not-found must preserve HTTP 404 status so NextNodeServer never returns 200 for missing routes.
  const notFoundHit = await handler.get("/_not-found", { kind: "APP_PAGE" });
  assert.equal(notFoundHit?.value?.status, 404);

  // FETCH cache lookups must never collide with release HTML files.
  resetLocalCacheForTests();
  assert.equal(await handler.get("/docs/advanced/nextcompile", { kind: "FETCH" }), null);
});

// ── NextServer driver tests ──────────────────────────────────────────────────

test("dispatchNextServer runs guard, serves R2 static assets, and delegates dynamic routes to NextNodeServer", async () => {
  const r2Assets = {
    "_next/static/chunks/app.js": "console.log('static')",
    "_nextdeploy/releases/v1/robots.txt": "User-agent: *",
  };
  const env = {
    ASSETS: {
      get: async (k) => (r2Assets[k] ? { body: r2Assets[k], writeHttpMetadata() {} } : null),
    },
  };
  const manifest = { assetVersion: "v1" };

  let serverHits = 0;
  const createServer = async () => ({
    prepare: async () => {},
    getRequestHandler: () => async (req, res) => {
      serverHits++;
      if (req.url === "/robots.txt") {
        res.statusCode = 404;
        res.end("not found");
        return;
      }
      res.statusCode = 200;
      res.setHeader("content-type", "text/html");
      res.end(`rendered:${req.url}`);
    },
  });

  // Static asset bypasses NextNodeServer completely.
  const staticRes = await dispatchNextServer(
    new Request("https://app.example.com/_next/static/chunks/app.js"),
    env,
    {},
    { manifest, createServer },
  );
  assert.equal(staticRes.status, 200);
  assert.equal(await staticRes.text(), "console.log('static')");
  assert.equal(serverHits, 0);

  // Dynamic route hits NextNodeServer.
  const pageRes = await dispatchNextServer(
    new Request("https://app.example.com/docs/intro"),
    env,
    {},
    { manifest, createServer },
  );
  assert.equal(pageRes.status, 200);
  assert.equal(await pageRes.text(), "rendered:/docs/intro");
  assert.equal(serverHits, 1);

  // Root public file falls back to R2 when NextNodeServer returns 404.
  const robotsRes = await dispatchNextServer(
    new Request("https://app.example.com/robots.txt"),
    env,
    {},
    { manifest, createServer },
  );
  assert.equal(robotsRes.status, 200);
  assert.equal(await robotsRes.text(), "User-agent: *");
});

test("dispatchNextServer serves pure SSG from R2, routing RSC Flight and ISR through NextNodeServer", async () => {
  const freshDate = new Date();
  const staleDate = new Date(Date.now() - 120_000);
  const r2Assets = {
    "_nextdeploy/releases/v1/docs/advanced/nextcompile.html": {
      body: "<h1>Pre-rendered SSG Doc</h1>",
      writeHttpMetadata() {},
    },
    "_nextdeploy/releases/v1/blog/fresh.html": {
      body: "<h1>Fresh ISR</h1>",
      uploaded: freshDate,
      writeHttpMetadata() {},
    },
    "_nextdeploy/releases/v1/blog/stale.html": {
      body: "<h1>Stale ISR</h1>",
      uploaded: staleDate,
      writeHttpMetadata() {},
    },
  };
  const env = {
    ASSETS: {
      get: async (k) => r2Assets[k] || null,
    },
  };
  const manifest = {
    assetVersion: "v1",
    routes: {
      ssg: {
        "/docs/advanced/nextcompile": "/docs/advanced/nextcompile.html",
      },
      isr: {
        "/blog/fresh": "/blog/fresh.html",
        "/blog/stale": "/blog/stale.html",
      },
    },
    isr: {
      intervals: {
        "/blog/fresh": 60,
        "/blog/stale": 60,
      },
    },
  };

  let serverHits = 0;
  const createServer = async () => ({
    prepare: async () => {},
    getRequestHandler: () => async (req, res) => {
      serverHits++;
      res.statusCode = 200;
      res.setHeader("content-type", "text/html");
      res.end(`server:${req.url}`);
    },
  });

  // 1. SSG route GET hits R2 directly, 0 NextNodeServer hits.
  const ssgRes = await dispatchNextServer(
    new Request("https://app.example.com/docs/advanced/nextcompile"),
    env,
    {},
    { manifest, createServer },
  );
  assert.equal(ssgRes.status, 200);
  assert.equal(await ssgRes.text(), "<h1>Pre-rendered SSG Doc</h1>");
  assert.equal(serverHits, 0);

  // 2. RSC Flight request on the same SSG route falls through to NextNodeServer.
  const rscRes = await dispatchNextServer(
    new Request("https://app.example.com/docs/advanced/nextcompile", {
      headers: { rsc: "1" },
    }),
    env,
    {},
    { manifest, createServer },
  );
  assert.equal(rscRes.status, 200);
  assert.equal(await rscRes.text(), "server:/docs/advanced/nextcompile");
  assert.equal(serverHits, 1);

  // 3. ISR routes MUST pass through NextNodeServer -> CloudflareCacheHandler
  //    so on-demand revalidatePath / revalidateTag is never bypassed by build-time R2 HTML.
  const freshRes = await dispatchNextServer(
    new Request("https://app.example.com/blog/fresh"),
    env,
    {},
    { manifest, createServer },
  );
  assert.equal(freshRes.status, 200);
  assert.equal(await freshRes.text(), "server:/blog/fresh");
  assert.equal(serverHits, 2);

  // 4. Expired ISR also passes through NextNodeServer for regeneration.
  const staleRes = await dispatchNextServer(
    new Request("https://app.example.com/blog/stale"),
    env,
    {},
    { manifest, createServer },
  );
  assert.equal(staleRes.status, 200);
  assert.equal(await staleRes.text(), "server:/blog/stale");
  assert.equal(serverHits, 3);
});

test("ensureProcessCompat polyfills minimal workerd process and replaces throwing unenv stubs", () => {
  const workerdLikeProcess = {
    env: {},
    cwd() {
      throw new Error("[unenv] process.cwd is not implemented yet!");
    },
    uptime() {
      throw new Error("[unenv] process.uptime is not implemented yet!");
    },
  };
  ensureProcessCompat(workerdLikeProcess);
  assert.deepEqual(workerdLikeProcess.listeners("unhandledRejection"), []);
  assert.equal(workerdLikeProcess.on("exit", () => {}), workerdLikeProcess);
  assert.equal(workerdLikeProcess.cwd(), "/");
  assert.equal(workerdLikeProcess.uptime(), 0);
  assert.equal(typeof workerdLikeProcess.hrtime.bigint(), "bigint");
  assert.equal(workerdLikeProcess.stdout.isTTY, false);
  assert.equal(workerdLikeProcess.versions.node, "22.0.0");
});

// ── Built-in registry & segmentData cache tests ──────────────────────────────

test("loadBuiltinModule resolves workerd node:* built-ins and VFS fs shims", () => {
  assert.equal(loadBuiltinModule("fs"), fsShim);
  assert.equal(loadBuiltinModule("node:fs"), fsShim);
  assert.equal(loadBuiltinModule("fs/promises"), fsPromises);
  assert.equal(loadBuiltinModule("node:fs/promises"), fsPromises);
  assert.equal(typeof loadBuiltinModule("path")?.join, "function");
  assert.equal(typeof loadBuiltinModule("node:path")?.resolve, "function");
  assert.equal(typeof loadBuiltinModule("crypto")?.createHash, "function");
  assert.equal(typeof loadBuiltinModule("node:crypto")?.randomUUID, "function");
  assert.equal(loadBuiltinModule("process"), globalThis.process);
  assert.equal(loadBuiltinModule("os")?.platform(), "linux");
  assert.equal(typeof loadBuiltinModule("node:stream/promises")?.pipeline, "function");
  assert.equal(typeof loadBuiltinModule("timers/promises")?.setTimeout, "function");
  assert.equal(typeof loadBuiltinModule("node:perf_hooks")?.performance?.now, "function");
  assert.ok(loadBuiltinModule("node:net"));
  assert.ok(loadBuiltinModule("node:dns"));
  assert.ok(loadBuiltinModule("node:module"));
  assert.ok(loadBuiltinModule("node:constants"));
  assert.equal(loadBuiltinModule("sys"), loadBuiltinModule("util"));
  assert.equal(loadBuiltinModule("nonexistent-pkg"), undefined);
});

test("CloudflareCacheHandler round-trips APP_PAGE rscData + segmentData Map through R2 and guards stale legacy entries", async () => {
  const r2Store = new Map();
  const waitUntilPromises = [];

  globalThis.__nextdeployEnv = {
    ASSETS: {
      get: async (k) => (r2Store.has(k) ? { body: r2Store.get(k), json: async () => JSON.parse(r2Store.get(k)) } : null),
      put: async (k, v) => {
        r2Store.set(k, v);
      },
    },
  };
  globalThis.__nextdeployWorkerCtx = {
    waitUntil: (p) => waitUntilPromises.push(p),
  };

  const handler = new CloudflareCacheHandler({ assetVersion: "v1" });
  const segMap = new Map([
    ["/_tree", Buffer.from("tree-payload")],
    ["/_index", Buffer.from("index-payload")],
  ]);
  await handler.set("/docs", {
    kind: "APP_PAGE",
    html: "<h1>Docs</h1>",
    rscData: Buffer.from("flight-payload"),
    segmentData: segMap,
  });
  await Promise.all(waitUntilPromises);

  // Simulate cold isolate by clearing L1 and verify Buffer + Map revival from R2.
  resetLocalCacheForTests();
  const hit = await handler.get("/docs", { kind: "APP_PAGE" });
  assert.ok(Buffer.isBuffer(hit?.value?.rscData));
  assert.equal(hit.value.rscData.toString("utf8"), "flight-payload");
  assert.ok(hit?.value?.segmentData instanceof Map);
  assert.ok(Buffer.isBuffer(hit.value.segmentData.get("/_tree")));
  assert.equal(hit.value.segmentData.get("/_tree").toString("utf8"), "tree-payload");
  assert.equal(hit.value.segmentData.get("/_index").toString("utf8"), "index-payload");

  // Guard against stale legacy R2 entries where Map serialized as `{}`.
  r2Store.set(
    "_nextdeploy/cache/v1/legacy-docs.json",
    JSON.stringify({
      value: {
        kind: "APP_PAGE",
        html: "<h1>Legacy</h1>",
        segmentData: {},
      },
      lastModified: Date.now(),
      tags: [],
    }),
  );
  resetLocalCacheForTests();
  const legacyHit = await handler.get("/legacy-docs", { kind: "APP_PAGE" });
  assert.equal(legacyHit?.value?.html, "<h1>Legacy</h1>");
  assert.equal(legacyHit?.value?.segmentData, undefined);
});

test("CloudflareCacheHandler loads .segments/**/*.segment.rsc using VFS .meta segmentPaths", async () => {
  installNextServerGlobals({
    vfs: {
      files: {
        "package.json": '{"name":"demo"}',
        ".next/BUILD_ID": "build-turbo-1",
        ".next/server/app/docs.meta": JSON.stringify({
          segmentPaths: ["/_tree", "/docs/__PAGE__"],
          headers: { "x-next-meta": "ok" },
        }),
      },
      dirs: {
        "": ["package.json", ".next"],
        ".next": ["BUILD_ID", "server"],
        ".next/server": ["app"],
        ".next/server/app": ["docs.meta"],
      },
    },
    assetVersion: "v1",
  });

  const releaseStore = new Map([
    ["_nextdeploy/releases/v1/docs.html", { body: "<h1>Docs Shell</h1>" }],
    ["_nextdeploy/releases/v1/docs.rsc", { body: "0:[\"$\",\"div\",null,{}]\n" }],
    ["_nextdeploy/releases/v1/docs.segments/_tree.segment.rsc", { body: "seg-tree-data" }],
    ["_nextdeploy/releases/v1/docs.segments/docs/__PAGE__.segment.rsc", { body: "seg-page-data" }],
  ]);
  globalThis.__nextdeployEnv = {
    ASSETS: {
      get: async (k) => releaseStore.get(k) || null,
    },
  };

  const handler = new CloudflareCacheHandler({ assetVersion: "v1" });
  const hit = await handler.get("/docs", { kind: "APP_PAGE" });
  assert.equal(hit?.value?.kind, "APP_PAGE");
  assert.equal(hit?.value?.html, "<h1>Docs Shell</h1>");
  assert.deepEqual(hit?.value?.headers, { "x-next-meta": "ok" });
  assert.ok(hit?.value?.segmentData instanceof Map);
  assert.equal(hit.value.segmentData.get("/_tree").toString("utf8"), "seg-tree-data");
  assert.equal(hit.value.segmentData.get("/docs/__PAGE__").toString("utf8"), "seg-page-data");
});

test("vfs statSync reports UTF-8 byte length for multibyte files", () => {
  const multibyte = "NextDeploy — 🚀";
  installNextServerGlobals({
    vfs: {
      files: { ".next/meta.json": multibyte },
      dirs: { "": [".next"], ".next": ["meta.json"] },
    },
  });
  const st = fsShim.statSync("/.next/meta.json");
  assert.equal(st.size, Buffer.byteLength(multibyte, "utf8"));
  assert.notEqual(st.size, multibyte.length);
});

test("http_bridge destroy before headersSent does not leak internal error text", async () => {
  const { res, responsePromise } = createStreamingServerResponse("GET");
  res.destroy(new Error("SECRET_DB_PASSWORD_LEAK"));
  const response = await responsePromise;
  assert.equal(response.status, 500);
  const body = await response.text();
  assert.equal(body, "Internal Server Error");
  assert.ok(!body.includes("SECRET_DB_PASSWORD_LEAK"));
});

test("CloudflareCacheHandler bounds L1 cache with LRU eviction and tolerates circular values", async () => {
  resetLocalCacheForTests();
  globalThis.__nextdeployEnv = {
    ASSETS: {
      get: async () => null,
      put: async () => {},
    },
  };
  globalThis.__nextdeployWorkerCtx = null;

  const handler = new CloudflareCacheHandler({ assetVersion: "v1" });
  for (let i = 0; i < 270; i++) {
    await handler.set(`/k/${i}`, { n: i });
  }
  // Oldest keys (0..13) were evicted; newest key remains hot in L1.
  assert.equal(await handler.get("/k/0"), null);
  const newest = await handler.get("/k/269");
  assert.equal(newest?.value?.n, 269);

  // Circular value must not throw from set() during R2 JSON serialization.
  const circular = { name: "loop" };
  circular.self = circular;
  await handler.set("/circular", circular);
  const circHit = await handler.get("/circular");
  assert.equal(circHit?.value?.name, "loop");
});

test("dispatchNextServer populates Symbol.for('__cloudflare-context__') per request", async () => {
  const dbBinding = { prepare: () => "d1" };
  const env = { DB: dbBinding };
  const workerCtx = { waitUntil: () => {} };
  const cf = { country: "US" };
  const req = new Request("https://hersi.dev/api/blog/comments");
  Object.defineProperty(req, "cf", { value: cf });

  let seenInside;
  const res = await dispatchNextServer(req, env, workerCtx, {
    manifest: { routes: { ssg: {}, isr: {} }, isr: {} },
    createServer: async () => ({
      getRequestHandler: () => (_nodeReq, nodeRes) => {
        seenInside = globalThis[Symbol.for("__cloudflare-context__")];
        nodeRes.statusCode = 200;
        nodeRes.setHeader("content-type", "application/json");
        nodeRes.end(JSON.stringify({ ok: seenInside?.env?.DB === dbBinding }));
      },
    }),
  });

  assert.equal(res.status, 200);
  const body = await res.json();
  assert.equal(body.ok, true);
  assert.equal(seenInside?.env, env);
  assert.equal(seenInside?.ctx, workerCtx);
  assert.equal(seenInside?.cf, cf);
  assert.equal(globalThis[Symbol.for("__cloudflare-context__")], undefined);
});
