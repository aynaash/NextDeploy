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
//   stale timestamp under kv:"rev:<path>" / "revTag:<tag>" so other Worker
//   instances on the same deployment see the invalidation. The dispatcher
//   consults isStale() before serving a cached SSG/ISR asset.
//
// Both tiers are best-effort. True global cache invalidation requires the
// ISR revalidator (Queue + consumer worker + R2 rewrite) which is a
// separate milestone — this module is the API surface plus the local
// correctness layer.

import { getContext } from "./context.mjs";

/**
 * The subset of a Workers KV namespace this module calls.
 * @typedef {object} CacheKV
 * @property {(key: string, type?: "json") => Promise<unknown>} get
 * @property {(key: string, value: string, options?: { expirationTtl?: number }) => Promise<unknown>} put
 * @property {(key: string) => Promise<unknown>} delete
 */

/**
 * @typedef {object} CacheEnv
 * @property {CacheKV} [NEXTCOMPILE_CACHE]
 */

/**
 * The request-context fields this module reads; context.mjs's
 * createRequestContext builds an object with this shape.
 * @typedef {object} CacheContext
 * @property {CacheEnv} [env]
 * @property {string[]} [revalidatedPaths]
 * @property {string[]} [revalidatedTags]
 * @property {{ waitUntil(promise: Promise<unknown>): void } | null} [workerCtx]
 */

// ── Tier 1: in-memory maps ───────────────────────────────────────────────────

// Time-boxed stale markers: path/tag → epoch-ms when it was revalidated. A
// route marker counts for STALE_WINDOW_MS and then self-clears. Without the
// window a single revalidatePath() poisoned the route for the entire lifetime
// of the warm isolate, turning stale-while-revalidate into a permanent miss.
const STALE_WINDOW_MS = 60 * 1000;
// Each map holds at most this many keys; the oldest is dropped first. Paths
// and tags can come from user input (revalidatePath(`/post/${id}`)), so an
// unbounded map is an isolate-wide memory leak shared by every user.
const MAX_MARKERS = 10_000;
// unstable_cache entries kept per isolate (least recently used dropped first).
const MAX_MEMO_ENTRIES = 1_000;
// How long KV keeps a revalidation marker.
const KV_MARKER_TTL_S = 24 * 60 * 60;

/** @type {Map<string, number>} path → revalidatedAt */
const staleRoutes = new Map();
/** @type {Map<string, number>} tag → revalidatedAt */
const staleTags = new Map();
/** @type {Map<string, number>} path → when this isolate last re-rendered it */
const clearedRoutes = new Map();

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
 * markStale records a revalidation marker.
 * @param {Map<string, number>} map
 * @param {string} key
 */
function markStale(map, key) {
  setBounded(map, key, Date.now(), MAX_MARKERS);
}

/**
 * activeMarker returns when key was marked stale if that is still inside the
 * window, clearing it once the window has passed so the marker self-heals.
 * @param {Map<string, number>} map
 * @param {string} key
 * @param {number} nowMs
 * @returns {number | undefined}
 */
function activeMarker(map, key, nowMs) {
  const at = map.get(key);
  if (at === undefined) return undefined;
  if (nowMs - at > STALE_WINDOW_MS) {
    map.delete(key);
    return undefined;
  }
  return at;
}

// tagIndex is populated from the manifest (called from dispatcher.mjs) so
// revalidateTag can expand to its affected routes. Bounded by the manifest.
/** @type {Record<string, unknown>} */
let tagIndex = {};

/**
 * Called once at worker init with the manifest.isr map so tag-based
 * invalidation can fan out to the right paths.
 * @param {{ tags?: Record<string, unknown> } | null | undefined} manifestISR
 */
export function initCacheIndex(manifestISR) {
  tagIndex = manifestISR?.tags ?? {};
}

/**
 * Paths the manifest registered for tag.
 * @param {string} tag
 * @returns {string[]}
 */
function pathsForTag(tag) {
  const paths = Object.hasOwn(tagIndex, tag) ? tagIndex[tag] : undefined;
  if (!Array.isArray(paths)) return [];
  return paths.filter((p) => typeof p === "string");
}

// ── Public API matching next/cache ───────────────────────────────────────────

/**
 * revalidatePath marks the given path as stale in the local cache and (if
 * KV binding is available) writes a global stale marker. Next's second
 * argument ("page" | "layout") may be passed and is not acted on: only the
 * exact path is marked.
 * @param {string} path
 * @returns {Promise<void>}
 */
export async function revalidatePath(path) {
  if (!path) return;
  markStale(staleRoutes, path);
  const ctx = safeContext();
  ctx?.revalidatedPaths?.push(path);
  await persistToKV(ctx, `rev:${path}`);
}

/**
 * revalidateTag expands to every path registered with the tag at build
 * time and marks each as stale.
 * @param {string} tag
 * @returns {Promise<void>}
 */
export async function revalidateTag(tag) {
  if (!tag) return;
  markStale(staleTags, tag);
  const ctx = safeContext();
  ctx?.revalidatedTags?.push(tag);
  await persistToKV(ctx, `revTag:${tag}`);
  for (const path of pathsForTag(tag)) {
    markStale(staleRoutes, path);
    ctx?.revalidatedPaths?.push(path);
    await persistToKV(ctx, `rev:${path}`);
  }
}

