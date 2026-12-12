// @ts-check
// nextcompile runtime — middleware/proxy matcher evaluation.
//
// Next's `matcher` config gates which requests run middleware. A request runs
// iff SOME rule matches, where a rule matches iff: the path matches AND every
// `has` condition is present AND every `missing` condition is absent. That
// disjunction-of-conjunctions shape is load-bearing — AND-ing across rules
// would make any two-entry matcher impossible to satisfy.
//
// Conditions are { type: "header"|"cookie"|"query"|"host", key, value? }.
// `value` is optional: empty means "key present with a non-empty value"; when
// set it is a regex anchored as `^${value}$`, as Next's matchHas does.
//
// The path leg: Next compiles each matcher `source` (path-to-regexp syntax:
// "/dashboard/:path*", "/((?!api|_next/static).*)") into a `regexp` under
// basePath and the locale prefix, and tests it against the full pathname.
// `pattern` carries that compiled regexp when the build manifest had it;
// otherwise `pathname` (the source) is compiled here the same way. A matcher
// that can't be compiled runs the middleware: skipping auth middleware
// because of a matcher this runtime doesn't understand would fail open.

import { pathMatches } from "./guard.mjs";

/**
 * One has/missing condition, as manifest.json carries it (Go:
 * ManifestMiddleCond; `key` and `value` are omitempty).
 * @typedef {object} MatcherCondition
 * @property {string} type    "header" | "cookie" | "query" | "host"
 * @property {string} [key]
 * @property {string} [value]
 */

/**
 * One matcher rule (Go: ManifestMiddleMat; every field is omitempty).
 * @typedef {object} MatcherRule
 * @property {string} [pathname]  The matcher source, in Next's path syntax.
 * @property {string} [pattern]   Next-compiled regex source; wins over pathname.
 * @property {readonly MatcherCondition[]} [has]
 * @property {readonly MatcherCondition[]} [missing]
 */

/**
 * What a matcher is compiled against: Next's basePath and i18n defaults.
 * @typedef {object} MatchOptions
 * @property {string} [basePath]       next.config basePath ("" or absent: none).
 * @property {string} [defaultLocale]  i18n default locale, when i18n is on.
 * @property {readonly string[]} [locales]  i18n locales; absent: the default locale only.
 */

/**
 * Should the middleware/proxy run for this request, given its matcher list?
 *
 * An empty/absent matcher list returns true: Next runs middleware broadly when
 * a matcher is unspecified, and preserving that avoids a behavior regression
 * for apps that rely on it. Rules only ever *restrict*.
 *
 * @param {Request} request
 * @param {readonly (MatcherRule | null | undefined)[] | null | undefined} matchers
 * @param {MatchOptions} [opts]
 * @returns {boolean}
 */
export function middlewareMatches(request, matchers, opts = {}) {
  if (!matchers || matchers.length === 0) return true;
  let url;
  try {
    url = new URL(request.url);
  } catch {
    return true; // unparseable URL: run it, same as no matcher
  }
  return matchers.some((rule) => ruleMatches(rule, request, url, opts));
}

/**
 * @param {MatcherRule | null | undefined} rule
 * @param {Request} request
 * @param {URL} url
 * @param {MatchOptions} opts
 * @returns {boolean}
 */
function ruleMatches(rule, request, url, opts) {
  if (!rule || typeof rule !== "object") return false;
  if (!matcherPaths(url.pathname).some((p) => pathRuleMatches(rule, p, opts))) return false;
  for (const cond of rule.has ?? []) {
    if (!conditionPresent(cond, request, url)) return false;
  }
  for (const cond of rule.missing ?? []) {
    if (conditionPresent(cond, request, url)) return false;
  }
  return true;
}

/**
 * The spellings of a request path the matcher must test: the path as sent,
 * and its percent-decoded form when that differs. The public-file and
 * /_next/static servers decode the path to find the R2 key, so
 * "/%70rivate/report.pdf" and "/private%2Freport.pdf" are both served as
 * private/report.pdf; testing only the raw path let them skip a
 * "/private/:path*" proxy. A rule matching either spelling runs the
 * middleware, which only ever adds checks. A malformed escape decodes to
 * nothing new (serve.mjs looks such a path up raw as well).
 * @param {string} pathname
 * @returns {string[]}
 */
function matcherPaths(pathname) {
  if (!pathname.includes("%")) return [pathname];
  try {
    // A valid escape always decodes to something else.
    return [pathname, decodeURIComponent(pathname)];
  } catch {
    return [pathname];
  }
}

