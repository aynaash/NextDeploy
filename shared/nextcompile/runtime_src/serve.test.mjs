// @ts-check
// Tests for static R2 asset serving. Run with: node --test serve.test.mjs
import { test } from "node:test";
import assert from "node:assert/strict";

import {
  parseRange,
  isListedPublicFile,
  isPublicDotfile,
  serveISRFromR2,
  serveRootPublicFromR2,
  serveSSGFromR2,
  serveStaticFromR2,
  servablePublicFiles,
  versionedKey,
} from "./serve.mjs";

/** @typedef {import("./serve.mjs").AssetObject} AssetObject */
/** @typedef {import("./serve.mjs").AssetBucket} AssetBucket */
/** @typedef {import("./serve.mjs").AssetEnv} AssetEnv */

/**
 * A manifest listing public files: only those are served at the root.
 * @param {string[]} keys
 * @param {import("./serve.mjs").AssetManifest} [rest]
 * @returns {import("./serve.mjs").AssetManifest}
 */
function pub(keys, rest = {}) {
  return { ...rest, publicFiles: keys };
}

/** Every public file the range / media-type tests serve. */
const PUB = pub(["clip.mp4", "data.bin", "x.constructor", "x.__proto__", "x.tostring", "x.txt"]);

/**
 * Records the key passed to ASSETS.get so we can assert what R2 was queried for.
 * @param {Record<string, string>} [stored]
 * @returns {{ calls: string[], env: AssetEnv }}
 */
function mockEnv(stored = {}) {
  /** @type {string[]} */
  const calls = [];
  return {
    calls,
    env: {
      ASSETS: {
        get: (key) => {
          calls.push(key);
          const body = stored[key];
          return Promise.resolve(body === undefined ? null : { body, writeHttpMetadata() { /* no metadata */ } });
        },
      },
    },
  };
}

/**
 * @param {Response | null} res
 * @returns {Response}
 */
function must(res) {
  assert.ok(res, "expected a Response");
  return res;
}

// The regression: route-group / dynamic-segment chunks are requested URL-encoded
// (".../[...slug]/..." → ".../%5B...slug%5D/..."), but R2 stores the literal key.
// Without decoding, the GET misses → 404 → ChunkLoadError → client-side exception.
void test("serveStaticFromR2 decodes %5B...%5D before the R2 lookup", async () => {
  const { env, calls } = mockEnv();
  const encoded = "/_next/static/chunks/app/(docs)/docs/%5B...slug%5D/page-abc.js";
  await serveStaticFromR2(env, encoded);
  assert.equal(calls[0], "_next/static/chunks/app/(docs)/docs/[...slug]/page-abc.js");
});

void test("mutable public assets use the build-specific R2 prefix", async () => {
  const { env, calls } = mockEnv();
  await serveRootPublicFromR2(env, "/logo.svg", pub(["logo.svg"], { assetVersion: "build-1" }));
  assert.equal(calls[0], "_nextdeploy/releases/build-1/logo.svg");
});

// Next serves public/ at the root only. A "/public/" alias reached the same R2
// object as the root path under a different path, which the edge guard judged
// separately: "/public/admin/report.pdf" got past an "/admin/*" rule.
void test("the /public/ prefix is not an alias for the public bundle", async () => {
  const { env, calls } = mockEnv({ "admin/report.pdf": "SECRET", "logo.svg": "<svg/>" });
  assert.equal(await serveStaticFromR2(env, "/public/admin/report.pdf"), null);
  assert.equal(await serveStaticFromR2(env, "/public/%61dmin/report.pdf"), null);
  assert.equal(await serveStaticFromR2(env, "/public/logo.svg"), null);
  assert.deepEqual(calls, []);
});

void test("content-hashed Next assets stay shared across build versions", async () => {
  const { env, calls } = mockEnv();
  await serveStaticFromR2(env, "/_next/static/chunks/app.js");
  assert.equal(calls[0], "_next/static/chunks/app.js");
});

