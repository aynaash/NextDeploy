// @ts-check
// Static + SSG asset serving from R2.
//
// Conventions upheld by the nextdeploy packager when uploading to R2:
//   - /_next/static/<hash>/...   →  keyed under "_next/static/<hash>/..."
//   - /public/foo.png            →  keyed under "foo.png"  (Next serves
//                                   /public content at the root)
//   - SSG/ISR HTML               →  keyed under the file path from the
//                                   manifest (e.g. "index.html",
//                                   "blog.html", "news.html"), with the
//                                   route's ".rsc" payload and
//                                   ".segments/" prefetch files next to it
//
// env.ASSETS is the R2 binding for the public bundle; it's declared
// automatically by cloudflare_bindings.go when compute routes exist. The
// same bucket also holds NextDeploy's own objects under "_nextdeploy/"
// (the incremental cache, release index, encrypted deploy state), which a
// request path must never reach.

/**
 * The subset of an R2 object this module reads. R2ObjectBody satisfies it.
 * @typedef {object} AssetObject
 * @property {BodyInit | null} body
 * @property {number} [size]
 * @property {string} [httpEtag]
 * @property {Date} [uploaded]
 * @property {Record<string, string>} [customMetadata]
 * @property {(headers: Headers) => void} [writeHttpMetadata]
 */

/**
 * The subset of the R2 binding this module calls. R2Bucket satisfies it.
 * @typedef {object} AssetBucket
 * @property {(key: string, options?: { range: { offset: number, length: number } }) => Promise<AssetObject | null>} get
 * @property {(key: string) => Promise<{ size: number } | null>} [head]
 */

/**
 * @typedef {object} AssetEnv
 * @property {AssetBucket} [ASSETS]
 */

/**
 * The manifest fields this module reads.
 * @typedef {object} AssetManifest
 * @property {string} [assetVersion]
 * @property {{ ssg?: Record<string, string>, isr?: Record<string, string> }} [routes]
 */

/**
 * Serve a /_next/static or /public path from R2. Returns null on miss so
 * the dispatcher can fall through to a 404 or compute route. Pass the
 * request so Range headers are honored (Safari needs 206 for video).
 * @param {AssetEnv} env
 * @param {string} pathname
 * @param {AssetManifest} [manifest]
 * @param {Request} [request]
 * @returns {Promise<Response | null>}
 */
export async function serveStaticFromR2(env, pathname, manifest, request) {
  const bucket = env.ASSETS;
  if (!bucket) return null;

  const isNextStatic = pathname.startsWith("/_next/static/");
  let rel;
  if (isNextStatic) {
    rel = pathname.slice(1); // drop leading slash
  } else if (pathname.startsWith("/public/")) {
    rel = pathname.slice("/public/".length);
  } else {
    // Next also serves public/* at root — these only reach here via a
    // caller that hinted "this is a public asset". Keep the contract tight:
    // return null so we don't accidentally 200 on non-static paths.
    return null;
  }
  // R2 keys are stored decoded (literal "[", "]", spaces, …), but browsers
  // request route-group / dynamic-segment chunk paths URL-encoded
  // (".../[...slug]/page.js" → ".../%5B...slug%5D/page.js"). Decode so the GET
  // matches the stored key — otherwise the chunk 404s and the page throws a
  // ChunkLoadError ("Application error: a client-side exception").
  const decoded = safeDecode(rel);
  if (!isServableKey(decoded)) return null;

  if (isNextStatic) {
    return respondFromR2(bucket, decoded, request, "public, max-age=31536000, immutable");
  }
  // /public/<page>.html is the same R2 object as the guarded route: keep it
  // out of this unguarded path exactly like serveRootPublicFromR2 does.
  if (isPrerenderedPageKey(decoded, manifest)) return null;
  return respondFromR2(bucket, versionedKey(decoded, manifest?.assetVersion), request, "public, max-age=300");
}

/**
 * Serve a public/* file requested at the bare root path (e.g.
 * /install.sh, /robots.txt, /favicon.ico). Next serves public/ at the
 * root, and the packager uploads those files to R2 keyed by their
 * basename — so the request path minus the leading slash is the R2
 * key. Restricted to paths whose final segment contains a "." to keep
 * real 404s from spending an R2 GET each.
 * @param {AssetEnv} env
 * @param {string} pathname
 * @param {AssetManifest} [manifest]
 * @param {Request} [request]
 * @returns {Promise<Response | null>}
 */
