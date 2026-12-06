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

const DEFAULT_CACHE_TTL = 60 * 60 * 24; // 24h
// Next's defaults: images.maximumRedirects and images.maximumResponseBody.
const MAX_REDIRECTS = 3;
const MAX_UPSTREAM_BYTES = 50_000_000;
// Next's default images.contentSecurityPolicy.
const IMAGE_CSP = "script-src 'none'; frame-src 'none'; sandbox;";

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
// Upstream headers worth keeping on a passthrough response.
const PASSTHROUGH_HEADERS = ["cache-control", "content-length", "etag", "last-modified"];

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
 * @typedef {object} ImagesConfig
 * @property {RemotePattern[]} [remotePatterns]
 * @property {string[]} [domains]
 * @property {string[]} [formats]
 * @property {boolean} [unoptimized]
 */

/** @typedef {import("./serve.mjs").AssetManifest & { images?: ImagesConfig }} ImageManifest */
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
 * @property {URL} appURL
 * @property {boolean} sameOrigin
 * @property {ImageEnv} env
 * @property {ImageManifest} manifest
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
 * @param {Request} request
 * @param {ImageEnv} env
 * @param {ImageManifest} manifest
 * @returns {Promise<Response>}
 */
export async function handleImageRequest(request, env, manifest) {
  try {
    return await handle(request, env, manifest);
  } catch (err) {
    if (err instanceof ImageError) return textError(err.status, err.message);
    throw err;
  }
}

/**
 * @param {Request} request
 * @param {ImageEnv} env
 * @param {ImageManifest} manifest
 * @returns {Promise<Response>}
 */