// Reviewer repro (round 8, F): public files went out with
// "public, max-age=300" (or the upload's metadata); Next's send answers
// every public file with "public, max-age=0".
void test("content-hashed Next assets are cached immutable, public files as Next sends them (bug: max-age=300)", async () => {
  const { env } = mockEnv({ "_next/static/a.js": "1", "logo.svg": "<svg/>" });
  const chunk = must(await serveStaticFromR2(env, "/_next/static/a.js"));
  assert.equal(chunk.headers.get("cache-control"), "public, max-age=31536000, immutable");
  const logo = must(await serveRootPublicFromR2(env, "/logo.svg", pub(["logo.svg"])));
  assert.equal(logo.headers.get("cache-control"), "public, max-age=0");

  // Upload metadata does not override it, on GET or HEAD.
  /** @type {AssetEnv} */
  const stored = {
    ASSETS: {
      get: () => Promise.resolve({ body: "x", size: 1, writeHttpMetadata(h) { h.set("cache-control", "public, max-age=3600"); } }),
      head: () => Promise.resolve({ size: 1, writeHttpMetadata(h) { h.set("cache-control", "public, max-age=3600"); } }),
    },
  };
  for (const method of ["GET", "HEAD"]) {
    const res = must(await serveRootPublicFromR2(stored, "/logo.svg", pub(["logo.svg"]), new Request("https://a.test/logo.svg", { method })));
    assert.equal(res.headers.get("cache-control"), "public, max-age=0", method);
  }
});

// Reviewer repro (round 8, C): public/.env was served. Next's send hides a
// dotfile (the last path segment starts with "." and is longer than one
// character: 404) but serves files under a dot directory (/.well-known/x).
void test("public dotfiles are never served, files under a dot directory are (bug: /.env answered)", async () => {
  const keys = [".env", "dir/.htaccess", ".well-known/.hidden", ".well-known/apple-app-site-association", "_next/static/.x"];
  const { env, calls } = mockEnv(Object.fromEntries(keys.map((k) => [k, "body " + k])));
  const manifest = pub(keys);
  for (const path of ["/.env", "/dir/.htaccess", "/.well-known/.hidden", "/%2Eenv"]) {
    assert.equal(await serveRootPublicFromR2(env, path, manifest), null, path);
    // Listed, as Next lists it (round 8 follow-up, 3: an unlisted /.env
    // reached app/[slug]); the caller answers the 404 page.
    assert.equal(isListedPublicFile(path, manifest), true, path);
    assert.equal(isPublicDotfile(path), true, path);
  }
  assert.equal(await serveStaticFromR2(env, "/_next/static/.x"), null);
  assert.deepEqual(calls, []);
  const ok = must(await serveRootPublicFromR2(env, "/.well-known/apple-app-site-association", manifest));
  assert.equal(await ok.text(), "body .well-known/apple-app-site-association");
  assert.equal(isPublicDotfile("/.well-known/apple-app-site-association"), false);
  assert.equal(isPublicDotfile("/."), false, "a one-character name is not a dotfile to send");
  assert.deepEqual(servablePublicFiles(manifest), keys);
});

void test("SSG and root public objects use the build-specific R2 prefix", async () => {
  const { env, calls } = mockEnv();
  await serveSSGFromR2(env, "/index.html", { assetVersion: "build-1" });
  await serveRootPublicFromR2(env, "/robots.txt", pub(["robots.txt"], { assetVersion: "build-1" }));
  assert.deepEqual(calls, [
    "_nextdeploy/releases/build-1/index.html",
    "_nextdeploy/releases/build-1/robots.txt",
  ]);
});

void test("serveStaticFromR2 serves a decoded key and 200s", async () => {
  const key = "_next/static/chunks/app/[id]/page-x.js";
  const { env } = mockEnv({ [key]: "console.log(1)" });
  const res = must(await serveStaticFromR2(env, "/_next/static/chunks/app/%5Bid%5D/page-x.js"));
  assert.equal(res.status, 200);
  assert.equal(await res.text(), "console.log(1)");
});

void test("serveStaticFromR2 ignores paths outside the static prefixes", async () => {
  const { env, calls } = mockEnv({ "x.js": "1" });
  assert.equal(await serveStaticFromR2(env, "/x.js"), null);
  assert.equal(await serveStaticFromR2(env, "/_next/data/x.json"), null);
  assert.deepEqual(calls, []);
});

void test("serveRootPublicFromR2 also decodes the key", async () => {
  const { env, calls } = mockEnv();
  await serveRootPublicFromR2(env, "/my%20file.txt", pub(["my file.txt"]));
  assert.equal(calls[0], "my file.txt");
});