export async function serveRootPublicFromR2(env, pathname, manifest, request) {
  const bucket = env.ASSETS;
  if (!bucket) return null;
  if (pathname.length < 2 || pathname.endsWith("/")) return null;
  const last = pathname.slice(pathname.lastIndexOf("/") + 1);
  if (!last.includes(".")) return null;

  const key = safeDecode(pathname.slice(1));
  if (!isServableKey(key)) return null;
  // Never serve prerendered PAGE output here — those keys are the SSG/ISR
  // route targets, reachable only through the guarded dispatch path. Serving
  // them at their bare key (e.g. /dashboard.html or /dashboard.rsc) would
  // bypass the edge guard, which matched the request path "/dashboard.html",
  // not the protected route "/dashboard".
  if (isPrerenderedPageKey(key, manifest)) return null;

  return respondFromR2(bucket, versionedKey(key, manifest?.assetVersion), request, "public, max-age=300");
}

// Media types for files uploaded before the packager knew them (they were
// stored as application/octet-stream, which Safari refuses to play). A Map,
// so an extension like "constructor" can never hit an Object.prototype key.
const MEDIA_TYPES = new Map([
  ["mp4", "video/mp4"],
  ["m4v", "video/mp4"],
  ["webm", "video/webm"],
  ["mov", "video/quicktime"],
  ["ogv", "video/ogg"],
  ["mp3", "audio/mpeg"],
  ["m4a", "audio/mp4"],
  ["wav", "audio/wav"],
  ["ogg", "audio/ogg"],
  ["vtt", "text/vtt; charset=utf-8"],
]);

/**
 * parseRange turns a single "bytes=a-b" / "bytes=a-" / "bytes=-n" header into
 * an inclusive [start, end] within size, or null when it is malformed,
 * multi-range or unsatisfiable (the caller then serves the whole file, which
 * RFC 9110 allows: a server may ignore Range).
 * @param {string} header
 * @param {number} size
 * @returns {{ start: number, end: number } | null}
 */
export function parseRange(header, size) {
  const m = /^bytes=(\d*)-(\d*)$/.exec(header.trim());
  if (!m || size <= 0) return null;
  const first = m[1] ?? "";
  const last = m[2] ?? "";
  if (first === "" && last === "") return null;
  let start;
  let end;
  if (first === "") {
    const n = Number(last);
    if (n === 0) return null;
    start = Math.max(0, size - n);
    end = size - 1;
  } else {
    start = Number(first);
    end = last === "" ? size - 1 : Math.min(Number(last), size - 1);
  }
  if (start >= size || end < start) return null;
  return { start, end };
}

/**
 * GET an R2 object and build the response. When the request has a Range
 * header, the range is forwarded to R2 and answered with 206 and
 * Content-Range; browsers (Safari above all) need that to play or seek
 * video. A Range R2 can't satisfy falls back to the full 200 body, which
 * RFC 9110 allows. Returns null on a miss.
 * @param {AssetBucket} bucket
 * @param {string} key
 * @param {Request | undefined} request
 * @param {string} cacheControl
 * @returns {Promise<Response | null>}
 */
async function respondFromR2(bucket, key, request, cacheControl) {
  const rangeHeader = request?.headers.get("range");
  /** @type {AssetObject | null} */
  let obj = null;
  /** @type {{ start: number, end: number, size: number } | null} */
  let span = null;
  // Work out the byte span ourselves from the object's size, then ask R2 for
  // exactly that, so Content-Range never depends on R2's own range echo.
  if (rangeHeader && bucket.head) {
    try {
      const meta = await bucket.head(key);
      if (!meta) return null;
      const range = parseRange(rangeHeader, meta.size);
      if (range) {
        const got = await bucket.get(key, { range: { offset: range.start, length: range.end - range.start + 1 } });
        const size = typeof got?.size === "number" ? got.size : meta.size;
        // The object can be replaced between head() and get(). If the new
        // one is shorter than the span we asked for, the slice R2 returned
        // no longer matches the Content-Range we would send: serve it whole.
        if (got && range.end < size) {
          obj = got;
          span = { ...range, size };
        }
      }
    } catch {
      // R2 refused the range: fall back to the full body below.
      obj = null;
      span = null;
    }
  }
  obj ??= await bucket.get(key);
  if (!obj) return null;

  const headers = new Headers();
  obj.writeHttpMetadata?.(headers);
  if (obj.httpEtag) headers.set("etag", obj.httpEtag);
  if (!headers.has("cache-control")) headers.set("cache-control", cacheControl);
  const ct = headers.get("content-type");
  if (!ct || ct === "application/octet-stream") {
    const ext = key.slice(key.lastIndexOf(".") + 1).toLowerCase();
    const media = MEDIA_TYPES.get(ext);
    if (media) headers.set("content-type", media);
  }
  headers.set("accept-ranges", "bytes");

  if (span) {
    headers.set("content-range", `bytes ${String(span.start)}-${String(span.end)}/${String(span.size)}`);
    headers.set("content-length", String(span.end - span.start + 1));
    return new Response(obj.body, { status: 206, headers });
  }
  return new Response(obj.body, { headers });
}

