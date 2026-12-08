// @ts-check
// Public files under the nextserver driver are served where Next serves them:
// after middleware / proxy, before dynamic routes. The driver lists the
// manifest's public files in the VFS public/ folder and the VFS reads their
// bytes from R2, so router-server's own filesystem phase answers them.
//
// routerLikeServer stands in for router-server: at boot it scans the VFS
// public/ folder as setupFsCheck does (fs.promises readdir), and per request
// it runs middleware, then answers a public-folder hit the way serveStatic /
// send do (fs.stat, then createReadStream piped into the response), then
// falls through to dynamic routes.
// Run with: node --test shared/nextcompile/runtime_src/nextserver/public_files.test.mjs

import { test, beforeEach } from "node:test";
import assert from "node:assert/strict";

import fs from "./vfs_fs_shim.mjs";
import { installNextServerGlobals, dispatchNextServer, resetNextServerHandlerForTests } from "./nextserver_driver.mjs";

/** @typedef {import("./http_bridge.mjs").NodeRequestHandler} NodeRequestHandler */
/** @typedef {import("./http_bridge.mjs").StreamingServerResponse} StreamingServerResponse */
/** @typedef {import("./vfs_fs_shim.mjs").VFSStats} VFSStats */
/** @typedef {Parameters<NodeRequestHandler>[0]} IncomingRequest */

const UPLOADED = new Date("2026-01-02T03:04:05Z");

/**
 * An R2 binding over fixed text objects that honours ranged GETs and
 * records every key it was asked for.
 *
 * @param {Record<string, string | Uint8Array>} objects
 * @param {{ head?: boolean, streamBodies?: boolean }} [opts]
 */
function fakeR2(objects, opts = {}) {
  /** @type {string[]} */
  const gets = [];
  /** @param {string} k */
  const find = (k) => (Object.hasOwn(objects, k) ? objects[k] : undefined);
  /**
   * @param {string | Uint8Array} text
   * @returns {string | Uint8Array | ReadableStream<Uint8Array>}
   */
  const bodyOf = (text) => {
    if (!opts.streamBodies) return text;
    const bytes = typeof text === "string" ? new TextEncoder().encode(text) : text;
    return new ReadableStream({
      start(controller) {
        // Two chunks, so a reader pulls more than once.
        controller.enqueue(bytes.slice(0, 1));
        controller.enqueue(bytes.slice(1));
        controller.close();
      },
    });
  };
  const bucket = {
    gets,
    /**
     * @param {string} k
     * @param {{ range: { offset: number, length: number } }} [options]
     */
    get(k, options) {
      gets.push(options ? `${k}@${String(options.range.offset)}+${String(options.range.length)}` : k);
      const text = find(k);
      if (text === undefined) return Promise.resolve(null);
      const r = options?.range;
      const body = r ? text.slice(r.offset, r.offset + r.length) : text;
      return Promise.resolve({ body: bodyOf(body), size: text.length, uploaded: UPLOADED, httpEtag: '"e"' });
    },
    /** @type {((k: string) => Promise<{ size: number, uploaded: Date } | null>) | undefined} */
    head: undefined,
  };
  if (opts.head !== false) {
    bucket.head = (k) => {
      const text = find(k);
      return Promise.resolve(text === undefined ? null : { size: text.length, uploaded: UPLOADED });
    };
  }
  return bucket;
}

/**
 * fs.stat as a promise.
 *
 * @param {string} path
 * @returns {Promise<VFSStats>}
 */
function statAsync(path) {
  return new Promise((resolve, reject) => {
    fs.stat(path, (err, st) => {
      if (err || !st) reject(err instanceof Error ? err : new Error("no stat"));
      else resolve(st);
    });
  });
}

/**
 * Every file under a VFS directory, as request paths ("/a/b.txt").
 *
 * @param {string} dir
 * @param {string} [prefix]
 * @returns {Promise<Set<string>>}
 */
