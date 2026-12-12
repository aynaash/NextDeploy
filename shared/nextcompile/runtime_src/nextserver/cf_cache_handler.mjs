// @ts-check
// Cloudflare-backed Next.js CacheHandler for NextNodeServer.
//
// Implements Next.js's official incrementalCache CacheHandler contract:
//   - get(key, ctx)
//   - set(key, data, ctx)
//   - revalidateTag(tags)
//
// Storage tiers:
//   L1: In-isolate Map (instant hits during warm isolate lifetime)
//   L2: R2 (env.ASSETS under `_nextdeploy/cache/<cacheVersion>/<key>.json`;
//       cacheVersion is manifest.cacheVersion, the build's assetVersion plus a
//       BUILD_ID hash, so a server-code change never reads the old code's
//       entries)
//       with background ctx.waitUntil writes so responses never wait on R2 PUT.
//   Tag index: In-memory Map + optional KV (env.NEXTCOMPILE_CACHE) timestamps
//       under `tag:<name>` so revalidateTag works across Worker isolates.
//
// Module state (L1 and the local tag map) lives per isolate: it is shared by
// every request the isolate serves, concurrently, and lost when the isolate
// is evicted. Both are bounded, and both only ever make a read *miss* sooner:
// R2 holds the entries and KV holds the cross-isolate tag timestamps.

import { Buffer as NodeBuffer } from "node:buffer";

// eslint-disable-next-line @typescript-eslint/no-unsafe-assignment -- @cloudflare/workers-types declares a global `var Buffer: any` that shadows @types/node's typed Buffer value (so this import is `any`); BufferConstructor is @types/node's own type for it.
const Buffer = /** @type {BufferConstructor} */ (NodeBuffer);

const MAX_L1_ENTRIES = 256;
const MAX_L1_BYTES = 16 * 1024 * 1024;
// Object-graph nodes the L1 size estimate walks before calling an entry too
// big to keep in memory (it still goes to R2).
const MAX_ESTIMATE_NODES = 100_000;
const MAX_LOCAL_TAGS = 4096;
// KV marker reads are remembered per isolate this long. Every request to a
// tagged entry or a fast-path page reads markers; KV bills each read and
// rate-limits a hot key, and a revalidation is not seen sooner than KV's own
// propagation (up to 60 s) anyway. Revalidations made in this isolate skip
// the memo (local maps, and the write forgets the memoized read).
const MARKER_MEMO_TTL_MS = 5_000;
const MAX_MARKER_MEMO = 1024;
// When KV cannot be read (an outage, or the daily read quota spent), an entry
// written within this window is still served; an older one misses and is
// re-rendered once, then is young again. A failed read must not invalidate
// every entry on every request: that turns a KV outage into a full re-render
// (and an R2 write) per request.
const KV_FAILURE_GRACE_MS = 5 * 60_000;
// Next.js writes an entry's tags (explicit and implicit `_N_T_/…`) into this
// header of APP_PAGE / APP_ROUTE / PAGES values (NEXT_CACHE_TAGS_HEADER).
const NEXT_CACHE_TAGS_HEADER = "x-next-cache-tags";

/**
 * A cached value as Next.js hands it to set(): APP_PAGE, APP_ROUTE, PAGES,
 * FETCH, REDIRECT or IMAGE. Only the fields this handler reads are named.
 *
 * @typedef {{
 *   kind?: unknown,
 *   html?: unknown,
 *   rscData?: unknown,
 *   segmentData?: unknown,
 *   body?: unknown,
 *   buffer?: unknown,
 *   headers?: unknown,
 *   [field: string]: unknown,
 * }} CacheValue
 */

/**
 * @typedef {object} CacheEntry
 * @property {CacheValue | null} value
 * @property {number} lastModified
 * @property {string[]} tags
 * @property {unknown} [cacheControl] Next 16 stores the entry's revalidate/expire with it.
 */

/** @typedef {{ entry: CacheEntry, bytes: number }} L1Slot */

/**
 * The parts of Next's get() context this handler reads.
 *
 * @typedef {{ kind?: unknown, kindHint?: unknown, fetchCache?: unknown, tags?: unknown, softTags?: unknown, isFallback?: unknown }} GetContext
 */

/**
 * The parts of Next's set() context this handler reads.
 *
 * @typedef {{ tags?: unknown, fetchCache?: unknown, cacheControl?: unknown, revalidate?: unknown }} SetContext
 */

/** @typedef {{ value: CacheValue | null, lastModified: number, cacheControl?: unknown }} CacheResult */

/**
 * The parts of an R2 object (or a test fake) this handler reads.
 *
 * @typedef {object} R2ObjectLike
 * @property {(() => Promise<string>) | undefined} [text]
 * @property {(() => Promise<unknown>) | undefined} [json]
 * @property {(() => Promise<ArrayBuffer>) | undefined} [arrayBuffer]
 * @property {ReadableStream | string | ArrayBuffer | Uint8Array | null | undefined} [body]
 * @property {Record<string, string> | undefined} [customMetadata]
 * @property {unknown} [uploaded]
 */

/**
 * @typedef {object} R2Like
 * @property {(key: string) => Promise<R2ObjectLike | null>} get
 * @property {((key: string) => Promise<unknown>) | undefined} [head] metadata only (R2 bindings have it)
 * @property {((key: string, value: string, options?: object) => Promise<unknown>) | undefined} [put]
 */

/**
 * @typedef {object} KVLike
 * @property {(key: string) => Promise<string | null>} get
 * @property {(key: string, value: string, options?: { expirationTtl?: number }) => Promise<unknown>} put
 */

/** @typedef {{ ASSETS?: R2Like | undefined, NEXTCOMPILE_CACHE?: KVLike | undefined }} CacheEnv */

/** @typedef {{ waitUntil: (p: Promise<unknown>) => void }} WaitUntilContext */

