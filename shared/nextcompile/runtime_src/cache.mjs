// @ts-check
// Next.js cache + revalidation primitives.
//
// Matches the public surface of Next's `next/cache` module:
//   - revalidatePath(path, type?)    — mark a path as stale
//   - revalidateTag(tag)             — fan out to every path carrying the tag
//   - unstable_cache(fn, key, opts)  — memoize a server-only function
//
// The adapter wires `import "next/cache"` → this module via esbuild
// --alias, so user code imports work without source changes.
//
// Two-tier implementation:
//
//   Tier 1 (always available): in-memory maps scoped to this Worker isolate.
//   Every incoming request checks against them before serving SSG/ISR from
//   R2. One isolate serves many users' requests concurrently and can be
//   evicted at any time, so these maps are a best-effort cache: never the
//   source of truth, and every one of them has a size bound.
//
//   Tier 2 (when env.NEXTCOMPILE_CACHE KV binding is present): writes a
//   marker under kv:"rev:<path>" / "revTag:<tag>" so other Worker instances
//   on the same deployment see the invalidation. A revalidation covering
//   more than MAX_PATH_MARKER_WRITES pages (revalidatePath("/", "layout"),
//   a tag on thousands of pages) writes one sweep marker, kv:"rev:*",
//   instead: a Worker invocation has 50 subrequests on the free plan. The
//   dispatcher consults readStaleness() before serving a cached SSG/ISR
//   asset.
//
// Marker lifecycle:
//
//   - Only paths with pre-rendered HTML (the manifest's routes.ssg and
//     routes.isr) get a path marker: nothing else is ever served from R2,
//     so a marker for any other path is a wasted KV write. A tag reaches
//     pages only through its fan-out to the manifest's paths for it, so
//     staleness is always a per-path question. "revTag:" markers remain for
//     unstable_cache, whose tags are not in the manifest.
//   - A marker's value is a token, "<epoch ms>:<uuid>". The write-back
//     deletes the exact token it saw before rendering, never a newer one
//     (see clearStale).
//   - KV markers live MARKER_TTL_SECONDS (30 days), so KV doesn't keep a
//     key for every path ever revalidated. A marker is removed earlier by
//     the write-back of a fresh render. A page that gets no cacheable GET
//     for 30 days after a revalidation is served its last-written HTML
//     again; an ISR page with an interval is still re-rendered on that
//     schedule. unstable_cache entries are capped at the same age, so no
//     entry outlives the tag marker that invalidated it.
//   - When the fresh render cannot be written back (a HEAD, a response
//     that sets cookies, not 200, not HTML, no ASSETS), the marker stays:
//     clearing it would serve the old R2 HTML again. Such a page renders on
//     every request until a cacheable GET writes it back.
//
// Both tiers are best-effort. True global cache invalidation requires the
// ISR revalidator (Queue + consumer worker + R2 rewrite) which is a
// separate milestone — this module is the API surface plus the local
// correctness layer.

import { getContext, runInCacheScope } from "./context.mjs";

/**
 * The subset of a Workers KV namespace this module calls.
 * @typedef {object} CacheKV
 * @property {(key: string, type?: "json") => Promise<unknown>} get
 * @property {(key: string, value: string, options?: { expirationTtl?: number }) => Promise<unknown>} put
 * @property {(key: string) => Promise<unknown>} delete
 */

/** @typedef {import("./context.mjs").WorkerEnv} WorkerEnv */
/** @typedef {import("./context.mjs").RequestContext} RequestContext */

// ── Tier 1: in-memory maps ───────────────────────────────────────────────────

