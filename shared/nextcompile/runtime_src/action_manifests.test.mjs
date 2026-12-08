// @ts-check
// Tests for Next's manifests singletons (action_manifests.mjs).
// Run with: node --test shared/nextcompile/runtime_src/action_manifests.test.mjs
import { afterEach, test } from "node:test";
import assert from "node:assert/strict";

import {
  primeActionManifests,
  registerRouteClientManifest,
  clientManifestRecord,
  appRouteKey,
  MAX_ROUTE_MANIFESTS,
} from "./action_manifests.mjs";

const LEGACY = Symbol.for("next.server.action-manifests");
const CURRENT = Symbol.for("next.server.manifests");
/** @type {Record<symbol, unknown>} */
const g = globalThis;

/**
 * @typedef {{
 *   serverActionsManifest: { encryptionKey?: string, node?: unknown, edge?: unknown },
 *   serverModuleMap: Record<string, unknown>,
 *   clientReferenceManifestsPerPage: Record<string, unknown>,
 * }} Legacy
 * @typedef {{
 *   serverActionsManifest: { encryptionKey?: string },
 *   serverModuleMap: Record<string, unknown>,
 *   clientReferenceManifestsPerRoute: Map<string, { page: string, clientReferenceManifest: unknown }>,
 *   proxiedClientReferenceManifest: Record<string, Record<string, unknown>>,
 * }} Current
 */

/** @returns {{ legacy: Legacy, current: Current }} */
function singletons() {
  return { legacy: /** @type {Legacy} */ (g[LEGACY]), current: /** @type {Current} */ (g[CURRENT]) };
}

afterEach(() => {
  Reflect.deleteProperty(g, LEGACY);
  Reflect.deleteProperty(g, CURRENT);
});

void test("primeActionManifests: both singleton shapes carry the key and server module map before any request", () => {
  primeActionManifests({ encryptionKey: "a2V5", actions: { abc: { module: "app/page", export: "42" } } });
  const { legacy, current } = singletons();
  // Next <= 16.3 (encryption-utils.js getActionEncryptionKey / getServerModuleMap).
  assert.equal(legacy.serverActionsManifest.encryptionKey, "a2V5");
  assert.deepEqual(legacy.serverModuleMap["abc"], { id: "42", name: "abc", chunks: [] });
  assert.deepEqual(legacy.clientReferenceManifestsPerPage, {});
  // Next 16.4 (manifests-singleton.js getServerActionsManifest / getClientReferenceManifest).
  assert.equal(current.serverActionsManifest.encryptionKey, "a2V5");
  assert.ok(current.clientReferenceManifestsPerRoute instanceof Map);
  assert.deepEqual(current.proxiedClientReferenceManifest["clientModules"], {});
});

void test("primeActionManifests: tolerates a missing or malformed manifest", () => {
  primeActionManifests(null);
  assert.equal(singletons().legacy.serverActionsManifest.encryptionKey, undefined);
  primeActionManifests(/** @type {never} */ ({ actions: { bad: null, odd: { export: 7 } }, encryptionKey: "" }));
  const { legacy } = singletons();
  assert.deepEqual(Object.keys(legacy.serverModuleMap), []);
  assert.equal(legacy.serverActionsManifest.encryptionKey, undefined);
  // An action id like "constructor" is a plain key, not Object.prototype's.
  primeActionManifests({ actions: { constructor: { module: "m", export: "1" } } });
  assert.deepEqual(singletons().legacy.serverModuleMap.constructor, { id: "1", name: "constructor", chunks: [] });
});

void test("registerRouteClientManifest: keyed by route pattern; null route records nothing", () => {
  const cm = { clientModules: { "a#": { id: "1" } }, rscModuleMapping: { 1: {} }, edgeRscModuleMapping: {} };
  registerRouteClientManifest("/blog/[slug]", cm);
  registerRouteClientManifest(null, { clientModules: { "x#": {} } });
  registerRouteClientManifest("/x", undefined);
  const { legacy, current } = singletons();
  assert.deepEqual(Object.keys(legacy.clientReferenceManifestsPerPage), ["/blog/[slug]"]);
  assert.deepEqual([...current.clientReferenceManifestsPerRoute.keys()], ["/blog/[slug]"]);
  assert.deepEqual(current.clientReferenceManifestsPerRoute.get("/blog/[slug]"), { page: "/blog/[slug]", clientReferenceManifest: cm });
  assert.deepEqual(current.proxiedClientReferenceManifest["clientModules"], cm.clientModules);
  assert.deepEqual(current.proxiedClientReferenceManifest["rscModuleMapping"], cm.rscModuleMapping);
});

void test("registerRouteClientManifest: maps stay bounded; known routes still update", () => {
  for (let i = 0; i < MAX_ROUTE_MANIFESTS + 50; i++) registerRouteClientManifest(`/r${String(i)}`, { clientModules: {} });
  const { legacy, current } = singletons();
  assert.equal(Object.keys(legacy.clientReferenceManifestsPerPage).length, MAX_ROUTE_MANIFESTS);
  assert.equal(current.clientReferenceManifestsPerRoute.size, MAX_ROUTE_MANIFESTS);
  const fresh = { clientModules: { "z#": {} } };
  registerRouteClientManifest("/r0", fresh);
  assert.equal(legacy.clientReferenceManifestsPerPage["/r0"], fresh);
  assert.equal(current.clientReferenceManifestsPerRoute.get("/r0")?.clientReferenceManifest, fresh);
});