/**
 * @type {typeof globalThis & {
 *   __nextdeployEnv?: CacheEnv | null | undefined,
 *   __nextdeployWorkerCtxALS?: { getStore: () => unknown } | undefined,
 *   __nextdeployAssetVersion?: string | undefined,
 *   __nextdeployCacheVersion?: string | undefined,
 *   __nextdeployVFS?: { files: Record<string, string> } | undefined,
 * }}
 */
const g = globalThis;

/** @type {Map<string, L1Slot>} */
const l1Cache = new Map();
/**
 * Page paths this isolate saw re-rendered over an existing entry (a Pages
 * res.revalidate). Bounded like the tag map; KV holds the durable copy.
 * @type {Set<string>}
 */
const localRevalidatedPages = new Set();
/** @type {Map<string, number>} tag -> revalidatedAt (ms), insertion-ordered */
const localTagRevalidatedAt = new Map();
let l1Bytes = 0;
// The newest revalidatedAt dropped from localTagRevalidatedAt to keep it
// bounded. A tagged entry older than this may belong to a dropped tag, so it
// counts as invalidated (a miss, never a stale hit).
let evictedTagFloor = 0;

/**
 * @param {unknown} v
 * @returns {v is Record<string, unknown>}
 */
function isRecord(v) {
  return typeof v === "object" && v !== null;
}

/**
 * @param {unknown} v
 * @returns {v is unknown[]}
 */
function isArray(v) {
  return Array.isArray(v);
}

/**
 * @param {unknown} v
 * @returns {string[]}
 */
function stringList(v) {
  if (!isArray(v)) return [];
  /** @type {string[]} */
  const out = [];
  for (const x of v) {
    if (typeof x === "string" && x !== "") out.push(x);
  }
  return out;
}

/**
 * Approximate in-memory size of a cache value: every string, byte buffer,
 * array, Map and object field it holds. Cycles are counted once. A graph past
 * MAX_ESTIMATE_NODES returns Infinity so it is never held in L1.
 *
 * @param {unknown} root
 * @returns {number}
 */
function estimateValueBytes(root) {
  let bytes = 256;
  let nodes = 0;
  /** @type {Set<object>} */
  const seen = new Set();
  /** @type {unknown[]} */
  const stack = [root];
  while (stack.length > 0) {
    if (++nodes > MAX_ESTIMATE_NODES) return Number.POSITIVE_INFINITY;
    const v = stack.pop();
    if (typeof v === "string") {
      bytes += v.length * 2;
    } else if (ArrayBuffer.isView(v) || v instanceof ArrayBuffer) {
      bytes += v.byteLength;
    } else if (isRecord(v)) {
      if (seen.has(v)) continue;
      seen.add(v);
      bytes += 32;
      if (v instanceof Map || v instanceof Set) {
        for (const item of v) stack.push(item);
      } else if (Array.isArray(v)) {
        for (const item of v) stack.push(item);
      } else {
        for (const k of Object.keys(v)) {
          bytes += k.length * 2;
          stack.push(v[k]);
        }
      }
    } else {
      bytes += 8;
    }
  }
  return bytes;
}

/** @param {string} key */
function l1Delete(key) {
  const existing = l1Cache.get(key);
  if (!existing) return;
  l1Bytes = Math.max(0, l1Bytes - existing.bytes);
  l1Cache.delete(key);
}

/**
 * @param {string} key
 * @returns {CacheEntry | undefined}
 */
function l1Get(key) {
  const slot = l1Cache.get(key);
  if (!slot) return undefined;
  // Refresh recency for LRU eviction.
  l1Cache.delete(key);
  l1Cache.set(key, slot);
  return slot.entry;
}

/**
 * @param {string} key
 * @param {CacheEntry} entry
 */
function l1Set(key, entry) {
  l1Delete(key);
  const sz = estimateValueBytes(entry.value);
  // Do not cache single entries larger than the entire L1 byte budget.
  if (sz > MAX_L1_BYTES) return;
  while (l1Cache.size >= MAX_L1_ENTRIES || (l1Cache.size > 0 && l1Bytes + sz > MAX_L1_BYTES)) {
    const oldestKey = l1Cache.keys().next().value;
    if (oldestKey === undefined) break;
    l1Delete(oldestKey);
  }
  l1Cache.set(key, { entry, bytes: sz });
  l1Bytes += sz;
}

/**
 * @param {string} tag
 * @param {number} at
 */
function recordLocalTag(tag, at) {
  localTagRevalidatedAt.delete(tag);
  localTagRevalidatedAt.set(tag, at);
  while (localTagRevalidatedAt.size > MAX_LOCAL_TAGS) {
    const oldest = localTagRevalidatedAt.entries().next().value;
    if (oldest === undefined) break;
    localTagRevalidatedAt.delete(oldest[0]);
    evictedTagFloor = Math.max(evictedTagFloor, oldest[1]);
  }
}

/**
 * The KV key of a tag revalidation: one key per tag, shared by every deploy,
 * never expiring. A rollback must see the revalidations made while the newer
 * deploy was live (its own cached entries predate them), and entries and
 * prerenders are compared by time, so a revalidation from before a deploy
 * does not touch that deploy's newer entries. Growth: one small key per
 * distinct tag the app ever revalidates (its path tags plus any per-record
 * tags such as "post-123").
 *
 * @param {string} tag
 * @returns {string}
 */
function tagMarkerKey(tag) {
  return `tag:${tag}`;
}

/**
 * The KV key of "this page was revalidated on demand since the deploy":
 * scoped to the deploy, whose prerendered R2 HTML it outdates. It never
 * expires, like a tag marker: once it is gone the fast path serves the
 * build-time HTML the revalidation replaced, and KV cannot tell a deploy
 * that is still live from one that is not. Growth: one small key per page
 * revalidated on demand per deploy (res.revalidate or Next's
 * x-prerender-revalidate; revalidatePath / revalidateTag use tag markers).
 *
 * @param {string} pagePath
 * @returns {string}
 */