// Each map holds at most this many keys; the oldest is dropped first. Tags
// can come from user input (revalidateTag(`post-${id}`)), so an unbounded
// map is an isolate-wide memory leak shared by every user. Path markers are
// limited to the manifest's pre-rendered paths, so their bound grows to fit
// the manifest and no path marker is ever evicted.
const MAX_MARKERS = 10_000;
// How long a KV revalidation marker lives (see the header).
export const MARKER_TTL_SECONDS = 30 * 24 * 60 * 60;
const MARKER_TTL_MS = MARKER_TTL_SECONDS * 1000;
// The most per-path KV markers one revalidatePath / revalidateTag writes. A
// Worker invocation may make 50 subrequests on the free plan (1000 paid),
// counting the request's own KV and R2 reads, so revalidatePath("/",
// "layout") over thousands of pages cannot write a marker per page. Past this
// many, one sweep marker (SWEEP_KEY) is written instead.
export const MAX_PATH_MARKER_WRITES = 20;
// The sweep marker: every page whose HTML was written before its time is
// stale. A re-render then records "cleared:<renderStartedAt>" under the
// page's rev:<path>, so only pages not yet re-rendered stay stale.
const SWEEP_KEY = "rev:*";
const CLEARED_PREFIX = "cleared:";
// unstable_cache entries kept per isolate (least recently used dropped first).
const MAX_MEMO_ENTRIES = 1_000;

/**
 * path → when revalidatePath (or a tag fan-out) marked it. A marker stays
 * until clearStale records a re-render that started after it.
 * @type {Map<string, number>}
 */
const staleRoutes = new Map();
/** @type {Map<string, number>} path → when this isolate last re-rendered it */
const clearedRoutes = new Map();
/**
 * tag → when revalidateTag last ran for it on this isolate. It applies to
 * an unstable_cache entry stored before it for as long as the entry lives;
 * pages see a tag only through the fan-out to their path markers.
 * @type {Map<string, number>}
 */
const tagRevalidatedAt = new Map();
// The newest revalidation time among tags dropped from tagRevalidatedAt by
// its bound. An unstable_cache entry with tags stored at or before it can no
// longer prove its tags are fresh, so it is a miss (recomputed, never stale
// data). Pages never consult it.
let evictedTagFloor = 0;
// The same floor for path markers dropped from staleRoutes: a path last
// re-rendered at or before it might be one of them. It only rises without a
// manifest index (no known pre-rendered paths); with one, the bound fits
// every path, so a page that was never revalidated never counts as stale.
let evictedRouteFloor = 0;

/**
 * Record a revalidateTag in tagRevalidatedAt, raising evictedTagFloor for
 * any tag the bound pushes out.
 * @param {string} tag
 * @param {number} at
 */
function recordTagRevalidation(tag, at) {
  tagRevalidatedAt.delete(tag);
  tagRevalidatedAt.set(tag, at);
  while (tagRevalidatedAt.size > MAX_MARKERS) {
    const oldest = tagRevalidatedAt.entries().next();
    if (oldest.done) break;
    evictedTagFloor = Math.max(evictedTagFloor, oldest.value[1]);
    tagRevalidatedAt.delete(oldest.value[0]);
  }
}

/**
 * setBounded inserts key as the newest entry and drops the oldest entry once
 * the map is over max.
 * @template V
 * @param {Map<string, V>} map
 * @param {string} key
 * @param {V} value
 * @param {number} max
 */
function setBounded(map, key, value, max) {
  map.delete(key);
  map.set(key, value);
  while (map.size > max) {
    const oldest = map.keys().next();
    if (oldest.done) break;
    map.delete(oldest.value);
  }
}

/**
 * markRouteStale records a path revalidation, raising evictedRouteFloor for
 * any marker the bound pushes out.
 * @param {string} path
 */
function markRouteStale(path) {
  staleRoutes.delete(path);
  staleRoutes.set(path, Date.now());
  const bound = Math.max(MAX_MARKERS, prerendered?.size ?? 0);
  while (staleRoutes.size > bound) {
    const oldest = staleRoutes.entries().next();
    if (oldest.done) break;
    evictedRouteFloor = Math.max(evictedRouteFloor, oldest.value[1]);
    staleRoutes.delete(oldest.value[0]);
  }
}

