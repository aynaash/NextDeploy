// @ts-check
// Static + SSG asset serving from R2.
//
// Conventions upheld by the nextdeploy packager when uploading to R2:
//   - /_next/static/<hash>/...   →  keyed under "_next/static/<hash>/..."
//   - public/foo.png             →  keyed under "foo.png" and served at
//                                   /foo.png only: Next serves public/ at
//                                   the root and never under "/public/"
//   - SSG/ISR HTML               →  keyed under the file path from the
//                                   manifest (e.g. "index.html",
//                                   "blog.html", "news.html"), with the
//                                   route's ".rsc" payload and
//                                   ".segments/" prefetch files next to it
//   - auto-static Pages HTML     →  "<route>.html" for every
//                                   routes-manifest static route
//
// Page output and public files share one release folder, so a root path is
// served from it only when the build lists the key as a public file
// (manifest.publicFiles). Anything else there (page HTML / RSC, the ISR tag
// map) is reachable only through the guarded routes that own it.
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
 * @property {(key: string) => Promise<AssetHead | null>} [head]
 */

/**
 * The subset of an R2 head() result (an R2Object: metadata, no body) this
 * module reads.
 * @typedef {object} AssetHead
 * @property {number} size
 * @property {Date} [uploaded]
 * @property {string} [httpEtag]
 * @property {(headers: Headers) => void} [writeHttpMetadata]
 */

/**
 * @typedef {object} AssetEnv
 * @property {AssetBucket} [ASSETS]
 */

/**
 * The manifest fields this module reads.
 * @typedef {object} AssetManifest
 * @property {string} [assetVersion]
 * @property {{ static?: readonly string[], ssg?: Record<string, string>, isr?: Record<string, string> }} [routes]
 * @property {readonly string[]} [publicFiles]  R2 keys of the files under public/.
 */

/**
 * Serve a /_next/static path from R2. Returns null on miss so the dispatcher
 * can fall through to a 404 or compute route. Pass the request so Range
 * headers are honored (Safari needs 206 for video).
 *
 * There is no "/public/" alias: Next serves public/ at the root only
 * (serveRootPublicFromR2). An alias would be a second path to every public
 * file, one the edge guard judges separately from the file's real path, so
 * "/public/admin/report.pdf" would get past an "/admin/*" rule.
 *
 * /_next/static files are content-hashed and shared by every build, so no
 * manifest (asset version, prerendered pages) is needed to find one.
 * @param {AssetEnv} env
 * @param {string} pathname
 * @param {Request} [request]
 * @returns {Promise<Response | null>}
 */
export async function serveStaticFromR2(env, pathname, request) {
  const bucket = env.ASSETS;
  if (!bucket) return null;

  if (!pathname.startsWith("/_next/static/")) return null;
  // R2 keys are stored decoded (literal "[", "]", spaces, …), but browsers
  // request route-group / dynamic-segment chunk paths URL-encoded
  // (".../[...slug]/page.js" → ".../%5B...slug%5D/page.js"). Decode so the GET
  // matches the stored key — otherwise the chunk 404s and the page throws a
  // ChunkLoadError ("Application error: a client-side exception").
  const decoded = safeDecode(pathname.slice(1));
  if (!isServableKey(decoded)) return null;
  return respondFromR2(bucket, decoded, request, "public, max-age=31536000, immutable");
}

/** Next's Cache-Control for a public/ file (send's default maxAge 0). */
const PUBLIC_FILE_CACHE_CONTROL = "public, max-age=0";

/**
 * Serve a public/* file requested at the bare root path (e.g.
 * /install.sh, /robots.txt, /favicon.ico). Next serves public/ at the
 * root, and the packager uploads those files to R2 keyed by their path
 * under public/ — so the request path minus the leading slash is the R2
 * key.
 *
 * Only a key the build lists as a public file (manifest.publicFiles, Go:
 * the files under public/) is looked up. The same release folder holds
 * every page's prerendered output — SSG / ISR HTML, the ".html" of each
 * auto-static Pages Router page, ".rsc" payloads, ".segments/" files — and
 * the ISR tag map. Served at their bare key ("/admin.html") they would get
 * past the edge guard, which judged the path "/admin.html", not the page
 * "/admin". A miss costs no R2 GET either.
 *
 * A HEAD request gets the headers without the body.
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

  const key = safeDecode(pathname.slice(1));
  if (!isServableKey(key)) return null;
  if (!publicFileSet(manifest).has(key)) return null;
  // A public file whose key a page's output also writes (public/admin.html
  // next to page /admin) shares one R2 object with it: which upload won is
  // unknown, so it is never served here.
  if (isPrerenderedPageKey(key, manifest)) return null;

  // Next's serveStatic (send) answers every public file with
  // "public, max-age=0", whatever the upload stored.
  return respondFromR2(bucket, versionedKey(key, manifest?.assetVersion), request, PUBLIC_FILE_CACHE_CONTROL, true);
}

/**
 * Whether a request path names a file the manifest lists under public/ (and
 * that serveRootPublicFromR2 would serve). Next's filesystem phase serves
 * public files before dynamic routes: "/robots.txt" is the file even when an
 * app/[slug] page exists. The dispatcher asks this first so only listed
 * files, never every dynamic path, cost an R2 lookup ahead of routing.
 * @param {string} pathname  the request path without basePath
 * @param {AssetManifest | undefined} manifest
 * @returns {boolean}
 */