async function handle(request, env, manifest) {
  const url = new URL(request.url);
  const src = url.searchParams.get("url");
  if (!src) {
    return textError(400, "missing ?url= parameter");
  }

  const width = parseIntOrDefault(url.searchParams.get("w"), 0);
  const quality = clamp(parseIntOrDefault(url.searchParams.get("q"), 75), 1, 100);
  const fm = url.searchParams.get("fm");
  if (fm && !OUTPUT_FORMATS.has(fm)) {
    return textError(400, "unsupported ?fm= format");
  }
  // An explicit ?fm= wins; otherwise pick from next.config formats by what
  // this browser accepts, like Next (a browser without AVIF gets WebP or the
  // source format, never an image it can't decode).
  const format = fm ?? negotiateFormat(manifest.images?.formats, request.headers.get("accept"));

  // Resolve FIRST, then classify by the RESOLVED URL — never by the raw
  // string. Protocol-relative ("//evil.com"), leading-whitespace
  // ("%20https://evil.com"), "http:evil.com", and relative inputs all collapse
  // to a concrete origin here, so none can slip past the allowlist the way the
  // old /^https?:\/\// regex gate let them (that was an open-SSRF hole).
  let resolvedURL;
  try {
    resolvedURL = new URL(src, url);
  } catch {
    return textError(400, "invalid ?url= parameter");
  }

  const sameOrigin = checkTarget(resolvedURL, url);
  if (!sameOrigin && !passesRemotePatternCheck(resolvedURL, manifest)) {
    return textError(403, "url does not match any remotePatterns / domains entry in next.config");
  }

  /** @type {LoadArgs} */
  const loadArgs = { resolvedURL, appURL: url, sameOrigin, env, manifest };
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
    ? transformWithWasmAndCache(wasm, request, loadArgs, opts)
    : passthroughFetch(loadArgs, opts);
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
    throw new ImageError(403, "url resolves to a blocked host");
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
 * Load the source image: from R2 for same-origin paths, otherwise with
 * fetch(), following redirects by hand so every hop is checked again.
 * @param {LoadArgs} args
 * @param {RequestInitCfProperties} cfOpts
 * @returns {Promise<Response>}
 */
async function loadUpstreamImage(args, cfOpts) {
  if (args.sameOrigin && args.env.ASSETS) {
    const pathname = args.resolvedURL.pathname;
    const fromStatic = await serveStaticFromR2(args.env, pathname, args.manifest);
    if (fromStatic) return fromStatic;
    const fromPublic = await serveRootPublicFromR2(args.env, pathname, args.manifest);
    if (fromPublic) return fromPublic;
  }
  let target = args.resolvedURL;
  for (let hop = 0; ; hop++) {
    const res = await fetch(target.toString(), { cf: cfOpts, redirect: "manual" });
    const location = res.headers.get("location");
    if (!isRedirect(res.status) || !location) return res;
    await res.body?.cancel();
    if (hop >= MAX_REDIRECTS) {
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
 * @returns {Promise<Upstream>}
 */
async function acceptUpstream(upstream) {
  if (!upstream.ok) {
    await upstream.body?.cancel();
    const status = upstream.status >= 400 && upstream.status <= 599 ? upstream.status : 502;
    throw new ImageError(status, `upstream image fetch failed: ${String(upstream.status)}`);
  }
  if (!upstream.body) throw new ImageError(502, "upstream image has no body");
  let body = upstream.body;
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
  if (type.startsWith("image/svg")) {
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
 * Headers every image response carries, whatever path produced it.
 * @param {Headers} headers
 * @param {string} defaultCacheControl
 * @param {boolean} varyAccept
 * @returns {Headers}
 */
function secureImageHeaders(headers, defaultCacheControl, varyAccept) {
  if (!headers.has("cache-control")) headers.set("cache-control", defaultCacheControl);
  if (varyAccept) headers.append("vary", "accept");
  headers.set("content-security-policy", IMAGE_CSP);
  headers.set("x-content-type-options", "nosniff");
  headers.delete("set-cookie");
  return headers;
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
  const upstream = await acceptUpstream(await loadUpstreamImage(loadArgs, { cacheTtl: DEFAULT_CACHE_TTL }));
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
  const headers = secureImageHeaders(new Headers(resp.headers), `public, max-age=${String(DEFAULT_CACHE_TTL)}, immutable`, varyAccept);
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
 * @returns {Promise<Response>}
 */
async function transformWithWasmAndCache(transform, request, loadArgs, { width, quality, format, varyAccept }) {
  const edgeCache = typeof caches !== "undefined" && request.method === "GET" ? caches.default : null;
  // The negotiated format is part of the result, so it is part of the key:
  // the Cache API does not vary on Accept.
  const keyURL = new URL(request.url);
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
  const upstream = await acceptUpstream(await loadUpstreamImage(loadArgs, { cacheTtl: DEFAULT_CACHE_TTL }));
  const inputBytes = await readCapped(upstream.body, MAX_UPSTREAM_BYTES);
  const { body, contentType } = await transform(inputBytes, {
    width,
    quality,
    format: format || "auto",
    sourceContentType: upstream.contentType,
  });
  const headers = secureImageHeaders(new Headers({
    "content-type": contentType,
    "x-nextcompile-image": "wasm",
  }), `public, max-age=${String(DEFAULT_CACHE_TTL)}, immutable`, varyAccept);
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
  /** @type {RequestInitCfProperties} */
  const cfOpts = { cacheTtl: DEFAULT_CACHE_TTL };
  const cfFormat = toCfImageFormat(format);
  if (width > 0 || cfFormat) {
    /** @type {RequestInitCfPropertiesImage} */
    const image = { quality };
    if (width > 0) image.width = width;
    if (cfFormat) image.format = cfFormat;
    cfOpts.image = image;
  }
  const upstream = await acceptUpstream(await loadUpstreamImage(loadArgs, cfOpts));
  const headers = new Headers({ "content-type": upstream.contentType });
  for (const name of PASSTHROUGH_HEADERS) {
    const v = upstream.response.headers.get(name);
    if (v !== null) headers.set(name, v);
  }
  headers.set("x-nextcompile-image", upstream.response.headers.has("cf-resized") ? "cf-image" : "passthrough");
  secureImageHeaders(headers, `public, max-age=${String(DEFAULT_CACHE_TTL)}`, varyAccept);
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
 * @param {string | null} s
 * @param {number} d
 * @returns {number}
 */
function parseIntOrDefault(s, d) {
  if (!s) return d;
  const n = parseInt(s, 10);
  return Number.isFinite(n) ? n : d;
}

/**
 * @param {number} n
 * @param {number} lo
 * @param {number} hi
 * @returns {number}
 */
function clamp(n, lo, hi) {
  return Math.max(lo, Math.min(hi, n));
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