// tagIndex is populated from the manifest (called from dispatcher.mjs) so
// revalidateTag can expand to its affected routes. Bounded by the manifest.
/** @type {Record<string, unknown>} */
let tagIndex = {};
/**
 * The paths with pre-rendered HTML (manifest routes.ssg + routes.isr), or
 * null before the manifest is known, when every path is accepted.
 * @type {Set<string> | null}
 */
let prerendered = null;

/**
 * Called at worker init with the manifest's isr map (tag fan-out) and its
 * routes (which paths have pre-rendered HTML).
 * @param {{ tags?: Record<string, unknown> } | null | undefined} manifestISR
 * @param {{ ssg?: Record<string, unknown>, isr?: Record<string, unknown> } | null} [routes]
 */
export function initCacheIndex(manifestISR, routes) {
  tagIndex = manifestISR?.tags ?? {};
  prerendered = routes ? new Set([...Object.keys(routes.ssg ?? {}), ...Object.keys(routes.isr ?? {})]) : null;
}

/**
 * Paths the manifest registered for tag.
 * @param {string} tag
 * @returns {string[]}
 */
function pathsForTag(tag) {
  const paths = Object.hasOwn(tagIndex, tag) ? tagIndex[tag] : undefined;
  if (!Array.isArray(paths)) return [];
  /** @type {unknown[]} */
  const listed = paths;
  return listed.filter((p) => typeof p === "string").filter((p) => prerendered === null || prerendered.has(p));
}

/**
 * The pre-rendered paths a revalidatePath(path, type) covers, as Next
 * defines it: no type is that exact path; "page" is every path the route
 * pattern renders ("/blog/[slug]" covers /blog/a and /blog/b); "layout" is
 * every path under it ("/blog" covers /blog and /blog/a/b; "/" covers all).
 * Route groups "(name)" and slots "@name" are not URL segments. Without a
 * manifest index the exact path is returned as given.
 * @param {string} path
 * @param {"layout" | "page" | undefined} type
 * @returns {string[]}
 */
function pathsForRevalidation(path, type) {
  const exact = normalizePath(path);
  if (prerendered === null) return [exact];
  if (type !== "page" && type !== "layout") return prerendered.has(exact) ? [exact] : [];
  const pattern = urlSegments(path);
  return [...prerendered].filter((p) => segmentsMatch(pattern, urlSegments(p), type === "layout"));
}

/**
 * @param {string} path
 * @returns {string}
 */
function normalizePath(path) {
  const withSlash = path.startsWith("/") ? path : `/${path}`;
  return withSlash.length > 1 ? withSlash.replace(/\/+$/, "") || "/" : withSlash;
}

/**
 * A path's URL segments, without route groups and parallel-route slots.
 * @param {string} path
 * @returns {string[]}
 */
function urlSegments(path) {
  return path.split("/").filter((s) => s !== "" && !/^\(.*\)$/.test(s) && !s.startsWith("@"));
}

/**
 * Whether a concrete path's segments fit a route pattern: [x] is one
 * segment, [...x] one or more, [[...x]] zero or more. With prefix, the
 * pattern may also end before the path does (a layout covers its subtree).
 * @param {string[]} pattern
 * @param {string[]} segs
 * @param {boolean} prefix
 * @returns {boolean}
 */
function segmentsMatch(pattern, segs, prefix) {
  const [head, ...rest] = pattern;
  if (head === undefined) return prefix || segs.length === 0;
  if (/^\[\[\.\.\..+\]\]$/.test(head)) return true;
  if (/^\[\.\.\..+\]$/.test(head)) return segs.length > 0;
  if (segs.length === 0) return false;
  const [seg, ...more] = segs;
  if (/^\[.+\]$/.test(head) || head === seg) return segmentsMatch(rest, more, prefix);
  return false;
}

// ── Public API matching next/cache ───────────────────────────────────────────

/**
 * revalidatePath marks the pre-rendered paths it covers as stale in the
 * local cache and (if KV binding is available) writes a global marker for
 * each. With type "page" or "layout", path is a route pattern or a layout
 * prefix (see pathsForRevalidation).
 * @param {string} path
 * @param {"layout" | "page"} [type]
 * @returns {Promise<void>}
 */