async function scanPublic(dir, prefix = "") {
  /** @type {Set<string>} */
  const out = new Set();
  /** @type {import("./vfs_fs_shim.mjs").VFSDirent[]} */
  let entries;
  try {
    entries = /** @type {import("./vfs_fs_shim.mjs").VFSDirent[]} */ (await fs.promises.readdir(dir, { withFileTypes: true }));
  } catch {
    return out;
  }
  for (const entry of entries) {
    if (entry.isDirectory()) {
      for (const item of await scanPublic(`${dir}/${entry.name}`, `${prefix}/${entry.name}`)) out.add(item);
    } else {
      out.add(`${prefix}/${entry.name}`);
    }
  }
  return out;
}

/**
 * serveStatic / send for one file: stat it, answer HEAD and conditional
 * requests from the stat, stream the bytes (or the requested range).
 *
 * @param {IncomingRequest} req
 * @param {StreamingServerResponse} res
 * @param {string} fsPath
 */
async function sendLike(req, res, fsPath) {
  const st = await statAsync(fsPath);
  const etag = `W/"${st.size.toString(16)}-${st.mtime.getTime().toString(16)}"`;
  res.setHeader("cache-control", "public, max-age=0");
  res.setHeader("last-modified", st.mtime.toUTCString());
  res.setHeader("etag", etag);
  if (req.headers["if-none-match"] === etag) {
    res.statusCode = 304;
    res.end();
    return;
  }
  let start = 0;
  let end = Math.max(0, st.size - 1);
  const range = /^bytes=(\d+)-(\d+)$/.exec(String(req.headers["range"] ?? ""));
  if (range) {
    start = Number(range[1]);
    end = Number(range[2]);
    res.statusCode = 206;
    res.setHeader("content-range", `bytes ${String(start)}-${String(end)}/${String(st.size)}`);
  }
  res.setHeader("content-length", String(st.size === 0 ? 0 : end - start + 1));
  if (req.method === "HEAD") {
    res.end();
    return;
  }
  await new Promise((resolve, reject) => {
    fs.createReadStream(fsPath, { start, end }).on("error", reject).pipe(/** @type {NodeJS.WritableStream} */ (/** @type {unknown} */ (res)));
    res.on("finish", resolve);
  });
}

/**
 * @typedef {object} RouterLike
 * @property {((req: IncomingRequest, res: StreamingServerResponse) => boolean) | undefined} [middleware]
 *   answers and returns true to end the request (a denial, a redirect)
 * @property {NodeRequestHandler} [dynamic] the app's dynamic routes
 */

/**
 * A createServer behaving like Next's router-server for public files.
 *
 * @param {RouterLike} [routes]
 */
function routerLikeServer(routes = {}) {
  /** @type {string[]} */
  const hits = [];
  /** @type {import("./nextserver_driver.mjs").CreateServer} */
  const createServer = async () => {
    const publicItems = await scanPublic("/public");
    return {
      getRequestHandler: () => async (req, res) => {
        hits.push(req.url);
        if (routes.middleware?.(req, res)) return;
        const pathname = decodeURIComponent(new URL(req.url, "http://n").pathname);
        if (publicItems.has(pathname)) {
          if (req.method !== "GET" && req.method !== "HEAD") {
            res.statusCode = 405;
            res.end("Method Not Allowed");
            return;
          }
          // send's dotfiles "ignore": a last segment starting with "."
          // errors 404 before any stat; router-server renders the 404 page.
          const last = pathname.slice(pathname.lastIndexOf("/") + 1);
          if (last.length > 1 && last.startsWith(".")) {
            res.statusCode = 404;
            res.end("the app's 404 page");
            return;
          }
          await sendLike(req, res, `/public${pathname}`);
          return;
        }
        if (routes.dynamic) {
          await routes.dynamic(req, res);
          return;
        }
        res.statusCode = 404;
        res.end("not found");
      },
    };
  };
  return { hits, createServer };
}

/** @returns {{ waitUntil: (p: Promise<unknown>) => void }} */
function workerCtx() {
  return {
    waitUntil() {
      // Nothing in these tests outlives its request.
    },
  };
}

