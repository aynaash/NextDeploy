// @ts-check
// next.config headers() on the responses the nextserver engine answers
// itself, ahead of Next: /_next/static from R2, /_next/image, the edge
// guard's 302 / 401 / 429 and the internal-trigger 403.
//
// Next's router (resolve-routes) applies every matching headers() rule to
// every request it routes, static files and errors included, before the
// route answers. These responses never reach that router, so the same rules
// are applied here, from the build's own routes-manifest.json (in the VFS),
// the way Next applies them:
//   - a rule matches when its compiled regex (case-insensitive unless
//     caseSensitiveRoutes) matches the path, with the default locale
//     inserted for an i18n app, and its has / missing conditions hold
//     (matchHas);
//   - the path's named params and what the has conditions capture are
//     substituted into the header key and value (compileNonPath);
//   - a later rule's value for the same header wins; set-cookie values add up.
// A header the response sets itself wins over the rule's, as when Next's own
// handler sets it after the router.

import { localeMatchPath, matchHas } from "../middleware_match.mjs";

/** @typedef {import("../middleware_match.mjs").MatcherCondition} MatcherCondition */

/**
 * One path parameter of a rule's source, in capture-group order.
 * @typedef {object} SourceKey
 * @property {string | number} name   a number for an unnamed group
 * @property {boolean} repeat         "*" or "+": the value is split into segments
 * @property {string} prefix          what the segments are split on
 */

/**
 * One headers() rule of routes-manifest.json, compiled.
 * @typedef {object} HeaderRule
 * @property {RegExp} regex
 * @property {SourceKey[]} keys
 * @property {{ key: string, value: string }[]} headers
 * @property {MatcherCondition[] | undefined} has
 * @property {MatcherCondition[] | undefined} missing
 */

/**
 * @typedef {object} HeaderRules
 * @property {HeaderRule[]} rules
 * @property {string} basePath
 * @property {string | undefined} defaultLocale
 * @property {string[] | undefined} locales
 */

/** @typedef {{ files?: Record<string, unknown> }} VFSLike */

/** @type {typeof globalThis & { __nextdeployVFS?: VFSLike }} */
const g = globalThis;

/** Rules per installed VFS (fixed for the isolate's lifetime). @type {WeakMap<object, HeaderRules>} */
const compiled = new WeakMap();

const NO_RULES = /** @type {HeaderRules} */ ({ rules: [], basePath: "", defaultLocale: undefined, locales: undefined });

/**
 * @param {unknown} v
 * @returns {v is Record<string, unknown>}
 */
function isRecord(v) {
  return typeof v === "object" && v !== null && !Array.isArray(v);
}

/**
 * The build's routes-manifest.json from the VFS: ".next/routes-manifest.json",
 * or under a monorepo app's folder ("apps/web/.next/routes-manifest.json").
 * @param {Record<string, unknown>} files
 * @returns {Record<string, unknown> | null}
 */
function routesManifestOf(files) {
  const key = Object.prototype.hasOwnProperty.call(files, ".next/routes-manifest.json")
    ? ".next/routes-manifest.json"
    : Object.keys(files)
      .filter((k) => k.endsWith("/routes-manifest.json") && !k.includes("node_modules/"))
      .sort((a, b) => a.length - b.length)[0];
  const raw = key === undefined ? undefined : files[key];
  if (typeof raw !== "string") return null;
  try {
    /** @type {unknown} */
    const parsed = JSON.parse(raw);
    return isRecord(parsed) ? parsed : null;
  } catch {
    return null;
  }
}

/**
 * The headers() rules of the installed VFS's routes manifest.
 * @param {VFSLike | undefined} vfs
 * @returns {HeaderRules}
 */
export function headerRules(vfs = g.__nextdeployVFS) {
  if (!vfs || !isRecord(vfs.files)) return NO_RULES;
  const cached = compiled.get(vfs);
  if (cached) return cached;
  const manifest = routesManifestOf(vfs.files);
  const i18n = isRecord(manifest?.["i18n"]) ? manifest["i18n"] : undefined;
  /** @type {HeaderRules} */
  const out = {
    rules: compileRules(manifest?.["headers"], manifest?.["caseSensitive"] === true),
    basePath: typeof manifest?.["basePath"] === "string" ? manifest["basePath"] : "",
    defaultLocale: typeof i18n?.["defaultLocale"] === "string" ? i18n["defaultLocale"] : undefined,
    locales: Array.isArray(i18n?.["locales"]) ? i18n["locales"].filter((l) => typeof l === "string") : undefined,
  };
  compiled.set(vfs, out);
  return out;
}

/**
 * @param {unknown} list routes-manifest.json "headers"
 * @param {boolean} caseSensitive
 * @returns {HeaderRule[]}
 */
