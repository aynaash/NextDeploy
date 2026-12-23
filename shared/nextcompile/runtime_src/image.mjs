// @ts-check
// /_next/image handler — Next.js's image optimization endpoint.
//
// Contract:
//   GET /_next/image?url=<src>&w=<width>&q=<quality>[&fm=<format>]
//
// Behavior:
//   1. Validate src against manifest.images.remotePatterns (anti-SSRF).
//   2. If env.IMAGES binding exists (Cloudflare Images), use its transform
//      API — best-quality output with native edge transcoding.
//   3. Otherwise fall back to fetch+return: pass the upstream image through
//      (resized by cf.image when Cloudflare's image resizing is on) with a
//      reasonable cache policy.
//
// Security, matching Next's own optimizer:
//   - every remote hostname must match a remotePatterns / domains entry;
//     Next's default is deny-all for external domains until the app opts in;
//   - loopback / private / link-local / reserved IP literals are refused, on
//     the first URL and on every redirect hop (redirects are followed by
//     hand, at most 3, so a redirect can't reach a host the first URL could
//     not);
//   - the upstream must be an image (not SVG), and every response carries a
//     sandboxing Content-Security-Policy and nosniff, so an allowlisted host
//     serving HTML or SVG can't run script on the app's origin;
//   - only image-describing headers are copied from the upstream (never
//     Set-Cookie).
//
// Not covered here: a hostname that resolves to a private address. Workers
// have no DNS lookup that fetch() would honour, so that check can only be
// done by the network that performs the fetch.

import { serveStaticFromR2, serveRootPublicFromR2 } from "./serve.mjs";
import { isInternalTriggerPath } from "./trigger_path.mjs";

// The edge cache TTL when the manifest has no images.minimumCacheTTL (it
// comes from the build's resolved config, which always has one).
const DEFAULT_CACHE_TTL = 60 * 60 * 24; // 24h
// Next's defaults: images.maximumRedirects and images.maximumResponseBody.
const MAX_REDIRECTS = 3;
const MAX_UPSTREAM_BYTES = 50_000_000;
// Next's images.deviceSizes / imageSizes / qualities defaults
// (next/dist/shared/lib/image-config.js). Every allowed (w, q) pair is one
// billed Cloudflare transform and one cache entry per image and format, so
// only these, or the app's own lists, are accepted. Next 16 dropped 16 from
// imageSizes and limited qualities to [75]; before 16, qualities was
// undefined, which allows any 1-100.
const DEFAULT_DEVICE_SIZES = [640, 750, 828, 1080, 1200, 1920, 2048, 3840];
const DEFAULT_IMAGE_SIZES = [32, 48, 64, 96, 128, 256, 384];
const DEFAULT_IMAGE_SIZES_BEFORE_16 = [16, 32, 48, 64, 96, 128, 256, 384];
const DEFAULT_QUALITIES = [75];
// Next's limit on the length of ?url=.
const MAX_URL_PARAM_LENGTH = 3072;
// Next adds these to an app's own localPatterns: static imports are always
// allowed (next/dist/server/config.js).
/** @type {LocalPattern[]} */
const STATIC_IMPORT_LOCAL_PATTERNS = [
  { pathname: "/_next/static/media/**", search: "" },
  { pathname: "/_next/static/immutable/media/**", search: "" },
];
// Next 16's default when an app declares no localPatterns: any local path,
// but no query string.
/** @type {LocalPattern[]} */
const DEFAULT_LOCAL_PATTERNS = [{ pathname: "**", search: "" }];
// Next's default images.contentSecurityPolicy and contentDispositionType.
const IMAGE_CSP = "script-src 'none'; frame-src 'none'; sandbox;";
const IMAGE_DISPOSITION = "attachment";

// Output formats accepted from ?fm= and negotiated from Accept: short name →
// MIME type. Limited to what both Cloudflare paths can produce.
const OUTPUT_FORMATS = new Map([
  ["avif", "image/avif"],
  ["webp", "image/webp"],
  ["jpeg", "image/jpeg"],
  ["jpg", "image/jpeg"],
  ["png", "image/png"],
]);
// Source types the Images binding can re-encode to as-is.
const IMAGES_BINDING_OUTPUT = new Set(["image/jpeg", "image/png", "image/gif", "image/webp", "image/avif"]);
// Upstream headers worth keeping on a passthrough response. Cache-Control
// is Next's own (imageCacheControl), never the upstream's.
const PASSTHROUGH_HEADERS = ["content-length", "etag", "last-modified"];
// Next's Cache-Control for a static import (/_next/static/media): a year.
const STATIC_IMAGE_CACHE_CONTROL = "public, max-age=315360000, immutable";
// The file extension Next's Content-Disposition gives each output type (the
// "mime" package send uses, with Next's avif / heic / jxl additions).
const IMAGE_EXTENSIONS = new Map([
  ["image/avif", "avif"],
  ["image/webp", "webp"],
  ["image/png", "png"],
  ["image/apng", "apng"],
  ["image/jpeg", "jpeg"],
  ["image/gif", "gif"],
  ["image/svg+xml", "svg"],
  ["image/x-icon", "ico"],
  ["image/bmp", "bmp"],
  ["image/tiff", "tiff"],
  ["image/heic", "heic"],
  ["image/jxl", "jxl"],
  ["image/jp2", "jp2"],
]);

/**
 * next.config images.remotePatterns entry, as the manifest carries it.
 * @typedef {object} RemotePattern
 * @property {string} [protocol]
 * @property {string} [hostname]
 * @property {string} [port]
 * @property {string} [pathname]
 * @property {string} [search]
 */

/**
 * next.config images.localPatterns entry, as the manifest carries it. An
 * absent search allows any query string; "" allows none.
 * @typedef {object} LocalPattern
 * @property {string} [pathname]
 * @property {string} [search]
 */

/**
 * @typedef {object} ImagesConfig
 * @property {RemotePattern[]} [remotePatterns]
 * @property {LocalPattern[]} [localPatterns]  absent: Next's version default
 * @property {string[]} [domains]
 * @property {string[]} [formats]
 * @property {boolean} [unoptimized]
 * @property {number[]} [deviceSizes]  allowed ?w= values, with imageSizes
 * @property {number[]} [imageSizes]
 * @property {number[]} [qualities]    allowed ?q= values
 * @property {boolean} [dangerouslyAllowSVG]  serve SVG sources as is
 * @property {string} [contentSecurityPolicy]
 * @property {string} [contentDispositionType]  "attachment" or "inline"
 * @property {number} [minimumCacheTTL]  seconds
 * @property {number} [maximumRedirects]
 * @property {number} [maximumResponseBody]  bytes
 */

/**
 * The images limits in force: the app's next.config values, Next's defaults
 * for the rest.
 * @typedef {object} ImageLimits
 * @property {number} maxRedirects
 * @property {number} maxBytes
 * @property {number} ttl
 * @property {string} csp
 * @property {string} disposition
 * @property {boolean} allowSVG
 */