const PDF = "_nextdeploy/releases/v1/reports/q1.pdf";
const manifest = { assetVersion: "v1", publicFiles: ["reports/q1.pdf", "robots.txt", "empty.txt"] };
const objects = {
  [PDF]: "PDF-SECRET",
  "_nextdeploy/releases/v1/robots.txt": "User-agent: *",
  "_nextdeploy/releases/v1/empty.txt": "",
};

beforeEach(() => {
  resetNextServerHandlerForTests();
  installNextServerGlobals({ vfs: { files: { "package.json": "{}" }, dirs: { "": ["package.json"] } }, assetVersion: "v1" });
});

/**
 * @param {string} path
 * @param {RequestInit} [init]
 */
function req(path, init) {
  return new Request(`https://a.test${path}`, init);
}

// Reviewer repro (pubfallback): the driver retried every Next 404 as a
// public file, so a middleware denial of /reports/q1.pdf came back 200.
void test("a middleware 404 denial of a public file stays a denial (bug: overridden by the R2 fallback)", async () => {
  const { createServer } = routerLikeServer({
    middleware(rq, res) {
      if (!rq.url.startsWith("/reports/")) return false;
      res.statusCode = 404;
      res.end("denied by middleware");
      return true;
    },
  });
  const res = await dispatchNextServer(req("/reports/q1.pdf"), { ASSETS: fakeR2(objects) }, workerCtx(), { manifest, createServer });
  assert.equal(res.status, 404);
  assert.equal(await res.text(), "denied by middleware");
});

// Reviewer repro (pubfallback): Next's public folder was empty in the VFS, so
// a root [...slug] page answered /reports/q1.pdf and /robots.txt.
void test("a catch-all page does not shadow a public file (bug: [...slug] answered /robots.txt)", async () => {
  const assets = fakeR2(objects);
  const { createServer, hits } = routerLikeServer({
    dynamic(_rq, res) {
      res.statusCode = 200;
      res.end("<html>catch-all page</html>");
    },
  });
  const opts = { manifest, createServer };
  const pdf = await dispatchNextServer(req("/reports/q1.pdf"), { ASSETS: assets }, workerCtx(), opts);
  assert.equal(pdf.status, 200);
  assert.equal(await pdf.text(), "PDF-SECRET");
  assert.equal(pdf.headers.get("content-length"), "10");
  assert.equal(pdf.headers.get("last-modified"), UPLOADED.toUTCString());

  const robots = await dispatchNextServer(req("/robots.txt"), { ASSETS: assets }, workerCtx(), opts);
  assert.equal(await robots.text(), "User-agent: *");

  const page = await dispatchNextServer(req("/reports/q2.pdf"), { ASSETS: assets }, workerCtx(), opts);
  assert.equal(await page.text(), "<html>catch-all page</html>");
  assert.deepEqual(hits, ["/reports/q1.pdf", "/robots.txt", "/reports/q2.pdf"]);
});

void test("middleware runs before a public file and its headers stay on the file's response", async () => {
  const { createServer } = routerLikeServer({
    middleware(_rq, res) {
      res.setHeader("x-middleware", "ran");
      return false;
    },
  });
  const res = await dispatchNextServer(req("/robots.txt"), { ASSETS: fakeR2(objects) }, workerCtx(), { manifest, createServer });
  assert.equal(res.headers.get("x-middleware"), "ran");
  assert.equal(await res.text(), "User-agent: *");
});

void test("HEAD, Range, conditional and non-GET requests for a public file follow Next's serveStatic", async () => {
  const assets = fakeR2(objects, { streamBodies: true });
  const { createServer } = routerLikeServer();
  const opts = { manifest, createServer };
  const env = { ASSETS: assets };

  const head = await dispatchNextServer(req("/reports/q1.pdf", { method: "HEAD" }), env, workerCtx(), opts);
  assert.equal(head.status, 200);
  assert.equal(head.headers.get("content-length"), "10");
  assert.equal(await head.text(), "");
  // HEAD needs only the metadata: no GET at all.
  assert.deepEqual(assets.gets, []);

  const part = await dispatchNextServer(req("/reports/q1.pdf", { headers: { range: "bytes=4-9" } }), env, workerCtx(), opts);
  assert.equal(part.status, 206);
  assert.equal(await part.text(), "SECRET");
  assert.deepEqual(assets.gets, [`${PDF}@4+6`]);

  const etag = head.headers.get("etag") ?? "";
  const cached = await dispatchNextServer(req("/reports/q1.pdf", { headers: { "if-none-match": etag } }), env, workerCtx(), opts);
  assert.equal(cached.status, 304);

  const post = await dispatchNextServer(req("/robots.txt", { method: "POST" }), env, workerCtx(), opts);
  assert.equal(post.status, 405);

  const empty = await dispatchNextServer(req("/empty.txt"), env, workerCtx(), opts);
  assert.equal(empty.status, 200);
  assert.equal(await empty.text(), "");
});