function compileRules(list, caseSensitive) {
  if (!Array.isArray(list)) return [];
  /** @type {HeaderRule[]} */
  const rules = [];
  for (const item of /** @type {unknown[]} */ (list)) {
    if (!isRecord(item) || typeof item["regex"] !== "string" || !Array.isArray(item["headers"])) continue;
    let regex;
    try {
      regex = new RegExp(item["regex"], caseSensitive ? "" : "i");
    } catch {
      continue; // Next compiled it; one this runtime cannot is skipped, never a crash.
    }
    const headers = /** @type {unknown[]} */ (item["headers"]).filter(
      /** @returns {h is { key: string, value: string }} */
      (h) => isRecord(h) && typeof h["key"] === "string" && typeof h["value"] === "string",
    );
    rules.push({
      regex,
      keys: typeof item["source"] === "string" ? sourceKeys(item["source"]) : [],
      headers,
      has: conditions(item["has"]),
      missing: conditions(item["missing"]),
    });
  }
  return rules;
}

/**
 * @param {unknown} v
 * @returns {MatcherCondition[] | undefined}
 */
function conditions(v) {
  return Array.isArray(v) ? /** @type {MatcherCondition[]} */ (v.filter((c) => isRecord(c) && typeof c["type"] === "string")) : undefined;
}

/**
 * The parameters of a path-to-regexp v6 source, in the order of their
 * capture groups: ":name" (with an optional "(pattern)") and unnamed
 * "(pattern)" groups, each with its modifier. The "/" or "." before a
 * parameter is its prefix, which a repeated value is split on.
 * @param {string} source
 * @returns {SourceKey[]}
 */
export function sourceKeys(source) {
  /** @type {SourceKey[]} */
  const keys = [];
  let unnamed = 0;
  for (let i = 0; i < source.length; ) {
    const c = source.charAt(i);
    if (c === "\\") {
      i += 2;
      continue;
    }
    if (c !== ":" && c !== "(") {
      i++;
      continue;
    }
    const prev = i > 0 ? source.charAt(i - 1) : "";
    let j = i;
    /** @type {string | number} */
    let name = "";
    if (c === ":") {
      j++;
      while (j < source.length && /[0-9A-Za-z_]/.test(source.charAt(j))) j++;
      name = source.slice(i + 1, j);
    }
    if (source.charAt(j) === "(") j = groupEnd(source, j);
    if (name === "") name = unnamed++;
    const mod = source.charAt(j);
    const repeat = mod === "*" || mod === "+";
    if (mod === "*" || mod === "+" || mod === "?") j++;
    keys.push({ name, repeat, prefix: prev === "/" || prev === "." ? prev : "/" });
    i = Math.max(j, i + 1);
  }
  return keys;
}

/**
 * The index just past the balanced "(...)" group starting at start.
 * @param {string} src
 * @param {number} start
 * @returns {number}
 */
function groupEnd(src, start) {
  let depth = 0;
  for (let k = start; k < src.length; k++) {
    const ch = src.charAt(k);
    if (ch === "\\") {
      k++;
    } else if (ch === "(") {
      depth++;
    } else if (ch === ")" && --depth === 0) {
      return k + 1;
    }
  }
  return src.length;
}

/**
 * The headers next.config headers() gives this request, in the order Next
 * sets them: [name, value] pairs, set-cookie possibly repeated.
 * @param {Request} request
 * @param {HeaderRules} [config]
 * @returns {[string, string][]}
 */
export function configHeadersFor(request, config = headerRules()) {
  if (config.rules.length === 0) return [];
  // A Request's url is always an absolute URL.
  const url = new URL(request.url);
  /** @type {import("../middleware_match.mjs").MatchOptions} */
  const localeOpts = { basePath: config.basePath };
  if (config.defaultLocale !== undefined) localeOpts.defaultLocale = config.defaultLocale;
  if (config.locales !== undefined) localeOpts.locales = config.locales;
  const path = localeMatchPath(url.pathname, localeOpts);
  /** @type {Map<string, string>} later rules overwrite, keyed lowercase */
  const set = new Map();
  /** @type {string[]} */
  const cookies = [];
  for (const rule of config.rules) {
    const m = rule.regex.exec(path);
    if (!m) continue;
    const params = pathParams(rule.keys, m);
    if (rule.has || rule.missing) {
      const captured = matchHas(request, url, rule.has, rule.missing);
      if (!captured) continue;
      Object.assign(params, captured);
    }
    const substitute = Object.keys(params).length > 0;
    for (const header of rule.headers) {
      let { key, value } = header;
      try {
        if (substitute) {
          key = compileNonPath(key, params);
          value = compileNonPath(value, params);
        }
      } catch {
        continue; // a value Next could not compile either
      }
      if (key.toLowerCase() === "set-cookie") cookies.push(value);
      else set.set(key.toLowerCase(), value);
    }
  }
  return [...set.entries(), ...cookies.map((c) => /** @type {[string, string]} */ (["set-cookie", c]))];
}

/**
 * The named path params of a match, as Next's getPathMatch returns them
 * (removeUnnamedParams): a repeated param as its segments.
 * @param {SourceKey[]} keys
 * @param {RegExpExecArray} m
 * @returns {Record<string, string | string[]>}
 */