/**
 * The manifest fields the handler reads. nextVersion picks Next's defaults
 * (they changed in Next 16); unknown means the latest.
 * @typedef {import("./serve.mjs").AssetManifest & { images?: ImagesConfig, nextVersion?: string, basePath?: string }} ImageManifest
 */
/** @typedef {import("./serve.mjs").AssetEnv & { IMAGES?: unknown }} ImageEnv */

/**
 * The subset of the Cloudflare Images binding this module calls.
 * @typedef {object} ImagesBinding
 * @property {(stream: ReadableStream) => ImageTransformer} input
 */

/**
 * @typedef {object} ImageTransformer
 * @property {(transform: { width?: number }) => ImageTransformer} transform
 * @property {(options: { format: string, quality?: number }) => Promise<{ response(): Response }>} output
 */

/**
 * Optional Wasm transform an app can install on globalThis.
 * @typedef {(input: Uint8Array, options: { width: number, quality: number, format: string, sourceContentType: string }) => Promise<{ body: BodyInit, contentType: string }>} WasmImageTransform
 */

/**
 * @typedef {object} LoadArgs
 * @property {URL} resolvedURL
 * @property {string} href  the source as Next's validateParams leaves it
 *   (the raw ?url= for a local image, the parsed URL for a remote one): it
 *   names the file in Content-Disposition and marks a static import
 * @property {URL} appURL
 * @property {boolean} sameOrigin
 * @property {ImageEnv} env
 * @property {ImageManifest} manifest
 * @property {ImageLimits} limits
 * @property {InternalFetch | undefined} [loadLocal]
 * @property {boolean} [publicViaApp]
 */

/**
 * Answers a same-origin image URL by running the app itself (its router,
 * middleware, route handlers), the way Next's fetchInternalImage hands a
 * local `url` to its own request handler instead of the network.
 * @typedef {(url: URL) => Promise<Response>} InternalFetch
 */

/**
 * @typedef {object} TransformOpts
 * @property {number} width
 * @property {number} quality
 * @property {string} format short output format ("avif", …), or "" to keep the source format
 * @property {boolean} varyAccept whether format was negotiated from the Accept header
 */

/** A request the handler refuses, carrying the HTTP status to answer with. */
class ImageError extends Error {
  /**
   * @param {number} status
   * @param {string} message
   */
  constructor(status, message) {
    super(message);
    this.name = "ImageError";
    this.status = status;
  }
}

/**
 * What an engine lets the optimizer ask it. Every hook is optional: without
 * it the optimizer behaves as it always has.
 * @typedef {object} ImageHooks
 * @property {(target: URL) => Promise<URL | null>} [authorizeLocal]  for a
 *   same-origin source: the URL to load it from (the same one, or where the
 *   app's middleware rewrote it), or null when the app refuses it (legacy
 *   engine: dispatcher.mjs authorizeLocalImage).
 * @property {InternalFetch} [loadLocal]  how to load a same-origin image that
 *   is not a build asset (/_next/static) or public/ file on R2: through the
 *   app's own router, never a network request to its origin (nextserver
 *   engine). Without it such an image is fetched over the network.
 * @property {boolean} [publicViaApp]  with loadLocal: public/ files go
 *   through the app's router too (nextserver engine, when middleware / proxy
 *   or next.config headers / redirects / rewrites run ahead of Next's
 *   filesystem phase), so a middleware denial or rewrite of a public image
 *   applies to /_next/image as it does in Next. /_next/static stays on R2:
 *   the engine serves it from R2 ahead of the router for every request.
 */

/**
 * @param {Request} request
 * @param {ImageEnv} env
 * @param {ImageManifest} manifest
 * @param {ImageHooks} [hooks]
 * @returns {Promise<Response>}
 */
export async function handleImageRequest(request, env, manifest, hooks = {}) {
  try {
    return await handle(request, env, manifest, hooks);
  } catch (err) {
    if (err instanceof ImageError) return textError(err.status, err.message);
    throw err;
  }
}

/**
 * @param {Request} request
 * @param {ImageEnv} env
 * @param {ImageManifest} manifest
 * @param {ImageHooks} hooks
 * @returns {Promise<Response>}
 */
async function handle(request, env, manifest, hooks) {
  const url = new URL(request.url);
  const src = url.searchParams.get("url");
  if (!src) {
    return textError(400, "missing ?url= parameter");
  }

  const size = validateSize(url.searchParams, manifest.images, nextMajor(manifest.nextVersion));
  if (typeof size === "string") return textError(400, size);
  const { width, quality } = size;
  const fm = url.searchParams.get("fm");
  if (fm && !OUTPUT_FORMATS.has(fm)) {
    return textError(400, "unsupported ?fm= format");
  }
  // An explicit ?fm= wins; otherwise pick from next.config formats by what
  // this browser accepts, like Next (a browser without AVIF gets WebP or the
  // source format, never an image it can't decode).
  const format = fm ?? negotiateFormat(manifest.images?.formats, request.headers.get("accept"));

  // Classify the way Next's validateParams does, then judge the RESOLVED URL,
  // never the raw string: a local image is a "/path" (not "//host"), anything
  // else must be an absolute http(s) URL that a remotePatterns entry allows,
  // even on the app's own host. "../x", "x" and "\x" are refused, so no
  // spelling reaches an R2 file the guard did not see (resolveImageSource).
  const source = resolveImageSource(src, url);
  if ("error" in source) return textError(400, source.error);
  let resolvedURL = source.url;
  if (source.local && !localPatternAllowed(resolvedURL, manifest)) {
    return textError(400, '"url" parameter is not allowed');
  }

  // Next's validateParams refuses a remote URL no remotePatterns / domains
  // entry allows with a 400, before it looks at the address; a private
  // address the app did allowlist is refused below, with the same 400.
  if (!source.local && !passesRemotePatternCheck(resolvedURL, manifest)) {
    return textError(400, '"url" parameter is not allowed');
  }
  const sameOrigin = checkTarget(resolvedURL, url);
  // The app renders a same-origin source without another pass through the
  // Worker's fetch(), which is what refuses outside requests for these.
  if (sameOrigin && isInternalTriggerPath(resolvedURL.pathname)) {
    return textError(400, '"url" parameter is not allowed');
  }

  // The transform's identity: the resolved source and the validated
  // parameters, never the raw query, so unknown parameters ("&r=1") can't
  // mint new transforms or cache entries.
  const identity = { src: resolvedURL.href, width, quality };
  // Next fetches a same-origin source through the app's router, middleware
  // included; an engine that does not dispatch it that way says here whether
  // the app serves it. Before any transform or cached copy is served.
  if (sameOrigin && hooks.authorizeLocal) {
    const allowed = await hooks.authorizeLocal(resolvedURL);
    // Next's answer when what its router returned is not an image.
    if (allowed?.origin !== url.origin) return textError(400, "The requested resource isn't a valid image.");
    resolvedURL = /** @type {URL} */ (allowed);
  }

  /** @type {LoadArgs} */
  const loadArgs = {
    resolvedURL,
    href: source.local ? src : source.url.href,
    appURL: url,
    sameOrigin,
    env,
    manifest,
    limits: imageLimits(manifest.images),
    loadLocal: hooks.loadLocal,
    publicViaApp: hooks.publicViaApp === true,
  };
  /** @type {TransformOpts} */
  const opts = { width, quality, format, varyAccept: !fm };

  if (manifest.images?.unoptimized) {
    return passthroughFetch(loadArgs, { width: 0, quality, format: "", varyAccept: false });
  }
  if (isImagesBinding(env.IMAGES)) {
    return transformWithCloudflareImages(env.IMAGES, loadArgs, opts);
  }
  const wasm = wasmTransform();
  return wasm
    ? transformWithWasmAndCache(wasm, request, loadArgs, opts, identity)
    : passthroughFetch(loadArgs, opts);
}