function pageMarkerKey(pagePath) {
  const version = currentCacheVersion();
  return version ? `rv:${version}:${pagePath}` : `rv:${pagePath}`;
}

/**
 * The running build's cache scope: manifest.cacheVersion (assetVersion plus a
 * BUILD_ID hash), or the assetVersion when the manifest predates it.
 *
 * @returns {string}
 */
function currentCacheVersion() {
  const cacheVersion = g.__nextdeployCacheVersion ?? "";
  return cacheVersion !== "" ? cacheVersion : (g.__nextdeployAssetVersion ?? "");
}

/** @typedef {{ ok: true, value: string | null } | { ok: false }} MarkerRead */

/** @type {Map<string, { at: number, read: Promise<MarkerRead> }>} insertion-ordered */
const markerReads = new Map();

/**
 * A KV marker, read at most once per key per MARKER_MEMO_TTL_MS in this
 * isolate. A failed read is remembered too: under a spent quota, retrying on
 * every request only spends more.
 *
 * @param {KVLike} kv
 * @param {string} key
 * @returns {Promise<MarkerRead>}
 */
function readMarker(kv, key) {
  const now = Date.now();
  const memo = markerReads.get(key);
  if (memo && now - memo.at < MARKER_MEMO_TTL_MS) return memo.read;
  /** @type {Promise<MarkerRead>} */
  const read = Promise.resolve()
    .then(() => kv.get(key))
    .then(
      /** @returns {MarkerRead} */
      (value) => ({ ok: true, value }),
      /** @returns {MarkerRead} */
      (/** @type {unknown} */ err) => {
        console.error(
          "[nextcompile cacheHandler] KV marker read FAILED (outage or quota spent?): revalidations stay unseen until KV recovers",
          key,
          err,
        );
        return { ok: false };
      },
    );
  markerReads.delete(key);
  markerReads.set(key, { at: now, read });
  while (markerReads.size > MAX_MARKER_MEMO) {
    const oldest = markerReads.keys().next().value;
    if (oldest === undefined) break;
    markerReads.delete(oldest);
  }
  return read;
}

/**
 * Remember that a page was revalidated on demand: the deploy's prerendered
 * R2 HTML is stale from now on, so the driver's fast path must leave the page
 * to Next.
 *
 * @param {string} pagePath
 * @param {CacheEnv} env
 */
async function recordPageRevalidated(pagePath, env) {
  localRevalidatedPages.delete(pagePath);
  localRevalidatedPages.add(pagePath);
  while (localRevalidatedPages.size > MAX_LOCAL_TAGS) {
    const oldest = localRevalidatedPages.values().next().value;
    if (oldest === undefined) break;
    localRevalidatedPages.delete(oldest);
  }
  const kv = env.NEXTCOMPILE_CACHE;
  if (!kv) return;
  await writePageMarker(kv, pagePath);
}

/**
 * Write a page marker. Its value is when it was written.
 *
 * @param {KVLike} kv
 * @param {string} pagePath
 */
async function writePageMarker(kv, pagePath) {
  const key = pageMarkerKey(pagePath);
  markerReads.delete(key);
  const put = Promise.resolve()
    .then(() => kv.put(key, String(Date.now())))
    .catch((/** @type {unknown} */ err) => {
      console.error("[nextcompile cacheHandler] KV page revalidation write failed", pagePath, err);
    });
  await runInBackground(put);
}

/**
 * Whether a page was revalidated on demand since the deploy. A failed KV
 * read counts as revalidated: a needless render, never stale HTML.
 *
 * @param {string} pagePath
 * @param {CacheEnv} env
 * @returns {Promise<boolean>}
 */
async function pageRevalidated(pagePath, env) {
  if (localRevalidatedPages.has(pagePath)) return true;
  const kv = env.NEXTCOMPILE_CACHE;
  if (!kv) return false;
  const read = await readMarker(kv, pageMarkerKey(pagePath));
  if (!read.ok) return true;
  return read.value !== null;
}

/**
 * Record an on-demand revalidation of a page (Pages res.revalidate, which
 * revalidates no tag). The driver calls it from Next's revalidate hook and
 * for requests carrying Next's x-prerender-revalidate header.
 *
 * @param {string} pagePath the page path, basePath and query removed
 * @param {CacheEnv} [env]
 * @returns {Promise<void>}
 */
export async function markPageRevalidated(pagePath, env = getEnv()) {
  const path = pagePath.replace(/\/+$/, "") || "/";
  await recordPageRevalidated(path, env);
}

/** @returns {CacheEnv} */
function getEnv() {
  return g.__nextdeployEnv ?? {};
}

/**
 * @param {unknown} v
 * @returns {v is WaitUntilContext}
 */
function hasWaitUntil(v) {
  return isRecord(v) && typeof v["waitUntil"] === "function";
}

/**
 * The current request's Worker ctx, from the driver's AsyncLocalStorage.
 * There is deliberately no global fallback: a ctx left on globalThis belongs
 * to whichever request set it last, and a write handed to that request's
 * waitUntil can be dropped when it finishes. No store means the caller
 * awaits the write itself.
 *
 * @returns {WaitUntilContext | null}
 */
function getWorkerCtx() {
  const als = g.__nextdeployWorkerCtxALS;
  if (als && typeof als.getStore === "function") {
    const store = als.getStore();
    if (hasWaitUntil(store)) return store;
  }
  return null;
}

/**
 * Keep the isolate alive for a background write, or wait for it when there
 * is no request context.
 *
 * @param {Promise<unknown>} p
 */
async function runInBackground(p) {
  const workerCtx = getWorkerCtx();
  if (workerCtx) {
    workerCtx.waitUntil(p);
  } else {
    await p;
  }
}

/**
 * @param {string} key
 * @param {string} cacheVersion
 */