function pathParams(keys, m) {
  /** @type {Record<string, string | string[]>} */
  const params = {};
  keys.forEach((key, i) => {
    const value = m[i + 1];
    if (value === undefined || typeof key.name === "number") return;
    params[key.name] = key.repeat ? value.split(key.prefix) : value;
  });
  return params;
}

/**
 * Next's compileNonPath: substitute the params into a header key or value,
 * as path-to-regexp compiles them ("/:path*" joins segments with "/"); any
 * other ":", "*", "?", "+", "(", ")", "{", "}" stays literal.
 * @param {string} value
 * @param {Record<string, string | string[]>} params
 * @returns {string}
 */
export function compileNonPath(value, params) {
  if (!value.includes(":")) return value;
  let v = value;
  for (const key of Object.keys(params)) {
    if (!v.includes(`:${key}`)) continue;
    const k = key.replace(/[.*+?^${}()|[\]\\]/g, "\\$&");
    v = v
      .replace(new RegExp(`:${k}\\*`, "g"), `:${key}--ESCAPED_PARAM_ASTERISKS`)
      .replace(new RegExp(`:${k}\\?`, "g"), `:${key}--ESCAPED_PARAM_QUESTION`)
      .replace(new RegExp(`:${k}\\+`, "g"), `:${key}--ESCAPED_PARAM_PLUS`)
      .replace(new RegExp(`:${k}(?!\\w)`, "g"), `--ESCAPED_PARAM_COLON${key}`);
  }
  // Backslash is escaped too. Next leaves it out, so its compile step eats a
  // backslash in a value that has a param ("x\\y:id" loses one, "a\:id"
  // keeps ":id" unsubstituted) while a value without a param keeps it. Here
  // a backslash is always literal, both ways.
  v = v
    .replace(/(\\|:|\*|\?|\+|\(|\)|\{|\})/g, "\\$1")
    .replace(/--ESCAPED_PARAM_PLUS/g, "+")
    .replace(/--ESCAPED_PARAM_COLON/g, ":")
    .replace(/--ESCAPED_PARAM_QUESTION/g, "?")
    .replace(/--ESCAPED_PARAM_ASTERISKS/g, "*");
  return compilePattern(`/${v}`, params).slice(1);
}

/**
 * path-to-regexp v6 compile (no encoding, no validation) of a pattern whose
 * only syntax is escaped characters and ":name" parameters with an optional
 * modifier, which is all compileNonPath leaves. Throws where path-to-regexp
 * throws: a missing required param, an array for a param that does not
 * repeat.
 * @param {string} pattern
 * @param {Record<string, string | string[]>} params
 * @returns {string}
 */
function compilePattern(pattern, params) {
  let out = "";
  let pending = ""; // a raw "/" or "." that becomes the next param's prefix
  for (let i = 0; i < pattern.length; ) {
    const c = pattern.charAt(i);
    if (c === "\\") {
      out += pending + pattern.charAt(i + 1);
      pending = "";
      i += 2;
      continue;
    }
    if (c === ":") {
      let j = i + 1;
      while (j < pattern.length && /[0-9A-Za-z_]/.test(pattern.charAt(j))) j++;
      const name = pattern.slice(i + 1, j);
      if (name === "") throw new TypeError(`Missing parameter name at ${String(i)}`);
      const mod = "*+?".includes(pattern.charAt(j)) && j < pattern.length ? pattern.charAt(j) : "";
      if (mod) j++;
      out += renderParam(name, mod, pending, params[name]);
      pending = "";
      i = j;
      continue;
    }
    if ("*+?(){}".includes(c)) throw new TypeError(`Unexpected ${c} at ${String(i)}`);
    out += pending;
    pending = c === "/" || c === "." ? c : "";
    if (!pending) out += c;
    i++;
  }
  return out + pending;
}

/**
 * @param {string} name
 * @param {string} mod
 * @param {string} prefix
 * @param {string | string[] | undefined} value
 * @returns {string}
 */
function renderParam(name, mod, prefix, value) {
  const optional = mod === "?" || mod === "*";
  const repeat = mod === "*" || mod === "+";
  if (Array.isArray(value)) {
    if (!repeat) throw new TypeError(`Expected "${name}" to not repeat, but got an array`);
    if (value.length === 0) {
      if (optional) return "";
      throw new TypeError(`Expected "${name}" to not be empty`);
    }
    return value.map((segment) => prefix + segment).join("");
  }
  if (typeof value === "string") return prefix + value;
  if (optional) return "";
  throw new TypeError(`Expected "${name}" to be a string`);
}

/**
 * The response with the next.config headers() Next would add for this
 * request; a header the response sets itself wins. The same response when
 * no rule applies.
 * @param {Request} request
 * @param {Response} response
 * @param {HeaderRules} [config]
 * @returns {Response}
 */
export function withConfigHeaders(request, response, config) {
  const add = configHeadersFor(request, config);
  if (add.length === 0) return response;
  const headers = new Headers(response.headers);
  for (const [name, value] of add) {
    if (name === "set-cookie") headers.append(name, value);
    else if (!headers.has(name)) headers.set(name, value);
  }
  return new Response(response.body, { status: response.status, statusText: response.statusText, headers });
}
