// @ts-check
// Next's manifests singletons for closure-bound inline Server Actions.
//
// An inline "use server" function that captures variables has those values
// encrypted while the page renders (encryptActionBoundArgs) and decrypted when
// the action runs (decryptActionBoundArgs). Both read a process-wide singleton:
//   - next.server.action-manifests up to Next 16.3 (encryption-utils.js):
//     { clientReferenceManifestsPerPage, serverActionsManifest, serverModuleMap }
//   - next.server.manifests from Next 16.4 (manifests-singleton.js):
//     { clientReferenceManifestsPerRoute: Map, proxiedClientReferenceManifest,
//       rscModuleMappingForUseCache, serverActionsManifest, serverModuleMap }
// Next's own renderer sets them before any render. This engine runs the
// compiled pages and actions without it, so it sets them: once at module init
// (primeActionManifests, from the Worker entry) with the encryption key and
// the server module map, so a cold isolate's first GET can already encrypt,
// and per route as each page renders or an action runs
// (registerRouteClientManifest).
//
// The per-route maps are keyed by the route PATTERN ("/blog/[slug]", as
// Next's workStore.route), never the request path: request paths are
// attacker-chosen and unbounded, routes are a fixed set. The maps are capped
// anyway. A singleton something else created is never touched.

/**
 * @typedef {{ module: string, export: string, numericExport?: boolean, async?: boolean, runtime?: string }} ActionEntry
 *   One action_manifest.json entry: the compiled page module that can load the
 *   action, and the moduleId of the action worker module. numericExport says
 *   Next wrote that id as a number; async that its require returns a promise.
 * @typedef {{ id: string | number, name: string, chunks: string[], async?: true }} ServerModuleEntry
 *   One server module map entry, the shape React's resolveServerReference reads.
 * @typedef {{ actions?: Record<string, ActionEntry>, encryptionKey?: string }} ActionManifest
 */

const LEGACY_MANIFESTS = Symbol.for("next.server.action-manifests");
const MANIFESTS = Symbol.for("next.server.manifests");

/**
 * The floor of the per-route bound. Keys come from the compiled route table (a
 * static route's path, a dynamic entry's pattern), so the real bound is the
 * app's route count: the Worker entry passes it to setRouteCount, and an app
 * with more routes than this records them all.
 */
export const MAX_ROUTE_MANIFESTS = 1024;

let routeLimit = MAX_ROUTE_MANIFESTS;

/**
 * Size the per-route maps from the app's route count (static + dynamic
 * entries). Never below MAX_ROUTE_MANIFESTS; a count that is not a finite
 * number resets to it.
 *
 * @param {number} count
 */
export function setRouteCount(count) {
  routeLimit = Number.isFinite(count) ? Math.max(MAX_ROUTE_MANIFESTS, Math.floor(count)) : MAX_ROUTE_MANIFESTS;
}

/** @returns {number} how many routes the per-route maps hold at most */
export function routeManifestLimit() {
  return routeLimit;
}

/** @type {WeakSet<object>} the singletons this module created */
const ownSingletons = new WeakSet();

/**
 * @param {unknown} v
 * @returns {v is Record<string, unknown>}
 */
function isRecord(v) {
  return typeof v === "object" && v !== null && !Array.isArray(v);
}

/**
 * @param {unknown} v
 * @returns {Record<string, unknown>}
 */
function recordOr(v) {
  return isRecord(v) ? v : {};
}

/**
 * The id to require an action worker by. Turbopack keys its module registry
 * with a Map, so a moduleId Next wrote as a number must be required as that
 * number: "134228" is a different key. Webpack's registry is a plain object,
 * where the two are the same key.
 *
 * @param {Pick<ActionEntry, "export" | "numericExport">} entry
 * @returns {string | number}
 */
export function moduleRequireId(entry) {
  if (entry.numericExport === true) {
    const n = Number(entry.export);
    if (Number.isSafeInteger(n)) return n;
  }
  return entry.export;
}

/**
 * Next's server module map for decoding server references (a "$h" argument,
 * or bound args): actionId → { id: moduleId, name: actionId, chunks: [] }, as
 * Next's createServerModuleMap builds it, plus async for an async worker so
 * React unwraps the promise its require returns. Entries that are not
 * { export: string } are skipped: the manifest is build output, but it is
 * still JSON.
 *
 * @param {unknown} actions
 * @returns {Record<string, ServerModuleEntry>}
 */
function serverModuleMapOf(actions) {
  /** @type {Record<string, ServerModuleEntry>} */
  const map = {};
  // No prototype, so an action id like "constructor" is just a key, and React's
  // `bundlerConfig[id]` lookup never reaches Object.prototype.
  Object.setPrototypeOf(map, null);
  for (const [id, entry] of Object.entries(recordOr(actions))) {
    if (!isRecord(entry) || typeof entry["export"] !== "string") continue;
    const moduleId = moduleRequireId({ export: entry["export"], numericExport: entry["numericExport"] === true });
    map[id] = entry["async"] === true ? { id: moduleId, name: id, chunks: [], async: true } : { id: moduleId, name: id, chunks: [] };
  }
  return map;
}

/** @type {WeakMap<object, Record<string, ServerModuleEntry>>} */
const serverModuleMaps = new WeakMap();

