// @ts-check
// Tests for the /_next/image handler. Run with: node --test image.test.mjs
// The network, R2, the Images binding and the Cache API are all fakes.
import { test, afterEach, mock } from "node:test";
import assert from "node:assert/strict";

import {
  handleImageRequest,
  isBlockedHost,
  negotiateFormat,
  remotePatternMatches,
  sniffImageType,
} from "./image.mjs";

/** @typedef {import("./image.mjs").ImageManifest} ImageManifest */
/** @typedef {import("./image.mjs").ImageEnv} ImageEnv */

/** @type {ImageManifest} */
const manifest = {
  images: {
    remotePatterns: [{ protocol: "https", hostname: "cdn.example.com" }],
    domains: [],
    formats: ["image/avif", "image/webp"],
  },
};

const PNG = new Uint8Array([0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a, 0, 0, 0, 13, 1, 2, 3, 4, 5, 6]);

/**
 * @param {string} rawUrlParam
 * @param {{ origin?: string, query?: string, headers?: Record<string, string> }} [opts]
 * @returns {Request}
 */
function imgReq(rawUrlParam, opts = {}) {
  const origin = opts.origin ?? "https://app.example.com";
  return new Request(`${origin}/_next/image?url=${rawUrlParam}${opts.query ?? ""}`, { headers: opts.headers ?? {} });
}

/**
 * @param {BodyInit | null} [body]
 * @param {Record<string, string>} [headers]
 * @param {number} [status]
 * @returns {Response}
 */
function img(body = PNG, headers = { "content-type": "image/png" }, status = 200) {
  return new Response(body, { status, headers });
}

/** @type {{ url: string, init: RequestInit | undefined }[]} */
let fetchCalls = [];

/**
 * Replace fetch with a router over URL strings.
 * @param {(url: string) => Response} route
 */
function stubFetch(route) {
  fetchCalls = [];
  mock.method(globalThis, "fetch", (/** @type {RequestInfo | URL} */ input, /** @type {RequestInit | undefined} */ init) => {
    const url = typeof input === "string" ? input : input instanceof URL ? input.href : input.url;
    fetchCalls.push({ url, init });
    return Promise.resolve(route(url));
  });
}

/**
 * Install a global for one test.
 * @param {string} name
 * @param {unknown} value
 */
function setGlobal(name, value) {
  Object.defineProperty(globalThis, name, { value, configurable: true, writable: true });
}

afterEach(() => {
  mock.restoreAll();
  Reflect.deleteProperty(globalThis, "caches");
  Reflect.deleteProperty(globalThis, "__nextdeployWasmImageTransform");
});

// ── URL validation ───────────────────────────────────────────────────────────

void test("missing, unparsable and non-http urls are rejected with 400", async () => {
  stubFetch(() => img());
  assert.equal((await handleImageRequest(new Request("https://app.example.com/_next/image"), {}, manifest)).status, 400);
  assert.equal((await handleImageRequest(imgReq("http://[::1"), {}, manifest)).status, 400);
  assert.equal((await handleImageRequest(imgReq("data:text/html,x"), {}, manifest)).status, 400);
  assert.equal((await handleImageRequest(imgReq("file:///etc/passwd"), {}, manifest)).status, 400);
  assert.equal(fetchCalls.length, 0);
});

void test("protocol-relative //evil.com is blocked (403)", async () => {
  stubFetch(() => img());
  const res = await handleImageRequest(imgReq("//evil.com/x"), {}, manifest);
  assert.equal(res.status, 403);
  assert.equal(fetchCalls.length, 0);
});

void test("leading-whitespace %20https://evil.com is blocked (403)", async () => {
  stubFetch(() => img());
  const res = await handleImageRequest(imgReq("%20https://evil.com/x"), {}, manifest);
  assert.equal(res.status, 403);
});

void test("same-origin relative path passes and passthrough-fetches", async () => {
  stubFetch(() => img());
  const res = await handleImageRequest(imgReq("/local/logo.png"), {}, manifest);
  assert.equal(res.status, 200);
  assert.equal(res.headers.get("x-nextcompile-image"), "passthrough");
  assert.equal(fetchCalls[0]?.url, "https://app.example.com/local/logo.png");
});