/**
 * Parse a KV marker value (an epoch-ms string). A marker that exists but is
 * not a number is treated as "just now", so it still counts as stale.
 * @param {unknown} value
 * @returns {number} 0 when there is no marker
 */
function markerTime(value) {
  if (value === null || value === undefined) return 0;
  const n = Number(value);
  return Number.isFinite(n) && n > 0 ? n : Number.MAX_SAFE_INTEGER;
}

/**
 * isStale is consulted by the dispatcher before returning a cached SSG/ISR
 * asset. Checks both tiers so a revalidation from any worker instance is
 * visible to any other instance (within KV consistency). A tag marker only
 * counts until the path has been re-rendered after it: the tag marker itself
 * stays (other paths share the tag), the per-path "cleared" time moves on.
 * @param {string} path
 * @param {string[] | undefined} tags
 * @param {CacheEnv | undefined} env
 * @returns {Promise<boolean>}
 */
export async function isStale(path, tags, env) {
  const now = Date.now();
  const tagList = Array.isArray(tags) ? tags : [];
  if (activeMarker(staleRoutes, path, now) !== undefined) return true;
  const clearedHere = clearedRoutes.get(path) ?? 0;
  for (const t of tagList) {
    const at = activeMarker(staleTags, t, now);
    if (at !== undefined && at > clearedHere) return true;
  }

  const kv = env?.NEXTCOMPILE_CACHE;
  if (!kv) return false;
  if (await kv.get(`rev:${path}`)) return true;
  /** @type {number | undefined} */
  let cleared;
  for (const t of tagList) {
    const tagAt = markerTime(await kv.get(`revTag:${t}`));
    if (tagAt === 0) continue;
    cleared ??= Math.max(clearedHere, markerTime(await kv.get(`clr:${path}`)));
    if (tagAt > cleared) return true;
  }
  return false;
}

/**
 * clearStale records that an ISR route has been re-rendered and written back
 * to R2, so the markers that made it stale stop applying to it.
 * @param {string} path
 * @param {string[] | undefined} tags
 * @param {CacheEnv | undefined} env
 * @returns {Promise<void>}
 */
export async function clearStale(path, tags, env) {
  const now = Date.now();
  staleRoutes.delete(path);
  setBounded(clearedRoutes, path, now, MAX_MARKERS);
  const kv = env?.NEXTCOMPILE_CACHE;
  if (!kv) return;
  try {
    await kv.delete(`rev:${path}`);
    if (Array.isArray(tags) && tags.length > 0) {
      await kv.put(`clr:${path}`, String(now), { expirationTtl: KV_MARKER_TTL_S });
    }
  } catch (err) {
    // Non-fatal: tier 1 has already cleared this isolate.
    console.warn("[nextcompile cache] clearing KV stale markers failed", path, err);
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
    const keyHash = await sha256Hex(`${fixedKey}-${JSON.stringify(args)}`);
    const hit = memoCache.get(keyHash);
    if (hit && isCacheHitUsable(hit.at, revalidate, tags)) {
      setBounded(memoCache, keyHash, hit, MAX_MEMO_ENTRIES);
      return /** @type {R} */ (readEntry(hit));
    }

    const ctx = safeContext();
    const kv = ctx?.env?.NEXTCOMPILE_CACHE;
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

    const value = await fn(...args);
    const at = Date.now();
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
      // Cloudflare KV enforces a minimum TTL of 60 seconds.
      const ttl = typeof revalidate === "number" && revalidate >= 60 ? revalidate : 3600;
      const stored = json === undefined ? `{"at":${String(at)}}` : `{"value":${json},"at":${String(at)}}`;
      const write = kv.put(kvKey, stored, { expirationTtl: ttl }).catch((/** @type {unknown} */ err) => {
        console.warn("[nextcompile cache] unstable_cache KV write failed", err);
      });
      ctx.workerCtx?.waitUntil(write);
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
  for (const t of tags) {
    const tagAt = staleTags.get(t);
    if (tagAt !== undefined && tagAt >= at) return false;
  }
  if (typeof revalidate !== "number") return true;
  return Date.now() - at < revalidate * 1000;
}

// ── Tier 2: KV binding persistence ───────────────────────────────────────────

/**
 * @param {CacheContext | null} ctx
 * @param {string} key
 * @returns {Promise<void>}
 */
async function persistToKV(ctx, key) {
  const kv = ctx?.env?.NEXTCOMPILE_CACHE;
  if (!kv) return;
  try {
    await kv.put(key, String(Date.now()), { expirationTtl: KV_MARKER_TTL_S });
  } catch (err) {
    // KV put failures are non-fatal; tier 1 is still in effect on this isolate.
    console.warn("[nextcompile cache] writing KV stale marker failed", key, err);
  }
}

/**
 * The active request context, or null outside a request.
 * @returns {CacheContext | null}
 */
function safeContext() {
  /** @type {unknown} */
  let ctx;
  try {
    ctx = getContext();
  } catch {
    return null;
  }
  if (!isContextObject(ctx)) return null;
  // context.mjs createRequestContext builds every request context; this
  // module only reads the fields CacheContext names, each optionally.
  return ctx;
}

/**
 * @param {unknown} v
 * @returns {v is CacheContext}
 */
function isContextObject(v) {
  return typeof v === "object" && v !== null;
}
