// @ts-check
// Dynamic route matching + param extraction.
//
// The generated dispatch.mjs pre-compiles each Next dynamic route into a
// RegExp literal + ordered paramNames list. matchDynamic is the linear-scan
// reference matcher: the dispatcher routes with route_trie.mjs, and
// route_trie.test.mjs uses matchDynamic as the oracle the trie must equal.

/**
 * The fields of a dynamicTable entry the linear scan reads.
 * @typedef {object} RegexRouteEntry
 * @property {RegExp} pattern                 Build-time compiled route regex.
 * @property {readonly string[]} paramNames  Capture-group names, in order.
 */

/**
 * Walk dynamicTable (pre-sorted by specificity at build time) and return
 * the first match along with extracted params. Null on no match.
 *
 * @template {RegexRouteEntry} E
 * @param {string} pathname
 * @param {readonly E[]} dynamicTable
 * @returns {{ entry: E, params: Record<string, string> } | null}
 */
export function matchDynamic(pathname, dynamicTable) {
  for (const entry of dynamicTable) {
    const m = entry.pattern.exec(pathname);
    if (!m) continue;
    return {
      entry,
      params: paramsFromMatch(m, entry.paramNames),
    };
  }
  return null;
}

/**
 * Turn regex capture groups into a { name: value } params map. Catch-all
 * segments ([...foo], [[...foo]]) decode slashes so the route handler
 * receives the segments as-is.
 * @param {RegExpExecArray} match
 * @param {readonly string[]} names
 * @returns {Record<string, string>}
 */
function paramsFromMatch(match, names) {
  /** @type {Record<string, string>} */
  const out = {};
  for (const [i, name] of names.entries()) {
    const raw = match[i + 1];
    if (raw === undefined) continue;
    try {
      out[name] = decodeURIComponent(raw);
    } catch {
      // Malformed URL component — pass through raw. Handler decides.
      out[name] = raw;
    }
  }
  return out;
}

/**
 * @typedef {object} RouteContext
 * @property {Record<string, string>} params
 * @property {URLSearchParams} searchParams
 */

/**
 * buildRouteContext packages the extracted params + URL bits into the
 * shape Next-compiled handlers expect on their second argument. Keeping
 * this separate from matchDynamic means the dispatcher can synthesize a
 * context for static matches too (with an empty params map).
 * @param {URL} url
 * @param {Record<string, string> | null | undefined} params
 * @returns {RouteContext}
 */
export function buildRouteContext(url, params) {
  return {
    params: params ?? {},
    searchParams: url.searchParams,
  };
}