/**
 * The limits next.config sets, with Next's default for each one it leaves
 * out. A value of the wrong type counts as left out.
 * @param {ImagesConfig | undefined} images
 * @returns {ImageLimits}
 */
function imageLimits(images) {
  /**
   * @param {unknown} v
   * @param {number} fallback
   * @returns {number}
   */
  const count = (v, fallback) => (typeof v === "number" && Number.isInteger(v) && v >= 0 ? v : fallback);
  /**
   * @param {unknown} v
   * @param {string} fallback
   * @returns {string}
   */
  const text = (v, fallback) => (typeof v === "string" && v !== "" ? v : fallback);
  return {
    maxRedirects: count(images?.maximumRedirects, MAX_REDIRECTS),
    maxBytes: count(images?.maximumResponseBody, MAX_UPSTREAM_BYTES),
    ttl: count(images?.minimumCacheTTL, DEFAULT_CACHE_TTL),
    csp: text(images?.contentSecurityPolicy, IMAGE_CSP),
    disposition: text(images?.contentDispositionType, IMAGE_DISPOSITION),
    allowSVG: images?.dangerouslyAllowSVG === true,
  };
}

/**
 * Resolve ?url= the way Next's image optimizer classifies it (validateParams):
 * a local image is a path starting with one "/"; anything else must parse as
 * an absolute URL on its own. Protocol-relative ("//host"), relative
 * ("../x", "x") and backslash ("\\x", "/\\host", which the URL parser reads
 * as "//host") forms are refused, so the only local targets are the ones the
 * guard routes (guard.mjs requestRoutes uses this same function). A local
 * target that is the optimizer itself is refused: it would fetch itself.
 *
 * @param {string} src the raw ?url= value
 * @param {URL} appURL the /_next/image request URL
 * @returns {{ url: URL, local: boolean } | { error: string }}
 */
export function resolveImageSource(src, appURL) {
  if (src.length > MAX_URL_PARAM_LENGTH) return { error: '"url" parameter is too long' };
  if (src.startsWith("//")) return { error: '"url" parameter cannot be a protocol-relative URL (//)' };
  if (src.startsWith("/")) {
    if (src.startsWith("/\\")) return { error: '"url" parameter is invalid' };
    let local;
    try {
      local = new URL(src, appURL.origin);
    } catch {
      return { error: '"url" parameter is invalid' };
    }
    if (local.origin !== appURL.origin) return { error: '"url" parameter is invalid' };
    let decoded;
    try {
      decoded = decodeURIComponent(local.pathname);
    } catch {
      return { error: '"url" parameter is invalid' };
    }
    if (/\/_next\/image($|\/)/.test(decoded)) return { error: '"url" parameter cannot be recursive' };
    return { url: local, local: true };
  }
  let remote;
  try {
    remote = new URL(src);
  } catch {
    return { error: '"url" parameter is invalid' };
  }
  if (remote.protocol !== "http:" && remote.protocol !== "https:") return { error: '"url" parameter is invalid' };
  return { url: remote, local: false };
}

/**
 * The major version of manifest.nextVersion: an installed version
 * ("16.0.10", "v15.4.0-canary.1") or a package.json range ("^15.3.0",
 * "~16.1.0", ">=15.2.0 <17"), read as its lowest concrete version. 0 when
 * unknown ("latest", "workspace:*", "<16", absent): that selects the looser
 * pre-16 defaults, because a 400 for an image the app's own Next would serve
 * breaks the page, while the wider set is still a fixed, finite one.
 * @param {string | undefined} version
 * @returns {number}
 */
function nextMajor(version) {
  const m = /^\s*(?:[=^~]|>=?)?\s*v?(\d+)(?:[.\s]|$)/.exec(version ?? "");
  return m?.[1] ? Number(m[1]) : 0;
}

/**
 * Next's hasLocalMatch over the localPatterns in effect: the app's own list
 * plus the static-import patterns Next adds, or Next 16's default (any path,
 * no query string). Before Next 16 an app without localPatterns allows every
 * local image.
 * @param {URL} local
 * @param {ImageManifest} manifest
 * @returns {boolean}
 */
function localPatternAllowed(local, manifest) {
  const own = manifest.images?.localPatterns;
  let patterns;
  if (Array.isArray(own)) patterns = [...own, ...STATIC_IMPORT_LOCAL_PATTERNS];
  else if (nextMajor(manifest.nextVersion) >= 16) patterns = DEFAULT_LOCAL_PATTERNS;
  else return true;
  return patterns.some(
    (p) => (p.search === undefined || p.search === local.search) && globToRegExp(p.pathname ?? "**", true).test(local.pathname),
  );
}

/**
 * checkTarget refuses a URL the proxy must never fetch and reports whether
 * it is same-origin with the app. Only http(s) is fetchable (blocks data:,
 * file:, blob:, …). A cross-origin loopback / private / link-local IP
 * literal is refused even if an operator allowlisted too broadly (blocks the
 * 169.254.169.254 metadata endpoint, localhost, private ranges). The app's
 * own origin is allowed, so `nextdeploy dev` on localhost still serves its
 * images.
 * @param {URL} target
 * @param {URL} appURL
 * @returns {boolean} whether target is same-origin with the app
 */
function checkTarget(target, appURL) {
  if (target.protocol !== "http:" && target.protocol !== "https:") {
    throw new ImageError(400, "unsupported url scheme");
  }
  const sameOrigin = target.origin === appURL.origin;
  if (!sameOrigin && isBlockedHost(target.hostname)) {
    // Next 16 refuses a private address with the same 400 and text as a host
    // nobody allowlisted (fetchExternalImage). Unlike Next, there is no
    // dangerouslyAllowLocalIP: a Worker never fetches a private address.
    throw new ImageError(400, '"url" parameter is not allowed');
  }
  return sameOrigin;
}