void test("same-origin images work when the app itself runs on localhost (nextdeploy dev)", async () => {
  stubFetch(() => img());
  const res = await handleImageRequest(imgReq("/logo.png", { origin: "http://localhost:8787" }), {}, manifest);
  assert.equal(res.status, 200);
  // …but another local port is still a different, blocked origin.
  const other = await handleImageRequest(imgReq("http://localhost:9000/x.png", { origin: "http://localhost:8787" }), {}, manifest);
  assert.equal(other.status, 403);
});

void test("allowlisted remote host passes", async () => {
  stubFetch(() => img());
  const res = await handleImageRequest(imgReq("https://cdn.example.com/a.png"), {}, manifest);
  assert.equal(res.status, 200);
  assert.equal(fetchCalls[0]?.init?.redirect, "manual");
});

void test("the allowlist is exact on protocol and port", async () => {
  stubFetch(() => img());
  assert.equal((await handleImageRequest(imgReq("http://cdn.example.com/a.png"), {}, manifest)).status, 403);
  /** @type {ImageManifest} */
  const httpOnly = { images: { remotePatterns: [{ protocol: "http", hostname: "cdn.example.com", port: "" }] } };
  assert.equal((await handleImageRequest(imgReq("https://cdn.example.com/a.png"), {}, httpOnly)).status, 403);
  assert.equal((await handleImageRequest(imgReq("http://cdn.example.com:8080/a.png"), {}, httpOnly)).status, 403);
  assert.equal((await handleImageRequest(imgReq("http://cdn.example.com/a.png"), {}, httpOnly)).status, 200);
});

void test("legacy images.domains is an exact hostname match", async () => {
  stubFetch(() => img());
  /** @type {ImageManifest} */
  const legacy = { images: { domains: ["img.example.com"] } };
  assert.equal((await handleImageRequest(imgReq("https://img.example.com/a.png"), {}, legacy)).status, 200);
  assert.equal((await handleImageRequest(imgReq("https://x.img.example.com/a.png"), {}, legacy)).status, 403);
  assert.equal((await handleImageRequest(imgReq("https://cdn.example.com/a.png"), {}, {})).status, 403);
});

void test("isBlockedHost refuses every non-unicast address form the URL parser can produce", () => {
  const blocked = [
    "localhost", "LOCALHOST", "localhost.", "app.localhost",
    "127.0.0.1", "127.255.255.254", "0.0.0.0", "0.1.2.3", "10.1.2.3", "100.64.0.1", "100.127.255.255",
    "169.254.169.254", "172.16.0.1", "172.31.255.255", "192.0.0.8", "192.0.2.1", "192.168.1.1",
    "198.18.0.1", "198.51.100.7", "203.0.113.9", "224.0.0.1", "240.0.0.1", "255.255.255.255",
    "[::1]", "[::]", "[::ffff:7f00:1]", "[::ffff:a9fe:a9fe]", "[::ffff:a00:1]", "[::7f00:1]",
    "[::ffff:0:7f00:1]", "[64:ff9b::a00:1]", "[64:ff9b:1::1]", "[100::1]", "[2001::1]", "[2001:db8::1]",
    "[2002:7f00:1::]", "[fc00::1]", "[fd12:3456::1]", "[fe80::1]", "[febf::1]", "[fec0::1]", "[ff02::1]",
    "[zz::1]",
  ];
  for (const h of blocked) assert.equal(isBlockedHost(h), true, h);
  const allowed = [
    "cdn.example.com", "10.example.com", "localhost.example.com", "8.8.8.8", "1.1.1.1", "172.15.0.1",
    "172.32.0.1", "100.128.0.1", "192.169.0.1", "223.255.255.255", "[2606:4700:4700::1111]",
    "[::ffff:808:808]", "[2001:4860::8888]",
  ];
  for (const h of allowed) assert.equal(isBlockedHost(h), false, h);
});