export async function revalidatePath(path, type) {
  if (!path) return;
  const ctx = safeContext();
  ctx?.revalidatedPaths.push(path);
  const paths = pathsForRevalidation(path, type);
  for (const p of paths) markRouteStale(p);
  await persistPathMarkers(ctx, paths);
}

/**
 * Write a KV marker per path, or one sweep marker when there are more paths
 * than one invocation can afford subrequests for. The sweep is coarser (it
 * also re-renders pages outside the scope once) but never misses a page.
 * @param {RequestContext | null} ctx
 * @param {string[]} paths
 * @returns {Promise<void>}
 */
async function persistPathMarkers(ctx, paths) {
  if (paths.length > MAX_PATH_MARKER_WRITES) {
    await persistToKV(ctx, SWEEP_KEY);
    return;
  }
  await Promise.all(paths.map((p) => persistToKV(ctx, `rev:${p}`)));
}

/**
 * revalidateTag expands to every path registered with the tag at build
 * time and marks each as stale.
 * @param {string} tag
 * @returns {Promise<void>}
 */
export async function revalidateTag(tag) {
  if (!tag) return;
  recordTagRevalidation(tag, Date.now());
  const ctx = safeContext();
  ctx?.revalidatedTags.push(tag);
  await persistToKV(ctx, `revTag:${tag}`);
  const paths = pathsForTag(tag);
  for (const path of paths) {
    markRouteStale(path);
    ctx?.revalidatedPaths.push(path);
  }
  await persistPathMarkers(ctx, paths);
}

/**
 * Parse a KV marker value: "<epoch ms>:<uuid>", or a bare epoch-ms string
 * from older deployments. A marker that exists but carries no time is
 * treated as "just now", so it still counts as stale.
 * @param {unknown} value
 * @returns {number} 0 when there is no marker
 */
function markerTime(value) {
  if (value === null || value === undefined) return 0;
  const n = typeof value === "string" || typeof value === "number" ? Number.parseInt(String(value), 10) : Number.NaN;
  return Number.isFinite(n) && n > 0 ? n : Number.MAX_SAFE_INTEGER;
}

/**
 * What the cached page's markers said when it was checked.
 * @typedef {object} Staleness
 * @property {boolean} stale
 * @property {string | null} token  the KV marker seen, for clearStale
 * @property {boolean} [swept]  a KV sweep marker newer than the page made it
 *   stale: clearStale records the re-render instead of deleting
 */

/**
 * readStaleness is consulted by the dispatcher before returning a cached
 * SSG/ISR page. It checks this isolate's marker, then the KV markers another
 * isolate may have written: the page's own rev:<path>, and the sweep marker
 * a large revalidation writes instead of one per page. The sweep applies
 * when it is newer than both the deploy (deployedAt, epoch ms; 0 when
 * unknown) and the page's last recorded re-render. A KV read error is
 * logged and the page counts as fresh: the cached HTML is served rather
 * than failing the request.
 * @param {string} path
 * @param {WorkerEnv | undefined} env
 * @param {number} [deployedAt]
 * @returns {Promise<Staleness>}
 */
export async function readStaleness(path, env, deployedAt = 0) {
  let stale = staleRoutes.has(path);
  if (!stale && evictedRouteFloor > 0) stale = evictedRouteFloor >= (clearedRoutes.get(path) ?? 0);
  const kv = cacheKV(env);
  if (!kv) return { stale, token: null };
  try {
    const [value, sweep] = await Promise.all([kv.get(`rev:${path}`), kv.get(SWEEP_KEY)]);
    const token = typeof value === "string" && value !== "" ? value : null;
    if (token !== null && !token.startsWith(CLEARED_PREFIX)) return { stale: true, token };
    const clearedAt = token === null ? 0 : markerTime(token.slice(CLEARED_PREFIX.length));
    const sweptAt = typeof sweep === "string" && sweep !== "" ? markerTime(sweep) : 0;
    if (sweptAt > Math.max(clearedAt, deployedAt)) return { stale: true, token, swept: true };
    return { stale, token: null };
  } catch (err) {
    console.error("[nextcompile cache] reading the KV revalidation marker failed; serving the cached page", path, err);
    return { stale, token: null };
  }
}