void test("a public file gone from R2 is Next's error, never another file", async () => {
  const { createServer } = routerLikeServer();
  const res = await dispatchNextServer(req("/robots.txt"), { ASSETS: fakeR2({}) }, workerCtx(), { manifest, createServer });
  assert.equal(res.status, 500);
});

void test("without head() the stat comes from a GET whose body is released", async () => {
  const assets = fakeR2(objects, { head: false, streamBodies: true });
  const { createServer } = routerLikeServer();
  const res = await dispatchNextServer(req("/robots.txt"), { ASSETS: assets }, workerCtx(), { manifest, createServer });
  assert.equal(await res.text(), "User-agent: *");
  assert.equal(assets.gets[0], "_nextdeploy/releases/v1/robots.txt");
});

// Reviewer repro (round 8 follow-up, 3): dotfiles were left out of Next's
// public folder, so "/.env" fell through to app/[slug] (200, slug ".env").
// Next lists them and its send 404s them: the app's 404 page.
void test("a public dotfile is listed so Next answers its 404 page, and its bytes are never read from R2 (bug: /.env reached app/[slug])", async () => {
  /** @type {string[]} */
  const slugs = [];
  const { createServer, hits } = routerLikeServer({
    dynamic: (rq, res) => {
      slugs.push(rq.url);
      res.end("slug page");
      return Promise.resolve();
    },
  });
  const dotted = { assetVersion: "v1", publicFiles: [".env", "dir/.htaccess", "robots.txt"] };
  const r2 = fakeR2({ ...objects, "_nextdeploy/releases/v1/.env": "SECRET=1", "_nextdeploy/releases/v1/dir/.htaccess": "SECRET" });
  /** @type {string[]} */
  const heads = [];
  const head = r2.head;
  r2.head = (k) => {
    heads.push(k);
    return head ? head(k) : Promise.resolve(null);
  };
  const env = { ASSETS: r2 };
  for (const path of ["/.env", "/dir/.htaccess", "/%2Eenv"]) {
    const res = await dispatchNextServer(req(path), env, workerCtx(), { manifest: dotted, createServer });
    assert.equal(res.status, 404, path);
    assert.equal(await res.text(), "the app's 404 page", path);
  }
  assert.deepEqual(slugs, []);
  assert.ok((await fs.promises.readdir("/public")).map(String).includes(".env"));
  await assert.rejects(fs.promises.readFile("/public/.env"), { code: "ENOENT" });
  await assert.rejects(fs.promises.stat("/public/dir/.htaccess"), { code: "ENOENT" });

  // The no-router fast path leaves a dotfile to Next as well.
  const fast = await dispatchNextServer(req("/.env"), env, workerCtx(), { manifest: dotted, createServer, ssgFastPath: true });
  assert.equal(fast.status, 404);
  assert.deepEqual(hits, ["/.env", "/dir/.htaccess", "/%2Eenv", "/.env"]);
  const secret = [...r2.gets, ...heads].filter((k) => k.includes(".env") || k.includes(".htaccess"));
  assert.deepEqual(secret, [], "no R2 read of a dotfile");
});