/**
 * isBlockedHost reports whether a URL hostname (as the WHATWG parser leaves
 * it: IPv4 in dotted-decimal, IPv6 bracketed and compressed) names loopback,
 * a private, link-local, shared, multicast or reserved address, or a
 * localhost name. Like Next's isPrivateIp, only ordinary unicast passes;
 * IPv4-mapped IPv6 is judged by its IPv4 address.
 * @param {string} hostname
 * @returns {boolean}
 */
export function isBlockedHost(hostname) {
  const h = hostname.toLowerCase().replace(/\.$/, "");
  if (h === "localhost" || h.endsWith(".localhost")) return true;
  if (h.startsWith("[") && h.endsWith("]")) return isBlockedIPv6(h.slice(1, -1));
  const v4 = parseIPv4(h);
  return v4 !== null && isBlockedIPv4(v4);
}

/**
 * @param {string} h
 * @returns {number | null} the address as an unsigned 32-bit number
 */
function parseIPv4(h) {
  const m = /^(\d{1,3})\.(\d{1,3})\.(\d{1,3})\.(\d{1,3})$/.exec(h);
  if (!m) return null;
  let n = 0;
  for (const part of m.slice(1)) {
    const octet = Number(part);
    if (octet > 255) return null;
    n = n * 256 + octet;
  }
  return n;
}

// [network, prefix length]: everything ipaddr.js does not call "unicast".
/** @type {[number, number][]} */
const BLOCKED_V4 = [
  [0x00000000, 8], // 0.0.0.0/8 "this network"
  [0x0a000000, 8], // 10/8 private
  [0x64400000, 10], // 100.64/10 carrier-grade NAT
  [0x7f000000, 8], // 127/8 loopback
  [0xa9fe0000, 16], // 169.254/16 link-local (cloud metadata)
  [0xac100000, 12], // 172.16/12 private
  [0xc0000000, 24], // 192.0.0/24 IETF protocol assignments
  [0xc0000200, 24], // 192.0.2/24 documentation
  [0xc0586300, 24], // 192.88.99/24 6to4 relay
  [0xc0a80000, 16], // 192.168/16 private
  [0xc6120000, 15], // 198.18/15 benchmarking
  [0xc6336400, 24], // 198.51.100/24 documentation
  [0xcb007100, 24], // 203.0.113/24 documentation
  [0xe0000000, 4], // 224/4 multicast
  [0xf0000000, 4], // 240/4 reserved, incl. 255.255.255.255
];

/**
 * @param {number} addr
 * @returns {boolean}
 */
function isBlockedIPv4(addr) {
  return BLOCKED_V4.some(([net, bits]) => Math.floor(addr / 2 ** (32 - bits)) === Math.floor(net / 2 ** (32 - bits)));
}

/**
 * @param {string} h IPv6 address without brackets, as the URL parser prints it
 * @returns {number[] | null} the eight 16-bit groups
 */
function parseIPv6(h) {
  // The URL parser prints IPv6 without embedded IPv4, compressed, lowercase.
  const halves = h.split("::");
  if (halves.length > 2) return null;
  /** @param {string} s */
  const groups = (s) => (s === "" ? [] : s.split(":").map((g) => Number.parseInt(g, 16)));
  const head = groups(halves[0] ?? "");
  const tail = halves.length === 2 ? groups(halves[1] ?? "") : [];
  const fill = halves.length === 2 ? 8 - head.length - tail.length : 0;
  const all = [...head, ...Array.from({ length: fill }, () => 0), ...tail];
  if (all.length !== 8 || all.some((g) => !Number.isInteger(g) || g < 0 || g > 0xffff)) return null;
  return all;
}

/**
 * @param {string} h
 * @returns {boolean}
 */
function isBlockedIPv6(h) {
  const g = parseIPv6(h);
  if (!g) return true; // not an address we understand: refuse
  const [g0 = 0, g1 = 0, g2 = 0, g3 = 0, g4 = 0, g5 = 0, g6 = 0, g7 = 0] = g;
  const low32 = g6 * 0x10000 + g7;
  const firstFiveZero = g0 === 0 && g1 === 0 && g2 === 0 && g3 === 0 && g4 === 0;
  if (firstFiveZero && g5 === 0xffff) return isBlockedIPv4(low32); // ::ffff:a.b.c.d mapped
  if (firstFiveZero && g5 === 0) return true; // ::, ::1, ::a.b.c.d (IPv4-compatible)
  if (g0 === 0 && g1 === 0 && g2 === 0 && g3 === 0 && g4 === 0xffff && g5 === 0) return true; // ::ffff:0:a.b.c.d (RFC 6145)
  if (g0 === 0x64 && g1 === 0xff9b) return true; // 64:ff9b::/96 and 64:ff9b:1::/48 NAT64
  if (g0 === 0x100 && g1 === 0 && g2 === 0 && g3 === 0) return true; // 100::/64 discard
  if (g0 === 0x2001 && g1 < 0x200) return true; // 2001::/23 IETF (Teredo, benchmarking, ORCHID)
  if (g0 === 0x2001 && g1 === 0xdb8) return true; // documentation
  if (g0 === 0x2002) return true; // 6to4
  if ((g0 & 0xfe00) === 0xfc00) return true; // fc00::/7 unique local
  if ((g0 & 0xffc0) === 0xfe80) return true; // fe80::/10 link-local
  if ((g0 & 0xffc0) === 0xfec0) return true; // fec0::/10 site-local (deprecated)
  if ((g0 & 0xff00) === 0xff00) return true; // ff00::/8 multicast
  return false;
}

/**
 * @param {URL} srcURL
 * @param {ImageManifest} manifest
 * @returns {boolean}
 */
function passesRemotePatternCheck(srcURL, manifest) {
  const images = manifest.images;
  if (!images) return false;
  if (Array.isArray(images.domains) && images.domains.some((d) => d !== "" && srcURL.hostname === d)) {
    return true; // Legacy Next 12–13 `images.domains`: exact hostname match.
  }
  return Array.isArray(images.remotePatterns) && images.remotePatterns.some((p) => remotePatternMatches(srcURL, p));
}

/**
 * Next 14+ `images.remotePatterns`, with the semantics of Next's
 * matchRemotePattern: each declared field must match; protocol and port are
 * exact (port "" means the default port only); a pattern without hostname
 * matches nothing (Next rejects it); pathname defaults to "**".
 * @param {URL} srcURL
 * @param {RemotePattern} p
 * @returns {boolean}
 */