/**
 * Path leg: the compiled `pattern` when there is one, else the `pathname`
 * source compiled the way Next compiles it. No path constraint matches every
 * path; a constraint that can't be compiled matches too (fails closed).
 * @param {MatcherRule} rule
 * @param {string} pathname  the full request pathname, basePath included
 * @param {MatchOptions} opts
 * @returns {boolean}
 */
function pathRuleMatches(rule, pathname, opts) {
  if (rule.pattern) {
    const re = cachedRegex(rule.pattern, () => rule.pattern ?? "");
    // Next's pattern already includes basePath and the locale prefix.
    return re ? testWithLocale(re, pathname, opts) : true;
  }
  if (!rule.pathname) return true;
  const source = rule.pathname;
  const base = opts.basePath ?? "";
  if (isLegacyGlob(source)) {
    // A plain "/app/*" glob: not Next syntax (Next rejects a bare "*"), but
    // older manifests carry it, so it keeps its glob meaning under basePath.
    return pathMatches(pathname, base + source);
  }
  // Next's i18n source adds a required locale segment; this runtime does not
  // compile that form, so an i18n app's source-only matcher always runs.
  if (opts.defaultLocale) return true;
  const re = cachedRegex(`src:${base}\u0000${source}`, () => sourceToRegex(source, base));
  return re ? re.test(pathname) : true;
}

/**
 * Test a compiled pattern against the path Next tests it on. For an i18n app
 * that is the locale-prefixed path (resolve-routes): a first segment that is
 * a configured locale (case-insensitively) stays, anything else gets the
 * default locale inserted after basePath. Only that one path is tested: the
 * pattern's locale group accepts any segment, so testing the raw path too
 * treated every first segment ("/blog/…") as a locale.
 * @param {RegExp} re
 * @param {string} pathname
 * @param {MatchOptions} opts
 * @returns {boolean}
 */
function testWithLocale(re, pathname, opts) {
  return re.test(localeMatchPath(pathname, opts));
}

/**
 * The path Next's router tests a compiled route regex on (resolve-routes):
 * the request path, with the default locale inserted after basePath when
 * the app has i18n and the path starts with no locale (and is not under
 * /_next/).
 * @param {string} pathname
 * @param {MatchOptions} opts
 * @returns {string}
 */
export function localeMatchPath(pathname, opts) {
  if (!opts.defaultLocale) return pathname;
  const base = opts.basePath ?? "";
  const hadBase = base !== "" && (pathname === base || pathname.startsWith(base + "/"));
  const rest = hadBase ? pathname.slice(base.length) || "/" : pathname;
  if (rest.startsWith("/_next/") || startsWithLocale(rest, opts.locales?.length ? opts.locales : [opts.defaultLocale])) {
    return pathname;
  }
  return `${hadBase ? base : ""}/${opts.defaultLocale}${rest === "/" ? "" : rest}`;
}

/**
 * Whether the path's first segment is one of the locales, compared the way
 * Next's normalizeLocalePath does (case-insensitively).
 * @param {string} path
 * @param {readonly string[]} locales
 * @returns {boolean}
 */
function startsWithLocale(path, locales) {
  const first = (path.split("/")[1] ?? "").toLowerCase();
  return first !== "" && locales.some((l) => l.toLowerCase() === first);
}

/**
 * Compiled path regexes, keyed by their source. Matchers come from
 * manifest.json, fixed for the isolate's lifetime, so this stays small.
 * null marks a pattern that failed to compile.
 * @type {Map<string, RegExp | null>}
 */
const pathRegexes = new Map();

/**
 * @param {string} key
 * @param {() => string | null} build  the regex source, or null when uncompilable
 * @returns {RegExp | null}
 */
function cachedRegex(key, build) {
  let re = pathRegexes.get(key);
  if (re === undefined) {
    const src = build();
    try {
      re = src === null ? null : new RegExp(src);
    } catch {
      re = null;
    }
    pathRegexes.set(key, re);
  }
  return re;
}

/**
 * A glob from older manifests: literal segments and bare "*" only.
 * @param {string} source
 * @returns {boolean}
 */
function isLegacyGlob(source) {
  return source.includes("*") && /^[^:(){}\\?+]*$/.test(source) && /(?:^|\/)\*(?:\/|$)/.test(source);
}

// path-to-regexp's default param pattern and delimiter class.
const PARAM = "[^\\/#\\?]+?";
const DELIM_END = "[\\/#\\?]?$";

/**
 * Escape a literal for a RegExp source.
 * @param {string} s
 * @returns {string}
 */
function escapeRe(s) {
  return s.replace(/[.*+?^${}()|[\]\\/]/g, "\\$&");
}

