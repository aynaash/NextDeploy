// @ts-check
// Proves: caches.default works in the harness (a real workerd cache service,
// configured in the capnp config), and image.mjs's Wasm path uses it: the
// second identical /_next/image request is served from caches.default without
// running the transform or reading R2 again.
import assert from "node:assert/strict";
import { handleImageRequest } from "../../runtime_src/image.mjs";
import { fakeR2 } from "../fakes.mjs";
import { test } from "../t.mjs";

/** @typedef {Parameters<typeof handleImageRequest>[2]} ImageManifest */

/**
 * Only the manifest fields a test needs; the runtime treats the rest as absent.
 * @param {Record<string, unknown>} images
 * @returns {ImageManifest}
 */
const imageManifest = (images) => /** @type {ImageManifest} */ (/** @type {unknown} */ ({ images }));

test("cache: caches.default stores, matches and deletes a cacheable response", async () => {
  const key = `https://cache.test/probe/${crypto.randomUUID()}`;
  await caches.default.put(key, new Response("v1", { headers: { "cache-control": "public, max-age=60" } }));
  const hit = await caches.default.match(key);
  assert.ok(hit, "caches.default.match missed right after put: is cacheApiOutbound configured?");
  assert.equal(await hit.text(), "v1");
  assert.equal(await caches.default.delete(key), true);
  assert.equal(await caches.default.match(key), undefined);
});

test("cache: the Wasm image path serves a repeat request from caches.default", async () => {
  const g = /** @type {Record<string, unknown>} */ (/** @type {unknown} */ (globalThis));
  const prev = g["__nextdeployWasmImageTransform"];
  let calls = 0;
  g["__nextdeployWasmImageTransform"] = async (/** @type {Uint8Array} */ input, /** @type {{ width: number }} */ opts) => {
    calls++;
    return { body: `w${String(opts.width)}:${String(input.byteLength)}`, contentType: "image/webp" };
  };
  try {
    // A unique query string keeps the cache key fresh across runs (the cache
    // directory is per run anyway).
    const url = `https://app.test/_next/image?url=${encodeURIComponent("/photo.png")}&w=64&q=75&r=${crypto.randomUUID()}`;
    const envWithPhoto = { ASSETS: fakeR2({ "photo.png": { body: new Uint8Array([1, 2, 3, 4]), contentType: "image/png" } }) };
    // photo.png is a public/ file: the build lists it in publicFiles.
    const manifest = { ...imageManifest({ formats: ["image/webp"] }), publicFiles: ["photo.png"] };
    const first = await handleImageRequest(new Request(url), envWithPhoto, manifest);
    assert.equal(first.status, 200);
    assert.equal(first.headers.get("content-type"), "image/webp");
    assert.equal(await first.text(), "w64:4");
    const second = await handleImageRequest(new Request(url), envWithPhoto, manifest);
    assert.equal(second.status, 200);
    assert.equal(await second.text(), "w64:4");
    assert.equal(calls, 1, "the transform ran again: the cached response was not used");
    assert.equal(envWithPhoto.ASSETS.gets.length, 1, "R2 was read again on a cache hit");
  } finally {
    g["__nextdeployWasmImageTransform"] = prev;
  }
});

test("cache: image requests to blocked hosts are refused before any fetch", async () => {
  const res = await handleImageRequest(
    new Request(`https://app.test/_next/image?url=${encodeURIComponent("http://169.254.169.254/latest")}&w=32`),
    {},
    imageManifest({ remotePatterns: [{ hostname: "**" }] }),
  );
  // Next 16 refuses a private address with 400 and the same text as a host
  // nobody allowlisted, even when the app allows every host (#143).
  assert.equal(res.status, 400);
  assert.equal(await res.text(), '"url" parameter is not allowed');
});