void test("decimal, octal, hex and trailing-dot IPv4 and mapped IPv6 are blocked even when allowlisted", async () => {
  stubFetch(() => img());
  for (const u of [
    "http://2130706433/x.png", "http://0177.0.0.1/x.png", "http://0x7f.1/x.png", "http://127.1/x.png",
    "http://127.0.0.1./x.png", "http://%31%32%37.0.0.1/x.png", "http://0/x.png", "http://169.254.169.254/latest",
    "http://[::ffff:127.0.0.1]/x.png", "http://[0:0:0:0:0:0:0:1]/x.png", "http://[::127.0.0.1]/x.png",
    "http://[64:ff9b::10.0.0.1]/x.png", "http://[FE80::1]/x.png", "http://localhost./x.png",
  ]) {
    // Allowlist the exact host, so only the address check stands in the way.
    /** @type {ImageManifest} */
    const allowlisted = { images: { remotePatterns: [{ hostname: new URL(u).hostname }] } };
    const res = await handleImageRequest(imgReq(encodeURIComponent(u)), {}, allowlisted);
    assert.equal(res.status, 403, u);
  }
  assert.equal(fetchCalls.length, 0);
});

// ── Redirects: every hop is checked ──────────────────────────────────────────

void test("a redirect from an allowlisted host to a blocked address is refused, not followed", async () => {
  stubFetch((url) =>
    url.startsWith("https://cdn.example.com/")
      ? new Response(null, { status: 302, headers: { location: "http://169.254.169.254/latest/meta-data" } })
      : img(),
  );
  const res = await handleImageRequest(imgReq("https://cdn.example.com/a.png"), {}, manifest);
  assert.equal(res.status, 403);
  assert.deepEqual(fetchCalls.map((c) => c.url), ["https://cdn.example.com/a.png"]);
});

void test("a redirect to a non-http scheme is refused", async () => {
  stubFetch(() => new Response(null, { status: 301, headers: { location: "file:///etc/passwd" } }));
  const res = await handleImageRequest(imgReq("https://cdn.example.com/a.png"), {}, manifest);
  assert.equal(res.status, 400);
});

void test("an ordinary redirect (relative or to another public host) is followed", async () => {
  stubFetch((url) => {
    if (url === "https://cdn.example.com/a.png") return new Response(null, { status: 307, headers: { location: "/b.png" } });
    if (url === "https://cdn.example.com/b.png") return new Response(null, { status: 308, headers: { location: "https://bucket.s3.example.net/b.png" } });
    return img();
  });
  const res = await handleImageRequest(imgReq("https://cdn.example.com/a.png"), {}, manifest);
  assert.equal(res.status, 200);
  assert.deepEqual(fetchCalls.map((c) => c.url), [
    "https://cdn.example.com/a.png",
    "https://cdn.example.com/b.png",
    "https://bucket.s3.example.net/b.png",
  ]);
});

void test("more than three redirects answer 508", async () => {
  let n = 0;
  stubFetch(() => new Response(null, { status: 302, headers: { location: `/r${String(++n)}.png` } }));
  const res = await handleImageRequest(imgReq("https://cdn.example.com/a.png"), {}, manifest);
  assert.equal(res.status, 508);
  assert.equal(fetchCalls.length, 4);
});

void test("an upstream error keeps its status; a non-error, non-image status becomes 502", async () => {
  stubFetch(() => img("nope", { "content-type": "text/plain" }, 404));
  assert.equal((await handleImageRequest(imgReq("https://cdn.example.com/a.png"), {}, manifest)).status, 404);
  stubFetch(() => new Response(null, { status: 302 })); // redirect without Location
  assert.equal((await handleImageRequest(imgReq("https://cdn.example.com/a.png"), {}, manifest)).status, 502);
  stubFetch(() => new Response(null, { status: 304 }));
  assert.equal((await handleImageRequest(imgReq("https://cdn.example.com/a.png"), {}, manifest)).status, 502);
});

// ── What the upstream may be, and what the response carries ──────────────────

void test("an upstream that is not an image (HTML, SVG) is refused with 400", async () => {
  for (const [body, type] of [["<script>alert(1)</script>", "text/html"], ["<svg onload=alert(1)>", "image/svg+xml"], ["x", "image/png, text/html"]]) {
    stubFetch(() => img(body, { "content-type": type ?? "" }));
    const res = await handleImageRequest(imgReq("https://cdn.example.com/a.png"), {}, manifest);
    assert.equal(res.status, 400, type);
  }
});