void test("a malformed percent-escape falls back to the raw key, never throws", async () => {
  const { env, calls } = mockEnv();
  const res = await serveStaticFromR2(env, "/_next/static/chunks/bad%E0%A4%A.js");
  assert.equal(res, null); // miss, but no throw
  assert.equal(calls[0], "_next/static/chunks/bad%E0%A4%A.js");
});

void test("serveRootPublicFromR2 looks up the request key", async () => {
  const { env, calls } = mockEnv({ "robots.txt": "User-agent:*" });
  const res = must(await serveRootPublicFromR2(env, "/robots.txt", pub(["robots.txt"])));
  assert.equal(await res.text(), "User-agent:*");
  assert.equal(calls[0], "robots.txt");
});

void test("serveRootPublicFromR2 tolerates a malformed percent-escape", async () => {
  const { env } = mockEnv({ "robots.txt": "User-agent:*" });
  // A lone "%E0%A4%A" cannot be decoded; the lookup must miss, not throw.
  const res = await serveRootPublicFromR2(env, "/bad%E0%A4%A.txt");
  assert.equal(res, null);
});

void test("serveRootPublicFromR2 skips extensionless paths and directories without an R2 GET", async () => {
  const { env, calls } = mockEnv({ about: "x" });
  assert.equal(await serveRootPublicFromR2(env, "/about"), null);
  assert.equal(await serveRootPublicFromR2(env, "/docs/"), null);
  assert.equal(await serveRootPublicFromR2(env, "/"), null);
  assert.deepEqual(calls, []);
});

void test("no ASSETS binding means every serve function misses", async () => {
  /** @type {AssetEnv} */
  const env = {};
  assert.equal(await serveStaticFromR2(env, "/_next/static/a.js"), null);
  assert.equal(await serveRootPublicFromR2(env, "/robots.txt"), null);
  assert.equal(await serveSSGFromR2(env, "/index.html"), null);
  assert.deepEqual(await serveISRFromR2(env, "/index.html"), { response: null, expired: false });
});

// ── Path → key mapping: nothing outside the public bundle is reachable ──────

void test("encoded traversal and dot segments never reach R2", async () => {
  const { env, calls } = mockEnv({ "_nextdeploy/state/app/state.json": "secret" });
  const paths = [
    "/_next/static/..%2F..%2F_nextdeploy%2Fstate%2Fapp%2Fstate.json",
    "/_next/static/%2E%2E/x.js",
    "/public/..%2Fx.png",
    "/public/a%2F.%2Fb.png",
    "/public//x.png",
    "/public/..%5Cx.png",
    "/..%2F_nextdeploy%2Fstate%2Fapp%2Fstate.json",
  ];
  for (const p of paths) {
    assert.equal(await serveStaticFromR2(env, p), null, p);
    assert.equal(await serveRootPublicFromR2(env, p), null, p);
  }
  assert.deepEqual(calls, []);
});

void test("NextDeploy's own _nextdeploy/ objects are never served as public files", async () => {
  // Without an assetVersion the request key is the bare R2 key, so these
  // paths used to fetch the incremental cache and the deploy state.
  const { env, calls } = mockEnv({
    "_nextdeploy/cache/fetch/abc.json": "{\"private\":true}",
    "_nextdeploy/state/app/state.json": "ciphertext",
    "_nextdeploy/releases/index.json": "[]",
  });
  assert.equal(await serveRootPublicFromR2(env, "/_nextdeploy/cache/fetch/abc.json"), null);
  assert.equal(await serveRootPublicFromR2(env, "/_nextdeploy/state/app/state.json"), null);
  assert.equal(await serveStaticFromR2(env, "/public/_nextdeploy/releases/index.json"), null);
  assert.deepEqual(calls, []);
});

/** @type {import("./serve.mjs").AssetManifest} */
const guardedManifest = {
  routes: { ssg: { "/dashboard": "/dashboard.html" }, isr: { "/feed": "/feed.html" } },
  publicFiles: ["dashboard.png", "dashboard-help.html"],
};

void test("prerendered page HTML is not served at its bare key", async () => {
  const { env, calls } = mockEnv({ "dashboard.html": "<html>secret</html>", "feed.html": "<html/>" });
  assert.equal(await serveRootPublicFromR2(env, "/dashboard.html", guardedManifest), null);
  assert.equal(await serveRootPublicFromR2(env, "/feed.html", guardedManifest), null);
  // Encoding the name does not get around it either.
  assert.equal(await serveRootPublicFromR2(env, "/dash%62oard.html", guardedManifest), null);
  assert.deepEqual(calls, []);
});