void test("only listed, servable public files that no page output shares are put in Next's public folder", async () => {
  const { createServer } = routerLikeServer();
  const listed = {
    assetVersion: "v1",
    routes: { static: ["/admin"], ssg: {}, isr: {} },
    publicFiles: ["robots.txt", "admin.html", "_nextdeploy/x", "a/../b"],
  };
  const env = { ASSETS: fakeR2({ ...objects, "_nextdeploy/releases/v1/admin.html": "SECRET" }) };
  const admin = await dispatchNextServer(req("/admin.html"), env, workerCtx(), { manifest: listed, createServer });
  assert.equal(admin.status, 404);
  const robots = await dispatchNextServer(req("/robots.txt"), env, workerCtx(), { manifest: listed, createServer });
  assert.equal(await robots.text(), "User-agent: *");
  const listing = await fs.promises.readdir("/public");
  assert.deepEqual(listing, ["robots.txt"]);
});

void test("no public files and no R2 binding leave Next's public folder empty and the file unanswered", async () => {
  const { createServer } = routerLikeServer();
  const none = await dispatchNextServer(req("/robots.txt"), {}, workerCtx(), { manifest: { assetVersion: "v1" }, createServer });
  assert.equal(none.status, 404);

  resetNextServerHandlerForTests();
  const unbound = await dispatchNextServer(req("/robots.txt"), {}, workerCtx(), { manifest, createServer });
  assert.equal(unbound.status, 500);
});

// With nothing in Next's router layer ahead of its filesystem phase, a
// public file is the same answer before Next boots.
void test("with no middleware or routing rules a public file is answered without booting Next", async () => {
  const { createServer, hits } = routerLikeServer();
  const env = { ASSETS: fakeR2(objects) };
  const fast = { manifest: { ...manifest, basePath: "/docs" }, createServer, ssgFastPath: true };
  const res = await dispatchNextServer(req("/docs/robots.txt"), env, workerCtx(), fast);
  assert.equal(await res.text(), "User-agent: *");
  assert.deepEqual(hits, []);

  // Outside the basePath, POST, a missing file and middleware all go to Next.
  await dispatchNextServer(req("/robots.txt"), env, workerCtx(), fast);
  await dispatchNextServer(req("/docs/robots.txt", { method: "POST" }), env, workerCtx(), fast);
  await dispatchNextServer(req("/docs/nope.txt"), env, workerCtx(), fast);
  const missing = { ...fast, manifest: { ...fast.manifest, publicFiles: ["gone.txt"] } };
  await dispatchNextServer(req("/docs/gone.txt"), env, workerCtx(), missing);
  for (const mw of [{ middleware: {} }, { proxy: {} }, { features: { middleware: true } }, { features: { proxy: true } }]) {
    await dispatchNextServer(req("/docs/robots.txt"), env, workerCtx(), { ...fast, manifest: { ...fast.manifest, ...mw } });
  }
  assert.deepEqual(hits, [
    "/robots.txt",
    "/docs/robots.txt",
    "/docs/nope.txt",
    "/docs/gone.txt",
    "/docs/robots.txt",
    "/docs/robots.txt",
    "/docs/robots.txt",
    "/docs/robots.txt",
  ]);
});

// /_next/image of a same-origin route handler: the driver hands the target
// to Next's router (like fetchInternalImage) instead of fetching its own
// origin, and with none of the requester's headers, as Next does: the
// optimized image is cached for everyone.
void test("a same-origin route-handler image is rendered through Next, without the requester's cookies (bug: network self-fetch)", async () => {
  const PNG = new Uint8Array([0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a, 0, 0, 0, 13, 1, 2, 3, 4]);
  /** @type {{ url: string, method: string, cookie: unknown }[]} */
  const seen = [];
  const { createServer } = routerLikeServer({
    dynamic(rq, res) {
      seen.push({ url: rq.url, method: rq.method, cookie: rq.headers["cookie"] });
      res.statusCode = 200;
      res.setHeader("content-type", "image/png");
      res.end(PNG);
    },
  });
  const realFetch = globalThis.fetch;
  /** @type {string[]} */
  const fetched = [];
  globalThis.fetch = (input) => {
    fetched.push(String(input instanceof Request ? input.url : input));
    return Promise.resolve(new Response("network", { status: 599 }));
  };
  try {
    const images = { deviceSizes: [640], imageSizes: [64], qualities: [75] };
    const res = await dispatchNextServer(
      req("/_next/image?url=%2Fapi%2Favatar&w=64&q=75", { headers: { cookie: "session=alice" } }),
      { ASSETS: fakeR2(objects) },
      workerCtx(),
      { manifest: { ...manifest, images }, createServer },
    );
    assert.equal(res.status, 200);
    assert.equal(res.headers.get("content-type"), "image/png");
    assert.deepEqual(new Uint8Array(await res.arrayBuffer()), PNG);
  } finally {
    globalThis.fetch = realFetch;
  }
  assert.deepEqual(seen, [{ url: "/api/avatar", method: "GET", cookie: undefined }]);
  assert.deepEqual(fetched, []);
});