/**
 * Compile a matcher source the way Next's getMiddlewareMatchers does:
 * `${basePath}/:nextData(_next/data/[^/]{1,})?${source}{(\\.json)}?` through
 * path-to-regexp (strict: false, end: true). Supports literals, `:name`,
 * `:name(re)`, `(re)` groups and the ? * + modifiers, with "/" or "." as the
 * prefix; returns null for anything else ({} groups, unbalanced parens).
 * @param {string} source
 * @param {string} basePath
 * @returns {string | null}
 */
export function sourceToRegex(source, basePath) {
  if (!source.startsWith("/")) return null;
  const nextData = "(?:\\/(_next\\/data\\/[^/]{1,}))?";
  if (source === "/") {
    return `^${escapeRe(basePath)}${nextData}(?:\\/(\\/?index|\\/?index\\.json))?${DELIM_END}`;
  }
  const body = compilePath(source);
  if (body === null) return null;
  return `^${escapeRe(basePath)}${nextData}${body}(?:\\.json)?${DELIM_END}`;
}

/**
 * path-to-regexp v6 tokensToRegexp over one source path (no anchors).
 * @param {string} src
 * @returns {string | null}
 */
function compilePath(src) {
  let out = "";
  let i = 0;
  while (i < src.length) {
    const c = src.charAt(i);
    if (c === "{" || c === "}") return null;
    if (c === "*" || c === "+" || c === "?") return null; // a modifier with nothing to modify
    if (c === "\\") {
      if (i + 1 >= src.length) return null;
      out += escapeRe(src.charAt(i + 1));
      i += 2;
      continue;
    }
    if (c === ":" || c === "(") {
      let j = i;
      let named = false;
      if (c === ":") {
        j++;
        const start = j;
        while (j < src.length && /[0-9A-Za-z_]/.test(src.charAt(j))) j++;
        if (j === start) return null;
        named = true;
      }
      let pattern = PARAM;
      if (src.charAt(j) === "(") {
        const group = readGroup(src, j);
        if (group === null) return null;
        pattern = group.body;
        j = group.end;
      } else if (!named) {
        return null;
      }
      const mod = "?*+".includes(src.charAt(j)) && j < src.length ? src.charAt(j) : "";
      if (mod) j++;
      // The "/" or "." just before the token is its prefix (path-to-regexp's
      // default prefixes), so "/:p*" also matches the bare parent path.
      const prev = src.charAt(i - 1);
      let prefix = "";
      if (i > 0 && (prev === "/" || prev === ".") && !src.slice(0, i).endsWith("\\" + prev)) {
        prefix = escapeRe(prev);
        out = out.slice(0, out.length - prefix.length);
      }
      out += paramRegex(prefix, pattern, mod);
      i = j;
      continue;
    }
    out += escapeRe(c);
    i++;
  }
  return out;
}

/**
 * One parameter token as path-to-regexp v6 renders it.
 * @param {string} prefix   escaped prefix ("" or "\\/" or "\\.")
 * @param {string} pattern
 * @param {string} mod      "", "?", "*" or "+"
 * @returns {string}
 */
function paramRegex(prefix, pattern, mod) {
  if (!prefix) {
    return mod === "*" || mod === "+" ? `((?:${pattern})${mod})` : `(${pattern})${mod}`;
  }
  if (mod === "*" || mod === "+") {
    return `(?:${prefix}((?:${pattern})(?:${prefix}(?:${pattern}))*))${mod === "*" ? "?" : ""}`;
  }
  return `(?:${prefix}(${pattern}))${mod}`;
}

/**
 * The regex inside a balanced (...) group starting at `start`, honouring
 * backslash escapes. Null when unbalanced or empty.
 * @param {string} src
 * @param {number} start  index of "("
 * @returns {{ body: string, end: number } | null}
 */
function readGroup(src, start) {
  let depth = 0;
  for (let k = start; k < src.length; k++) {
    const ch = src.charAt(k);
    if (ch === "\\") {
      k++;
      continue;
    }
    if (ch === "(") depth++;
    else if (ch === ")") {
      depth--;
      if (depth === 0) {
        const body = src.slice(start + 1, k);
        return body ? { body, end: k + 1 } : null;
      }
    }
  }
  return null;
}

/**
 * @param {MatcherCondition | null | undefined} cond
 * @param {Request} request
 * @param {URL} url
 * @returns {boolean}
 */
function conditionPresent(cond, request, url) {
  return conditionParams(cond, request, url) !== null;
}

