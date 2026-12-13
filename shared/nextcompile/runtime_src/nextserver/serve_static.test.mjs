// @ts-check
// serve_static.mjs answers a public/ file the way Next's serveStatic (send)
// does, reading it through the VFS from R2.
//
// Smoke repro (Next 16.5.1 on Cloudflare, middleware or i18n present): the
// bundle's serve-static.js shim always rejected with ENOENT, so router-server
// turned every public/ file (and /_next/image of a local image) into a
// plain-text 500.
// Run with: node --test shared/nextcompile/runtime_src/nextserver/serve_static.test.mjs

import { test, beforeEach } from "node:test";
import assert from "node:assert/strict";

import { installNextServerGlobals } from "./nextserver_driver.mjs";
import { mountRemoteFiles } from "./vfs_fs_shim.mjs";
import { createStreamingServerResponse, requestToIncomingMessage } from "./http_bridge.mjs";
import { parseByteRange, resolveStaticPath, serveStatic } from "./serve_static.mjs";

const UPLOADED = new Date("2026-01-02T03:04:05Z");
const ETAG = `W/"${(13).toString(16)}-${UPLOADED.getTime().toString(16)}"`;
/** @type {Record<string, string>} */
const FILES = { "robots.txt": "User-agent: *", "img/logo.png": "PNGDATA", "empty.txt": "" };

/** @param {string} ext */
const lookup = (ext) => ({ txt: "text/plain", png: "image/png" })[ext] ?? null;

beforeEach(() => {
  installNextServerGlobals({ vfs: { files: { "package.json": "{}" }, dirs: { "": ["package.json"] } }, assetVersion: "" });
  mountRemoteFiles("public", Object.keys(FILES), {
    stat(key) {
      const body = FILES[key.slice("public/".length)];
      return Promise.resolve(body === undefined ? null : { size: body.length, mtime: UPLOADED });
    },
    open(key, range) {
      const body = FILES[key.slice("public/".length)];
      if (body === undefined) return Promise.resolve(null);
      return Promise.resolve(range ? body.slice(range.start, range.end + 1) : body);
    },
  });
});

/**
 * Serve urlPath under /public for a request and return the Response, or the
 * error serveStatic rejected with.
 *
 * @param {string} urlPath
 * @param {RequestInit} [init]
 * @param {import("./serve_static.mjs").ServeStaticOptions} [opts]
 * @returns {Promise<Response | (Error & { statusCode?: number, code?: string })>}
 */
async function serve(urlPath, init, opts = { root: "/public", etag: true }) {
  const request = new Request(`https://a.test${urlPath}`, init);
  const req = requestToIncomingMessage(request);
  const { res, responsePromise } = createStreamingServerResponse(request.method);
  try {
    await serveStatic(req, res, urlPath, opts, lookup);
  } catch (err) {
    return /** @type {Error} */ (err);
  }
  if (!res.writableEnded) res.end();
  return await responsePromise;
}

/**
 * @param {Response | Error} r
 * @returns {Response}
 */
function ok(r) {
  if (r instanceof Error) throw r;
  return r;
}

/**
 * @param {Response | (Error & { statusCode?: number, code?: string })} r
 * @returns {Error & { statusCode?: number, code?: string }}
 */
function failed(r) {
  if (!(r instanceof Error)) throw new Error(`expected an error, got ${String(r.status)}`);
  return r;
}

void test("a public file streams with send's headers", async () => {
  const res = ok(await serve("/robots.txt"));
  assert.equal(res.status, 200);
  assert.equal(await res.text(), "User-agent: *");
  assert.equal(res.headers.get("content-type"), "text/plain; charset=UTF-8");
  assert.equal(res.headers.get("cache-control"), "public, max-age=0");
  assert.equal(res.headers.get("accept-ranges"), "bytes");
  assert.equal(res.headers.get("content-length"), "13");
  assert.equal(res.headers.get("last-modified"), UPLOADED.toUTCString());
  assert.equal(res.headers.get("etag"), ETAG);
  const png = ok(await serve("/img/logo.png"));
  assert.equal(png.headers.get("content-type"), "image/png");
  assert.equal(await png.text(), "PNGDATA");
});

void test("HEAD and an empty file send no body", async () => {
  const head = ok(await serve("/robots.txt", { method: "HEAD" }));
  assert.equal(head.headers.get("content-length"), "13");
  assert.equal(await head.text(), "");
  const empty = ok(await serve("/empty.txt"));
  assert.equal(empty.headers.get("content-length"), "0");
  assert.equal(await empty.text(), "");
});

void test("conditional GETs answer 304 or fail with 412", async () => {
  const byEtag = ok(await serve("/robots.txt", { headers: { "if-none-match": ETAG } }));
  assert.equal(byEtag.status, 304);
  assert.equal(byEtag.headers.get("content-type"), null);
  const byDate = ok(await serve("/robots.txt", { headers: { "if-modified-since": UPLOADED.toUTCString() } }));
  assert.equal(byDate.status, 304);
  const stale = ok(await serve("/robots.txt", { headers: { "if-modified-since": new Date(0).toUTCString() } }));
  assert.equal(stale.status, 200);
  const noCache = ok(await serve("/robots.txt", { headers: { "if-none-match": ETAG, "cache-control": "no-cache" } }));
  assert.equal(noCache.status, 200);
  const listed = ok(await serve("/robots.txt", { headers: { "if-none-match": `"other", ${ETAG}` } }));
  assert.equal(listed.status, 304);
  const any = ok(await serve("/robots.txt", { headers: { "if-none-match": "*" } }));
  assert.equal(any.status, 304);
  assert.equal(failed(await serve("/robots.txt", { headers: { "if-match": '"nope"' } })).statusCode, 412);
  const matched = ok(await serve("/robots.txt", { headers: { "if-match": ETAG } }));
  assert.equal(matched.status, 200);
  await matched.text();
  const since = { "if-unmodified-since": new Date(0).toUTCString() };
  assert.equal(failed(await serve("/robots.txt", { headers: since })).statusCode, 412);
});