export function isListedPublicFile(pathname, manifest) {
  if (pathname.length < 2 || pathname.endsWith("/")) return false;
  const key = safeDecode(pathname.slice(1));
  return publicFileSet(manifest).has(key) && isSafeKey(key) && !isPrerenderedPageKey(key, manifest);
}

/**
 * Whether a request path names a public/ dotfile ("/.env",
 * "/dir/.htaccess"). Next lists those in its public folder, so the path is
 * the file, not a dynamic route; its send then refuses the bytes (dotfiles
 * "ignore": 404) and router-server answers the app's 404 page. Callers that
 * found isListedPublicFile answer that 404, never the bytes.
 * @param {string} pathname  the request path without basePath
 * @returns {boolean}
 */
export function isPublicDotfile(pathname) {
  const key = safeDecode(pathname.slice(1));
  return isDotfileName(key.slice(key.lastIndexOf("/") + 1));
}

/**
 * The public/ files Next's public folder lists: the manifest's list less any
 * key that is not a safe key or that a page's prerendered output shares
 * (isListedPublicFile, per key). Dotfiles stay listed, as Next lists them,
 * so routing treats their path as the file; their bytes are never served
 * (serveRootPublicFromR2, and the nextserver driver's remote source never
 * reads one from R2). The nextserver driver lists exactly these in Next's
 * public folder.
 * @param {AssetManifest | undefined} manifest
 * @returns {string[]}
 */
export function servablePublicFiles(manifest) {
  return [...publicFileSet(manifest)].filter((key) => isSafeKey(key) && !isPrerenderedPageKey(key, manifest));
}

/** @type {WeakMap<readonly string[], Set<string>>} */
const publicFileSets = new WeakMap();

/**
 * The manifest's public file keys as a Set, built once per manifest list.
 * @param {AssetManifest | undefined} manifest
 * @returns {Set<string>}
 */