function cacheObjectKey(key, cacheVersion) {
  const clean = key.replace(/^\/+/, "");
  const prefix = cacheVersion ? `_nextdeploy/cache/${cacheVersion}` : "_nextdeploy/cache";
  return `${prefix}/${clean}.json`;
}

/**
 * @param {string} relPath
 * @param {string} assetVersion
 */
function releaseAssetKey(relPath, assetVersion) {
  const clean = relPath.replace(/^\/+/, "");
  return assetVersion ? `_nextdeploy/releases/${assetVersion}/${clean}` : clean;
}

/** @param {Uint8Array} bytes */
function bytesToBase64(bytes) {
  return Buffer.from(bytes.buffer, bytes.byteOffset, bytes.byteLength).toString("base64");
}

/**
 * @param {unknown} value
 * @returns {unknown}
 */
function serializeBinary(value) {
  if (value instanceof Uint8Array) {
    return { __ndType: "Buffer", base64: bytesToBase64(value) };
  }
  return value;
}

/**
 * Turn a persisted binary field back into a Buffer. Accepts this handler's
 * `{ __ndType: "Buffer" }` form and the `{ type: "Buffer", data: [...] }`
 * form JSON.stringify gives a Buffer (how older versions stored APP_ROUTE
 * bodies). With `numericKeys`, a `{ "0": n, "1": n }` object (a Uint8Array
 * through JSON.stringify) is bytes too.
 *
 * @param {unknown} value
 * @param {boolean} numericKeys
 * @returns {unknown}
 */
function reviveBinary(value, numericKeys) {
  if (Buffer.isBuffer(value)) {
    return value;
  }
  if (value instanceof Uint8Array) {
    return Buffer.from(value.buffer, value.byteOffset, value.byteLength);
  }
  if (!isRecord(value)) {
    return value;
  }
  if (value["__ndType"] === "Buffer" && typeof value["base64"] === "string") {
    return Buffer.from(value["base64"], "base64");
  }
  const data = value["data"];
  if (value["type"] === "Buffer" && isArray(data)) {
    return Buffer.from(data.map(Number));
  }
  if (!numericKeys) return value;
  // An empty Uint8Array goes through JSON.stringify as `{}`, so in a field
  // that only ever holds bytes, no keys at all is empty bytes.
  const keys = Object.keys(value);
  if (keys.every((k, idx) => k === String(idx))) {
    return Buffer.from(keys.map((k) => Number(value[k])));
  }
  return value;
}

/**
 * The binary field of each value kind: APP_ROUTE bodies and IMAGE buffers
 * are Buffers, as is APP_PAGE's rscData.
 *
 * @param {CacheValue} value
 * @returns {string | undefined}
 */
function binaryFieldOf(value) {
  if (value.kind === "APP_ROUTE") return "body";
  if (value.kind === "IMAGE") return "buffer";
  return undefined;
}

/**
 * @param {CacheValue | null} value
 * @returns {unknown}
 */
function serializeCacheValue(value) {
  if (!value) return value;
  /** @type {CacheValue} */
  const out = { ...value };
  if (out.rscData != null) {
    out.rscData = serializeBinary(out.rscData);
  }
  const field = binaryFieldOf(out);
  if (field !== undefined && out[field] != null) {
    out[field] = serializeBinary(out[field]);
  }
  const seg = out.segmentData;
  if (seg instanceof Map) {
    /** @type {[unknown, unknown][]} */
    const entries = [];
    for (const [k, v] of /** @type {Map<unknown, unknown>} */ (seg)) {
      entries.push([k, serializeBinary(v)]);
    }
    out.segmentData = { __ndType: "Map", entries };
  }
  return out;
}

/**
 * @param {unknown} value
 * @returns {CacheValue | null}
 */
function reviveCacheValue(value) {
  if (!isRecord(value)) return null;
  /** @type {CacheValue} */
  const out = { ...value };
  if (out.rscData != null) {
    out.rscData = reviveBinary(out.rscData, true);
  }
  const field = binaryFieldOf(out);
  if (field !== undefined && out[field] != null) {
    // Bodies and image buffers are always bytes, so a numeric-key object
    // (a Uint8Array body through JSON.stringify) is bytes here too.
    out[field] = reviveBinary(out[field], true);
  }
  const seg = out.segmentData;
  if (seg instanceof Map) {
    /** @type {Map<unknown, unknown>} */
    const revived = new Map();
    for (const [k, v] of seg.entries()) {
      revived.set(k, reviveBinary(v, true));
    }
    out.segmentData = revived;
  } else if (isRecord(seg) && seg["__ndType"] === "Map" && isArray(seg["entries"])) {
    /** @type {Map<unknown, unknown>} */
    const revived = new Map();
    for (const pair of seg["entries"]) {
      if (isArray(pair)) {
        revived.set(pair[0], reviveBinary(pair[1], true));
      }
    }
    out.segmentData = revived;
  } else if (seg !== undefined) {
    // Guard against stale legacy R2 JSON entries where Map serialized to `{}`.
    out.segmentData = undefined;
  }
  return out;
}

/**
 * The tags Next.js wrote into a value's x-next-cache-tags header.
 *
 * @param {unknown} value
 * @returns {string[]}
 */
function headerTagsOf(value) {
  if (!isRecord(value) || !isRecord(value["headers"])) return [];
  const raw = value["headers"][NEXT_CACHE_TAGS_HEADER];
  if (typeof raw !== "string" || raw === "") return [];
  return raw.split(",").filter((t) => t !== "");
}

/**
 * @param {...string[]} lists
 * @returns {string[]}
 */
function unionTags(...lists) {
  return [...new Set(lists.flat())];
}

/**
 * A build output file from the VFS: `<distDir>/server/<router>/<clean><ext>`
 * (".next/server/app/blog.meta", ".next/server/pages/blog/x.json"). The VFS
 * is keyed relative to the standalone root, so a monorepo app's files sit
 * under its own folder ("apps/web/.next/..."): any key ending in the path
 * matches.
 *
 * @param {"app" | "pages"} router
 * @param {string} clean
 * @param {string} ext
 * @returns {string | undefined}
 */
