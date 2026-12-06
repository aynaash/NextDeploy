// Static + SSG asset serving from R2.
//
// Conventions upheld by the nextdeploy packager when uploading to R2:
//   - /_next/static/<hash>/...   →  keyed under "_next/static/<hash>/..."
//   - /public/foo.png            →  keyed under "foo.png"  (Next serves
//                                   /public content at the root)
//   - SSG/ISR HTML               →  keyed under the file path from the
//                                   manifest (e.g. "index.html",
//                                   "blog.html", "news.html")
//
// env.ASSETS is the R2 binding for the public bundle; it's declared
// automatically by cloudflare_bindings.go when compute routes exist.

/**
 * Serve a /_next/static or /public path from R2. Returns null on miss so
 * the dispatcher can fall through to a 404 or compute route. Pass the
 * request so Range headers are honored (Safari needs 206 for video).
 */
export async function serveStaticFromR2(env, pathname, manifest, request) {
  if (!env.ASSETS) return null;

  const key = r2KeyForStatic(pathname, manifest?.assetVersion);
  if (!key) return null;

  return respondFromR2(
    env,
    key,
    request,
    pathname.startsWith("/_next/static/")
      ? "public, max-age=31536000, immutable"
      : "public, max-age=300",
  );
}

/**
 * Serve a public/* file requested at the bare root path (e.g.
 * /install.sh, /robots.txt, /favicon.ico). Next serves public/ at the
 * root, and the packager uploads those files to R2 keyed by their
 * basename — so the request path minus the leading slash is the R2
 * key. Restricted to paths whose final segment contains a "." to keep
 * real 404s from spending an R2 GET each.
 */
export async function serveRootPublicFromR2(env, pathname, manifest, request) {
  if (!env.ASSETS) return null;
  if (pathname.length < 2 || pathname.endsWith("/")) return null;
  const last = pathname.slice(pathname.lastIndexOf("/") + 1);
  if (!last.includes(".")) return null;

  const key = safeDecode(pathname.slice(1));
  // Never serve prerendered PAGE HTML here — those keys are the SSG/ISR route
  // targets, reachable only through the guarded dispatch path. Serving them at
  // their bare ".html" key (e.g. /dashboard.html) would bypass the edge guard,
  // which matched the request path "/dashboard.html", not the protected route
  // "/dashboard".
  if (isPrerenderedPageKey(key, manifest)) return null;

  return respondFromR2(env, versionedKey(key, manifest?.assetVersion), request, "public, max-age=300");
}

// Media types for files uploaded before the packager knew them (they were
// stored as application/octet-stream, which Safari refuses to play).
const MEDIA_TYPES = {
  mp4: "video/mp4",
  m4v: "video/mp4",
  webm: "video/webm",
  mov: "video/quicktime",
  ogv: "video/ogg",
  mp3: "audio/mpeg",
  m4a: "audio/mp4",
  wav: "audio/wav",
  ogg: "audio/ogg",
  vtt: "text/vtt; charset=utf-8",
};

/**
 * GET an R2 object and build the response. When the request has a Range
 * header, the range is forwarded to R2 and answered with 206 and
 * Content-Range; browsers (Safari above all) need that to play or seek
 * video. A Range R2 can't satisfy falls back to the full 200 body, which
 * RFC 9110 allows. Returns null on a miss.
 */
// parseRange turns a single "bytes=a-b" / "bytes=a-" / "bytes=-n" header into
// an inclusive [start, end] within size, or null when it is malformed,
// multi-range or unsatisfiable (the caller then serves the whole file).
export function parseRange(header, size) {
  const m = /^bytes=(\d*)-(\d*)$/.exec(String(header).trim());
  if (!m || (m[1] === "" && m[2] === "") || size <= 0) return null;
  let start, end;
  if (m[1] === "") {
    const n = Number(m[2]);
    if (n === 0) return null;
    start = Math.max(0, size - n);
    end = size - 1;
  } else {
    start = Number(m[1]);
    end = m[2] === "" ? size - 1 : Math.min(Number(m[2]), size - 1);
  }
  if (start >= size || end < start) return null;
  return { start, end };
}

