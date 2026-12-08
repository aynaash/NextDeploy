// @ts-check
// Dynamic route matching + param extraction.
//
// The generated dispatch.mjs pre-compiles each Next dynamic route into a
// RegExp literal + ordered paramNames list. matchDynamic is the linear-scan
// reference matcher: the dispatcher routes with route_trie.mjs, and
// route_trie.test.mjs uses matchDynamic as the oracle the trie must equal.

/**
 * Route params as Next hands them to pages and handlers: a string per
 * [segment], an array of segments per [...catchAll] / [[...optional]].
 * @typedef {Record<string, string | string[]>} RouteParams
 */

/**
 * The fields of a dynamicTable entry the linear scan reads.
 * @typedef {object} RegexRouteEntry
 * @property {RegExp} pattern                 Build-time compiled route regex.
 * @property {readonly string[]} paramNames  Capture-group names, in order.
 * @property {string} [route]                Next route pattern; marks which params are catch-alls.
 */

/**
 * Walk dynamicTable (pre-sorted by specificity at build time) and return
 * the first match along with extracted params. Null on no match.
 *
 * @template {RegexRouteEntry} E
 * @param {string} pathname
 * @param {readonly E[]} dynamicTable
 * @returns {{ entry: E, params: RouteParams } | null}
 */
export function matchDynamic(pathname, dynamicTable) {
  for (const entry of dynamicTable) {
    const m = entry.pattern.exec(pathname);
    if (!m) continue;
    return {
      entry,
      params: paramsFromMatch(m, entry.paramNames, catchAllNames(entry.route)),
    };
  }
  return null;
}

/**
 * The param names a route declares as [...x] or [[...x]].
 * @param {string | undefined} route
 * @returns {Set<string>}
 */
function catchAllNames(route) {
  /** @type {Set<string>} */
  const out = new Set();
  for (const seg of (route ?? "").split("/")) {
    const m = /^\[\[?\.\.\.([^\]]+)\]\]?$/.exec(seg);
    if (m?.[1]) out.add(m[1]);
  }
  return out;
}

/**
 * A path segment with an invalid percent-escape ("%zz", a lone "%"). Next's
 * route matcher throws its DecodeError for one and the server answers 400;
 * the dispatcher does the same (malformedPathResponse).
 */
export class PathDecodeError extends Error {
  /** @param {string} segment */
  constructor(segment) {
    super(`failed to decode path segment: ${segment}`);
    this.name = "PathDecodeError";
  }
}

/**
 * decodeURIComponent for one path segment, strict like Next's route matcher:
 * a malformed escape throws PathDecodeError. Leaving it raw let a request the
 * guard and the middleware matchers could not decode still reach a route
 * ("/%61dmin/x%" routed as team "admin").
 * @param {string} raw
 * @returns {string}
 */
export function decodeSegment(raw) {
  try {
    return decodeURIComponent(raw);
  } catch {
    throw new PathDecodeError(raw);
  }
}

/**
 * Whether any segment of a URL path holds an invalid percent-escape.
 * @param {string} pathname
 * @returns {boolean}
 */
export function hasMalformedSegment(pathname) {
  for (const seg of pathname.split("/")) {
    if (!seg.includes("%")) continue;
    try {
      decodeURIComponent(seg);
    } catch {
      return true;
    }
  }
  return false;
}

/**
 * The key a URL path has in the route tables (staticTable, routes.ssg /
 * routes.isr, the trie's literals): each segment decoded on its own, then
 * the path delimiters inside it escaped again the way Next spells a
 * prerendered path (escapePathDelimiters(value, true)), so "/caf%C3%A9" is
 * route "/café" while "/blog/a%2Fb" stays one segment ("/blog/a%2Fb", the key
 * Next gives the param "a/b"). Throws PathDecodeError on a malformed escape.
 * @param {string} pathname  as requested (percent-encoded)
 * @returns {string}
 */
export function routeLookupKey(pathname) {
  return pathname
    .split("/")
    .map((seg) => (seg.includes("%") ? escapePathDelimiters(decodeSegment(seg)) : seg))
    .join("/");
}

