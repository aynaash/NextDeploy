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
//   L2: R2 (env.ASSETS under `_nextdeploy/cache/<assetVersion>/<key>.json`)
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
const TAG_KV_TTL_SECONDS = 7 * 24 * 60 * 60;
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
 * @typedef {{ kind?: unknown, kindHint?: unknown, fetchCache?: unknown, tags?: unknown, softTags?: unknown }} GetContext
 */

/**
 * The parts of Next's set() context this handler reads.
 *
 * @typedef {{ tags?: unknown, fetchCache?: unknown, cacheControl?: unknown }} SetContext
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
 *   __nextdeployWorkerCtx?: unknown,
 *   __nextdeployWorkerCtxALS?: { getStore: () => unknown } | undefined,
 *   __nextdeployAssetVersion?: string | undefined,
 *   __nextdeployVFS?: { files: Record<string, string> } | undefined,
 * }}
 */
const g = globalThis;

/** @type {Map<string, L1Slot>} */
const l1Cache = new Map();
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

/** @returns {WaitUntilContext | null} */
function getWorkerCtx() {
  const als = g.__nextdeployWorkerCtxALS;
  if (als && typeof als.getStore === "function") {
    const store = als.getStore();
    if (hasWaitUntil(store)) return store;
  }
  const fallback = g.__nextdeployWorkerCtx;
  return hasWaitUntil(fallback) ? fallback : null;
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
 * @param {string} assetVersion
 */
function cacheObjectKey(key, assetVersion) {
  const clean = key.replace(/^\/+/, "");
  const prefix = assetVersion ? `_nextdeploy/cache/${assetVersion}` : "_nextdeploy/cache";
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
  const keys = Object.keys(value);
  if (keys.length > 0 && keys.every((k, idx) => k === String(idx))) {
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
 * @param {string} clean
 * @returns {Record<string, unknown> | null}
 */
function readRouteMetaFromVFS(clean) {
  const files = g.__nextdeployVFS?.files;
  if (!files) return null;
  const exactKey = `.next/server/app/${clean}.meta`;
  let raw = Object.prototype.hasOwnProperty.call(files, exactKey) ? files[exactKey] : undefined;
  if (raw === undefined) {
    const suffix = `/server/app/${clean}.meta`;
    for (const k of Object.keys(files)) {
      if (k.endsWith(suffix)) {
        raw = files[k];
        break;
      }
    }
  }
  if (typeof raw !== "string" || !raw) return null;
  try {
    /** @type {unknown} */
    const parsed = JSON.parse(raw);
    return isRecord(parsed) ? parsed : null;
  } catch {
    return null;
  }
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
 * @param {KVLike} kv
 * @param {string} tag
 * @returns {Promise<number>} the tag's revalidatedAt in KV, 0 when unknown
 */
async function kvTagRevalidatedAt(kv, tag) {
  try {
    const raw = await kv.get(`tag:${tag}`);
    return raw ? Number(raw) || 0 : 0;
  } catch {
    // Non-fatal: KV unavailable reads as "not revalidated".
    return 0;
  }
}

/**
 * @param {string[]} tags
 * @param {number} lastModified
 * @param {CacheEnv} env
 * @returns {Promise<boolean>}
 */
async function isEntryInvalidatedByTags(tags, lastModified, env) {
  if (tags.length === 0) return false;
  const lm = lastModified || 0;
  if (lm < evictedTagFloor) return true;
  for (const tag of tags) {
    const localAt = localTagRevalidatedAt.get(tag) ?? 0;
    if (localAt > lm) return true;
  }
  const kv = env.NEXTCOMPILE_CACHE;
  if (!kv) return false;
  const remote = await Promise.all(tags.map((tag) => kvTagRevalidatedAt(kv, tag)));
  let invalidated = false;
  remote.forEach((at, i) => {
    const tag = tags[i];
    if (tag !== undefined && at > lm) {
      recordLocalTag(tag, at);
      invalidated = true;
    }
  });
  return invalidated;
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
 * @param {unknown} raw
 * @returns {CacheEntry | null}
 */
function parseStoredEntry(raw) {
  if (!isRecord(raw)) return null;
  const value = reviveCacheValue(raw["value"]);
  // A binary field that is still not bytes after revival would reach the
  // response as "[object Object]": treat the entry as a miss so Next
  // regenerates it.
  const field = value ? binaryFieldOf(value) : undefined;
  if (value && field !== undefined && value[field] != null && !Buffer.isBuffer(value[field])) {
    return null;
  }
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
 * Build-time prerendered HTML only answers App Router page lookups.
 *
 * @param {GetContext} ctx
 * @param {string | undefined} keyKind
 */
function wantsPrerenderedPage(ctx, keyKind) {
  if (ctx.fetchCache) return false;
  if (ctx.kindHint === "fetch" || ctx.kindHint === "pages") return false;
  if (ctx.kind !== undefined && ctx.kind !== "APP_PAGE") return false;
  return keyKind === undefined || keyKind === "APP_PAGE";
}

export class CloudflareCacheHandler {
  /** @param {{ assetVersion?: string | undefined } & Record<string, unknown>} [options] */
  constructor(options = {}) {
    this.options = options;
    this.assetVersion = options.assetVersion ?? g.__nextdeployAssetVersion ?? "";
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
      const obj = await assets.get(cacheObjectKey(key, this.assetVersion));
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
    const route = routePathOfKey(key);
    if (route && wantsPrerenderedPage(ctx, route.kind)) {
      try {
        return await this.#getPrerendered(key, route.path, ctxTags, env, assets);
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
      .put(cacheObjectKey(key, this.assetVersion), payloadJSON, {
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
        const put = kv.put(`tag:${tag}`, String(now), { expirationTtl: TAG_KV_TTL_SECONDS }).catch(() => {
          // Non-fatal: the local map still invalidates in this isolate.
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
  evictedTagFloor = 0;
}

/**
 * Sizes of the per-isolate state, for tests that check it stays bounded.
 *
 * @returns {{ l1Entries: number, l1Bytes: number, localTags: number }}
 */
export function localCacheStatsForTests() {
  return { l1Entries: l1Cache.size, l1Bytes, localTags: localTagRevalidatedAt.size };
}

export default CloudflareCacheHandler;