void test("prerendered page HTML is not served under /public/ either", async () => {
  const { env, calls } = mockEnv({ "dashboard.html": "<html>secret</html>" });
  assert.equal(await serveStaticFromR2(env, "/public/dashboard.html"), null);
  assert.deepEqual(calls, []);
});

void test("a prerendered page's RSC payload and segment files are not public", async () => {
  const { env, calls } = mockEnv({ "dashboard.rsc": "0:secret", "dashboard.segments/_tree.segment.rsc": "x" });
  assert.equal(await serveRootPublicFromR2(env, "/dashboard.rsc", guardedManifest), null);
  assert.equal(await serveRootPublicFromR2(env, "/dashboard.segments/_tree.segment.rsc", guardedManifest), null);
  assert.equal(await serveStaticFromR2(env, "/public/dashboard.rsc"), null);
  assert.deepEqual(calls, []);
});

void test("a public file that only shares a prefix with a page is still served", async () => {
  const { env } = mockEnv({ "dashboard.png": "png", "dashboard-help.html": "<p/>" });
  assert.ok(await serveRootPublicFromR2(env, "/dashboard.png", guardedManifest));
  assert.ok(await serveRootPublicFromR2(env, "/dashboard-help.html", guardedManifest));
});

void test("a route target without .html guards only its exact key, not .rsc siblings", async () => {
  const manifest = { routes: { ssg: { "/feed.xml": "/feed.xml" } }, publicFiles: ["feed.xml", "feed.rsc"] };
  const { env } = mockEnv({ "feed.xml": "<rss/>", "feed.rsc": "rsc" });
  assert.equal(await serveRootPublicFromR2(env, "/feed.xml", manifest), null);
  assert.ok(await serveRootPublicFromR2(env, "/feed.rsc", manifest));
});

// ── Range support ─────────────────────────────────────────────────────────────
// Safari won't play or seek a video unless Range gets a 206.
// Mirrors R2: head() gives size; get() takes an {offset,length} object and
// returns a body slice. Its range echo is deliberately unusable (production
// R2 gave us "NaN-NaN"), so the code must not depend on it.

/**
 * @param {string} key
 * @param {Uint8Array} bytes
 * @param {string} [contentType]
 * @param {{ sizeAfterHead?: number, failRangedGet?: boolean, noGetSize?: boolean }} [opts]
 * @returns {AssetEnv}
 */
function mockRangeEnv(key, bytes, contentType = "application/octet-stream", opts = {}) {
  const size = bytes.length;
  /** @param {Headers} h */
  const meta = (h) => { h.set("content-type", contentType); };
  /** @type {AssetBucket} */
  const bucket = {
    head: (k) => Promise.resolve(k === key ? { size } : null),
    get: (k, options) => {
      if (k !== key) return Promise.resolve(null);
      const current = opts.sizeAfterHead === undefined ? bytes : bytes.slice(0, opts.sizeAfterHead);
      const r = options?.range;
      if (!r) return Promise.resolve({ body: current, size: current.length, writeHttpMetadata: meta });
      if (opts.failRangedGet) return Promise.reject(new RangeError("unsatisfiable"));
      const end = Math.min(r.offset + r.length, current.length);
      const body = current.slice(r.offset, end);
      if (opts.noGetSize) return Promise.resolve({ body, writeHttpMetadata: meta });
      return Promise.resolve({ body, size: current.length, writeHttpMetadata: meta });
    },
  };
  return { ASSETS: bucket };
}

/**
 * @param {string} [r]
 * @returns {Request}
 */
const rangeReq = (r) => new Request("https://nextdeploy.org/clip.mp4", r ? { headers: { range: r } } : {});
const VIDEO = new Uint8Array(1000).map((_, i) => i % 256);

void test("a Range request gets 206 with Content-Range", async () => {
  const env = mockRangeEnv("clip.mp4", VIDEO, "video/mp4");
  const res = must(await serveRootPublicFromR2(env, "/clip.mp4", PUB, rangeReq("bytes=0-1")));
  assert.equal(res.status, 206);
  assert.equal(res.headers.get("content-range"), "bytes 0-1/1000");
  assert.equal(res.headers.get("content-length"), "2");
  assert.equal(res.headers.get("accept-ranges"), "bytes");
  assert.deepEqual(new Uint8Array(await res.arrayBuffer()), VIDEO.slice(0, 2));
});