/**
 * isServableKey reports whether a decoded request key may be looked up in
 * the assets bucket at all. R2 keys are flat strings, so "a/../b" is a
 * different key from "b", not a traversal; but no packaged asset ever has a
 * "." / ".." / empty segment or a backslash, so such a key is refused
 * outright rather than trusting the store's key semantics. "_nextdeploy/"
 * holds NextDeploy's own objects (incremental cache entries, release index,
 * deploy state) and is never a public asset.
 * @param {string} key
 * @returns {boolean}
 */
function isServableKey(key) {
  if (key === "" || key.includes("\\") || key.includes("\0")) return false;
  if (key.startsWith("_nextdeploy/")) return false;
  for (const seg of key.split("/")) {
    if (seg === "" || seg === "." || seg === "..") return false;
  }
  return true;
}

/**
 * isPrerenderedPageKey reports whether an R2 key is part of a prerendered
 * SSG/ISR page (as opposed to a genuine public/ file): the page HTML target
 * itself, or the route's ".rsc" payload and ".segments/" prefetch files the
 * packager uploads next to it. Used to keep page output out of the unguarded
 * public serving paths.
 * @param {string} key
 * @param {AssetManifest | undefined} manifest
 * @returns {boolean}
 */
function isPrerenderedPageKey(key, manifest) {
  const routes = manifest?.routes;
  if (!routes) return false;
  for (const table of [routes.ssg, routes.isr]) {
    if (!table) continue;
    for (const target of Object.values(table)) {
      const page = target.replace(/^\/+/, "");
      if (page === key) return true;
      if (!page.endsWith(".html")) continue;
      const base = page.slice(0, -".html".length);
      if (key === `${base}.rsc` || key.startsWith(`${base}.segments/`)) return true;
    }
  }
  return false;
}

/**
 * Build the response headers for a prerendered HTML object.
 * @param {AssetObject} obj
 * @returns {Headers}
 */
function htmlHeaders(obj) {
  const headers = new Headers();
  obj.writeHttpMetadata?.(headers);
  if (!headers.has("content-type")) {
    headers.set("content-type", "text/html; charset=utf-8");
  }
  if (!headers.has("cache-control")) {
    headers.set("cache-control", "public, max-age=0, must-revalidate");
  }
  return headers;
}

/**
 * Serve a pre-rendered HTML file (SSG or ISR) from R2. The dispatcher
 * resolves the R2 key from manifest.routes.ssg/isr and passes it here.
 * @param {AssetEnv} env
 * @param {string} htmlKey
 * @param {AssetManifest} [manifest]
 * @returns {Promise<Response | null>}
 */
export async function serveSSGFromR2(env, htmlKey, manifest) {
  if (!env.ASSETS) return null;
  // Manifest entries are typically "/foo.html" — normalize to the bare key.
  const key = versionedKey(htmlKey.replace(/^\/+/, ""), manifest?.assetVersion);
  const obj = await env.ASSETS.get(key);
  if (!obj) return null;
  return new Response(obj.body, { headers: htmlHeaders(obj) });
}

/**
 * Serve an ISR pre-rendered HTML file from R2 while enforcing time-based
 * `revalidate` intervals from manifest.isr.intervals.
 * @param {AssetEnv} env
 * @param {string} htmlKey
 * @param {AssetManifest} [manifest]
 * @param {number} [revalidateSeconds]
 * @returns {Promise<{ response: Response | null, expired: boolean }>}
 */
export async function serveISRFromR2(env, htmlKey, manifest, revalidateSeconds = 0) {
  if (!env.ASSETS) return { response: null, expired: false };
  const key = versionedKey(htmlKey.replace(/^\/+/, ""), manifest?.assetVersion);
  const obj = await env.ASSETS.get(key);
  if (!obj) return { response: null, expired: false };

  if (revalidateSeconds > 0) {
    const stamped = Number(obj.customMetadata?.["revalidatedAt"]) ||
      (obj.uploaded instanceof Date ? obj.uploaded.getTime() : 0);
    if (stamped > 0 && Date.now() - stamped > revalidateSeconds * 1000) {
      return { response: null, expired: true };
    }
  }

  return { response: new Response(obj.body, { headers: htmlHeaders(obj) }), expired: false };
}

/**
 * Prefix a mutable asset key with its build's release folder.
 * @param {string} key
 * @param {string | undefined} assetVersion
 * @returns {string}
 */
export function versionedKey(key, assetVersion) {
  return assetVersion
    ? `_nextdeploy/releases/${assetVersion}/${key}`
    : key;
}

/**
 * safeDecode URL-decodes a key, falling back to the raw value on a malformed
 * escape sequence (never throws — a bad %xx must not 500 the asset path).
 * @param {string} s
 * @returns {string}
 */
function safeDecode(s) {
  try {
    return decodeURIComponent(s);
  } catch {
    return s;
  }
}