void test("registerRouteClientManifest: the same manifest object is merged once", () => {
  const cm = { clientModules: { "a#": { id: "1" } } };
  registerRouteClientManifest("/", cm);
  const { current } = singletons();
  const mergedOnce = current.proxiedClientReferenceManifest["clientModules"];
  registerRouteClientManifest("/", cm);
  assert.equal(current.proxiedClientReferenceManifest["clientModules"], mergedOnce, "no re-merge on every request");
});

void test("singletons the app or Next created are never touched", () => {
  const theirs = { serverActionsManifest: { encryptionKey: "theirs" } };
  const theirsCurrent = { serverActionsManifest: { encryptionKey: "theirs" } };
  g[LEGACY] = theirs;
  g[CURRENT] = theirsCurrent;
  primeActionManifests({ encryptionKey: "ours" });
  registerRouteClientManifest("/", { clientModules: {} });
  assert.deepEqual(theirs, { serverActionsManifest: { encryptionKey: "theirs" } });
  assert.deepEqual(theirsCurrent, { serverActionsManifest: { encryptionKey: "theirs" } });
});

void test("clientManifestRecord and appRouteKey", () => {
  const inner = { clientModules: {} };
  assert.equal(clientManifestRecord({ default: inner }), inner);
  assert.deepEqual(clientManifestRecord({ clientModules: {} }), { clientModules: {} });
  assert.equal(clientManifestRecord(null), undefined);
  assert.equal(appRouteKey("/docs/a/", "/docs"), "/a");
  assert.equal(appRouteKey("/docs", "/docs"), "/");
  assert.equal(appRouteKey("/a//", undefined), "/a");
  assert.equal(appRouteKey("/other", "/docs"), "/other");
});

void test("moduleRequireId keeps a numeric moduleId a number (Turbopack keys modules in a Map)", async () => {
  const { moduleRequireId } = await import("./action_manifests.mjs");
  assert.equal(moduleRequireId({ export: "134228", numericExport: true }), 134228);
  assert.equal(moduleRequireId({ export: "9459" }), "9459");
  // Not a safe integer: stays the string Go wrote rather than a rounded number.
  assert.equal(moduleRequireId({ export: "99999999999999999999", numericExport: true }), "99999999999999999999");
});

void test("serverModuleMapFor builds React's server module map once per manifest", async () => {
  const { serverModuleMapFor } = await import("./action_manifests.mjs");
  const manifest = {
    actions: {
      sync: { module: "app/page", export: "134228", numericExport: true },
      lazy: { module: "app/page", export: "7", async: true },
      bad: { module: "app/page" },
    },
  };
  const map = serverModuleMapFor(/** @type {never} */ (manifest));
  assert.equal(Object.getPrototypeOf(map), null);
  assert.deepEqual({ ...map }, {
    sync: { id: 134228, name: "sync", chunks: [] },
    lazy: { id: "7", name: "lazy", chunks: [], async: true },
  });
  assert.equal(serverModuleMapFor(/** @type {never} */ (manifest)), map);
  assert.deepEqual(Object.keys(serverModuleMapFor(null)), []);
});

void test("registerRouteClientManifest records every route of an app with more than MAX_ROUTE_MANIFESTS routes (bug: route 1025 lost its manifest)", async () => {
  const { setRouteCount } = await import("./action_manifests.mjs");
  const routes = MAX_ROUTE_MANIFESTS + 476; // 1500
  try {
    setRouteCount(routes);
    for (let i = 0; i < routes; i++) registerRouteClientManifest(`/r${String(i)}`, { clientModules: {} });
    const { legacy, current } = singletons();
    // Next <= 16.3 reads clientReferenceManifestsPerPage[route]: the last route
    // must be there, or its closure-bound actions cannot encrypt their args.
    assert.equal(Object.keys(legacy.clientReferenceManifestsPerPage).length, routes);
    assert.ok(Object.hasOwn(legacy.clientReferenceManifestsPerPage, `/r${String(routes - 1)}`));
    assert.equal(current.clientReferenceManifestsPerRoute.size, routes);
    // Still bounded: a key past the app's own route count is not recorded.
    registerRouteClientManifest("/not-a-route", { clientModules: {} });
    assert.equal(Object.keys(legacy.clientReferenceManifestsPerPage).length, routes);
  } finally {
    setRouteCount(0);
  }
});

void test("setRouteCount never lowers the bound below MAX_ROUTE_MANIFESTS", async () => {
  const { setRouteCount, routeManifestLimit } = await import("./action_manifests.mjs");
  setRouteCount(3);
  assert.equal(routeManifestLimit(), MAX_ROUTE_MANIFESTS);
  setRouteCount(5000);
  assert.equal(routeManifestLimit(), 5000);
  setRouteCount(Number.NaN);
  assert.equal(routeManifestLimit(), MAX_ROUTE_MANIFESTS);
  setRouteCount(0);
});