/**
 * Whether the cached page for path is stale (see readStaleness).
 * @param {string} path
 * @param {WorkerEnv | undefined} env
 * @param {number} [deployedAt]
 * @returns {Promise<boolean>}
 */
export async function isStale(path, env, deployedAt = 0) {
  return (await readStaleness(path, env, deployedAt)).stale;
}

/**
 * clearStale records that a page was re-rendered and written back to R2, so
 * the markers that made it stale stop applying. Only markers older than
 * the render are cleared: here, one set at or before renderStartedAt; in
 * KV, the exact token readStaleness saw before the render. A revalidation
 * that lands mid-render writes a new token, which stays. When a sweep
 * marker made the page stale, the sweep is shared by every page and stays;
 * the page's rev:<path> records "cleared:<renderStartedAt>" instead, so a
 * sweep written mid-render (newer than that) still applies.
 *
 * KV has no compare-and-swap, so a window remains: a revalidation written
 * between this get and delete, or one not yet visible at this location
 * (KV propagates within about 60 seconds), can be deleted with the old
 * token. The page is then served the HTML this render wrote until the next
 * revalidation.
 * @param {string} path
 * @param {WorkerEnv | undefined} env
 * @param {{ renderStartedAt?: number, token?: string | null, swept?: boolean }} [seen]
 * @returns {Promise<void>}
 */
export async function clearStale(path, env, seen = {}) {
  const renderStartedAt = seen.renderStartedAt ?? Date.now();
  const marker = staleRoutes.get(path);
  if (marker !== undefined && marker <= renderStartedAt) staleRoutes.delete(path);
  setBounded(clearedRoutes, path, Math.max(clearedRoutes.get(path) ?? 0, renderStartedAt), MAX_MARKERS);
  const kv = cacheKV(env);
  if (!kv || (!seen.token && !seen.swept)) return;
  try {
    const current = await kv.get(`rev:${path}`);
    if (current !== (seen.token ?? null)) return;
    if (seen.swept) {
      await kv.put(`rev:${path}`, `${CLEARED_PREFIX}${String(renderStartedAt)}`, { expirationTtl: MARKER_TTL_SECONDS });
    } else {
      await kv.delete(`rev:${path}`);
    }
  } catch (err) {
    // Non-fatal: tier 1 has already cleared this isolate.
    console.warn("[nextcompile cache] clearing the KV revalidation marker failed", path, err);
  }
}

/**
 * One memoized result. The value is kept serialized so every hit hands out a
 * fresh copy: a caller that mutates its result can't change what another
 * request (possibly another user's) gets back. Next does the same.
 * @typedef {{ json: string | undefined, at: number }} MemoEntry
 */

/** @type {Map<string, MemoEntry>} */
const memoCache = new Map();

/**
 * @param {MemoEntry} entry
 * @returns {unknown}
 */
function readEntry(entry) {
  return entry.json === undefined ? undefined : JSON.parse(entry.json);
}

/**
 * @param {string} s
 * @returns {Promise<string>}
 */
async function sha256Hex(s) {
  const digest = await crypto.subtle.digest("SHA-256", new TextEncoder().encode(s));
  return Array.from(new Uint8Array(digest), (b) => b.toString(16).padStart(2, "0")).join("");
}