void test("a ranged get() that reports no size is judged by head()'s size", async () => {
  const env = mockRangeEnv("clip.mp4", VIDEO, "video/mp4", { noGetSize: true });
  const res = must(await serveRootPublicFromR2(env, "/clip.mp4", PUB, rangeReq("bytes=10-19")));
  assert.equal(res.status, 206);
  assert.equal(res.headers.get("content-range"), "bytes 10-19/1000");
  assert.deepEqual(new Uint8Array(await res.arrayBuffer()), VIDEO.slice(10, 20));
});

void test("an open-ended and a suffix Range map to the right bytes", async () => {
  const env = mockRangeEnv("clip.mp4", VIDEO, "video/mp4");
  const open = must(await serveRootPublicFromR2(env, "/clip.mp4", PUB, rangeReq("bytes=900-")));
  assert.equal(open.headers.get("content-range"), "bytes 900-999/1000");
  const suffix = must(await serveRootPublicFromR2(env, "/clip.mp4", PUB, rangeReq("bytes=-100")));
  assert.equal(suffix.status, 206);
  assert.equal(suffix.headers.get("content-range"), "bytes 900-999/1000");
  assert.deepEqual(new Uint8Array(await suffix.arrayBuffer()), VIDEO.slice(900));
});

void test("no Range gets 200 and still advertises Accept-Ranges", async () => {
  const env = mockRangeEnv("clip.mp4", VIDEO, "video/mp4");
  const res = must(await serveRootPublicFromR2(env, "/clip.mp4", PUB, rangeReq()));
  assert.equal(res.status, 200);
  assert.equal(res.headers.get("accept-ranges"), "bytes");
  assert.equal(res.headers.get("content-range"), null);
});

void test("unsatisfiable, multi-range, zero-suffix and malformed Ranges get the full 200 body", async () => {
  const env = mockRangeEnv("clip.mp4", VIDEO, "video/mp4");
  for (const r of ["bytes=5000-", "bytes=1000-1000", "bytes=0-1,5-6", "bytes=-0", "bytes=-", "bytes=abc", "items=0-1"]) {
    const res = must(await serveRootPublicFromR2(env, "/clip.mp4", PUB, rangeReq(r)));
    assert.equal(res.status, 200, r);
    assert.equal((await res.arrayBuffer()).byteLength, 1000, r);
  }
});

void test("a Range for a missing object is a miss, not an error", async () => {
  const env = mockRangeEnv("clip.mp4", VIDEO, "video/mp4");
  assert.equal(await serveRootPublicFromR2(env, "/other.mp4", PUB, rangeReq("bytes=0-1")), null);
});

void test("R2 refusing the ranged GET falls back to the full 200 body", async () => {
  const env = mockRangeEnv("clip.mp4", VIDEO, "video/mp4", { failRangedGet: true });
  const res = must(await serveRootPublicFromR2(env, "/clip.mp4", PUB, rangeReq("bytes=0-9")));
  assert.equal(res.status, 200);
  assert.equal((await res.arrayBuffer()).byteLength, 1000);
});

void test("an object that shrank between head() and get() is served whole, never with a wrong Content-Range", async () => {
  const env = mockRangeEnv("clip.mp4", VIDEO, "video/mp4", { sizeAfterHead: 500 });
  const res = must(await serveRootPublicFromR2(env, "/clip.mp4", PUB, rangeReq("bytes=900-999")));
  assert.equal(res.status, 200);
  assert.equal(res.headers.get("content-range"), null);
  assert.equal((await res.arrayBuffer()).byteLength, 500);
});

void test("an old octet-stream video is served as video/mp4", async () => {
  const env = mockRangeEnv("clip.mp4", VIDEO); // stored before the packager knew .mp4
  const res = must(await serveRootPublicFromR2(env, "/clip.mp4", PUB, rangeReq()));
  assert.equal(res.headers.get("content-type"), "video/mp4");
});

void test("a non-media octet-stream file keeps its type", async () => {
  const env = mockRangeEnv("data.bin", VIDEO);
  const res = must(await serveRootPublicFromR2(env, "/data.bin", PUB, new Request("https://nextdeploy.org/data.bin")));
  assert.equal(res.headers.get("content-type"), "application/octet-stream");
});