void test("a generic content type is decided by the file's magic bytes", async () => {
  stubFetch(() => img(PNG, { "content-type": "application/octet-stream" }));
  const png = await handleImageRequest(imgReq("https://cdn.example.com/a.png"), {}, manifest);
  assert.equal(png.status, 200);
  assert.equal(png.headers.get("content-type"), "image/png");
  assert.deepEqual(new Uint8Array(await png.arrayBuffer()), PNG);

  stubFetch(() => img("<html><script>x</script></html>", {}));
  const html = await handleImageRequest(imgReq("https://cdn.example.com/a.png"), {}, manifest);
  assert.equal(html.status, 400);
});

void test("a passthrough response is sandboxed and carries only image headers", async () => {
  stubFetch(() => img(PNG, {
    "content-type": "image/png",
    "set-cookie": "session=attacker",
    "access-control-allow-origin": "*",
    etag: "\"v1\"",
    "cache-control": "public, max-age=60",
  }));
  const res = await handleImageRequest(imgReq("https://cdn.example.com/a.png"), {}, manifest);
  assert.equal(res.status, 200);
  assert.equal(res.headers.get("set-cookie"), null);
  assert.equal(res.headers.get("access-control-allow-origin"), null);
  assert.equal(res.headers.get("etag"), "\"v1\"");
  assert.equal(res.headers.get("cache-control"), "public, max-age=60");
  assert.equal(res.headers.get("content-security-policy"), "script-src 'none'; frame-src 'none'; sandbox;");
  assert.equal(res.headers.get("x-content-type-options"), "nosniff");
});

void test("passthrough asks cf.image for the negotiated format and width, and varies on Accept", async () => {
  stubFetch(() => img(PNG, { "content-type": "image/avif", "cf-resized": "internal=ok" }));
  const res = await handleImageRequest(
    imgReq("https://cdn.example.com/a.png", { query: "&w=640&q=80", headers: { accept: "image/avif,image/webp,*/*" } }),
    {},
    manifest,
  );
  assert.equal(res.status, 200);
  assert.equal(res.headers.get("x-nextcompile-image"), "cf-image");
  assert.equal(res.headers.get("vary"), "accept");
  assert.deepEqual(fetchCalls[0]?.init?.cf, { cacheTtl: 86400, image: { quality: 80, width: 640, format: "avif" } });
});

void test("a browser without AVIF support is not sent AVIF", async () => {
  stubFetch(() => img());
  await handleImageRequest(imgReq("https://cdn.example.com/a.png", { query: "&w=64", headers: { accept: "image/webp,*/*" } }), {}, manifest);
  assert.deepEqual(fetchCalls[0]?.init?.cf, { cacheTtl: 86400, image: { quality: 75, width: 64, format: "webp" } });
  await handleImageRequest(imgReq("https://cdn.example.com/a.png", { query: "&w=64", headers: { accept: "image/*" } }), {}, manifest);
  assert.deepEqual(fetchCalls[1]?.init?.cf, { cacheTtl: 86400, image: { quality: 75, width: 64 } });
});

void test("?fm= picks the format explicitly (no Vary), and an unknown one is a 400", async () => {
  stubFetch(() => img());
  const res = await handleImageRequest(imgReq("https://cdn.example.com/a.png", { query: "&fm=jpg" }), {}, manifest);
  assert.equal(res.status, 200);
  assert.equal(res.headers.get("vary"), null);
  assert.deepEqual(fetchCalls[0]?.init?.cf, { cacheTtl: 86400, image: { quality: 75, format: "jpeg" } });
  const bad = await handleImageRequest(imgReq("https://cdn.example.com/a.png", { query: "&fm=svg" }), {}, manifest);
  assert.equal(bad.status, 400);
});

void test("unoptimized images pass through without resizing", async () => {
  stubFetch(() => img());
  /** @type {ImageManifest} */
  const unopt = { images: { ...manifest.images, unoptimized: true } };
  const res = await handleImageRequest(imgReq("https://cdn.example.com/a.png", { query: "&w=640", headers: { accept: "image/avif" } }), {}, unopt);
  assert.equal(res.status, 200);
  assert.deepEqual(fetchCalls[0]?.init?.cf, { cacheTtl: 86400 });
});

