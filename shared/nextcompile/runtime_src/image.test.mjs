// @ts-check
// Tests for the /_next/image handler. Run with: node --test image.test.mjs
// The network, R2, the Images binding and the Cache API are all fakes.
import { test, afterEach, mock } from "node:test";
import assert from "node:assert/strict";

import {
  handleImageRequest,
  contentDisposition,
  isBlockedHost,
  maxAgeOf,
  negotiateFormat,
  remotePatternMatches,
  resolveImageSource,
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
    deviceSizes: [640, 750],
    imageSizes: [64, 100, 320],
    qualities: [60, 75, 80],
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

void test("protocol-relative //evil.com is refused (400, Next's rule)", async () => {
  stubFetch(() => img());
  const res = await handleImageRequest(imgReq("//evil.com/x"), {}, manifest);
  assert.equal(res.status, 400);
  assert.equal(fetchCalls.length, 0);
});

void test("leading-whitespace %20https://evil.com is a remote host outside remotePatterns (400)", async () => {
  stubFetch(() => img());
  const res = await handleImageRequest(imgReq("%20https://evil.com/x"), {}, manifest);
  assert.equal(res.status, 400);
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
  // …but another local port is a different origin, refused unless allowlisted.
  const other = await handleImageRequest(imgReq("http://localhost:9000/x.png", { origin: "http://localhost:8787" }), {}, manifest);
  assert.equal(other.status, 400);
});

void test("a url that is neither absolute nor a single-slash path is refused, never served locally", async () => {
  stubFetch(() => img());
  /** @type {string[]} */
  const r2Reads = [];
  /** @type {ImageEnv} */
  const env = {
    ASSETS: {
      get: (key) => {
        r2Reads.push(key);
        return Promise.resolve({ body: PNG, writeHttpMetadata: (/** @type {Headers} */ h) => { h.set("content-type", "image/png"); } });
      },
    },
  };
  // Next's validateParams: only "/path" (local) or an absolute http(s) URL.
  for (const src of ["../private/report.png", "private/report.png", "%5Cprivate%5Creport.png", "/%5Cevil.com/x.png"]) {
    const res = await handleImageRequest(imgReq(src, { query: "&w=640&q=75" }), env, manifest);
    assert.equal(res.status, 400, src);
  }
  // A same-host absolute URL is a remote image in Next: it needs a
  // remotePatterns entry, it is not a local file.
  const abs = await handleImageRequest(imgReq("https://app.example.com/private/report.png", { query: "&w=640&q=75" }), env, manifest);
  assert.equal(abs.status, 400);
  assert.deepEqual(r2Reads, []);
  assert.equal(fetchCalls.length, 0);
});

void test("a protocol-relative url is a 400, as in Next", async () => {
  stubFetch(() => img());
  const res = await handleImageRequest(imgReq("//app.example.com/x.png"), {}, manifest);
  assert.equal(res.status, 400);
  assert.equal(fetchCalls.length, 0);
});

void test("a recursive url (the optimizer itself) is refused", async () => {
  stubFetch(() => img());
  for (const src of ["/_next/image?url=/a.png&w=640&q=75", "/%5Fnext/image?url=/a.png", "/_next/image/x", "/_next/image"]) {
    const res = await handleImageRequest(imgReq(encodeURIComponent(src), { query: "&w=640&q=75" }), {}, manifest);
    assert.equal(res.status, 400, src);
  }
  assert.equal(fetchCalls.length, 0);
});

void test("images.localPatterns limits local images; static imports stay allowed", async () => {
  stubFetch(() => img());
  /** @type {ImageManifest} */
  const restricted = { images: { ...manifest.images, localPatterns: [{ pathname: "/assets/**", search: "" }] } };
  /**
   * @param {string} src
   * @returns {Promise<number>}
   */
  const status = async (src) => (await handleImageRequest(imgReq(encodeURIComponent(src), { query: "&w=640&q=75" }), {}, restricted)).status;
  assert.equal(await status("/assets/a.png"), 200);
  assert.equal(await status("/assets/deep/b.png"), 200);
  assert.equal(await status("/other/a.png"), 400);
  assert.equal(await status("/assets/a.png?v=1"), 400);
  assert.equal(await status("/_next/static/media/logo.abc123.png"), 200);
  /** @type {ImageManifest} */
  const anySearch = { images: { ...manifest.images, localPatterns: [{ pathname: "/assets/**" }] } };
  const withQuery = await handleImageRequest(imgReq(encodeURIComponent("/assets/a.png?v=2"), { query: "&w=640&q=75" }), {}, anySearch);
  assert.equal(withQuery.status, 200);
});

void test("a local url with a query string needs localPatterns on Next 16, not before", async () => {
  stubFetch(() => img());
  /**
   * @param {string | undefined} nextVersion
   * @param {string} src
   * @returns {Promise<number>}
   */
  const status = async (nextVersion, src) => {
    /** @type {ImageManifest} */
    const m = { images: { ...manifest.images } };
    if (nextVersion !== undefined) m.nextVersion = nextVersion;
    return (await handleImageRequest(imgReq(encodeURIComponent(src), { query: "&w=640&q=75" }), {}, m)).status;
  };
  assert.equal(await status("16.0.10", "/a.png"), 200);
  assert.equal(await status("16.0.10", "/a.png?v=1"), 400);
  // Unknown version: Next 15's looser rule, not a 400 for a valid image.
  assert.equal(await status(undefined, "/a.png?v=1"), 200);
  assert.equal(await status("15.4.0", "/a.png?v=1"), 200);
  // A package.json range reads as its lowest concrete version.
  assert.equal(await status("^15.3.0", "/a.png?v=1"), 200);
  assert.equal(await status("^16.0.10", "/a.png?v=1"), 400);
  assert.equal(await status("14.2.35", "/a.png?v=1"), 200);
});

void test("a remote host outside remotePatterns is Next's 400 \"url\" parameter is not allowed, before any fetch", async () => {
  stubFetch(() => img());
  const res = await handleImageRequest(imgReq("https://evil.example.org/a.png", { query: "&w=640&q=75" }), {}, manifest);
  assert.equal(res.status, 400);
  assert.equal(await res.text(), '"url" parameter is not allowed');
  // Next checks the allowlist before the address: a private host nobody
  // allowlisted gets the same 400 as an allowlisted private one.
  const priv = await handleImageRequest(imgReq("http://10.0.0.1/a.png", { query: "&w=640&q=75" }), {}, manifest);
  assert.equal(priv.status, 400);
  assert.equal(fetchCalls.length, 0);
});

void test("allowlisted remote host passes", async () => {
  stubFetch(() => img());
  const res = await handleImageRequest(imgReq("https://cdn.example.com/a.png"), {}, manifest);
  assert.equal(res.status, 200);
  assert.equal(fetchCalls[0]?.init?.redirect, "manual");
});

void test("the allowlist is exact on protocol and port", async () => {
  stubFetch(() => img());
  assert.equal((await handleImageRequest(imgReq("http://cdn.example.com/a.png"), {}, manifest)).status, 400);
  /** @type {ImageManifest} */
  const httpOnly = { images: { remotePatterns: [{ protocol: "http", hostname: "cdn.example.com", port: "" }] } };
  assert.equal((await handleImageRequest(imgReq("https://cdn.example.com/a.png"), {}, httpOnly)).status, 400);
  assert.equal((await handleImageRequest(imgReq("http://cdn.example.com:8080/a.png"), {}, httpOnly)).status, 400);
  assert.equal((await handleImageRequest(imgReq("http://cdn.example.com/a.png"), {}, httpOnly)).status, 200);
});

void test("legacy images.domains is an exact hostname match", async () => {
  stubFetch(() => img());
  /** @type {ImageManifest} */
  const legacy = { images: { domains: ["img.example.com"] } };
  assert.equal((await handleImageRequest(imgReq("https://img.example.com/a.png"), {}, legacy)).status, 200);
  assert.equal((await handleImageRequest(imgReq("https://x.img.example.com/a.png"), {}, legacy)).status, 400);
  assert.equal((await handleImageRequest(imgReq("https://cdn.example.com/a.png"), {}, {})).status, 400);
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
    // Next 16 answers a private address 400 with the same text as a host
    // nobody allowlisted (fetchExternalImage), not 403.
    assert.equal(res.status, 400, u);
    assert.equal(await res.text(), '"url" parameter is not allowed', u);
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
  // Next re-checks the address on every hop and answers 400.
  assert.equal(res.status, 400);
  assert.equal(await res.text(), '"url" parameter is not allowed');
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
  // Next's max-age: the upstream's, raised to images.minimumCacheTTL.
  assert.equal(res.headers.get("cache-control"), "public, max-age=86400, must-revalidate");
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
  const res = await handleImageRequest(imgReq("/logo.png"), env, { ...manifest, publicFiles: ["logo.png"] });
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
  assert.equal(sniffImageType(bytes("....ftypheic")), "image/heic");
  assert.equal(sniffImageType(new Uint8Array([0x00, 0x00, 0x01, 0x00, 0x01])), "image/x-icon");
  assert.equal(sniffImageType(bytes("BM......")), "image/bmp");
  assert.equal(sniffImageType(bytes("<html>")), "");
  assert.equal(sniffImageType(new Uint8Array(0)), "");
});

void test("resolveImageSource refuses an over-long url and a local path with a bad escape", () => {
  const app = new URL("https://app.test/_next/image");
  assert.deepEqual(resolveImageSource("/" + "a".repeat(4000), app), { error: '"url" parameter is too long' });
  assert.deepEqual(resolveImageSource("/%E0.png", app), { error: '"url" parameter is invalid' });
});

// --- width / quality allowlist and upstream size cap ---------------------------

void test("w and q must be in next.config's allowlists, like Next (400 otherwise)", async () => {
  stubFetch(() => img());
  /**
   * @param {string} query
   * @returns {Promise<number>}
   */
  const status = async (query) => (await handleImageRequest(imgReq("https://cdn.example.com/a.png", { query }), {}, manifest)).status;

  assert.equal(await status("&w=640&q=80"), 200);
  assert.equal(await status("&w=100&q=60"), 200);
  assert.equal(await status("&w=641&q=75"), 400);
  assert.equal(await status("&w=640&q=81"), 400);
  for (const q of ["&w=640&q=abc", "&w=640&q=0", "&w=640&q=101", "&w=640&q=7.5", "&w=0&q=75", "&w=-640&q=75", "&w=6e2&q=75", "&w=&q=75"]) {
    assert.equal(await status(q), 400, q);
  }
  // A repeated parameter is refused, as Next refuses an array.
  assert.equal(await status("&w=640&w=750&q=75"), 400);
  assert.equal(await status("&w=640&q=75&q=80"), 400);
  // Only the two allowed requests reached the network.
  assert.equal(fetchCalls.length, 2);
});

void test("without sizes or qualities in the manifest, Next 16's defaults apply on Next 16", async () => {
  stubFetch(() => img());
  /** @type {ImageManifest} */
  const bare = { nextVersion: "16.4.6", images: { remotePatterns: [{ protocol: "https", hostname: "cdn.example.com" }] } };
  /**
   * @param {string} query
   * @returns {Promise<number>}
   */
  const status = async (query) => (await handleImageRequest(imgReq("https://cdn.example.com/a.png", { query }), {}, bare)).status;
  for (const w of [640, 750, 828, 1080, 1200, 1920, 2048, 3840, 32, 48, 64, 96, 128, 256, 384]) {
    assert.equal(await status(`&w=${String(w)}&q=75`), 200, String(w));
  }
  assert.equal(await status("&w=16&q=75"), 400);
  assert.equal(await status("&w=100&q=75"), 400);
  assert.equal(await status("&w=640&q=80"), 400);
  // No images block at all: still the default sizes (4000 is in neither list).
  const none = await handleImageRequest(imgReq("/a.png", { query: "&w=4000&q=75" }), {}, {});
  assert.equal(none.status, 400);
});

void test("before Next 16 the default sizes include 16 and any quality 1-100 is allowed", async () => {
  stubFetch(() => img());
  /**
   * @param {string | undefined} nextVersion
   * @param {string} query
   * @returns {Promise<number>}
   */
  const status = async (nextVersion, query) => {
    /** @type {ImageManifest} */
    const m = { images: { remotePatterns: [{ protocol: "https", hostname: "cdn.example.com" }] } };
    if (nextVersion !== undefined) m.nextVersion = nextVersion;
    return (await handleImageRequest(imgReq("https://cdn.example.com/a.png", { query }), {}, m)).status;
  };
  assert.equal(await status("15.4.0", "&w=16&q=90"), 200);
  assert.equal(await status("15.4.0", "&w=640&q=1"), 200);
  assert.equal(await status("15.4.0", "&w=640&q=101"), 400);
  assert.equal(await status("15.4.0", "&w=100&q=75"), 400);
  assert.equal(await status("16.0.10", "&w=16&q=75"), 400);
  assert.equal(await status("16.0.10", "&w=640&q=90"), 400);
  assert.equal(await status("v16.4.6", "&w=640&q=90"), 400);
  // Unknown version: the looser Next 15 defaults. A 400 for an image the
  // app's real Next would serve is worse than allowing Next 15's wider set.
  assert.equal(await status(undefined, "&w=640&q=90"), 200);
  assert.equal(await status("latest", "&w=16&q=90"), 200);
  // package.json ranges, as manifest.nextVersion carries them when no
  // installed copy was found: the lowest concrete version decides.
  assert.equal(await status("^15.3.0", "&w=640&q=90"), 200);
  assert.equal(await status("^15.3.0", "&w=16&q=75"), 200);
  assert.equal(await status("~15.5.0", "&w=640&q=90"), 200);
  assert.equal(await status(">=15.2.0 <17", "&w=640&q=90"), 200);
  assert.equal(await status("^16.0.10", "&w=640&q=90"), 400);
  assert.equal(await status("~16.1.0", "&w=16&q=75"), 400);
  assert.equal(await status("<16", "&w=640&q=90"), 200);
  // An explicit qualities list still wins on old Next.
  /** @type {ImageManifest} */
  const explicit = { nextVersion: "15.4.0", images: { remotePatterns: [{ protocol: "https", hostname: "cdn.example.com" }], qualities: [50] } };
  assert.equal((await handleImageRequest(imgReq("https://cdn.example.com/a.png", { query: "&w=640&q=90" }), {}, explicit)).status, 400);
});

void test("unknown query parameters do not mint new transforms or cache entries", async () => {
  stubFetch(() => img());
  const store = fakeCaches();
  const { calls } = installWasm();
  for (const extra of ["&r=1", "&r=2", "&x=a&y=b", ""]) {
    const res = await handleImageRequest(imgReq("https://cdn.example.com/a.png", { query: `&w=640&q=75${extra}`, headers: { accept: "image/webp" } }), {}, manifest);
    assert.equal(res.status, 200, extra);
  }
  assert.equal(calls.length, 1);
  assert.equal(store.size, 1);
});

/**
 * A response whose body streams `chunks` copies of a 1 MB buffer.
 * @param {number} chunks
 * @param {Record<string, string>} [headers]
 * @returns {Response}
 */
function bigImage(chunks, headers = { "content-type": "image/png" }) {
  const mb = new Uint8Array(1_000_000);
  let sent = 0;
  return new Response(
    new ReadableStream({
      pull(controller) {
        if (sent++ < chunks) controller.enqueue(mb);
        else controller.close();
      },
    }),
    { headers },
  );
}

void test("passthrough refuses an upstream image over 50 MB by Content-Length", async () => {
  stubFetch(() => img(PNG, { "content-type": "image/png", "content-length": "50000001" }));
  const res = await handleImageRequest(imgReq("https://cdn.example.com/a.png", { query: "&w=640&q=75" }), {}, manifest);
  assert.equal(res.status, 502);
});

void test("passthrough stops streaming an upstream image once it passes 50 MB", async () => {
  stubFetch(() => bigImage(51));
  const res = await handleImageRequest(imgReq("https://cdn.example.com/a.png", { query: "&w=640&q=75" }), {}, manifest);
  assert.equal(res.status, 200);
  await assert.rejects(res.arrayBuffer());
});

void test("passthrough streams an upstream image at the 50 MB limit whole", async () => {
  stubFetch(() => bigImage(50));
  const res = await handleImageRequest(imgReq("https://cdn.example.com/a.png", { query: "&w=640&q=75" }), {}, manifest);
  assert.equal((await res.arrayBuffer()).byteLength, 50_000_000);
});

void test("the Images binding never reads past 50 MB of upstream image", async () => {
  stubFetch(() => bigImage(51));
  /** @type {number[]} */
  const read = [];
  const binding = {
    input: (/** @type {ReadableStream<Uint8Array>} */ stream) => {
      const consumed = (async () => {
        let total = 0;
        try {
          for await (const c of stream) total += c.byteLength;
        } finally {
          read.push(total);
        }
      })();
      /** @type {import("./image.mjs").ImageTransformer} */
      const t = {
        transform: () => t,
        output: async () => {
          await consumed;
          return { response: () => new Response("x") };
        },
      };
      return t;
    },
  };
  const res = await handleImageRequest(imgReq("https://cdn.example.com/a.png", { query: "&w=640&q=75" }), { IMAGES: binding }, manifest);
  assert.equal(res.status, 502);
  assert.ok((read[0] ?? Infinity) <= 50_000_000);
});

void test("the Images binding refuses an upstream image over 50 MB by Content-Length", async () => {
  stubFetch(() => img(PNG, { "content-type": "image/png", "content-length": "60000000" }));
  const { binding } = fakeImages();
  const res = await handleImageRequest(imgReq("https://cdn.example.com/a.png", { query: "&w=640&q=75" }), { IMAGES: binding }, manifest);
  assert.equal(res.status, 502);
});

// "/public/<x>" is not a public-file path in Next, so the optimizer must not
// read the R2 object of "/<x>" for it: the guard judged "/public/admin/x.png",
// not the protected "/admin/x.png".
void test("a same-origin /public/ url is not mapped onto the public bundle (bug: guard bypass)", async () => {
  stubFetch(() => new Response("not found", { status: 404 }));
  /** @type {string[]} */
  const keys = [];
  /** @type {ImageEnv} */
  const env = {
    ASSETS: {
      get: (key) => {
        keys.push(key);
        return Promise.resolve(key === "admin/report.png"
          ? { body: PNG, writeHttpMetadata: (/** @type {Headers} */ h) => { h.set("content-type", "image/png"); } }
          : null);
      },
    },
  };
  const res = await handleImageRequest(imgReq("/public/admin/report.png", { query: "&w=640&q=75" }), env, manifest);
  assert.notEqual(res.status, 200);
  assert.ok(!keys.includes("admin/report.png"), keys.join(","));
});

// ── next.config images limits the manifest now carries ───────────────────────

/**
 * The shared manifest with extra images fields.
 * @param {Partial<import("./image.mjs").ImagesConfig>} extra
 * @returns {ImageManifest}
 */
function withImages(extra) {
  return { ...manifest, images: { ...manifest.images, ...extra } };
}

void test("a remote pattern with port \"\" allows only the default port", async () => {
  stubFetch(() => img());
  const pinned = withImages({ remotePatterns: [{ protocol: "https", hostname: "cdn.example.com", port: "" }] });
  assert.equal((await handleImageRequest(imgReq("https://cdn.example.com:8443/a.png"), {}, pinned)).status, 400);
  assert.equal((await handleImageRequest(imgReq("https://cdn.example.com/a.png"), {}, pinned)).status, 200);
});

void test("images.maximumRedirects is the redirect limit (0 follows none)", async () => {
  stubFetch(() => new Response(null, { status: 302, headers: { location: "/b.png" } }));
  const res = await handleImageRequest(imgReq("https://cdn.example.com/a.png"), {}, withImages({ maximumRedirects: 0 }));
  assert.equal(res.status, 508);
  assert.equal(fetchCalls.length, 1);
});

void test("images.maximumResponseBody caps the upstream image", async () => {
  stubFetch(() => img(new Uint8Array(64), { "content-type": "image/png", "content-length": "64" }));
  const res = await handleImageRequest(imgReq("https://cdn.example.com/a.png"), {}, withImages({ maximumResponseBody: 32 }));
  assert.equal(res.status, 502);
});

void test("images.contentSecurityPolicy and contentDispositionType are the response's headers", async () => {
  stubFetch(() => img());
  const custom = await handleImageRequest(
    imgReq("https://cdn.example.com/a.png"),
    {},
    withImages({ contentSecurityPolicy: "default-src 'none'", contentDispositionType: "inline" }),
  );
  assert.equal(custom.headers.get("content-security-policy"), "default-src 'none'");
  assert.equal(custom.headers.get("content-disposition"), 'inline; filename="a.png"');
  // Next's default disposition is attachment: an image opened on its own
  // downloads instead of rendering in the app's origin.
  const plain = await handleImageRequest(imgReq("https://cdn.example.com/a.png"), {}, manifest);
  assert.equal(plain.headers.get("content-disposition"), 'attachment; filename="a.png"');
});

// Next's image optimizer (setResponseHeaders) answers every image with
// Cache-Control "public, max-age=<max(minimumCacheTTL, upstream max-age)>,
// must-revalidate", or a year and immutable for a static import, and names
// the file in Content-Disposition: the source's base name (up to its first
// dot) with the output format's extension. The passthrough copied the
// source's Cache-Control (public/ files are max-age=0, so every view
// revalidated) and sent a bare "attachment".

/**
 * An R2 bucket holding one public file, served the way the packager stores it.
 * @param {string} contentType
 * @returns {ImageEnv}
 */
function publicFileEnv(contentType = "image/png") {
  return {
    ASSETS: {
      get: () => Promise.resolve({ body: PNG, writeHttpMetadata: (/** @type {Headers} */ h) => { h.set("content-type", contentType); } }),
    },
  };
}

void test("image Cache-Control is Next's: minimumCacheTTL floors the source's max-age (bug: copied public, max-age=0)", async () => {
  /** @type {ImageManifest} */
  const site = { ...withImages({ minimumCacheTTL: 14400 }), assetVersion: "v1", publicFiles: ["logo.png"] };
  const local = await handleImageRequest(imgReq("/logo.png", { query: "&w=64&q=75" }), publicFileEnv(), site);
  assert.equal(local.status, 200);
  assert.equal(local.headers.get("cache-control"), "public, max-age=14400, must-revalidate");

  for (const [upstream, want] of [
    ["public, max-age=0", 14400],
    ["public, max-age=90000", 90000],
    ["public, s-maxage=50000, max-age=10", 50000],
    ["no-store", 14400],
  ]) {
    stubFetch(() => img(PNG, { "content-type": "image/png", "cache-control": String(upstream) }));
    const remote = await handleImageRequest(imgReq("https://cdn.example.com/a.png", { query: "&w=64&q=75" }), {}, site);
    assert.equal(remote.headers.get("cache-control"), `public, max-age=${String(want)}, must-revalidate`, String(upstream));
  }
});

void test("a static import is cached for a year, immutable, as in Next", async () => {
  const res = await handleImageRequest(imgReq("/_next/static/media/logo.0a1b2c.png", { query: "&w=64&q=75" }), publicFileEnv(), withImages({ minimumCacheTTL: 14400 }));
  assert.equal(res.status, 200);
  assert.equal(res.headers.get("cache-control"), "public, max-age=315360000, immutable");
});

void test("Content-Disposition names the file with the output format's extension, as in Next (bug: bare attachment)", async () => {
  /** @type {ImageManifest} */
  const site = { ...manifest, assetVersion: "v1", publicFiles: ["logo.png"] };
  const local = await handleImageRequest(imgReq("/logo.png", { query: "&w=64&q=75" }), publicFileEnv(), site);
  assert.equal(local.headers.get("content-disposition"), 'attachment; filename="logo.png"');

  // The extension is the response's format, not the source's.
  stubFetch(() => img(PNG, { "content-type": "image/webp", "cf-resized": "internal=ok" }));
  const resized = await handleImageRequest(imgReq("https://cdn.example.com/photos/team.v2.png?s=1", { query: "&w=64&q=75" }), {}, manifest);
  assert.equal(resized.headers.get("content-disposition"), 'attachment; filename="team.webp"');

  const inline = await handleImageRequest(imgReq("/logo.png", { query: "&w=64&q=75" }), publicFileEnv("image/jpeg"), { ...site, images: { ...site.images, contentDispositionType: "inline" } });
  assert.equal(inline.headers.get("content-disposition"), 'inline; filename="logo.jpeg"');

  // Names the content-disposition package quotes or encodes, and the
  // fallback when the URL has no file name.
  for (const [src, want] of [
    ["https://cdn.example.com/a%22b.png", 'attachment; filename="a%22b.png"; filename*=UTF-8\'\'a%2522b.png'],
    ["https://cdn.example.com/%E6%97%A5.png", 'attachment; filename="%E6%97%A5.png"; filename*=UTF-8\'\'%25E6%2597%25A5.png'],
    ["https://cdn.example.com/dir/", 'attachment; filename="image.bin"'],
    ['/q"x.png', 'attachment; filename="q\\"x.png"'],
    ["/日.png", 'attachment; filename="?.png"; filename*=UTF-8\'\'%E6%97%A5.png'],
  ]) {
    stubFetch(() => img());
    const res = await handleImageRequest(imgReq(encodeURIComponent(String(src)), { query: "&w=64&q=75" }), {}, manifest);
    assert.equal(res.headers.get("content-disposition"), want, src);
  }
});

void test("images.minimumCacheTTL is the edge cache TTL", async () => {
  stubFetch(() => img());
  await handleImageRequest(imgReq("https://cdn.example.com/a.png"), {}, withImages({ minimumCacheTTL: 600 }));
  assert.deepEqual(fetchCalls[0]?.init?.cf, { cacheTtl: 600 });
});

void test("with dangerouslyAllowSVG an SVG is served as is, sandboxed", async () => {
  const svg = "<svg xmlns='http://www.w3.org/2000/svg'/>";
  stubFetch(() => img(svg, { "content-type": "image/svg+xml" }));
  const res = await handleImageRequest(imgReq("https://cdn.example.com/a.svg", { query: "&w=640&q=75" }), {}, withImages({ dangerouslyAllowSVG: true }));
  assert.equal(res.status, 200);
  assert.equal(res.headers.get("content-type"), "image/svg+xml");
  assert.equal(res.headers.get("content-security-policy"), "script-src 'none'; frame-src 'none'; sandbox;");
  assert.equal(await res.text(), svg);
  // Never handed to a transform: the Images binding would rasterise it.
  const { seen, binding } = fakeImages();
  stubFetch(() => img(svg, { "content-type": "image/svg+xml" }));
  const viaBinding = await handleImageRequest(imgReq("https://cdn.example.com/a.svg", { query: "&w=640&q=75" }), { IMAGES: binding }, withImages({ dangerouslyAllowSVG: true }));
  assert.equal(viaBinding.status, 200);
  assert.equal(await viaBinding.text(), svg);
  assert.equal(seen.transforms.length, 0);
});

// ── basePath ─────────────────────────────────────────────────────────────────
// Under basePath "/docs" a static import is "/docs/_next/static/media/x.png"
// and a public file "/docs/logo.png", but R2 keys them without the basePath.
// The optimizer looked them up as given, missed, and fetched the app's own
// URL instead (a subrequest through the whole Worker per image).

void test("basePath: same-origin images are read from R2 under their app path (bug: missed and self-fetched)", async () => {
  stubFetch(() => new Response("nope", { status: 404 }));
  /** @type {string[]} */
  const gets = [];
  /** @type {ImageEnv} */
  const env = {
    ASSETS: {
      get: (key) => {
        gets.push(key);
        return Promise.resolve(key === "_next/static/media/x.png" || key === "_nextdeploy/releases/v1/logo.png"
          ? { body: PNG, writeHttpMetadata: (/** @type {Headers} */ h) => { h.set("content-type", "image/png"); } }
          : null);
      },
    },
  };
  /** @type {ImageManifest} */
  const docs = { ...manifest, basePath: "/docs", assetVersion: "v1", publicFiles: ["logo.png"] };
  for (const src of ["/docs/_next/static/media/x.png", "/docs/logo.png"]) {
    const res = await handleImageRequest(imgReq(encodeURIComponent(src), { origin: "https://app.example.com/docs" }), env, docs);
    assert.equal(res.status, 200, src);
    assert.equal(fetchCalls.length, 0, src);
  }
  assert.deepEqual(gets, ["_next/static/media/x.png", "_nextdeploy/releases/v1/logo.png"]);
});

void test("basePath: a same-origin path outside the basePath is not an R2 file", async () => {
  stubFetch(() => new Response("nope", { status: 404 }));
  /** @type {string[]} */
  const gets = [];
  /** @type {ImageEnv} */
  const env = { ASSETS: { get: (key) => { gets.push(key); return Promise.resolve({ body: PNG }); } } };
  /** @type {ImageManifest} */
  const docs = { ...manifest, basePath: "/docs", publicFiles: ["logo.png"] };
  for (const src of ["/_next/static/media/x.png", "/docsx/logo.png"]) {
    const res = await handleImageRequest(imgReq(encodeURIComponent(src)), env, docs);
    assert.equal(res.status, 404, src);
  }
  assert.deepEqual(gets, []);
  assert.equal(fetchCalls.length, 2);
});

// ── same-origin images rendered by the app (route handlers) ──────────────────

// A same-origin image that is not an R2 file (a route handler such as
// /api/avatar) was fetched from the Worker's own origin over the network.
// With hooks.loadLocal the app renders it, as Next's fetchInternalImage does.
void test("a same-origin non-asset image is rendered by the app, never fetched from our own origin (bug: network self-fetch)", async () => {
  stubFetch(() => img());
  /** @type {string[]} */
  const internal = [];
  /** @param {URL} target */
  const internalFetch = (target) => {
    internal.push(target.href);
    return Promise.resolve(img());
  };
  /** @type {ImageEnv} */
  const env = { ASSETS: { get: () => Promise.resolve(null) } };
  const sameHost = { ...manifest, images: { ...manifest.images, remotePatterns: [{ protocol: "https", hostname: "app.example.com" }] } };

  const local = await handleImageRequest(imgReq("/api/avatar", { headers: { cookie: "session=s" } }), env, manifest, { loadLocal: internalFetch });
  assert.equal(local.status, 200);
  const absolute = await handleImageRequest(imgReq(encodeURIComponent("https://app.example.com/api/avatar?u=1")), env, sameHost, { loadLocal: internalFetch });
  assert.equal(absolute.status, 200);
  // No R2 binding at all: still the app, not the network.
  const unbound = await handleImageRequest(imgReq("/api/avatar"), {}, manifest, { loadLocal: internalFetch });
  assert.equal(unbound.status, 200);

  assert.deepEqual(internal, [
    "https://app.example.com/api/avatar",
    "https://app.example.com/api/avatar?u=1",
    "https://app.example.com/api/avatar",
  ]);
  assert.equal(fetchCalls.length, 0);
});

void test("with hooks.loadLocal, R2 files still come from R2 and remote images from the network", async () => {
  stubFetch(() => img());
  /** @type {string[]} */
  const internal = [];
  /** @param {URL} target */
  const internalFetch = (target) => {
    internal.push(target.href);
    return Promise.resolve(img());
  };
  /** @type {ImageEnv} */
  const env = {
    ASSETS: {
      get: (key) => Promise.resolve(key === "_next/static/media/x.png"
        ? { body: PNG, writeHttpMetadata: (/** @type {Headers} */ h) => { h.set("content-type", "image/png"); } }
        : null),
    },
  };
  assert.equal((await handleImageRequest(imgReq("/_next/static/media/x.png"), env, manifest, { loadLocal: internalFetch })).status, 200);
  assert.equal((await handleImageRequest(imgReq(encodeURIComponent("https://cdn.example.com/a.png")), env, manifest, { loadLocal: internalFetch })).status, 200);
  assert.deepEqual(internal, []);
  assert.deepEqual(fetchCalls.map((c) => c.url), ["https://cdn.example.com/a.png"]);
});

void test("an app answer that is not an image keeps its error status", async () => {
  stubFetch(() => img());
  const internalFetch = () => Promise.resolve(new Response("Unauthorized", { status: 401 }));
  const res = await handleImageRequest(imgReq("/api/avatar"), {}, manifest, { loadLocal: internalFetch });
  assert.equal(res.status, 401);
  assert.equal(fetchCalls.length, 0);
});

void test("maxAgeOf reads s-maxage, then max-age, as Next's getMaxAge; contentDisposition falls back to attachment", () => {
  assert.equal(maxAgeOf('public, max-age="120"'), 120);
  assert.equal(maxAgeOf("S-MAXAGE=5, max-age=9"), 5);
  assert.equal(maxAgeOf("max-age=abc"), 0);
  assert.equal(maxAgeOf(null), 0);
  assert.equal(contentDisposition("bad type!", "a.png"), 'attachment; filename="a.png"');
  assert.equal(contentDisposition("INLINE", "a.png"), 'inline; filename="a.png"');
});

// ── cron and queue trigger routes ────────────────────────────────────────────

void test("the optimizer never requests a cron or queue route (bug: ?url=/api/cron ran the job)", async () => {
  stubFetch(() => img());
  let calls = 0;
  const loadLocal = () => {
    calls++;
    return Promise.resolve(img());
  };
  const sameHost = { ...manifest, images: { ...manifest.images, remotePatterns: [{ protocol: "https", hostname: "app.example.com" }] } };
  for (const src of ["/api/cron", "/api/%63ron", "/API/Cron/", "/docs/api/cron", "/api/queue/jobs", "https://app.example.com/api/cron"]) {
    const res = await handleImageRequest(imgReq(encodeURIComponent(src)), {}, sameHost, { loadLocal });
    assert.equal(res.status, 400, src);
  }
  assert.equal(calls, 0);
  assert.equal((await handleImageRequest(imgReq("/api/avatar"), {}, sameHost, { loadLocal })).status, 200);
  assert.equal(calls, 1);
});