function readBuildFileFromVFS(router, clean, ext) {
  const files = g.__nextdeployVFS?.files;
  if (!files) return undefined;
  const exactKey = `.next/server/${router}/${clean}${ext}`;
  let raw = Object.prototype.hasOwnProperty.call(files, exactKey) ? files[exactKey] : undefined;
  if (raw === undefined) {
    const suffix = `/server/${router}/${clean}${ext}`;
    for (const k of Object.keys(files)) {
      if (k.endsWith(suffix)) {
        raw = files[k];
        break;
      }
    }
  }
  return typeof raw === "string" ? raw : undefined;
}

/**
 * A JSON object file from the VFS (see readBuildFileFromVFS); null when it
 * is absent or not a JSON object.
 *
 * @param {"app" | "pages"} router
 * @param {string} clean
 * @param {string} ext
 * @returns {Record<string, unknown> | null}
 */
function readBuildJSONFromVFS(router, clean, ext) {
  const raw = readBuildFileFromVFS(router, clean, ext);
  if (!raw) return null;
  try {
    /** @type {unknown} */
    const parsed = JSON.parse(raw);
    return isRecord(parsed) ? parsed : null;
  } catch {
    return null;
  }
}

/**
 * @param {string} clean
 * @returns {Record<string, unknown> | null}
 */
function readRouteMetaFromVFS(clean) {
  return readBuildJSONFromVFS("app", clean, ".meta");
}

/**
 * @param {R2ObjectLike | null | undefined} obj
 * @returns {Promise<string>}
 */
async function readR2Text(obj) {
  if (!obj) return "";
  if (typeof obj.text === "function") return await obj.text();
  if (typeof obj.body === "string") return obj.body;
  return await new Response(obj.body ?? null).text();
}

/**
 * @param {R2ObjectLike | null | undefined} obj
 * @returns {Promise<Buffer | undefined>}
 */
async function readR2Buffer(obj) {
  if (!obj) return undefined;
  if (typeof obj.arrayBuffer === "function") {
    return Buffer.from(await obj.arrayBuffer());
  }
  if (typeof obj.body === "string") {
    return Buffer.from(obj.body, "utf8");
  }
  return Buffer.from(await new Response(obj.body ?? null).arrayBuffer());
}

/**
 * @param {R2ObjectLike} obj
 * @returns {Promise<unknown>}
 */
async function readR2JSON(obj) {
  if (typeof obj.json === "function") return await obj.json();
  /** @type {unknown} */
  const parsed = JSON.parse(await readR2Text(obj));
  return parsed;
}

/**
 * A tag's revalidatedAt in KV: 0 when it was never revalidated, null when KV
 * could not be read.
 *
 * @param {KVLike} kv
 * @param {string} tag
 * @returns {Promise<number | null>}
 */
async function kvTagRevalidatedAt(kv, tag) {
  const read = await readMarker(kv, tagMarkerKey(tag));
  if (!read.ok) return null;
  return read.value ? Number(read.value) || 0 : 0;
}

/**
 * What a failed KV read means: "invalidate" (the fast path: Next answers
 * instead), or "grace" (CacheHandler.get: only an entry older than
 * KV_FAILURE_GRACE_MS misses, so an outage costs one re-render per entry per
 * window, not one per request).
 *
 * @typedef {"invalidate" | "grace"} KVFailurePolicy
 */

/**
 * @param {string[]} tags
 * @param {number} lastModified
 * @param {CacheEnv} env
 * @param {KVFailurePolicy} [onKVFailure]
 * @returns {Promise<boolean>}
 */
async function isEntryInvalidatedByTags(tags, lastModified, env, onKVFailure = "grace") {
  if (tags.length === 0) return false;
  const lm = lastModified || 0;
  if (lm < evictedTagFloor) return true;
  for (const tag of tags) {
    const localAt = localTagRevalidatedAt.get(tag) ?? 0;
    if (localAt > lm) return true;
  }
  const kv = env.NEXTCOMPILE_CACHE;
  if (!kv) return false;
  const remote = await Promise.all(tags.map(async (tag) => /** @type {const} */ ([tag, await kvTagRevalidatedAt(kv, tag)])));
  let invalidated = false;
  let failed = false;
  for (const [tag, at] of remote) {
    if (at === null) failed = true;
    else if (at > lm) {
      invalidated = true;
      recordLocalTag(tag, at);
    }
  }
  if (invalidated || !failed) return invalidated;
  // KV may hold a revalidation we cannot see.
  return onKVFailure === "invalidate" || !(Date.now() - lm < KV_FAILURE_GRACE_MS);
}

/**
 * The implicit tags Next gives a static App Router page at `pathname`
 * (getImplicitTags in next/dist/server/lib/implicit-tags.js): every layout
 * up the path, the page, and the path itself, with "/" and "/index" paired.
 *
 * @param {string} pathname
 * @returns {string[]}
 */
function derivedPageTags(pathname) {
  const page = pathname === "/" ? "/page" : `${pathname.replace(/\/+$/, "")}/page`;
  const tags = ["/layout"];
  let end = page.indexOf("/", 1);
  for (;;) {
    if (end === -1) end = page.length;
    const cur = page.slice(0, end);
    tags.push(cur.endsWith("/page") ? cur : `${cur}/layout`);
    if (end === page.length) break;
    end = page.indexOf("/", end + 1);
  }
  tags.push(pathname);
  if (pathname === "/") tags.push("/index");
  return tags.map((t) => `_N_T_${t}`);
}