async function respondFromR2(env, key, request, cacheControl) {
  const rangeHeader = request?.headers?.get?.("range");
  let obj = null;
  let span = null;
  // Work out the byte span ourselves from the object's size, then ask R2 for
  // exactly that, so Content-Range never depends on R2's own range echo.
  if (rangeHeader && typeof env.ASSETS.head === "function") {
    try {
      const meta = await env.ASSETS.head(key);
      if (!meta) return null;
      span = parseRange(rangeHeader, meta.size);
      if (span) {
        obj = await env.ASSETS.get(key, { range: { offset: span.start, length: span.end - span.start + 1 } });
        if (obj && typeof obj.size === "number") span.size = obj.size;
        else if (obj) span.size = meta.size;
      }
    } catch {
      obj = null;
      span = null;
    }
    if (!obj) span = null;
  }
  if (!obj) obj = await env.ASSETS.get(key);
  if (!obj) return null;

  const headers = new Headers();
  obj.writeHttpMetadata?.(headers);
  if (obj.httpEtag) headers.set("etag", obj.httpEtag);
  if (!headers.has("cache-control")) headers.set("cache-control", cacheControl);
  const ct = headers.get("content-type");
  if (!ct || ct === "application/octet-stream") {
    const ext = key.slice(key.lastIndexOf(".") + 1).toLowerCase();
    if (MEDIA_TYPES[ext]) headers.set("content-type", MEDIA_TYPES[ext]);
  }
  headers.set("accept-ranges", "bytes");

  if (span) {
    headers.set("content-range", `bytes ${span.start}-${span.end}/${span.size}`);
    headers.set("content-length", String(span.end - span.start + 1));
    return new Response(obj.body, { status: 206, headers });
  }
  return new Response(obj.body, { headers });
}

/**
 * isPrerenderedPageKey reports whether an R2 key is a prerendered SSG/ISR page
 * target (as opposed to a genuine public/ file). Used to keep page HTML out of
 * the unguarded root-public serving path — see serveRootPublicFromR2.
 */
function isPrerenderedPageKey(key, manifest) {
  const routes = manifest?.routes;
  if (!routes) return false;
  for (const bucket of ["ssg", "isr"]) {
    const table = routes[bucket];
    if (!table) continue;
    for (const target of Object.values(table)) {
      if (typeof target === "string" && target.replace(/^\/+/, "") === key) {
        return true;
      }
    }
  }
  return false;
}

/**
 * Serve a pre-rendered HTML file (SSG or ISR) from R2. The dispatcher
 * resolves the R2 key from manifest.routes.ssg/isr and passes it here.
 */
export async function serveSSGFromR2(env, htmlKey, manifest) {
  if (!env.ASSETS) return null;
  // Manifest entries are typically "/foo.html" — normalize to the bare key.
  const key = versionedKey(htmlKey.replace(/^\/+/, ""), manifest?.assetVersion);
  const obj = await env.ASSETS.get(key);
  if (!obj) return null;

  const headers = new Headers();
  obj.writeHttpMetadata?.(headers);
  if (!headers.has("content-type")) {
    headers.set("content-type", "text/html; charset=utf-8");
  }
  if (!headers.has("cache-control")) {
    headers.set("cache-control", "public, max-age=0, must-revalidate");
  }
  return new Response(obj.body, { headers });
}

/**
 * Serve an ISR pre-rendered HTML file from R2 while enforcing time-based
 * `revalidate` intervals from manifest.isr.intervals.
 * @returns {Promise<{ response: Response|null, expired: boolean }>}
 */
export async function serveISRFromR2(env, htmlKey, manifest, revalidateSeconds = 0) {
  if (!env.ASSETS) return { response: null, expired: false };
  const key = versionedKey(htmlKey.replace(/^\/+/, ""), manifest?.assetVersion);
  const obj = await env.ASSETS.get(key);
  if (!obj) return { response: null, expired: false };

  if (revalidateSeconds > 0) {
    const stamped = Number(obj.customMetadata?.revalidatedAt) ||
      (obj.uploaded instanceof Date ? obj.uploaded.getTime() : 0);
    if (stamped > 0 && Date.now() - stamped > revalidateSeconds * 1000) {
      return { response: null, expired: true };
    }
  }

  const headers = new Headers();
  obj.writeHttpMetadata?.(headers);
  if (!headers.has("content-type")) {
    headers.set("content-type", "text/html; charset=utf-8");
  }
  if (!headers.has("cache-control")) {
    headers.set("cache-control", "public, max-age=0, must-revalidate");
  }
  return { response: new Response(obj.body, { headers }), expired: false };
}

function r2KeyForStatic(pathname, assetVersion) {
  let key;
  if (pathname.startsWith("/_next/static/")) {
    key = pathname.slice(1); // drop leading slash
  } else if (pathname.startsWith("/public/")) {
    key = pathname.slice("/public/".length);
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
  const decoded = safeDecode(key);
  return pathname.startsWith("/_next/static/")
    ? decoded
    : versionedKey(decoded, assetVersion);
}

export function versionedKey(key, assetVersion) {
  return assetVersion
    ? `_nextdeploy/releases/${assetVersion}/${key}`
    : key;
}

// safeDecode URL-decodes a key, falling back to the raw value on a malformed
// escape sequence (never throws — a bad %xx must not 500 the asset path).
function safeDecode(s) {
  try {
    return decodeURIComponent(s);
  } catch {
    return s;
  }
}
