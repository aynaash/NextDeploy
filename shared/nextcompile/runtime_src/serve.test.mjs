// Tests for static R2 asset serving. Run with: node --test serve.test.mjs
import { test } from "node:test";
import assert from "node:assert";

import {
  serveStaticFromR2,
  serveRootPublicFromR2,
  serveSSGFromR2,
} from "./serve.mjs";

// Records the key passed to ASSETS.get so we can assert what R2 was queried for.
function mockEnv(stored = {}) {
  const calls = [];
  return {
    calls,
    env: {
      ASSETS: {
        get: async (key) => {
          calls.push(key);
          return stored[key] ? { body: stored[key], writeHttpMetadata() {} } : null;
        },
      },
    },
  };
}

// The regression: route-group / dynamic-segment chunks are requested URL-encoded
// (".../[...slug]/..." → ".../%5B...slug%5D/..."), but R2 stores the literal key.
// Without decoding, the GET misses → 404 → ChunkLoadError → client-side exception.
test("serveStaticFromR2 decodes %5B...%5D before the R2 lookup", async () => {
  const { env, calls } = mockEnv();
  const encoded = "/_next/static/chunks/app/(docs)/docs/%5B...slug%5D/page-abc.js";
  await serveStaticFromR2(env, encoded);
  assert.strictEqual(
    calls[0],
    "_next/static/chunks/app/(docs)/docs/[...slug]/page-abc.js",
  );
});

test("mutable public assets use the build-specific R2 prefix", async () => {
  const { env, calls } = mockEnv();
  await serveStaticFromR2(env, "/public/logo.svg", { assetVersion: "build-1" });
  assert.strictEqual(calls[0], "_nextdeploy/releases/build-1/logo.svg");
});

test("content-hashed Next assets stay shared across build versions", async () => {
  const { env, calls } = mockEnv();
  await serveStaticFromR2(env, "/_next/static/chunks/app.js", { assetVersion: "build-1" });
  assert.strictEqual(calls[0], "_next/static/chunks/app.js");
});

test("SSG and root public objects use the build-specific R2 prefix", async () => {
  const { env, calls } = mockEnv();
  await serveSSGFromR2(env, "/index.html", { assetVersion: "build-1" });
  await serveRootPublicFromR2(env, "/robots.txt", { assetVersion: "build-1", publicFiles: ["robots.txt"] });
  assert.deepStrictEqual(calls, [
    "_nextdeploy/releases/build-1/index.html",
    "_nextdeploy/releases/build-1/robots.txt",
  ]);
});

test("serveStaticFromR2 serves a decoded key and 200s", async () => {
  const key = "_next/static/chunks/app/[id]/page-x.js";
  const { env } = mockEnv({ [key]: "console.log(1)" });
  const res = await serveStaticFromR2(env, "/_next/static/chunks/app/%5Bid%5D/page-x.js");
  assert.ok(res, "expected a Response for an existing (encoded-request) asset");
  assert.strictEqual(res.status, 200);
});

test("serveRootPublicFromR2 also decodes the key", async () => {
  const { env, calls } = mockEnv();
  await serveRootPublicFromR2(env, "/my%20file.txt");
  assert.strictEqual(calls[0], "my file.txt");
});

test("a malformed percent-escape falls back to the raw key, never throws", async () => {
  const { env, calls } = mockEnv();
  const res = await serveStaticFromR2(env, "/_next/static/chunks/bad%E0%A4%A.js");
  assert.strictEqual(res, null); // miss, but no throw
  assert.strictEqual(calls[0], "_next/static/chunks/bad%E0%A4%A.js");
});


test("serveRootPublicFromR2 looks up the manifest-declared key", async () => {
  const { env, calls } = mockEnv({ "robots.txt": "User-agent:*" });
  const manifest = { publicFiles: ["robots.txt", "favicon.ico"] };
  const res = await serveRootPublicFromR2(env, "/robots.txt", manifest);
  assert.ok(res);
  assert.strictEqual(calls[0], "robots.txt");
});

test("serveRootPublicFromR2 tolerates a malformed percent-escape", async () => {
  const { env } = mockEnv({ "robots.txt": "User-agent:*" });
  const manifest = { publicFiles: ["robots.txt"] };
  // A lone "%E0%A4%A" cannot be decoded; the lookup must miss, not throw.
  const res = await serveRootPublicFromR2(env, "/bad%E0%A4%A.txt", manifest);
  assert.strictEqual(res, null);
});

// Range support: Safari won't play or seek a video unless Range gets a 206.
// This mock behaves like R2: get(key, { range: Headers }) parses the header
// and returns the slice plus a `range` field; size is the full object size.
// Mirrors R2: head() gives size; get() takes an {offset,length}/{suffix}
// object and returns a body slice. Its range echo is deliberately unusable
// (production R2 gave us "NaN-NaN"), so the code must not depend on it.
function mockRangeEnv(key, bytes, contentType = "application/octet-stream") {
  const size = bytes.length;
  const meta = (h) => h.set("content-type", contentType);
  return {
    ASSETS: {
      head: async (k) => (k === key ? { size, writeHttpMetadata: meta } : null),
      get: async (k, opts) => {
        if (k !== key) return null;
        const r = opts?.range;
        if (!r) return { body: bytes, size, writeHttpMetadata: meta };
        if (r instanceof Headers) throw new Error("expected an explicit range object");
        const offset = "suffix" in r ? size - r.suffix : r.offset;
        const length = "suffix" in r ? r.suffix : (r.length ?? size - r.offset);
        if (offset >= size || offset + length > size) throw new Error("unsatisfiable");
        return { body: bytes.slice(offset, offset + length), size, range: {}, writeHttpMetadata: meta };
      },
    },
  };
}
const rangeReq = (r) => new Request("https://nextdeploy.org/clip.mp4", r ? { headers: { range: r } } : {});
const VIDEO = new Uint8Array(1000);