void test("an extension named after an Object.prototype key keeps its type", async () => {
  for (const ext of ["constructor", "__proto__", "tostring"]) {
    const env = mockRangeEnv(`x.${ext}`, VIDEO);
    const res = must(await serveRootPublicFromR2(env, `/x.${ext}`, PUB, rangeReq()));
    assert.equal(res.headers.get("content-type"), "application/octet-stream", ext);
  }
});

void test("serveRootPublicFromR2 honors Range for public files", async () => {
  const env = mockRangeEnv("clip.mp4", VIDEO, "video/mp4");
  const res = must(await serveRootPublicFromR2(env, "/clip.mp4", PUB, rangeReq("bytes=10-19")));
  assert.equal(res.status, 206);
  assert.equal(res.headers.get("content-range"), "bytes 10-19/1000");
});

void test("parseRange covers the forms browsers send", () => {
  assert.deepEqual(parseRange("bytes=0-1", 1000), { start: 0, end: 1 });
  assert.deepEqual(parseRange("bytes=0-", 1000), { start: 0, end: 999 });
  assert.deepEqual(parseRange("bytes=990-5000", 1000), { start: 990, end: 999 });
  assert.deepEqual(parseRange("bytes=-100", 1000), { start: 900, end: 999 });
  assert.deepEqual(parseRange("bytes=-5000", 1000), { start: 0, end: 999 });
  assert.deepEqual(parseRange(" bytes=5-5 ", 1000), { start: 5, end: 5 });
  assert.equal(parseRange("bytes=1000-", 1000), null);
  assert.equal(parseRange("bytes=5-2", 1000), null);
  assert.equal(parseRange("bytes=0-1,5-6", 1000), null);
  assert.equal(parseRange("items=0-1", 1000), null);
  assert.equal(parseRange("bytes=-0", 1000), null);
  assert.equal(parseRange("bytes=0-0", 0), null);
  assert.equal(parseRange("bytes=99999999999999999999-", 1000), null);
});

void test("a range past the end is clamped, and the body length matches", async () => {
  const env = mockRangeEnv("clip.mp4", VIDEO, "video/mp4");
  const res = must(await serveRootPublicFromR2(env, "/clip.mp4", PUB, rangeReq("bytes=990-5000")));
  assert.equal(res.status, 206);
  assert.equal(res.headers.get("content-range"), "bytes 990-999/1000");
  assert.equal((await res.arrayBuffer()).byteLength, 10);
});

void test("the R2 etag is passed through", async () => {
  /** @type {AssetEnv} */
  const env = {
    ASSETS: { get: () => Promise.resolve({ body: "x", httpEtag: "\"abc\"" }) },
  };
  const res = must(await serveRootPublicFromR2(env, "/x.txt", PUB));
  assert.equal(res.headers.get("etag"), "\"abc\"");
});

// ── SSG / ISR HTML ───────────────────────────────────────────────────────────

void test("serveSSGFromR2 defaults HTML type and a revalidating cache policy", async () => {
  const { env } = mockEnv({ "blog.html": "<h1>hi</h1>" });
  const res = must(await serveSSGFromR2(env, "/blog.html"));
  assert.equal(res.headers.get("content-type"), "text/html; charset=utf-8");
  assert.equal(res.headers.get("cache-control"), "public, max-age=0, must-revalidate");
  assert.equal(await res.text(), "<h1>hi</h1>");
  assert.equal(await serveSSGFromR2(env, "/missing.html"), null);
});

/**
 * @param {Partial<AssetObject>} obj
 * @returns {AssetEnv}
 */
function isrEnv(obj) {
  return { ASSETS: { get: () => Promise.resolve({ body: "<p/>", ...obj }) } };
}

void test("serveISRFromR2 without an interval never expires a page", async () => {
  const old = await serveISRFromR2(isrEnv({ customMetadata: { revalidatedAt: "1" } }), "/feed.html");
  assert.equal(old.expired, false);
  assert.equal(await old.response?.text(), "<p/>");
});