/**
 * Whether a build-time prerendered page was revalidated on demand
 * (revalidatePath / revalidateTag) since the deploy. The driver's pure-SSG
 * fast path serves R2 HTML without asking Next, so it must check first: once
 * any of the page's tags was revalidated, Next (through this CacheHandler)
 * owns the page. The tags come from the page's `.meta` (what Next stamped on
 * the prerender, dynamic-route templates included), else from its path.
 * A Pages res.revalidate revalidates no tag: the driver records it
 * (markPageRevalidated).
 *
 * @param {string} pathname
 * @param {CacheEnv} env
 * @param {number} [deployedAt] when this deploy was built (ms); tag
 *   revalidations before it are already in its HTML
 * @returns {Promise<boolean>}
 */
export async function prerenderRevalidated(pathname, env, deployedAt = 0) {
  if (await pageRevalidated(pathname, env)) return true;
  const clean = pathname === "/" ? "index" : pathname.replace(/^\/+/, "");
  const meta = readRouteMetaFromVFS(clean);
  const metaTags = headerTagsOf(meta);
  const tags = metaTags.length > 0 ? metaTags : derivedPageTags(pathname);
  // Tag markers are shared by every deploy: one revalidated after this
  // deploy was built outdates its HTML (deployedAt 0: any one does). A KV
  // read that fails leaves the page to Next.
  return await isEntryInvalidatedByTags(tags, deployedAt, env, "invalidate");
}

/**
 * @param {CacheEntry} entry
 * @returns {CacheResult}
 */
function toResult(entry) {
  /** @type {CacheResult} */
  const out = { value: entry.value, lastModified: entry.lastModified };
  if (entry.cacheControl !== undefined) out.cacheControl = entry.cacheControl;
  return out;
}

/**
 * Whether every byte field of a revived value is bytes: the kind's body or
 * buffer, rscData, and each segmentData value. One that is still an object
 * would reach the response or Next's RSC/prefetch path as "[object Object]".
 *
 * @param {CacheValue} value
 * @returns {boolean}
 */
function binaryFieldsRevived(value) {
  const field = binaryFieldOf(value);
  if (field !== undefined && value[field] != null && !Buffer.isBuffer(value[field])) return false;
  if (value.rscData != null && !Buffer.isBuffer(value.rscData)) return false;
  const seg = value.segmentData;
  if (seg instanceof Map) {
    for (const v of /** @type {Map<unknown, unknown>} */ (seg).values()) {
      if (!Buffer.isBuffer(v)) return false;
    }
  }
  return true;
}

/**
 * @param {unknown} raw
 * @returns {CacheEntry | null}
 */
function parseStoredEntry(raw) {
  if (!isRecord(raw)) return null;
  const value = reviveCacheValue(raw["value"]);
  // A binary field that is still not bytes after revival would reach the
  // response as "[object Object]": treat the entry as a miss so Next
  // regenerates it.
  if (value && !binaryFieldsRevived(value)) return null;
  /** @type {CacheEntry} */
  const entry = {
    value,
    lastModified: Number(raw["lastModified"]) || 0,
    tags: stringList(raw["tags"]),
  };
  if (raw["cacheControl"] !== undefined) entry.cacheControl = raw["cacheControl"];
  return entry;
}

/**
 * Next 16.4+ scopes response-cache keys by owner:
 * `/route-cache/<KIND>/<sha256>/$<page path>` (getRouteCacheKey). Older
 * versions use the page path itself.
 *
 * @param {string} key
 * @returns {{ kind: string | undefined, path: string } | null}
 */
function routePathOfKey(key) {
  const m = /^\/route-cache\/([A-Z_]+)\/[0-9a-f]+\/\$(\/.*)$/.exec(key);
  if (m) return { kind: m[1], path: m[2] ?? "/" };
  if (key.startsWith("/")) return { kind: undefined, path: key };
  return null;
}

/**
 * Which build-time prerender, if any, answers a lookup: an App Router page
 * (APP_PAGE), a Pages Router getStaticProps page (PAGES) or a prerendered
 * route handler (APP_ROUTE: robots.txt, sitemap.xml, icons, any
 * force-static or revalidating GET handler). Fetches and images have none.
 * The kind comes from Next's get() context (`kind`; `kindHint` before Next
 * 15) and, from Next 16.4, the key.
 *
 * @param {GetContext} ctx
 * @param {string | undefined} keyKind
 * @returns {"APP_PAGE" | "PAGES" | "APP_ROUTE" | null}
 */
function prerenderedKind(ctx, keyKind) {
  if (ctx.fetchCache) return null;
  if (ctx.kindHint === "fetch") return null;
  const hinted = ctx.kindHint === "pages" ? "PAGES" : ctx.kindHint === "app" ? "APP_PAGE" : undefined;
  const kind = ctx.kind ?? hinted ?? keyKind ?? "APP_PAGE";
  if (keyKind !== undefined && kind !== keyKind) return null;
  return kind === "APP_PAGE" || kind === "PAGES" || kind === "APP_ROUTE" ? kind : null;
}

export class CloudflareCacheHandler {
  /** @param {{ assetVersion?: string | undefined, cacheVersion?: string | undefined } & Record<string, unknown>} [options] */
  constructor(options = {}) {
    this.options = options;
    // assetVersion finds the build's R2 release files (prerendered pages);
    // cacheVersion scopes the entries this handler writes to the build's
    // server code.
    this.assetVersion = options.assetVersion ?? g.__nextdeployAssetVersion ?? "";
    this.cacheVersion = options.cacheVersion ?? options.assetVersion ?? currentCacheVersion();
  }