/**
 * unstable_cache is Next's memoization primitive. Uses an in-memory
 * per-isolate LRU with optional Cloudflare KV persistence via
 * env.NEXTCOMPILE_CACHE. Like Next, the key covers the function's source,
 * the key parts and the JSON-encoded arguments, and a hit returns a parsed
 * copy of the stored JSON.
 * @template {unknown[]} A
 * @template R
 * @param {(...args: A) => R | Promise<R>} fn
 * @param {string[]} [key]
 * @param {{ revalidate?: number | false, tags?: string[] }} [opts]
 * @returns {(...args: A) => Promise<R>}
 */
export function unstable_cache(fn, key, opts) {
  if (opts?.revalidate === 0) {
    throw new Error('unstable_cache: revalidate must be false or > 0, not 0 (same rule as Next)');
  }
  const fixedKey = `${fn.toString()}-${Array.isArray(key) ? key.join(",") : ""}`;
  const tags = Array.isArray(opts?.tags) ? opts.tags : [];
  const revalidate = opts?.revalidate;

  return async function cached(...args) {
    const ctx = safeContext();
    // Like Next, draft mode bypasses the cache both ways: a draft viewer gets
    // freshly computed (draft) data, and that data is never stored where a
    // public visitor could be served it.
    if (ctx?.draft.enabled) return await fn(...args);
    const keyHash = await sha256Hex(`${fixedKey}-${JSON.stringify(args)}`);
    const kv = cacheKV(ctx?.env);
    const hit = memoCache.get(keyHash);
    // With KV bound, a revalidateTag on another isolate must also invalidate
    // this isolate's memory copy; it used to be served until the TTL ran out.
    if (hit && isCacheHitUsable(hit.at, revalidate, tags) && (await freshAgainstKVTags(hit.at, tags, kv))) {
      setBounded(memoCache, keyHash, hit, MAX_MEMO_ENTRIES);
      return /** @type {R} */ (readEntry(hit));
    }

    // Hashed: KV keys are capped at 512 bytes, and the function source plus
    // arguments easily exceed that.
    const kvKey = `uc:${keyHash}`;
    if (kv) {
      try {
        const kvTagAt = await newestTagMarkerInKV(tags, kv);
        const raw = await kv.get(kvKey, "json");
        if (isStoredEntry(raw) && raw.at > kvTagAt && isCacheHitUsable(raw.at, revalidate, tags)) {
          const entry = { json: raw.value === undefined ? undefined : JSON.stringify(raw.value), at: raw.at };
          setBounded(memoCache, keyHash, entry, MAX_MEMO_ENTRIES);
          return /** @type {R} */ (raw.value);
        }
      } catch (err) {
        // Recompute on KV error
        console.warn("[nextcompile cache] unstable_cache KV read failed", err);
      }
    }

    // The entry is as old as the data fn read, so it is stamped with the time
    // fn started: a revalidateTag that lands while fn runs is then newer than
    // the entry and invalidates it, instead of hiding behind a later stamp.
    const at = Date.now();
    const value = await runInCacheScope(() => fn(...args));
    let json;
    try {
      json = toJSON(value);
    } catch (err) {
      // Not serializable (BigInt, cycles): return it uncached rather than
      // failing a call whose function succeeded.
      console.warn("[nextcompile cache] unstable_cache result is not JSON-serializable; not cached", err);
      return value;
    }
    setBounded(memoCache, keyHash, { json, at }, MAX_MEMO_ENTRIES);

    if (kv) {
      // Cloudflare KV enforces a minimum TTL of 60 seconds. No entry may
      // outlive the tag markers that would invalidate it (see the header).
      const ttl = typeof revalidate === "number" && revalidate >= 60 ? Math.min(revalidate, MARKER_TTL_SECONDS) : 3600;
      const stored = json === undefined ? `{"at":${String(at)}}` : `{"value":${json},"at":${String(at)}}`;
      const write = kv.put(kvKey, stored, { expirationTtl: ttl }).catch((/** @type {unknown} */ err) => {
        console.warn("[nextcompile cache] unstable_cache KV write failed", err);
      });
      ctx?.workerCtx?.waitUntil(write);
    }
    return value;
  };
}

/**
 * JSON.stringify, typed honestly: it returns undefined for undefined,
 * functions and symbols.
 * @param {unknown} value
 * @returns {string | undefined}
 */