void test("same-origin images come from R2 without a fetch", async () => {
  stubFetch(() => img());
  /** @type {ImageEnv} */
  const env = {
    ASSETS: {
      get: (key) => Promise.resolve(key === "logo.png"
        ? { body: PNG, writeHttpMetadata: (/** @type {Headers} */ h) => { h.set("content-type", "image/png"); } }
        : null),
    },
  };
  const res = await handleImageRequest(imgReq("/logo.png"), env, manifest);
  assert.equal(res.status, 200);
  assert.equal(fetchCalls.length, 0);
});

// ── Cloudflare Images binding ────────────────────────────────────────────────

/**
 * @param {{ fail?: boolean }} [opts]
 */
function fakeImages(opts = {}) {
  /** @type {{ transforms: unknown[], outputs: unknown[] }} */
  const seen = { transforms: [], outputs: [] };
  /** @type {import("./image.mjs").ImageTransformer} */
  const transformer = {
    transform(t) { seen.transforms.push(t); return transformer; },
    output(o) {
      seen.outputs.push(o);
      if (opts.fail) return Promise.reject(new Error("ImagesError 9412"));
      return Promise.resolve({ response: () => new Response("out", { headers: { "content-type": o.format } }) });
    },
  };
  return { seen, binding: { input: () => transformer } };
}

void test("the Images binding gets a width transform and a MIME output format with the quality", async () => {
  stubFetch(() => img());
  const { seen, binding } = fakeImages();
  const res = await handleImageRequest(
    imgReq("https://cdn.example.com/a.png", { query: "&w=320&q=60", headers: { accept: "image/avif" } }),
    { IMAGES: binding },
    manifest,
  );
  assert.equal(res.status, 200);
  assert.deepEqual(seen.transforms, [{ width: 320 }]);
  assert.deepEqual(seen.outputs, [{ format: "image/avif", quality: 60 }]);
  assert.equal(res.headers.get("content-security-policy"), "script-src 'none'; frame-src 'none'; sandbox;");
  assert.equal(res.headers.get("vary"), "accept");
});

void test("without a negotiated format the Images binding keeps the source format", async () => {
  stubFetch(() => img());
  const { seen, binding } = fakeImages();
  await handleImageRequest(imgReq("https://cdn.example.com/a.png"), { IMAGES: binding }, manifest);
  assert.deepEqual(seen.transforms, []);
  assert.deepEqual(seen.outputs, [{ format: "image/png", quality: 75 }]);
});

void test("an Images binding failure is a logged 502", async () => {
  const error = mock.method(console, "error", () => undefined);
  stubFetch(() => img());
  const { binding } = fakeImages({ fail: true });
  const res = await handleImageRequest(imgReq("https://cdn.example.com/a.png"), { IMAGES: binding }, manifest);
  assert.equal(res.status, 502);
  assert.equal(error.mock.callCount(), 1);
});

void test("a binding named IMAGES that is not an Images binding is ignored", async () => {
  stubFetch(() => img());
  const res = await handleImageRequest(imgReq("https://cdn.example.com/a.png"), { IMAGES: { get() { return null; } } }, manifest);
  assert.equal(res.headers.get("x-nextcompile-image"), "passthrough");
});

// ── Wasm transform + edge cache ──────────────────────────────────────────────

/**
 * @param {{ failPut?: boolean, failMatch?: boolean }} [opts]
 */
function fakeCaches(opts = {}) {
  /** @type {Map<string, Response>} */
  const store = new Map();
  const cache = {
    match: (/** @type {Request} */ req) => opts.failMatch
      ? Promise.reject(new Error("No Cache was configured"))
      : Promise.resolve(store.get(req.url)?.clone()),
    put: (/** @type {Request} */ req, /** @type {Response} */ res) => {
      if (opts.failPut) return Promise.reject(new TypeError("Cache.put: unsupported response"));
      store.set(req.url, res);
      return Promise.resolve();
    },
  };
  setGlobal("caches", { default: cache });
  return store;
}

/** @returns {{ calls: unknown[] }} */
function installWasm() {
  /** @type {unknown[]} */
  const calls = [];
  setGlobal("__nextdeployWasmImageTransform", (/** @type {Uint8Array} */ input, /** @type {unknown} */ options) => {
    calls.push({ bytes: input.byteLength, options });
    return Promise.resolve({ body: "webp-bytes", contentType: "image/webp" });
  });
  return { calls };
}