  /**
   * @param {string} key
   * @param {GetContext} [ctx]
   * @returns {Promise<CacheResult | null>}
   */
  async get(key, ctx = {}) {
    const env = getEnv();
    const ctxTags = unionTags(stringList(ctx.tags), stringList(ctx.softTags));
    // Set when a cached copy of this key was revalidated: the build-time
    // snapshot is older still, so it must not answer either.
    let invalidated = false;

    const l1 = l1Get(key);
    if (l1) {
      if (!(await isEntryInvalidatedByTags(unionTags(l1.tags, ctxTags), l1.lastModified, env))) {
        return toResult(l1);
      }
      l1Delete(key);
      invalidated = true;
    }

    const assets = env.ASSETS;
    if (!assets || typeof assets.get !== "function") return null;
    try {
      const obj = await assets.get(cacheObjectKey(key, this.cacheVersion));
      if (obj) {
        const parsed = parseStoredEntry(await readR2JSON(obj));
        if (parsed) {
          const tags = unionTags(parsed.tags, headerTagsOf(parsed.value), ctxTags);
          if (!(await isEntryInvalidatedByTags(tags, parsed.lastModified, env))) {
            l1Set(key, parsed);
            return toResult(parsed);
          }
          invalidated = true;
        }
      }
    } catch {
      // Fall through to build-time prerendered R2 lookup.
    }
    if (invalidated) return null;

    // Fallback for build-time pre-rendered SSG/ISR routes stored in R2
    // (_nextdeploy/releases/<assetVersion>/<route>.html, optional .rsc, and
    // Next.js 16 .segments/**/*.segment.rsc).
    // Serves HTML, client-side RSC Flight navigations, and segment prefetches
    // without hitting NoFallbackError or Missing SegmentData errors.
    // Pages Router getStaticProps pages are served the way Next's
    // FileSystemCache serves them: the R2 HTML plus the build's
    // server/pages/<route>.json props (in the VFS). Without this, every such
    // page re-ran getStaticProps on the Worker, where its build-time inputs
    // (files read from disk) do not exist. Prerendered route handlers are
    // the build's <route>.body (R2) and <route>.meta (VFS).
    const route = routePathOfKey(key);
    const kind = route ? prerenderedKind(ctx, route.kind) : null;
    if (route && kind) {
      try {
        if (kind === "APP_ROUTE") return await this.#getPrerenderedRoute(key, route.path, ctxTags, env, assets);
        return kind === "PAGES"
          ? await this.#getPrerenderedPages(key, route.path, ctxTags, env, assets, ctx.isFallback === true)
          : await this.#getPrerendered(key, route.path, ctxTags, env, assets);
      } catch {
        // Non-fatal
      }
    }

    return null;
  }

  /**
   * @param {string} key
   * @param {string} path
   * @param {string[]} ctxTags
   * @param {CacheEnv} env
   * @param {R2Like} assets
   * @returns {Promise<CacheResult | null>}
   */
  async #getPrerendered(key, path, ctxTags, env, assets) {
    const clean = path === "/" ? "index" : path.replace(/^\/+/, "");
    const htmlObj = await assets.get(releaseAssetKey(`${clean}.html`, this.assetVersion));
    if (!htmlObj) return null;
    const meta = readRouteMetaFromVFS(clean);
    const segmentPaths = stringList(meta?.["segmentPaths"]);
    const metaHeaders = isRecord(meta?.["headers"]) ? meta["headers"] : {};
    const lastModified =
      Number(htmlObj.customMetadata?.["revalidatedAt"]) ||
      (htmlObj.uploaded instanceof Date ? htmlObj.uploaded.getTime() : Date.now());
    const tags = unionTags(headerTagsOf({ headers: metaHeaders }));
    // A tag revalidated since the deploy outdates the snapshot.
    if (await isEntryInvalidatedByTags(unionTags(tags, ctxTags), lastModified, env)) return null;