void test("a byte range answers 206, an unsatisfiable one 416", async () => {
  const part = ok(await serve("/robots.txt", { headers: { range: "bytes=0-3" } }));
  assert.equal(part.status, 206);
  assert.equal(part.headers.get("content-range"), "bytes 0-3/13");
  assert.equal(await part.text(), "User");
  const suffix = ok(await serve("/robots.txt", { headers: { range: "bytes=-1" } }));
  assert.equal(await suffix.text(), "*");
  const ignored = ok(await serve("/robots.txt", { headers: { range: "bytes=0-1", "if-range": '"old"' } }));
  assert.equal(ignored.status, 200);
  await ignored.text();
  const byDate = ok(await serve("/robots.txt", { headers: { range: "bytes=0-1", "if-range": UPLOADED.toUTCString() } }));
  assert.equal(byDate.status, 206);
  await byDate.text();
  const byTag = ok(await serve("/robots.txt", { headers: { range: "bytes=0-1", "if-range": ETAG } }));
  assert.equal(byTag.status, 206);
  await byTag.text();
  assert.equal(failed(await serve("/robots.txt", { headers: { range: "bytes=99-" } })).statusCode, 416);
});

void test("parseByteRange follows send for one range", () => {
  assert.deepEqual(parseByteRange("bytes=2-", 10), { start: 2, end: 9 });
  assert.deepEqual(parseByteRange("bytes=2-50", 10), { start: 2, end: 9 });
  assert.equal(parseByteRange("bytes=-", 10), null);
  assert.equal(parseByteRange("bytes=0-1,3-4", 10), null);
  assert.equal(parseByteRange("items=0-1", 10), null);
  assert.equal(parseByteRange("bytes=5-2", 10), "unsatisfiable");
});

void test("bad, climbing, dotfile, missing and directory paths reject like send", async () => {
  assert.equal(failed(await serve("/%E0%A4%A")).statusCode, 400);
  assert.equal(failed(await serve("/a%00b")).statusCode, 400);
  assert.equal(failed(await serve("/img/../../etc/passwd")).statusCode, 403);
  assert.equal(failed(await serve("/.env")).statusCode, 404);
  assert.equal(failed(await serve("/missing.txt")).statusCode, 404);
  assert.equal(failed(await serve("/img")).code, "ENOENT");
  assert.equal(resolveStaticPath("/.well-known/x.txt", "/public/"), "/public/.well-known/x.txt");
});

void test("etag: false leaves the ETag off, as Next's generateEtags: false asks", async () => {
  const res = ok(await serve("/robots.txt", undefined, { root: "/public", etag: false }));
  assert.equal(res.headers.get("etag"), null);
  await res.text();
});

// Production (nextdeploy.org, 2026-12-12): video players drop a connection
// mid-file to seek or re-range. Cloudflare cancelled the Response body, the
// bridge emitted "close", and pipeFile waited for a "finish" that never came,
// with the R2 read still pending: the runtime logged "Network connection
// lost" then "Worker's code had hung" for /videos/clips/*.mp4.
void test("a client that disconnects mid-file ends serveStatic and cancels the R2 body", async () => {
  const SIZE = 1 << 20;
  let cancelled = false;
  mountRemoteFiles("public", ["clip.mp4"], {
    stat: () => Promise.resolve({ size: SIZE, mtime: UPLOADED }),
    open() {
      let sent = false;
      return Promise.resolve(
        new ReadableStream({
          pull(controller) {
            if (!sent) {
              sent = true;
              controller.enqueue(new Uint8Array(64 * 1024));
              return undefined;
            }
            // A slow R2 read that is still in flight when the client leaves.
            return new Promise(() => undefined);
          },
          cancel() {
            cancelled = true;
          },
        }),
      );
    },
  });

  const request = new Request("https://a.test/clip.mp4");
  const { res, responsePromise } = createStreamingServerResponse(request.method);
  const served = serveStatic(requestToIncomingMessage(request), res, "/clip.mp4", { root: "/public", etag: true }, lookup);

  const response = await responsePromise;
  assert.equal(response.status, 200);
  const reader = /** @type {ReadableStream<Uint8Array>} */ (response.body).getReader();
  assert.equal((await reader.read()).done, false);
  await reader.cancel();

  /** @type {Promise<string>} */
  const hung = new Promise((resolve) => {
    setTimeout(() => {
      resolve("hung");
    }, 1000);
  });
  const outcome = await Promise.race([
    served.then(
      () => "settled",
      () => "settled",
    ),
    hung,
  ]);
  assert.equal(outcome, "settled", "serveStatic must not wait forever once the client has gone");
  assert.equal(cancelled, true, "the R2 body must be cancelled, not left mid-read");
});