void test("the Wasm path transforms once, caches per format, and serves the cached copy", async () => {
  stubFetch(() => img());
  const store = fakeCaches();
  const { calls } = installWasm();
  const req = () => imgReq("https://cdn.example.com/a.png", { query: "&w=100", headers: { accept: "image/webp" } });
  const first = await handleImageRequest(req(), {}, manifest);
  assert.equal(first.status, 200);
  assert.equal(await first.text(), "webp-bytes");
  assert.equal(first.headers.get("content-security-policy"), "script-src 'none'; frame-src 'none'; sandbox;");
  const second = await handleImageRequest(req(), {}, manifest);
  assert.equal(await second.text(), "webp-bytes");
  assert.equal(calls.length, 1);
  assert.deepEqual(calls[0], { bytes: PNG.byteLength, options: { width: 100, quality: 75, format: "webp", sourceContentType: "image/png" } });
  assert.deepEqual([...store.keys()].map((k) => new URL(k).searchParams.get("fm")), ["webp"]);
});

void test("a browser that negotiates a different format does not get another format's cached copy", async () => {
  stubFetch(() => img());
  const store = fakeCaches();
  const { calls } = installWasm();
  await handleImageRequest(imgReq("https://cdn.example.com/a.png", { headers: { accept: "image/avif" } }), {}, manifest);
  await handleImageRequest(imgReq("https://cdn.example.com/a.png", { headers: { accept: "image/png" } }), {}, manifest);
  assert.equal(calls.length, 2);
  assert.equal(store.size, 2);
});

void test("a failing edge-cache put is logged and the image is still served", async () => {
  const warn = mock.method(console, "warn", () => undefined);
  stubFetch(() => img());
  fakeCaches({ failPut: true });
  installWasm();
  const res = await handleImageRequest(imgReq("https://cdn.example.com/a.png"), {}, manifest);
  assert.equal(res.status, 200);
  assert.equal(await res.text(), "webp-bytes");
  assert.equal(warn.mock.callCount(), 1);
});

void test("an edge cache that can't be read is a miss, not a 500", async () => {
  const warn = mock.method(console, "warn", () => undefined);
  stubFetch(() => img());
  fakeCaches({ failMatch: true, failPut: true });
  installWasm();
  const res = await handleImageRequest(imgReq("https://cdn.example.com/a.png"), {}, manifest);
  assert.equal(res.status, 200);
  assert.equal(warn.mock.callCount(), 2);
});

void test("the Wasm path refuses an upstream body over 50 MB", async () => {
  const chunk = new Uint8Array(1_000_000);
  chunk.set(PNG);
  let sent = 0;
  /** @type {UnderlyingSource<Uint8Array>} */
  const source = {
    pull(controller) {
      if (sent++ > 51) controller.close();
      else controller.enqueue(chunk);
    },
  };
  stubFetch(() => img(new ReadableStream(source)));
  const { calls } = installWasm();
  const res = await handleImageRequest(imgReq("https://cdn.example.com/a.png"), {}, manifest);
  assert.equal(res.status, 502);
  assert.equal(calls.length, 0);
});

// ── Pure helpers ─────────────────────────────────────────────────────────────