/**
 * Next's matchHas over a route's has / missing lists: null when the route
 * does not match, else the params its has conditions capture, which next.config
 * headers / redirects / rewrites substitute into their values.
 * @param {Request} request
 * @param {URL} url
 * @param {readonly MatcherCondition[] | undefined} has
 * @param {readonly MatcherCondition[] | undefined} missing
 * @returns {Record<string, string> | null}
 */
export function matchHas(request, url, has, missing) {
  /** @type {Record<string, string>} */
  const params = {};
  for (const cond of has ?? []) {
    const captured = conditionParams(cond, request, url);
    if (!captured) return null;
    Object.assign(params, captured);
  }
  for (const cond of missing ?? []) {
    if (conditionParams(cond, request, url)) return null;
  }
  return params;
}

/**
 * Whether one condition holds, as Next's matchHas judges it, with what it
 * captures: a presence-only condition its value (under the key with its
 * letters only), a value regex its named groups (a host regex without any:
 * the whole match as "host"). null when it does not hold.
 * @param {MatcherCondition | null | undefined} cond
 * @param {Request} request
 * @param {URL} url
 * @returns {Record<string, string> | null}
 */
function conditionParams(cond, request, url) {
  if (!cond || typeof cond !== "object") return null;
  const actual = readCondition(cond, request, url);
  if (actual === null) return null;
  // Next (matchHas) counts an empty value as absent. A repeated query key is
  // an array there, which is present whatever its values are.
  if (actual.value === "" && !actual.repeated) return null;
  if (!cond.value) return { [(cond.key ?? "").replace(/[^A-Za-z]/g, "")]: actual.value }; // presence-only
  const re = valueRegex(cond.value);
  if (!re) return actual.value === cond.value ? {} : null;
  const m = re.exec(actual.value);
  if (!m) return null;
  if (m.groups) return { ...m.groups };
  return cond.type === "host" && m[0] ? { host: m[0] } : {};
}

/**
 * Compiled condition values. They come from manifest.json, which is fixed for
 * the isolate's lifetime, so this never grows past the matcher count.
 * @type {Map<string, RegExp | null>}
 */
const valueRegexes = new Map();

/**
 * Next's matchHas: `value` is a regex tested as `^${value}$` (no group
 * around it, so "a|b" reads as /^a|b$/, exactly as in Next). A value that is
 * not a valid regex is compared as a literal instead of throwing (null here).
 * @param {string} value
 * @returns {RegExp | null}
 */
function valueRegex(value) {
  let re = valueRegexes.get(value);
  if (re === undefined) {
    try {
      re = new RegExp(`^${value}$`);
    } catch {
      re = null;
    }
    valueRegexes.set(value, re);
  }
  return re;
}

/**
 * The value a condition tests, as Next's matchHas sees it, or null when
 * absent. A query key that occurs more than once is an array in Next: its
 * last value is the one tested, and it counts as present even when empty.
 * @typedef {{ value: string, repeated: boolean }} ConditionValue
 */

/**
 * @param {string | null} value
 * @returns {ConditionValue | null}
 */
function single(value) {
  return value === null ? null : { value, repeated: false };
}

/**
 * @param {MatcherCondition} cond
 * @param {Request} request
 * @param {URL} url
 * @returns {ConditionValue | null}
 */
function readCondition(cond, request, url) {
  const key = cond.key ?? "";
  switch (cond.type) {
    case "header":
      return key === "" ? null : single(request.headers.get(key));
    case "cookie":
      return single(readCookie(request, key));
    case "query": {
      const values = url.searchParams.getAll(key);
      const last = values.at(-1);
      return last === undefined ? null : { value: last, repeated: values.length > 1 };
    }
    case "host":
      return single(url.hostname); // Next's host condition ignores `key`
    default:
      return null;
  }
}

/**
 * Value of cookie `name` the way Next's has / missing matcher reads it
 * (next/dist/compiled/cookie, cookie@0.x parse): the first occurrence wins,
 * name and value trimmed, one pair of surrounding double quotes stripped
 * (value.slice(1, -1) when it starts with '"'), then percent-decoded (a
 * malformed escape keeps the raw value instead of throwing).
 * @param {Request} request
 * @param {string} name
 * @returns {string | null}
 */
function readCookie(request, name) {
  const raw = request.headers.get("cookie");
  if (!raw) return null;
  for (const part of raw.split(";")) {
    const idx = part.indexOf("=");
    if (idx === -1) continue;
    if (part.slice(0, idx).trim() === name) {
      let value = part.slice(idx + 1).trim();
      if (value.startsWith('"')) value = value.slice(1, -1);
      try {
        return decodeURIComponent(value);
      } catch {
        return value;
      }
    }
  }
  return null;
}