export function remotePatternMatches(srcURL, p) {
  if (p.protocol !== undefined && p.protocol.replace(/:$/, "") !== srcURL.protocol.replace(/:$/, "")) return false;
  if (p.port !== undefined && p.port !== srcURL.port) return false;
  if (!p.hostname) return false;
  if (!globToRegExp(p.hostname, false).test(srcURL.hostname)) return false;
  if (p.search !== undefined && p.search !== srcURL.search) return false;
  return globToRegExp(p.pathname ?? "**", true).test(srcURL.pathname);
}

/**
 * globToRegExp compiles the part of picomatch's glob syntax remotePatterns
 * use, matching how Next's picomatch treats it: "/" separates segments; a
 * segment that is exactly "**" spans any number of segments (a trailing
 * "/**" also matches the bare prefix); any other "*" run matches within one
 * segment, at least one character when it is the whole segment; "?" is one
 * character. A hostname is one segment, so "*.example.com" also matches
 * "a.b.example.com" in Next, and never a name starting with "." or the bare
 * "example.com". Other glob syntax ([], {}, extglobs) is matched literally,
 * which can only deny, never allow, more than Next.
 * @param {string} glob
 * @param {boolean} isPath
 * @returns {RegExp}
 */
function globToRegExp(glob, isPath) {
  if (!isPath) return new RegExp(`^${segmentToRegExp(glob, false)}$`);
  let out = "";
  glob.split("/").forEach((seg, i) => {
    if (seg === "**") {
      out += i === 0 ? ".*" : "(?:/.*)?";
    } else {
      out += (i === 0 ? "" : "/") + segmentToRegExp(seg, true);
    }
  });
  return new RegExp(`^${out}$`);
}

/**
 * @param {string} seg
 * @param {boolean} dot whether a leading "*" may match a leading "."
 * @returns {string}
 */
function segmentToRegExp(seg, dot) {
  const noDot = dot ? "" : "(?!\\.)";
  if (/^\*+$/.test(seg)) return `${noDot}[^/]+`;
  let out = "";
  for (let i = 0; i < seg.length; i++) {
    const c = seg.charAt(i);
    if (c === "*") {
      while (seg.charAt(i + 1) === "*") i++;
      out += out === "" ? `${noDot}[^/]*` : "[^/]*";
    } else if (c === "?") {
      out += "[^/]";
    } else {
      out += c.replace(/[.+^${}()|[\]\\]/g, "\\$&");
    }
  }
  return out;
}

/**
 * negotiateFormat picks the output format: the next.config format this
 * browser accepts with the highest q (ties go to config order), or "" to keep
 * the source format. Like Next, a format counts only when the Accept header
 * names it; "image/*" alone does not opt in to AVIF.
 * @param {string[] | undefined} formats MIME types from next.config, e.g. "image/avif"
 * @param {string | null} accept
 * @returns {string} a short format name, or ""
 */