void test("serveISRFromR2 serves a fresh page and expires an old one", async () => {
  const now = Date.now();
  const fresh = await serveISRFromR2(isrEnv({ customMetadata: { revalidatedAt: String(now - 1000) } }), "/feed.html", undefined, 60);
  assert.equal(fresh.expired, false);
  assert.ok(fresh.response);
  // An expired page still comes back: the dispatcher serves it stale while it
  // re-renders in the background (before, the R2 body was dropped unread).
  const old = await serveISRFromR2(isrEnv({ customMetadata: { revalidatedAt: String(now - 120_000) } }), "/feed.html", undefined, 60);
  assert.equal(old.expired, true);
  assert.equal(await old.response?.text(), "<p/>");
});

void test("serveISRFromR2 falls back to the upload time when revalidatedAt is missing or junk", async () => {
  const uploaded = new Date(Date.now() - 120_000);
  const old = await serveISRFromR2(isrEnv({ uploaded, customMetadata: { revalidatedAt: "junk" } }), "/feed.html", undefined, 60);
  assert.equal(old.expired, true);
  const unknownAge = await serveISRFromR2(isrEnv({}), "/feed.html", undefined, 60);
  assert.equal(unknownAge.expired, false);
  assert.ok(unknownAge.response);
});

void test("serveISRFromR2 never expires without a revalidate interval", async () => {
  const res = await serveISRFromR2(isrEnv({ uploaded: new Date(0) }), "/feed.html");
  assert.equal(res.expired, false);
  assert.ok(res.response);
});

void test("versionedKey prefixes only when a version is set", () => {
  assert.equal(versionedKey("a.png", "v1"), "_nextdeploy/releases/v1/a.png");
  assert.equal(versionedKey("a.png", undefined), "a.png");
  assert.equal(versionedKey("a.png", ""), "a.png");
});

// Bug: only a last segment with a "." was looked up, so public files without
// an extension (Apple's universal-links file, GitHub Pages' CNAME) 404ed. The
// manifest's publicFiles list (the R2 keys the packager uploaded from public/)
// says which dotless paths are real files.
void test("serveRootPublicFromR2 serves extensionless public files the manifest lists", async () => {
  const aasa = ".well-known/apple-app-site-association";
  const { env, calls } = mockEnv({ [aasa]: '{"applinks":{}}', CNAME: "example.com" });
  const manifest = { publicFiles: [aasa, "CNAME", "robots.txt"] };
  const res = must(await serveRootPublicFromR2(env, `/${aasa}`, manifest));
  assert.equal(await res.text(), '{"applinks":{}}');
  assert.equal(await must(await serveRootPublicFromR2(env, "/CNAME", manifest)).text(), "example.com");
  // A dotless path that is not a public file still costs no R2 GET.
  assert.equal(await serveRootPublicFromR2(env, "/dashboard", manifest), null);
  assert.deepEqual(calls, [aasa, "CNAME"]);
});

// ── Only public/ files are public ───────────────────────────────────────────
// The packager uploads "<route>.html" for every routes-manifest static route
// (Pages Router auto-static pages), next to public/ files in one release
// folder. The edge guard judges "/admin.html" as that path, not page "/admin",
// so serving the key let anyone read a protected page's HTML.

void test("auto-static Pages HTML is not served at its bare key (bug: /admin.html skipped the /admin guard)", async () => {
  const { env, calls } = mockEnv({
    "_nextdeploy/releases/v1/admin.html": "<p>SECRET-ADMIN-STATIC</p>",
    "_nextdeploy/releases/v1/admin/settings.html": "<p>SECRET-SETTINGS</p>",
    "_nextdeploy/releases/v1/robots.txt": "User-agent: *",
  });
  // The manifest Go builds for a Pages app: auto-static pages are only in
  // routes.static (they are not in prerender-manifest, so not ssg / isr).
  const manifest = pub(["robots.txt"], { assetVersion: "v1", routes: { static: ["/", "/admin", "/admin/settings", "/ssr"], ssg: {}, isr: {} } });
  assert.equal(await serveRootPublicFromR2(env, "/admin.html", manifest), null);
  assert.equal(await serveRootPublicFromR2(env, "/admin/settings.html", manifest), null);
  assert.equal(await serveRootPublicFromR2(env, "/%61dmin.html", manifest), null);
  assert.deepEqual(calls, []);
  const robots = must(await serveRootPublicFromR2(env, "/robots.txt", manifest));
  assert.equal(await robots.text(), "User-agent: *");
});