void test("remotePatternMatches follows Next's picomatch semantics", () => {
  /**
   * @param {import("./image.mjs").RemotePattern} p
   * @param {string} u
   */
  const m = (p, u) => remotePatternMatches(new URL(u), p);
  // Expected values were taken from Next's own compiled picomatch.
  assert.equal(m({ hostname: "*.example.com" }, "https://a.example.com/x"), true);
  assert.equal(m({ hostname: "*.example.com" }, "https://a.b.example.com/x"), true);
  assert.equal(m({ hostname: "*.example.com" }, "https://example.com/x"), false);
  assert.equal(m({ hostname: "**.example.com" }, "https://a.b.example.com/x"), true);
  assert.equal(m({ hostname: "**.example.com" }, "https://example.com/x"), false);
  assert.equal(m({ hostname: "**.example.com" }, "https://evilexample.com/x"), false);
  assert.equal(m({ hostname: "cdn-*.x.com" }, "https://cdn-1.x.com/x"), true);
  assert.equal(m({ hostname: "a.example.com" }, "https://aXexample.com/x"), false);
  assert.equal(m({ hostname: "**" }, "https://anything.test/x"), true);
  assert.equal(m({ hostname: "x?.com" }, "https://xa.com/"), true);
  assert.equal(m({}, "https://a.example.com/x"), false, "a pattern without hostname matches nothing");

  const h = "https://cdn.example.com";
  assert.equal(m({ hostname: "cdn.example.com", pathname: "/img/**" }, `${h}/img/a/b.png`), true);
  assert.equal(m({ hostname: "cdn.example.com", pathname: "/img/**" }, `${h}/img`), true);
  assert.equal(m({ hostname: "cdn.example.com", pathname: "/img/**" }, `${h}/imgx/a`), false);
  assert.equal(m({ hostname: "cdn.example.com", pathname: "/img/*" }, `${h}/img/a.png`), true);
  assert.equal(m({ hostname: "cdn.example.com", pathname: "/img/*" }, `${h}/img/a/b.png`), false);
  assert.equal(m({ hostname: "cdn.example.com", pathname: "/img/*" }, `${h}/img/`), false);
  assert.equal(m({ hostname: "cdn.example.com", pathname: "/img/*" }, `${h}/img/.hidden`), true);
  assert.equal(m({ hostname: "cdn.example.com", pathname: "/a/**/b.png" }, `${h}/a/b.png`), true);
  assert.equal(m({ hostname: "cdn.example.com", pathname: "/a/**/b.png" }, `${h}/a/x/y/b.png`), true);
  assert.equal(m({ hostname: "cdn.example.com", pathname: "/*.png" }, `${h}/.png`), true);
  assert.equal(m({ hostname: "cdn.example.com", pathname: "/a/b**" }, `${h}/a/bcd`), true);
  assert.equal(m({ hostname: "cdn.example.com", pathname: "/a/b**" }, `${h}/a/bcd/e`), false);
  assert.equal(m({ hostname: "cdn.example.com", pathname: "/a.png" }, `${h}/a.png`), true);
  assert.equal(m({ hostname: "cdn.example.com", pathname: "/a.png" }, `${h}/aXpng`), false);
  assert.equal(m({ hostname: "cdn.example.com", search: "?v=1" }, `${h}/a.png?v=1`), true);
  assert.equal(m({ hostname: "cdn.example.com", search: "?v=1" }, `${h}/a.png?v=2`), false);
  assert.equal(m({ hostname: "cdn.example.com", protocol: "https:" }, `${h}/a.png`), true);
});

void test("negotiateFormat picks the best accepted config format", () => {
  const both = ["image/avif", "image/webp"];
  assert.equal(negotiateFormat(both, "image/avif,image/webp,image/apng,*/*;q=0.8"), "avif");
  assert.equal(negotiateFormat(both, "image/webp,*/*"), "webp");
  assert.equal(negotiateFormat(both, "image/avif;q=0,image/webp"), "webp");
  assert.equal(negotiateFormat(both, "image/avif;q=0.5,image/webp;q=0.9"), "webp");
  assert.equal(negotiateFormat(both, "image/*,*/*"), "");
  assert.equal(negotiateFormat(both, null), "");
  assert.equal(negotiateFormat(undefined, "image/avif"), "");
  assert.equal(negotiateFormat(["image/gif"], "image/gif"), "");
});

void test("sniffImageType recognises the common image signatures", () => {
  const bytes = (/** @type {string} */ s) => Uint8Array.from(s, (c) => c.charCodeAt(0));
  assert.equal(sniffImageType(PNG), "image/png");
  assert.equal(sniffImageType(new Uint8Array([0xff, 0xd8, 0xff, 0xe0])), "image/jpeg");
  assert.equal(sniffImageType(bytes("GIF89a....")), "image/gif");
  assert.equal(sniffImageType(bytes("RIFF....WEBPVP8 ")), "image/webp");
  assert.equal(sniffImageType(bytes("....ftypavif")), "image/avif");
  assert.equal(sniffImageType(bytes("<html>")), "");
  assert.equal(sniffImageType(new Uint8Array(0)), "");
});