export function negotiateFormat(formats, accept) {
  if (!Array.isArray(formats) || !accept) return "";
  /** @type {Map<string, number>} */
  const q = new Map();
  for (const part of accept.toLowerCase().split(",")) {
    const [type = "", ...params] = part.split(";").map((s) => s.trim());
    let weight = 1;
    for (const p of params) {
      const m = /^q=([0-9.]+)$/.exec(p);
      if (m) weight = Number(m[1]);
    }
    if (Number.isFinite(weight)) q.set(type, weight);
  }
  let best = "";
  let bestQ = 0;
  for (const mime of formats) {
    const short = mime.replace(/^image\//, "");
    const weight = q.get(mime.toLowerCase()) ?? 0;
    if (OUTPUT_FORMATS.has(short) && weight > bestQ) {
      best = short;
      bestQ = weight;
    }
  }
  return best;
}

/**
 * Load the source image: from R2 for a same-origin build asset or public
 * file; any other same-origin image (a route handler such as /api/avatar)
 * from the app itself through args.loadLocal, never a network request
 * to the Worker's own origin; otherwise with fetch(), following redirects by
 * hand so every hop is checked again.
 * @param {LoadArgs} args
 * @param {RequestInitCfProperties} cfOpts
 * @returns {Promise<Response>}
 */
async function loadUpstreamImage(args, cfOpts) {
  const pathname = args.sameOrigin ? appPathUnder(args.resolvedURL.pathname, args.manifest.basePath ?? "") : null;
  if (pathname !== null && args.env.ASSETS) {
    const fromStatic = await serveStaticFromR2(args.env, pathname);
    if (fromStatic) return fromStatic;
    // A public file goes through the app's router when something there runs
    // ahead of Next's filesystem phase (middleware, a rewrite), as Next's
    // fetchInternalImage does.
    if (!(args.publicViaApp && args.loadLocal)) {
      const fromPublic = await serveRootPublicFromR2(args.env, pathname, args.manifest);
      if (fromPublic) return fromPublic;
    }
  }
  if (args.sameOrigin && args.loadLocal) return await args.loadLocal(args.resolvedURL);
  let target = args.resolvedURL;
  for (let hop = 0; ; hop++) {
    const res = await fetch(target.toString(), { cf: cfOpts, redirect: "manual" });
    const location = res.headers.get("location");
    if (!isRedirect(res.status) || !location) return res;
    await res.body?.cancel();
    if (hop >= args.limits.maxRedirects) {
      throw new ImageError(508, "upstream image redirected too many times");
    }
    let next;
    try {
      next = new URL(location, target);
    } catch {
      throw new ImageError(502, "upstream image redirect has an invalid Location");
    }
    // Like Next: the scheme and address are checked on every hop; the
    // allowlist applies to the URL the app asked for.
    checkTarget(next, args.appURL);
    target = next;
  }
}

/**
 * The app path of a same-origin URL path under next.config basePath, which
 * is how R2 keys the file ("/docs/_next/static/media/x.png" is
 * "_next/static/media/x.png", "/docs/logo.png" is public "logo.png"). A path
 * outside the basePath is not one of the app's files (Next answers it 404):
 * null.
 * @param {string} pathname
 * @param {string} basePath  "" when the app has none.
 * @returns {string | null}
 */
function appPathUnder(pathname, basePath) {
  if (!basePath) return pathname;
  if (pathname.startsWith(basePath + "/")) return pathname.slice(basePath.length);
  return null;
}

/**
 * @param {number} status
 * @returns {boolean}
 */
function isRedirect(status) {
  return status === 301 || status === 302 || status === 303 || status === 307 || status === 308;
}

/**
 * The checked upstream image.
 * @typedef {object} Upstream
 * @property {Response} response
 * @property {ReadableStream} body the response body (byte chunks)
 * @property {string} contentType the image MIME type (sniffed when the header was generic)
 */

/**
 * acceptUpstream turns a loaded response into an image the handler may
 * serve, or throws: a failed fetch keeps its 4xx/5xx status (anything else
 * becomes 502), and the body must be an image other than SVG. A missing or
 * generic (octet-stream) Content-Type is decided by the file's magic bytes,
 * the way Next decides.
 * @param {Response} upstream
 * @param {ImageLimits} limits
 * @returns {Promise<Upstream>}
 */
async function acceptUpstream(upstream, limits) {
  if (!upstream.ok) {
    await upstream.body?.cancel();
    const status = upstream.status >= 400 && upstream.status <= 599 ? upstream.status : 502;
    throw new ImageError(status, `upstream image fetch failed: ${String(upstream.status)}`);
  }
  if (!upstream.body) throw new ImageError(502, "upstream image has no body");
  // Every path (passthrough, Images binding, Wasm) streams through this cap,
  // so none reads more than maximumResponseBody from the upstream.
  if (Number(upstream.headers.get("content-length") ?? 0) > limits.maxBytes) {
    await upstream.body.cancel();
    throw new ImageError(502, "upstream image is too large");
  }
  let body = capStream(upstream.body, limits.maxBytes);
  let type = (upstream.headers.get("content-type") ?? "").split(";")[0]?.trim().toLowerCase() ?? "";
  if (type === "" || type === "application/octet-stream" || type === "binary/octet-stream") {
    const peeked = await peek(body, 16);
    body = peeked.stream;
    type = sniffImageType(peeked.head);
  }
  if (!type.startsWith("image/") || type.includes(",")) {
    await body.cancel();
    throw new ImageError(400, "the requested resource isn't a valid image");
  }
  if (type.startsWith("image/svg") && !limits.allowSVG) {
    await body.cancel();
    throw new ImageError(400, "SVG images are not optimized (Next's dangerouslyAllowSVG is off)");
  }
  return { response: upstream, body, contentType: type };
}

/**
 * peek reads at least n bytes (or all of a shorter stream) and returns them
 * with a stream that still yields every byte.
 * @param {ReadableStream} stream a byte stream
 * @param {number} n
 * @returns {Promise<{ head: Uint8Array, stream: ReadableStream<Uint8Array> }>}
 */
async function peek(stream, n) {
  const reader = stream.getReader();
  /** @type {Uint8Array[]} */
  const chunks = [];
  let total = 0;
  let done = false;
  while (total < n) {
    const r = await reader.read();
    if (r.done) {
      done = true;
      break;
    }
    const chunk = byteChunk(r.value);
    chunks.push(chunk);
    total += chunk.byteLength;
  }
  const head = new Uint8Array(total);
  let offset = 0;
  for (const c of chunks) {
    head.set(c, offset);
    offset += c.byteLength;
  }
  /** @type {UnderlyingSource<Uint8Array>} */
  const source = {
    start(controller) {
      if (head.byteLength > 0) controller.enqueue(head);
      if (done) controller.close();
    },
    async pull(controller) {
      const r = await reader.read();
      if (r.done) controller.close();
      else controller.enqueue(byteChunk(r.value));
    },
    cancel(/** @type {unknown} */ reason) {
      return reader.cancel(reason);
    },
  };
  return { head, stream: new ReadableStream(source) };
}

/**
 * A body chunk; fetch and R2 bodies only ever yield bytes.
 * @param {unknown} value
 * @returns {Uint8Array}
 */
function byteChunk(value) {
  if (value instanceof Uint8Array) return value;
  throw new TypeError("expected a byte stream chunk");
}

/**
 * sniffImageType names the image format from its first bytes, or "".
 * @param {Uint8Array} b
 * @returns {string}
 */
export function sniffImageType(b) {
  /** @param {number[]} sig @param {number} [at] */
  const has = (sig, at = 0) => sig.every((v, i) => b[at + i] === v);
  /** @param {string} s @param {number} at */
  const ascii = (s, at) => has(Array.from(s, (c) => c.charCodeAt(0)), at);
  if (has([0xff, 0xd8, 0xff])) return "image/jpeg";
  if (has([0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a])) return "image/png";
  if (ascii("GIF87a", 0) || ascii("GIF89a", 0)) return "image/gif";
  if (ascii("RIFF", 0) && ascii("WEBP", 8)) return "image/webp";
  if (ascii("ftypavif", 4) || ascii("ftypavis", 4)) return "image/avif";
  if (ascii("ftypheic", 4) || ascii("ftypheix", 4) || ascii("ftypmif1", 4)) return "image/heic";
  if (has([0x00, 0x00, 0x01, 0x00])) return "image/x-icon";
  if (ascii("BM", 0)) return "image/bmp";
  return "";
}

/**
 * Headers every image response carries, whatever path produced it. Cache-
 * Control and Content-Disposition are the ones Next's image optimizer sends
 * (setResponseHeaders); headers must already carry the output Content-Type.
 * @param {Headers} headers
 * @param {Upstream} upstream the source image
 * @param {LoadArgs} loadArgs
 * @param {boolean} varyAccept
 * @returns {Headers}
 */
function secureImageHeaders(headers, upstream, loadArgs, varyAccept) {
  const { limits } = loadArgs;
  headers.set("cache-control", imageCacheControl(loadArgs, upstream.response.headers.get("cache-control")));
  if (varyAccept) headers.append("vary", "accept");
  headers.set("content-security-policy", limits.csp);
  headers.set(
    "content-disposition",
    contentDisposition(limits.disposition, imageFileName(loadArgs.href, headers.get("content-type"))),
  );
  headers.set("x-content-type-options", "nosniff");
  headers.delete("set-cookie");
  return headers;
}

/**
 * Next's image Cache-Control: a static import (/_next/static/media) is
 * immutable for a year; anything else is cached for the source's own
 * s-maxage / max-age, raised to images.minimumCacheTTL, and must
 * revalidate (image-optimizer.js setResponseHeaders, transform.js).
 * @param {LoadArgs} loadArgs
 * @param {string | null} upstreamCacheControl the source's Cache-Control
 * @returns {string}
 */
function imageCacheControl(loadArgs, upstreamCacheControl) {
  const base = loadArgs.manifest.basePath ?? "";
  const { href } = loadArgs;
  if (href.startsWith(`${base}/_next/static/media`) || href.startsWith(`${base}/_next/static/immutable/media`)) {
    return STATIC_IMAGE_CACHE_CONTROL;
  }
  return `public, max-age=${String(Math.max(loadArgs.limits.ttl, maxAgeOf(upstreamCacheControl)))}, must-revalidate`;
}

/**
 * Next's getMaxAge: s-maxage, else max-age, of a Cache-Control value; 0
 * when it has neither.
 * @param {string | null} cacheControl
 * @returns {number}
 */
export function maxAgeOf(cacheControl) {
  /** @type {Map<string, string>} */
  const directives = new Map();
  for (const directive of (cacheControl ?? "").split(",")) {
    const [key = "", value = ""] = directive.trim().split("=", 2);
    directives.set(key.toLowerCase(), value.toLowerCase());
  }
  let age = [directives.get("s-maxage"), directives.get("max-age")].find((v) => v !== undefined && v !== "") ?? "";
  if (age.startsWith('"') && age.endsWith('"')) age = age.slice(1, -1);
  const n = Number.parseInt(age, 10);
  return Number.isNaN(n) ? 0 : n;
}

/**
 * Next's getFileNameWithExtension: the last path segment of the source up
 * to its first dot, with the output type's extension; "image.bin" when the
 * source names no file or the type has no extension.
 * @param {string} href
 * @param {string | null} contentType the output Content-Type
 * @returns {string}
 */
function imageFileName(href, contentType) {
  const query = href.indexOf("?");
  const path = query === -1 ? href : href.slice(0, query);
  const last = path.slice(path.lastIndexOf("/") + 1);
  const extension = IMAGE_EXTENSIONS.get((contentType ?? "").replace(/;.*$/s, "").trim().toLowerCase());
  if (!last || !extension) return "image.bin";
  const [name = ""] = last.split(".", 1);
  return `${name}.${extension}`;
}

/**
 * The Content-Disposition value the content-disposition package (which Next
 * uses) builds for a file name: a quoted filename, with ISO-8859-1
 * stand-ins and a UTF-8 filename* when the name needs one.
 * @param {string} type "attachment" or "inline"
 * @param {string} fileName
 * @returns {string}
 */
export function contentDisposition(type, fileName) {
  const kind = /^[!#$%&'*+.0-9A-Z^_`a-z|~-]+$/.test(type) ? type.toLowerCase() : IMAGE_DISPOSITION;
  const isQuotable = /^[\x20-\x7e\x80-\xff]+$/.test(fileName);
  const latin1 = fileName.replace(/[^\x20-\x7e\xa0-\xff]/g, "?");
  const hasFallback = latin1 !== fileName;
  let out = kind;
  if (isQuotable || hasFallback) out += `; filename="${(hasFallback ? latin1 : fileName).replace(/([\\"])/g, "\\$1")}"`;
  if (hasFallback || !isQuotable || /%[0-9A-Fa-f]{2}/.test(fileName)) {
    // The package percent-encodes the token-unsafe characters
    // encodeURIComponent leaves alone: ' ( ) *.
    const encoded = encodeURIComponent(fileName).replace(/['()*]/g, (c) => `%${c.charCodeAt(0).toString(16).toUpperCase()}`);
    out += `; filename*=UTF-8''${encoded}`;
  }
  return out;
}

/**
 * An SVG source with dangerouslyAllowSVG on, answered as is like Next does:
 * a vector is never resized or re-encoded (a transform would rasterise it).
 * @param {Upstream} upstream
 * @param {LoadArgs} loadArgs
 * @param {boolean} varyAccept
 * @returns {Response}
 */
function svgAsIs(upstream, loadArgs, varyAccept) {
  const headers = secureImageHeaders(new Headers({ "content-type": upstream.contentType }), upstream, loadArgs, varyAccept);
  return new Response(upstream.body, { status: 200, headers });
}

/**
 * Cloudflare Images binding path. env.IMAGES.input() returns a chainable
 * transform pipeline. This is the lowest-cost, highest-quality path when
 * the binding is configured — transforms happen natively at the edge.
 * @param {ImagesBinding} images
 * @param {LoadArgs} loadArgs
 * @param {TransformOpts} opts
 * @returns {Promise<Response>}
 */
async function transformWithCloudflareImages(images, loadArgs, { width, quality, format, varyAccept }) {
  const { limits } = loadArgs;
  const upstream = await acceptUpstream(await loadUpstreamImage(loadArgs, { cacheTtl: limits.ttl }), limits);
  if (upstream.contentType.startsWith("image/svg")) return svgAsIs(upstream, loadArgs, varyAccept);
  // output() takes a MIME type; with no target format, keep the source's
  // when the binding can write it.
  const outFormat = OUTPUT_FORMATS.get(format) ??
    (IMAGES_BINDING_OUTPUT.has(upstream.contentType) ? upstream.contentType : "image/jpeg");

  let pipeline = images.input(upstream.body);
  if (width > 0) pipeline = pipeline.transform({ width });
  let resp;
  try {
    const result = await pipeline.output({ format: outFormat, quality });
    resp = result.response();
  } catch (err) {
    console.error("[nextcompile image] Cloudflare Images transform failed", err);
    throw new ImageError(502, "image transform failed");
  }
  const headers = secureImageHeaders(new Headers(resp.headers), upstream, loadArgs, varyAccept);
  return new Response(resp.body, { status: resp.status, headers });
}

/**
 * The Wasm transform an app installed on globalThis, if any.
 * @returns {WasmImageTransform | undefined}
 */
function wasmTransform() {
  const fn = /** @type {{ __nextdeployWasmImageTransform?: unknown }} */ (globalThis).__nextdeployWasmImageTransform;
  return typeof fn === "function" ? /** @type {WasmImageTransform} */ (fn) : undefined;
}

/**
 * Read a whole body, refusing one larger than max bytes.
 * @param {ReadableStream} body a byte stream
 * @param {number} max
 * @returns {Promise<Uint8Array>}
 */
async function readCapped(body, max) {
  const reader = body.getReader();
  /** @type {Uint8Array[]} */
  const chunks = [];
  let total = 0;
  for (;;) {
    const r = await reader.read();
    if (r.done) break;
    const chunk = byteChunk(r.value);
    total += chunk.byteLength;
    if (total > max) {
      await reader.cancel();
      throw new ImageError(502, "upstream image is too large");
    }
    chunks.push(chunk);
  }
  const out = new Uint8Array(total);
  let offset = 0;
  for (const c of chunks) {
    out.set(c, offset);
    offset += c.byteLength;
  }
  return out;
}

/**
 * @param {WasmImageTransform} transform
 * @param {Request} request
 * @param {LoadArgs} loadArgs
 * @param {TransformOpts} opts
 * @param {{ src: string, width: number, quality: number }} identity the transform's cache identity
 * @returns {Promise<Response>}
 */
async function transformWithWasmAndCache(transform, request, loadArgs, { width, quality, format, varyAccept }, identity) {
  const edgeCache = typeof caches !== "undefined" && request.method === "GET" ? caches.default : null;
  // The key is the transform's identity, not the request's query: unknown
  // parameters share one entry. The negotiated format is part of the result,
  // so it is part of the key: the Cache API does not vary on Accept.
  const keyURL = new URL(loadArgs.appURL.pathname, loadArgs.appURL.origin);
  keyURL.searchParams.set("url", identity.src);
  keyURL.searchParams.set("w", String(identity.width));
  keyURL.searchParams.set("q", String(identity.quality));
  keyURL.searchParams.set("fm", format || "source");
  const cacheKey = new Request(keyURL.toString());
  if (edgeCache) {
    try {
      const cached = await edgeCache.match(cacheKey);
      if (cached) return cached;
    } catch (err) {
      // A cache that can't be read is a miss (local workerd without a cache
      // service throws here); the transform below still answers.
      console.warn("[nextcompile image] edge cache match failed", err);
    }
  }
  const { limits } = loadArgs;
  const upstream = await acceptUpstream(await loadUpstreamImage(loadArgs, { cacheTtl: limits.ttl }), limits);
  if (upstream.contentType.startsWith("image/svg")) return svgAsIs(upstream, loadArgs, varyAccept);
  const inputBytes = await readCapped(upstream.body, limits.maxBytes);
  const { body, contentType } = await transform(inputBytes, {
    width,
    quality,
    format: format || "auto",
    sourceContentType: upstream.contentType,
  });
  const headers = secureImageHeaders(new Headers({
    "content-type": contentType,
    "x-nextcompile-image": "wasm",
  }), upstream, loadArgs, varyAccept);
  const resp = new Response(body, { status: 200, headers });
  if (edgeCache) {
    try {
      await edgeCache.put(cacheKey, resp.clone());
    } catch (err) {
      // Serving the image matters more than caching it; a failed put only
      // costs a re-transform next time.
      console.warn("[nextcompile image] edge cache put failed", err);
    }
  }
  return resp;
}

/**
 * No-binding fallback: read from R2 (same-origin) or fetch upstream with
 * Cloudflare's cf.image subrequest resizing parameters when requested.
 * @param {LoadArgs} loadArgs
 * @param {TransformOpts} opts
 * @returns {Promise<Response>}
 */
async function passthroughFetch(loadArgs, { width, quality, format, varyAccept }) {
  const { limits } = loadArgs;
  /** @type {RequestInitCfProperties} */
  const cfOpts = { cacheTtl: limits.ttl };
  const cfFormat = toCfImageFormat(format);
  if (width > 0 || cfFormat) {
    /** @type {RequestInitCfPropertiesImage} */
    const image = { quality };
    if (width > 0) image.width = width;
    if (cfFormat) image.format = cfFormat;
    cfOpts.image = image;
  }
  const upstream = await acceptUpstream(await loadUpstreamImage(loadArgs, cfOpts), limits);
  const headers = new Headers({ "content-type": upstream.contentType });
  for (const name of PASSTHROUGH_HEADERS) {
    const v = upstream.response.headers.get(name);
    if (v !== null) headers.set(name, v);
  }
  headers.set("x-nextcompile-image", upstream.response.headers.has("cf-resized") ? "cf-image" : "passthrough");
  secureImageHeaders(headers, upstream, loadArgs, varyAccept);
  return new Response(upstream.body, { status: upstream.response.status, headers });
}

/**
 * @param {string} format
 * @returns {"avif" | "webp" | "jpeg" | "png" | undefined}
 */
function toCfImageFormat(format) {
  switch (format) {
    case "avif":
    case "webp":
    case "jpeg":
    case "png":
      return format;
    case "jpg":
      return "jpeg";
    default:
      return undefined;
  }
}

/**
 * @param {unknown} v
 * @returns {v is ImagesBinding}
 */
function isImagesBinding(v) {
  return typeof v === "object" && v !== null && "input" in v && typeof v.input === "function";
}

/**
 * The non-empty list, or the default.
 * @param {number[] | undefined} list
 * @param {number[]} fallback
 * @returns {number[]}
 */
function listOr(list, fallback) {
  return Array.isArray(list) && list.length > 0 ? list : fallback;
}

/**
 * Read ?w= and ?q= the way Next's image optimizer validates them
 * (validateParams): digits only, w in deviceSizes + imageSizes, q in 1..100
 * and in qualities, neither repeated. Anything else is a 400, so a client
 * can't mint unbounded transforms of one image.
 *
 * Unlike Next, an absent ?w= means "no resize" and an absent ?q= means 75
 * (or the first allowed quality): next/image always sends both, and older
 * NextDeploy callers sent neither. Neither widens the set of outputs.
 *
 * Defaults follow the app's Next major: before 16, imageSizes includes 16
 * and an app without qualities accepts any 1-100.
 *
 * @param {URLSearchParams} params
 * @param {ImagesConfig | undefined} images
 * @param {number} major the app's Next major version (0: unknown, the looser pre-16 rules)
 * @returns {{ width: number, quality: number } | string} the values, or the error message
 */
function validateSize(params, images, major) {
  const ws = params.getAll("w");
  const qs = params.getAll("q");
  if (ws.length > 1) return '"w" parameter (width) cannot be an array';
  if (qs.length > 1) return '"q" parameter (quality) cannot be an array';
  const before16 = major < 16;
  const sizes = [
    ...listOr(images?.deviceSizes, DEFAULT_DEVICE_SIZES),
    ...listOr(images?.imageSizes, before16 ? DEFAULT_IMAGE_SIZES_BEFORE_16 : DEFAULT_IMAGE_SIZES),
  ];
  // null: any quality 1-100 (Next before 16 without images.qualities).
  const qualities = Array.isArray(images?.qualities) && images.qualities.length > 0 ? images.qualities : before16 ? null : DEFAULT_QUALITIES;

  let width = 0;
  const w = ws[0];
  if (w !== undefined) {
    if (!/^[0-9]+$/.test(w) || Number(w) <= 0) return '"w" parameter (width) must be an integer greater than 0';
    width = Number(w);
    if (!sizes.includes(width)) return `"w" parameter (width) of ${String(width)} is not allowed`;
  }

  let quality = !qualities || qualities.includes(75) ? 75 : (qualities[0] ?? 75);
  const q = qs[0];
  if (q !== undefined) {
    quality = /^[0-9]+$/.test(q) ? Number(q) : NaN;
    if (!(quality >= 1 && quality <= 100)) return '"q" parameter (quality) must be an integer between 1 and 100';
    if (qualities && !qualities.includes(quality)) return `"q" parameter (quality) of ${q} is not allowed`;
  }
  return { width, quality };
}

/**
 * Pass a byte stream through, erroring it (and cancelling the source) once
 * more than max bytes have gone by. Next's images.maximumResponseBody.
 * @param {ReadableStream} body a byte stream
 * @param {number} max
 * @returns {ReadableStream<Uint8Array>}
 */
function capStream(body, max) {
  let total = 0;
  return body.pipeThrough(
    new TransformStream({
      transform(chunk, controller) {
        const bytes = byteChunk(chunk);
        total += bytes.byteLength;
        if (total > max) controller.error(new ImageError(502, "upstream image is too large"));
        else controller.enqueue(bytes);
      },
    }),
  );
}

/**
 * @param {number} status
 * @param {string} message
 * @returns {Response}
 */
function textError(status, message) {
  return new Response(message, {
    status,
    headers: { "content-type": "text/plain; charset=utf-8", "cache-control": "no-store" },
  });
}