/**
 * Next's escapePathDelimiters(segment, true): "/", "#", "?" and an already
 * encoded %2f / %23 / %3f / %5c are encoded once more.
 * @param {string} segment  decoded
 * @returns {string}
 */
function escapePathDelimiters(segment) {
  return segment.replace(/[/#?]|%(?:2f|23|3f|5c)/gi, (char) => encodeURIComponent(char));
}

/**
 * Turn regex capture groups into a { name: value } params map. A catch-all
 * capture is split on "/" and each segment decoded on its own, so an encoded
 * %2F stays inside its segment instead of becoming a separator.
 * @param {RegExpExecArray} match
 * @param {readonly string[]} names
 * @param {ReadonlySet<string>} catchAlls
 * @returns {RouteParams}
 */
function paramsFromMatch(match, names, catchAlls) {
  /** @type {RouteParams} */
  const out = {};
  for (const [i, name] of names.entries()) {
    const raw = match[i + 1];
    if (raw === undefined) continue;
    out[name] = catchAlls.has(name) ? raw.split("/").map(decodeSegment) : decodeSegment(raw);
  }
  return out;
}

// Keys a Promise or React's thenable protocol reads. React's use() reads
// .status/.value/.reason before it calls .then, so a param or query key with
// one of these names must never become an own property of the promise. Next
// skips the same well-known names (reflect-utils wellKnownProperties).
const RESERVED_PROMISE_KEYS = new Set([
  "then",
  "catch",
  "finally",
  "status",
  "value",
  "reason",
  "toJSON",
  "$$typeof",
  "__esModule",
  "constructor",
  "hasOwnProperty",
  "isPrototypeOf",
  "propertyIsEnumerable",
  "toString",
  "valueOf",
  "toLocaleString",
  "displayName",
  "_debugInfo",
  "__proto__",
]);

/**
 * Next 15 passes params / searchParams as a Promise; older code reads them
 * synchronously. Return a Promise of `values` that also carries each value as
 * an own property, except names the thenable protocol reads (those are only
 * reachable by awaiting). Never Object.assign: `?then=1` or
 * `?status=fulfilled&value=x` used to rewrite what use(searchParams) returned.
 *
 * @template {Record<string, unknown>} T
 * @param {T} values
 * @returns {Promise<T>}  also carrying the non-reserved values as own properties
 */
export function syncCompatPromise(values) {
  /** @type {Promise<T>} */
  const promise = new Promise((resolve) => {
    resolve(values);
  });
  for (const [key, value] of Object.entries(values)) {
    if (RESERVED_PROMISE_KEYS.has(key)) continue;
    Reflect.defineProperty(promise, key, { value, enumerable: true, writable: true, configurable: true });
  }
  return promise;
}

/**
 * The searchParams object Next hands to pages: one entry per key, an array
 * when the key repeats (`?q=a&q=b` → { q: ["a", "b"] }). Built with
 * Object.fromEntries so every key, "__proto__" included, is an own property.
 * @param {URLSearchParams} searchParams
 * @returns {Record<string, string | string[]>}
 */
export function searchParamsRecord(searchParams) {
  return Object.fromEntries(
    [...new Set(searchParams.keys())].map((key) => {
      const all = searchParams.getAll(key);
      // One value: joining a one-element list gives that value as a string.
      return [key, all.length > 1 ? all : all.join("")];
    }),
  );
}

/**
 * @typedef {object} RouteContext
 * @property {RouteParams} params
 * @property {URLSearchParams} searchParams
 */

/**
 * buildRouteContext packages the extracted params + URL bits into the
 * shape Next-compiled handlers expect on their second argument. Keeping
 * this separate from matchDynamic means the dispatcher can synthesize a
 * context for static matches too (with an empty params map).
 * @param {URL} url
 * @param {RouteParams | null | undefined} params
 * @returns {RouteContext}
 */
export function buildRouteContext(url, params) {
  return {
    params: params ?? {},
    searchParams: url.searchParams,
  };
}