    const [html, rscObj, ...segObjs] = await Promise.all([
      readR2Text(htmlObj),
      assets.get(releaseAssetKey(`${clean}.rsc`, this.assetVersion)).catch(() => null),
      ...segmentPaths.map((segPath) => {
        const relSeg = segPath.replace(/^\/+/, "");
        return assets
          .get(releaseAssetKey(`${clean}.segments/${relSeg}.segment.rsc`, this.assetVersion))
          .catch(() => null);
      }),
    ]);
    const rscData = await readR2Buffer(rscObj);
    /** @type {Map<string, Buffer> | undefined} */
    let segmentData;
    if (segmentPaths.length > 0) {
      segmentData = new Map();
      for (let i = 0; i < segmentPaths.length; i++) {
        const segBuf = await readR2Buffer(segObjs[i]);
        const segPath = segmentPaths[i];
        if (segBuf !== undefined && segPath !== undefined) {
          segmentData.set(segPath, segBuf);
        }
      }
    }
    const status = path === "/_not-found" ? 404 : meta?.["status"];
    /** @type {CacheEntry} */
    const entry = {
      value: {
        kind: "APP_PAGE",
        html,
        rscData,
        headers: metaHeaders,
        postponed: meta?.["postponed"],
        status,
        segmentData,
      },
      lastModified,
      tags,
    };
    l1Set(key, entry);
    return toResult(entry);
  }

  /**
   * A prerendered route handler, as Next's FileSystemCache reads it: the
   * response body from `<route>.body` (R2) with the status and headers of
   * `<route>.meta` (VFS), which Next requires too. When the .meta names the
   * route-cache key it was written for (Next 16.4+), only that key gets it,
   * as Next only takes a build seed whose routeCache.key matches.
   *
   * @param {string} key
   * @param {string} path
   * @param {string[]} ctxTags
   * @param {CacheEnv} env
   * @param {R2Like} assets
   * @returns {Promise<CacheResult | null>}
   */
  async #getPrerenderedRoute(key, path, ctxTags, env, assets) {
    const clean = path === "/" ? "index" : path.replace(/^\/+/, "");
    const meta = readRouteMetaFromVFS(clean);
    if (!meta) return null;
    const routeCache = meta["routeCache"];
    const seedKey = isRecord(routeCache) ? routeCache["key"] : undefined;
    if (typeof seedKey === "string" && key.startsWith("/route-cache/") && seedKey !== key) return null;
    const bodyObj = await assets.get(releaseAssetKey(`${clean}.body`, this.assetVersion));
    if (!bodyObj) return null;
    const headers = isRecord(meta["headers"]) ? meta["headers"] : {};
    const lastModified =
      Number(bodyObj.customMetadata?.["revalidatedAt"]) ||
      (bodyObj.uploaded instanceof Date ? bodyObj.uploaded.getTime() : Date.now());
    const tags = headerTagsOf({ headers });
    // A tag revalidated since the deploy outdates the snapshot.
    if (await isEntryInvalidatedByTags(unionTags(tags, ctxTags), lastModified, env)) return null;
    /** @type {CacheEntry} */
    const entry = {
      value: { kind: "APP_ROUTE", body: (await readR2Buffer(bodyObj)) ?? Buffer.alloc(0), headers, status: meta["status"] },
      lastModified,
      tags,
    };
    l1Set(key, entry);
    return toResult(entry);
  }

  /**
   * A Pages Router prerender, as Next's FileSystemCache reads it: the HTML
   * (R2), the getStaticProps result from `<route>.json` (VFS; a fallback
   * shell has none) and, when the build wrote one (Next 16.4+), the
   * `<route>.meta` headers and status. No props file means no prerender of
   * this route (the route renders): a miss.
   *
   * @param {string} key
   * @param {string} path
   * @param {string[]} ctxTags
   * @param {CacheEnv} env
   * @param {R2Like} assets
   * @param {boolean} isFallback
   * @returns {Promise<CacheResult | null>}
   */
  async #getPrerenderedPages(key, path, ctxTags, env, assets, isFallback) {
    const clean = path === "/" ? "index" : path.replace(/^\/+/, "");
    /** @type {unknown} */
    let pageData = {};
    if (!isFallback) {
      const raw = readBuildFileFromVFS("pages", clean, ".json");
      if (raw === undefined) return null;
      pageData = JSON.parse(raw);
    }
    const htmlObj = await assets.get(releaseAssetKey(`${clean}.html`, this.assetVersion));
    if (!htmlObj) return null;
    const meta = readBuildJSONFromVFS("pages", clean, ".meta");
    const headers = isRecord(meta?.["headers"]) ? meta["headers"] : undefined;
    const lastModified =
      Number(htmlObj.customMetadata?.["revalidatedAt"]) ||
      (htmlObj.uploaded instanceof Date ? htmlObj.uploaded.getTime() : Date.now());
    const tags = headerTagsOf({ headers });
    // A tag revalidated since the deploy outdates the snapshot.
    if (await isEntryInvalidatedByTags(unionTags(tags, ctxTags), lastModified, env)) return null;
    /** @type {CacheEntry} */
    const entry = {
      value: { kind: "PAGES", html: await readR2Text(htmlObj), pageData, headers, status: meta?.["status"] },
      lastModified,
      tags,
    };
    l1Set(key, entry);
    return toResult(entry);
  }

  /**
   * @param {string} key
   * @param {CacheValue | null} data
   * @param {SetContext} [ctx]
   * @returns {Promise<void>}
   */
  async set(key, data, ctx = {}) {
    const env = getEnv();
    const tags = unionTags(stringList(ctx.tags), headerTagsOf(data));
    /** @type {CacheEntry} */
    const entry = {
      value: data,
      lastModified: Date.now(),
      tags,
    };
    if (!ctx.fetchCache && ctx.cacheControl !== undefined) entry.cacheControl = ctx.cacheControl;
    l1Set(key, entry);

    const assets = env.ASSETS;
    if (typeof assets?.put !== "function") return;
    let payloadJSON;
    try {
      payloadJSON = JSON.stringify({ ...entry, value: serializeCacheValue(data) });
    } catch (err) {
      console.error("[nextcompile cacheHandler serialize failed]", err);
      return;
    }
    const writePromise = assets
      .put(cacheObjectKey(key, this.cacheVersion), payloadJSON, {
        httpMetadata: { contentType: "application/json" },
        customMetadata: { revalidatedAt: String(entry.lastModified) },
      })
      .catch((/** @type {unknown} */ err) => {
        console.error("[nextcompile cacheHandler R2 put failed]", err);
      });

    await runInBackground(writePromise);
  }

  /**
   * Every revalidation expires the tag now (Next's `durations`/profile
   * stale-while-revalidate window is not modelled: entries miss and
   * regenerate instead of serving stale).
   *
   * @param {string | string[]} tags
   * @returns {Promise<void>}
   */
  async revalidateTag(tags) {
    const list = Array.isArray(tags) ? tags : [tags];
    const now = Date.now();
    const env = getEnv();
    for (const tag of list) {
      if (!tag) continue;
      recordLocalTag(tag, now);
      for (const [k, slot] of l1Cache.entries()) {
        if (slot.entry.tags.includes(tag) || headerTagsOf(slot.entry.value).includes(tag)) {
          l1Delete(k);
        }
      }
      const kv = env.NEXTCOMPILE_CACHE;
      if (kv) {
        markerReads.delete(tagMarkerKey(tag));
        const put = Promise.resolve()
          .then(() => kv.put(tagMarkerKey(tag), String(now)))
          .catch((/** @type {unknown} */ err) => {
            // Not fatal here (the local map still invalidates this isolate),
            // but other isolates and locations keep serving the tag's stale
            // entries until their TTL, so say so.
            console.error("[nextcompile cacheHandler] KV tag revalidation write failed", tag, err);
          });
        await runInBackground(put);
      }
    }
  }
}

export function resetLocalCacheForTests() {
  l1Cache.clear();
  l1Bytes = 0;
  localTagRevalidatedAt.clear();
  localRevalidatedPages.clear();
  markerReads.clear();
  evictedTagFloor = 0;
}

/**
 * Sizes of the per-isolate state, for tests that check it stays bounded.
 *
 * @returns {{ l1Entries: number, l1Bytes: number, localTags: number, markerReads: number }}
 */
export function localCacheStatsForTests() {
  return { l1Entries: l1Cache.size, l1Bytes, localTags: localTagRevalidatedAt.size, markerReads: markerReads.size };
}

export default CloudflareCacheHandler;