test("a Range request gets 206 with Content-Range", async () => {
  const env = mockRangeEnv("clip.mp4", VIDEO, "video/mp4");
  const res = await serveRootPublicFromR2(env, "/clip.mp4", undefined, rangeReq("bytes=0-1"));
  assert.strictEqual(res.status, 206);
  assert.strictEqual(res.headers.get("content-range"), "bytes 0-1/1000");
  assert.strictEqual(res.headers.get("content-length"), "2");
  assert.strictEqual(res.headers.get("accept-ranges"), "bytes");
});

test("an open-ended and a suffix Range map to the right bytes", async () => {
  const env = mockRangeEnv("clip.mp4", VIDEO, "video/mp4");
  const open = await serveRootPublicFromR2(env, "/clip.mp4", undefined, rangeReq("bytes=900-"));
  assert.strictEqual(open.headers.get("content-range"), "bytes 900-999/1000");
  const suffix = await serveRootPublicFromR2(env, "/clip.mp4", undefined, rangeReq("bytes=-100"));
  assert.strictEqual(suffix.status, 206);
  assert.strictEqual(suffix.headers.get("content-range"), "bytes 900-999/1000");
});

test("no Range gets 200 and still advertises Accept-Ranges", async () => {
  const env = mockRangeEnv("clip.mp4", VIDEO, "video/mp4");
  const res = await serveRootPublicFromR2(env, "/clip.mp4", undefined, rangeReq());
  assert.strictEqual(res.status, 200);
  assert.strictEqual(res.headers.get("accept-ranges"), "bytes");
  assert.strictEqual(res.headers.get("content-range"), null);
});

test("an unsatisfiable Range falls back to the full 200 body", async () => {
  const env = mockRangeEnv("clip.mp4", VIDEO, "video/mp4");
  const res = await serveRootPublicFromR2(env, "/clip.mp4", undefined, rangeReq("bytes=5000-"));
  assert.strictEqual(res.status, 200);
});

test("an old octet-stream video is served as video/mp4", async () => {
  const env = mockRangeEnv("clip.mp4", VIDEO); // stored before the packager knew .mp4
  const res = await serveRootPublicFromR2(env, "/clip.mp4", undefined, rangeReq());
  assert.strictEqual(res.headers.get("content-type"), "video/mp4");
});

test("a non-media octet-stream file keeps its type", async () => {
  const env = mockRangeEnv("data.bin", VIDEO);
  const res = await serveRootPublicFromR2(env, "/data.bin", undefined, new Request("https://nextdeploy.org/data.bin"));
  assert.strictEqual(res.headers.get("content-type"), "application/octet-stream");
});

test("serveStaticFromR2 honors Range for /public/ paths too", async () => {
  const env = mockRangeEnv("clip.mp4", VIDEO, "video/mp4");
  const res = await serveStaticFromR2(env, "/public/clip.mp4", undefined, rangeReq("bytes=10-19"));
  assert.strictEqual(res.status, 206);
  assert.strictEqual(res.headers.get("content-range"), "bytes 10-19/1000");
});

test("parseRange covers the forms browsers send", async () => {
  const { parseRange } = await import("./serve.mjs");
  assert.deepStrictEqual(parseRange("bytes=0-1", 1000), { start: 0, end: 1 });
  assert.deepStrictEqual(parseRange("bytes=0-", 1000), { start: 0, end: 999 });
  assert.deepStrictEqual(parseRange("bytes=990-5000", 1000), { start: 990, end: 999 });
  assert.deepStrictEqual(parseRange("bytes=-100", 1000), { start: 900, end: 999 });
  assert.deepStrictEqual(parseRange("bytes=-5000", 1000), { start: 0, end: 999 });
  assert.strictEqual(parseRange("bytes=1000-", 1000), null);
  assert.strictEqual(parseRange("bytes=5-2", 1000), null);
  assert.strictEqual(parseRange("bytes=0-1,5-6", 1000), null);
  assert.strictEqual(parseRange("items=0-1", 1000), null);
});

test("a range past the end is clamped, and the body length matches", async () => {
  const env = mockRangeEnv("clip.mp4", VIDEO, "video/mp4");
  const res = await serveRootPublicFromR2(env, "/clip.mp4", undefined, rangeReq("bytes=990-5000"));
  assert.strictEqual(res.status, 206);
  assert.strictEqual(res.headers.get("content-range"), "bytes 990-999/1000");
  assert.strictEqual((await res.arrayBuffer()).byteLength, 10);
});