// Reviewer repro (round 8, A): /_next/image answered a listed public file
// from R2 before Next's router, so a middleware denial of the file was
// skipped for the optimized copy. Next's fetchInternalImage runs the source
// through routerServerHandler: middleware first, then public/.
void test("/_next/image of a public file runs middleware first (bug: R2 answered it past a middleware denial)", async () => {
  const PNG = new Uint8Array([0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a, 0, 0, 0, 13, 1, 2, 3, 4]);
  /** @type {string[]} */
  const denied = [];
  const { createServer, hits } = routerLikeServer({
    middleware(rq, res) {
      if (!rq.url.startsWith("/private/")) return false;
      denied.push(rq.url);
      res.statusCode = 403;
      res.end("Forbidden by middleware");
      return true;
    },
  });
  const images = { deviceSizes: [640], imageSizes: [64], qualities: [75] };
  const m = { ...manifest, images, middleware: true, publicFiles: [...manifest.publicFiles, "private/x.png", "open/y.png"] };
  const assets = fakeR2({ ...objects, "_nextdeploy/releases/v1/private/x.png": PNG, "_nextdeploy/releases/v1/open/y.png": PNG });
  const denial = await dispatchNextServer(req("/_next/image?url=%2Fprivate%2Fx.png&w=64&q=75"), { ASSETS: assets }, workerCtx(), { manifest: m, createServer });
  assert.notEqual(denial.status, 200);
  assert.deepEqual(denied, ["/private/x.png"]);

  // A file middleware lets through is then served by Next from public/.
  const open = await dispatchNextServer(req("/_next/image?url=%2Fopen%2Fy.png&w=64&q=75"), { ASSETS: assets }, workerCtx(), { manifest: m, createServer });
  assert.equal(open.status, 200, await open.clone().text());
  assert.deepEqual(hits, ["/private/x.png", "/open/y.png"]);

  // Nothing in the router layer (the build's ssgFastPath verdict, no
  // middleware): R2 answers without booting Next.
  resetNextServerHandlerForTests();
  const fast = routerLikeServer();
  const plain = { ...manifest, images, publicFiles: m.publicFiles };
  const direct = await dispatchNextServer(req("/_next/image?url=%2Fopen%2Fy.png&w=64&q=75"), { ASSETS: assets }, workerCtx(), { manifest: plain, createServer: fast.createServer, ssgFastPath: true });
  assert.equal(direct.status, 200);
  assert.deepEqual(fast.hits, []);
});

void test("an R2 object without a size or with an unreadable body is not served as the file", async () => {
  const { createServer } = routerLikeServer();
  const sizeless = {
    head: () => Promise.resolve({ uploaded: "not a date" }),
    get: () => Promise.resolve(null),
  };
  const noSize = await dispatchNextServer(req("/robots.txt"), { ASSETS: sizeless }, workerCtx(), { manifest, createServer });
  assert.equal(noSize.status, 500);

  resetNextServerHandlerForTests();
  const oddBody = {
    head: () => Promise.resolve({ size: 3 }),
    get: () => Promise.resolve({ body: { not: "a stream" }, size: 3 }),
  };
  const odd = await dispatchNextServer(req("/robots.txt"), { ASSETS: oddBody }, workerCtx(), { manifest, createServer });
  assert.equal(odd.status, 500);
});
