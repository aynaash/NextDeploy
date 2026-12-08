// @ts-check
// Contract between Go's manifest.json and the runtime that reads it.
//
// shared/nextcompile/manifest_golden_test.go writes testdata/manifest.golden.json
// from BuildManifest. Every field path below is one the runtime reads at
// request time (dispatcher, driver, cache, image, middleware matcher). If Go
// renames or drops one, this fails instead of the runtime silently reading
// undefined: the way the driver once read isr.pathTags while Go emitted
// isr.tags, so tagged ISR pages were served as plain static HTML.

import { test } from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { fileURLToPath } from "node:url";

import { initCacheIndex, revalidateTag } from "./cache.mjs";
import { createRequestContext, runWithContext } from "./context.mjs";
import { actionBodyLimit, isCsrfOriginAllowed } from "./actions.mjs";

/** @returns {Record<string, unknown>} */
function golden() {
  const path = fileURLToPath(new URL("../testdata/manifest.golden.json", import.meta.url).href);
  /** @type {unknown} */
  const parsed = JSON.parse(readFileSync(path, "utf8"));
  return /** @type {Record<string, unknown>} */ (parsed);
}

/**
 * @param {unknown} root
 * @param {string} path dotted; "[]" steps into the first array element
 * @returns {unknown}
 */
function at(root, path) {
  /** @type {unknown} */
  let cur = root;
  for (const part of path.split(".")) {
    if (part === "[]") {
      assert.ok(Array.isArray(cur), `${path}: expected an array`);
      cur = /** @type {unknown[]} */ (cur)[0];
      continue;
    }
    if (cur === null || typeof cur !== "object" || !Object.hasOwn(cur, part)) return undefined;
    cur = /** @type {Record<string, unknown>} */ (cur)[part];
  }
  return cur;
}

// The field paths the runtime reads from manifest.json.
const READ_BY_RUNTIME = [
  "basePath",
  "assetPrefix",
  "trailingSlash",
  "skipTrailingSlashRedirect",
  "previewModeId",
  "nextVersion",
  "assetVersion",
  "cacheVersion",
  "prerenderedAt",
  "routes.static",
  "routes.ssg",
  "routes.initialStatus",
  "routes.initialHeaders",
  "routes.isr",
  "isr.tags",
  "isr.intervals",
  "middleware.matchers.[].pathname",
  "middleware.matchers.[].pattern",
  "middleware.matchers.[].has.[].type",
  "middleware.matchers.[].has.[].key",
  "middleware.matchers.[].missing.[].value",
  "images.remotePatterns.[].hostname",
  "images.remotePatterns.[].port",
  "images.remotePatterns.[].pathname",
  "images.dangerouslyAllowSVG",
  "images.contentSecurityPolicy",
  "images.contentDispositionType",
  "images.minimumCacheTTL",
  "images.maximumRedirects",
  "images.maximumResponseBody",
  "images.formats",
  "images.deviceSizes",
  "images.imageSizes",
  "images.qualities",
  "images.localPatterns.[].pathname",
  "i18n.defaultLocale",
  "i18n.locales",
  "i18n.domains.[].locales",
  "i18n.domains.[].defaultLocale",
  "publicFiles",
  "features.middleware",
  "features.proxy",
  "serverActions.bodySizeLimit",
  "serverActions.allowedOrigins",
];

void test("every manifest field the runtime reads is emitted by Go's BuildManifest", () => {
  const manifest = golden();
  for (const path of READ_BY_RUNTIME) {
    assert.notEqual(at(manifest, path), undefined, `manifest.json has no ${path}; the runtime would read undefined`);
  }
});

void test("Go's isr.tags (tag -> paths) drives the legacy cache's tag fan-out", async () => {
  const manifest = golden();
  initCacheIndex(/** @type {never} */ (manifest["isr"]), /** @type {never} */ (manifest["routes"]));
  /** @type {string[]} */
  const puts = [];
  const kv = {
    get: () => Promise.resolve(null),
    /** @param {string} key */
    put: (key) => { puts.push(key); return Promise.resolve(); },
    delete: () => Promise.resolve(),
  };
  const req = new Request("https://app.example.com/");
  const ctx = createRequestContext(req, { NEXTCOMPILE_CACHE: kv }, new URL(req.url), {}, { waitUntil() { /* fake */ } });
  await runWithContext(ctx, () => revalidateTag("posts"));
  // The golden tags posts on /blog/fresh (ISR) and /tagged (SSG).
  assert.deepEqual(puts.sort(), ["rev:/blog/fresh", "rev:/tagged", "revTag:posts"]);
});

void test("Go's serverActions (bytes, origin hosts) is what the action handler enforces", () => {
  const manifest = /** @type {{ serverActions?: { bodySizeLimit?: number, allowedOrigins?: string[] } }} */ (golden());
  // The golden payload sets bodySizeLimit 5 MB and allows *.example.com.
  assert.equal(actionBodyLimit(manifest), 5 * 1024 * 1024);
  assert.equal(isCsrfOriginAllowed("shop.example.com", manifest.serverActions?.allowedOrigins), true);
  assert.equal(isCsrfOriginAllowed("evil.test", manifest.serverActions?.allowedOrigins), false);
});