/**
 * The server module map for one action manifest, built once per manifest
 * object. It is what decodeReply needs to resolve a server reference the
 * client passed as an argument; an empty map rejects every reference.
 *
 * @param {ActionManifest | null | undefined} actionManifest
 * @returns {Record<string, ServerModuleEntry>}
 */
export function serverModuleMapFor(actionManifest) {
  if (!actionManifest) return serverModuleMapOf(undefined);
  let map = serverModuleMaps.get(actionManifest);
  if (!map) {
    map = serverModuleMapOf(actionManifest.actions);
    serverModuleMaps.set(actionManifest, map);
  }
  return map;
}

/**
 * The two singletons this module owns, created on first use. Null for one the
 * app (or Next itself) created: that one is left alone.
 *
 * @returns {{ legacy: Record<string, unknown> | null, current: Record<string, unknown> | null }}
 */
function ownedSingletons() {
  /** @type {Record<symbol, unknown>} */
  const g = globalThis;
  if (g[LEGACY_MANIFESTS] === undefined) {
    const created = { clientReferenceManifestsPerPage: {}, serverActionsManifest: {}, serverModuleMap: {} };
    ownSingletons.add(created);
    g[LEGACY_MANIFESTS] = created;
  }
  if (g[MANIFESTS] === undefined) {
    const created = {
      clientReferenceManifestsPerRoute: new Map(),
      // With no Next workStore, 16.4 reads one merged manifest.
      proxiedClientReferenceManifest: { clientModules: {}, rscModuleMapping: {}, edgeRscModuleMapping: {} },
      rscModuleMappingForUseCache: {},
      serverActionsManifest: {},
      serverModuleMap: {},
    };
    ownSingletons.add(created);
    g[MANIFESTS] = created;
  }
  const legacy = g[LEGACY_MANIFESTS];
  const current = g[MANIFESTS];
  return {
    legacy: isRecord(legacy) && ownSingletons.has(legacy) ? legacy : null,
    current: isRecord(current) && ownSingletons.has(current) ? current : null,
  };
}

/**
 * Install both singletons with the encryption key and the server module map.
 * Safe at module init: it touches globals only (no I/O, timers or randomness).
 *
 * @param {ActionManifest | null | undefined} actionManifest  action_manifest.json
 */
export function primeActionManifests(actionManifest) {
  const key = actionManifest?.encryptionKey;
  const serverActionsManifest = { node: {}, edge: {}, encryptionKey: typeof key === "string" && key !== "" ? key : undefined };
  const serverModuleMap = serverModuleMapFor(actionManifest);
  const { legacy, current } = ownedSingletons();
  for (const s of [legacy, current]) {
    if (!s) continue;
    s["serverActionsManifest"] = serverActionsManifest;
    s["serverModuleMap"] = serverModuleMap;
  }
}

/**
 * Record one route's client reference manifest in both singletons. `route` is
 * the route pattern; a null route (nothing matched) records nothing. Past
 * routeManifestLimit() routes (the app's route count, see setRouteCount), new
 * keys are not recorded (16.4's merged manifest still gets them: it is what a
 * render with no workStore reads).
 *
 * @param {string | null} route
 * @param {Record<string, unknown> | undefined} manifest  the client manifest record
 */
export function registerRouteClientManifest(route, manifest) {
  if (route === null || !manifest) return;
  const { legacy, current } = ownedSingletons();

  if (legacy) {
    const perPage = recordOr(legacy["clientReferenceManifestsPerPage"]);
    if (perPage !== legacy["clientReferenceManifestsPerPage"]) legacy["clientReferenceManifestsPerPage"] = perPage;
    if (Object.hasOwn(perPage, route) || Object.keys(perPage).length < routeLimit) perPage[route] = manifest;
  }

  if (current) {
    const perRoute = current["clientReferenceManifestsPerRoute"];
    if (perRoute instanceof Map) {
      /** @type {unknown} */
      const known = perRoute.get(route);
      // The same JSON module object again: already merged, nothing to do.
      if (isRecord(known) && known["clientReferenceManifest"] === manifest) return;
      if (known !== undefined || perRoute.size < routeLimit) {
        perRoute.set(route, { page: route, clientReferenceManifest: manifest });
      }
    }
    const merged = recordOr(current["proxiedClientReferenceManifest"]);
    for (const k of ["clientModules", "rscModuleMapping", "edgeRscModuleMapping"]) {
      merged[k] = { ...recordOr(merged[k]), ...recordOr(manifest[k]) };
    }
  }
}

/**
 * An imported client manifest JSON module's record (under .default for
 * import(), top level for require()).
 *
 * @param {unknown} cm
 * @returns {Record<string, unknown> | undefined}
 */
export function clientManifestRecord(cm) {
  if (!isRecord(cm)) return undefined;
  const d = cm["default"];
  return isRecord(d) && "clientModules" in d ? d : cm;
}

/**
 * The app path a request path names in the route tables: basePath removed,
 * no trailing slash except "/". For a static route this is its pattern.
 *
 * @param {string} pathname
 * @param {string | undefined} basePath
 * @returns {string}
 */
export function appRouteKey(pathname, basePath) {
  let path = pathname;
  if (basePath) {
    if (path === basePath) path = "/";
    else if (path.startsWith(basePath + "/")) path = path.slice(basePath.length);
  }
  return path.replace(/\/+$/, "") || "/";
}