void test("the ISR tag map is not served (bug: /isr-tag-map.json listed every tag and path)", async () => {
  const { env, calls } = mockEnv({ "_nextdeploy/releases/v1/isr-tag-map.json": '{"tags":{"admin-reports":["/admin/reports"]}}' });
  assert.equal(await serveRootPublicFromR2(env, "/isr-tag-map.json", pub([], { assetVersion: "v1" })), null);
  assert.equal(await serveRootPublicFromR2(env, "/isr-tag-map.json", { assetVersion: "v1" }), null);
  assert.deepEqual(calls, []);
});

void test("a key not listed as a public file is never looked up", async () => {
  const { env, calls } = mockEnv({ "secret.txt": "x", "index.rsc": "0:x" });
  assert.equal(await serveRootPublicFromR2(env, "/secret.txt", pub(["robots.txt"])), null);
  assert.equal(await serveRootPublicFromR2(env, "/index.rsc"), null);
  assert.deepEqual(calls, []);
});

void test("a public file sharing its key with a page's output is not served", async () => {
  const { env, calls } = mockEnv({ "admin.html": "<p>which one?</p>", "index.html": "<p/>" });
  const manifest = pub(["admin.html", "index.html"], { routes: { static: ["/", "/admin"] } });
  assert.equal(await serveRootPublicFromR2(env, "/admin.html", manifest), null);
  assert.equal(await serveRootPublicFromR2(env, "/index.html", manifest), null);
  assert.deepEqual(calls, []);
});

// ── HEAD ─────────────────────────────────────────────────────────────────────

void test("HEAD on a public file answers from R2 metadata, with no body (bug: 404)", async () => {
  /** @type {string[]} */
  const calls = [];
  /** @type {AssetEnv} */
  const env = {
    ASSETS: {
      head: (k) => {
        calls.push(`head ${k}`);
        return Promise.resolve(k === "robots.txt" ? { size: 13, httpEtag: '"r"', writeHttpMetadata: (h) => { h.set("content-type", "text/plain"); } } : null);
      },
      get: (k) => {
        calls.push(`get ${k}`);
        return Promise.resolve(null);
      },
    },
  };
  const head = new Request("https://nextdeploy.org/robots.txt", { method: "HEAD" });
  const res = must(await serveRootPublicFromR2(env, "/robots.txt", pub(["robots.txt"]), head));
  assert.equal(res.status, 200);
  assert.equal(res.body, null);
  assert.equal(res.headers.get("content-length"), "13");
  assert.equal(res.headers.get("content-type"), "text/plain");
  assert.equal(res.headers.get("etag"), '"r"');
  assert.deepEqual(calls, ["head robots.txt"]);
  assert.equal(await serveRootPublicFromR2(env, "/gone.txt", pub(["gone.txt"]), head), null);
});

void test("HEAD without head() on the binding releases the GET body unread", async () => {
  let cancelled = false;
  const body = new ReadableStream({
    cancel() {
      cancelled = true;
    },
  });
  /** @type {AssetEnv} */
  const env = { ASSETS: { get: () => Promise.resolve({ body, size: 4 }) } };
  const head = new Request("https://nextdeploy.org/clip.mp4", { method: "HEAD", headers: { range: "bytes=0-1" } });
  const res = must(await serveRootPublicFromR2(env, "/clip.mp4", PUB, head));
  assert.equal(res.body, null);
  assert.equal(res.headers.get("content-length"), "4");
  assert.equal(res.headers.get("content-type"), "video/mp4");
  assert.ok(cancelled);
  const plain = must(await serveRootPublicFromR2({ ASSETS: { get: () => Promise.resolve({ body: "text" }) } }, "/x.txt", PUB, new Request("https://n.org/x.txt", { method: "HEAD" })));
  assert.equal(plain.headers.get("content-length"), null);
});

void test("a Range request for a listed public file missing from R2 is a miss, not a 206", async () => {
  const env = mockRangeEnv("clip.mp4", VIDEO, "video/mp4");
  const res = await serveRootPublicFromR2(env, "/x.txt", PUB, new Request("https://nextdeploy.org/x.txt", { headers: { range: "bytes=0-1" } }));
  assert.equal(res, null);
});

void test("serveISRFromR2 reports no response and not expired when the page is not in R2", async () => {
  const { env, calls } = mockEnv({});
  assert.deepEqual(await serveISRFromR2(env, "/blog.html", { assetVersion: "v1" }, 60), { response: null, expired: false });
  assert.deepEqual(calls, ["_nextdeploy/releases/v1/blog.html"]);
});