function publicFileSet(manifest) {
  const list = manifest?.publicFiles;
  if (!list) return new Set();
  let set = publicFileSets.get(list);
  if (!set) {
    set = new Set(list);
    publicFileSets.set(list, set);
  }
  return set;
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
 * @param {boolean} [forceCacheControl]  cacheControl wins over the object's stored one
 * @returns {Promise<Response | null>}
 */
async function respondFromR2(bucket, key, request, cacheControl, forceCacheControl = false) {
  if (request?.method === "HEAD") return await headFromR2(bucket, key, cacheControl, forceCacheControl);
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

  const headers = objectHeaders(obj, key, cacheControl, forceCacheControl);

  if (span) {
    headers.set("content-range", `bytes ${String(span.start)}-${String(span.end)}/${String(span.size)}`);
    headers.set("content-length", String(span.end - span.start + 1));
    return new Response(obj.body, { status: 206, headers });
  }
  return new Response(obj.body, { headers });
}

/**
 * The response headers of an R2 object: its stored HTTP metadata and ETag,
 * the default Cache-Control, and a media type for files stored as
 * application/octet-stream.
 * @param {AssetHead | AssetObject} obj
 * @param {string} key
 * @param {string} cacheControl
 * @param {boolean} forceCacheControl
 * @returns {Headers}
 */
function objectHeaders(obj, key, cacheControl, forceCacheControl) {
  const headers = new Headers();
  obj.writeHttpMetadata?.(headers);
  if (obj.httpEtag) headers.set("etag", obj.httpEtag);
  if (forceCacheControl || !headers.has("cache-control")) headers.set("cache-control", cacheControl);
  const ct = headers.get("content-type");
  if (!ct || ct === "application/octet-stream") {
    const ext = key.slice(key.lastIndexOf(".") + 1).toLowerCase();
    const media = MEDIA_TYPES.get(ext);
    if (media) headers.set("content-type", media);
  }
  headers.set("accept-ranges", "bytes");
  return headers;
}

/**
 * Answer a HEAD from R2 metadata alone: head() when the binding has it, so
 * no body is read; else a GET whose body is released unread.
 * @param {AssetBucket} bucket
 * @param {string} key
 * @param {string} cacheControl
 * @param {boolean} forceCacheControl
 * @returns {Promise<Response | null>}
 */
async function headFromR2(bucket, key, cacheControl, forceCacheControl) {
  /** @type {AssetHead | AssetObject | null} */
  let obj;
  if (bucket.head) {
    obj = await bucket.head(key);
  } else {
    obj = await bucket.get(key);
    const body = obj?.body;
    if (body instanceof ReadableStream) await body.cancel();
  }
  if (!obj) return null;
  const headers = objectHeaders(obj, key, cacheControl, forceCacheControl);
  if (typeof obj.size === "number") headers.set("content-length", String(obj.size));
  return new Response(null, { headers });
}

/**
 * isServableKey reports whether a decoded request key may be looked up in
 * the assets bucket at all. R2 keys are flat strings, so "a/../b" is a
 * different key from "b", not a traversal; but no packaged asset ever has a
 * "." / ".." / empty segment or a backslash, so such a key is refused
 * outright rather than trusting the store's key semantics. "_nextdeploy/"
 * holds NextDeploy's own objects (incremental cache entries, release index,
 * deploy state) and is never a public asset. A dotfile ("/.env",
 * "/dir/.htaccess") is refused as Next's send refuses it (dotfiles
 * "ignore": a last segment that starts with "." answers 404), while a file
 * under a dot directory ("/.well-known/x") is served.
 * @param {string} key
 * @returns {boolean}
 */
function isServableKey(key) {
  return isSafeKey(key) && !isDotfileName(key.slice(key.lastIndexOf("/") + 1));
}

/**
 * isServableKey without the dotfile rule: a key that names a file at all
 * (no "." / ".." / empty segment, no backslash or NUL, not NextDeploy's own
 * "_nextdeploy/" objects). A dotfile key is safe but never served.
 * @param {string} key
 * @returns {boolean}
 */
function isSafeKey(key) {
  if (key === "" || key.includes("\\") || key.includes("\0")) return false;
  if (key.startsWith("_nextdeploy/")) return false;
  for (const seg of key.split("/")) {
    if (seg === "" || seg === "." || seg === "..") return false;
  }
  return true;
}

/**
 * Whether a file name is one Next's send hides: longer than one character
 * and starting with "." (send containsDotFile + dotfiles "ignore" on the
 * last path segment).
 * @param {string} name
 * @returns {boolean}
 */
function isDotfileName(name) {
  return name.length > 1 && name.startsWith(".");
}

/**
 * isPrerenderedPageKey reports whether an R2 key is one the packager writes
 * for a page (Go: internal/packaging collectPrerenderedAssets): the SSG/ISR
 * route target itself, and for every SSG, ISR and static route the
 * "<route>.html", ".rsc" and ".segments/" files next to it. A public file
 * with such a key collides with the page's output in R2.
 * @param {string} key
 * @param {AssetManifest | undefined} manifest
 * @returns {boolean}
 */
function isPrerenderedPageKey(key, manifest) {
  const routes = manifest?.routes;
  if (!routes) return false;
  /** @type {string[]} */
  const bases = [];
  for (const table of [routes.ssg, routes.isr]) {
    if (!table) continue;
    for (const target of Object.values(table)) {
      const page = target.replace(/^\/+/, "");
      if (page === key) return true;
      if (page.endsWith(".html")) bases.push(page.slice(0, -".html".length));
    }
  }
  for (const route of routes.static ?? []) {
    bases.push(route === "/" || route === "" ? "index" : route.replace(/^\/+/, ""));
  }
  return bases.some((base) => key === `${base}.html` || key === `${base}.rsc` || key.startsWith(`${base}.segments/`));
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
 * Serve an ISR pre-rendered HTML file from R2 and report whether it is past
 * its `revalidate` interval (manifest.isr.intervals). An expired page still
 * comes back with its body: the dispatcher serves it stale while it
 * re-renders in the background, as Next does.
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

  let expired = false;
  if (revalidateSeconds > 0) {
    const stamped = Number(obj.customMetadata?.["revalidatedAt"]) ||
      (obj.uploaded instanceof Date ? obj.uploaded.getTime() : 0);
    expired = stamped > 0 && Date.now() - stamped > revalidateSeconds * 1000;
  }

  return { response: new Response(obj.body, { headers: htmlHeaders(obj) }), expired };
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