function toJSON(value) {
  return JSON.stringify(value);
}

/**
 * @param {unknown} raw
 * @returns {raw is { value?: unknown, at: number }}
 */
function isStoredEntry(raw) {
  return typeof raw === "object" && raw !== null && "at" in raw && typeof raw.at === "number";
}

/**
 * Whether no KV tag marker is newer than an entry stored at `at`. True when
 * there is no KV or no tags. A KV read error counts as stale (recompute).
 * @param {number} at
 * @param {string[]} tags
 * @param {CacheKV | null} kv
 * @returns {Promise<boolean>}
 */
async function freshAgainstKVTags(at, tags, kv) {
  if (!kv || tags.length === 0) return true;
  try {
    return (await newestTagMarkerInKV(tags, kv)) < at;
  } catch (err) {
    console.warn("[nextcompile cache] unstable_cache KV tag check failed", err);
    return false;
  }
}

/**
 * The newest KV revalidation time among tags, or 0.
 * @param {string[]} tags
 * @param {CacheKV} kv
 * @returns {Promise<number>}
 */
async function newestTagMarkerInKV(tags, kv) {
  let newest = 0;
  for (const t of tags) {
    newest = Math.max(newest, markerTime(await kv.get(`revTag:${t}`)));
  }
  return newest;
}

/**
 * isCacheHitUsable decides whether an entry stored at `at` is still valid.
 * Two axes: TTL vs revalidate window, and tag-based invalidation. A tag
 * revalidated after the entry was stored wins over TTL freshness — matches
 * Next's semantics.
 * @param {number} at
 * @param {number | false | undefined} revalidate
 * @param {string[]} tags
 * @returns {boolean}
 */
function isCacheHitUsable(at, revalidate, tags) {
  // Older than a KV tag marker lives: a revalidateTag it missed may be gone.
  if (tags.length > 0 && Date.now() - at >= MARKER_TTL_MS) return false;
  if (tags.length > 0 && evictedTagFloor >= at) return false;
  for (const t of tags) {
    const tagAt = tagRevalidatedAt.get(t);
    if (tagAt !== undefined && tagAt >= at) return false;
  }
  if (typeof revalidate !== "number") return true;
  return Date.now() - at < revalidate * 1000;
}

// ── Tier 2: KV binding persistence ───────────────────────────────────────────

/**
 * @param {RequestContext | null} ctx
 * @param {string} key
 * @returns {Promise<void>}
 */
async function persistToKV(ctx, key) {
  const kv = cacheKV(ctx?.env);
  if (!kv) return;
  try {
    // A unique token, so the write-back can delete exactly the marker it saw.
    await kv.put(key, `${String(Date.now())}:${crypto.randomUUID()}`, { expirationTtl: MARKER_TTL_SECONDS });
  } catch (err) {
    // KV put failures are non-fatal; tier 1 is still in effect on this isolate.
    console.warn("[nextcompile cache] writing KV stale marker failed", key, err);
  }
}

/**
 * The active request context, or null outside a request.
 * @returns {RequestContext | null}
 */
function safeContext() {
  try {
    return getContext();
  } catch {
    return null;
  }
}

/**
 * The NEXTCOMPILE_CACHE KV binding, if env has one. env is the app's own
 * binding map, so the value is checked, not trusted: a binding of another
 * kind under that name disables tier 2 instead of throwing.
 * @param {WorkerEnv | undefined} env
 * @returns {CacheKV | null}
 */
function cacheKV(env) {
  const v = env?.["NEXTCOMPILE_CACHE"];
  if (typeof v !== "object" || v === null) return null;
  if (!("get" in v && "put" in v && "delete" in v)) return null;
  if (typeof v.get !== "function" || typeof v.put !== "function" || typeof v.delete !== "function") return null;
  // Checked above: get/put/delete are functions; their signatures are KV's.
  return /** @type {CacheKV} */ (v);
}
