// @ts-check
// Shim target for `import "next/server"`. Covers the public surface
// Server Components + Actions + route handlers actually use:
//
//   - after(fn)                   queues work via ctx.waitUntil
//   - NextRequest / NextResponse  thin wrappers over the Web Request/Response
//   - userAgent(request)          parses UA headers (trimmed: we return
//                                 an object with the bare fields Next surfaces)
//   - ipAddress(request)          reads CF-Connecting-IP / X-Forwarded-For
//
// Only what's commonly imported by app code. Exotic surface (like the
// Next router internals that live in this module) isn't something user
// code touches; we return stubs that throw if reached.

import { parseCookieHeader } from "../context.mjs";

export { after } from "../context.mjs";

/** Statuses Response.redirect accepts; anything else is a RangeError there too. */
const REDIRECT_STATUSES = new Set([301, 302, 303, 307, 308]);

/**
 * @param {string | null} v
 * @returns {string | undefined}  undefined for a missing or empty header.
 */
function nonEmpty(v) {
  if (v === null || v === "") return undefined;
  return v;
}

/**
 * The client IP from headers: Cloudflare's CF-Connecting-IP, else the first
 * (client) entry of X-Forwarded-For, else X-Real-IP. "" when none is set.
 *
 * @param {Headers} h
 * @returns {string}
 */
function clientIp(h) {
  const cf = h.get("cf-connecting-ip");
  if (cf) return cf;
  // X-Forwarded-For is "client, proxy1, proxy2": only the first entry is the client.
  const xff = h.get("x-forwarded-for")?.split(",")[0]?.trim();
  if (xff) return xff;
  return h.get("x-real-ip") ?? "";
}

// NextResponse — mostly a convenience wrapper around Response with a few
// static factories. Our version mirrors the public API so app code like
// `return NextResponse.json({...})` or `NextResponse.redirect(url)`
// resolves against this shim without behavior change.
export class NextResponse extends Response {
  /**
   * @override
   * @param {unknown} data
   * @param {ResponseInit} [init]
   * @returns {NextResponse}
   */
  static json(data, init) {
    const res = Response.json(data, init);
    return new NextResponse(res.body, {
      status: res.status,
      statusText: res.statusText,
      headers: res.headers,
    });
  }

  /**
   * A redirect with mutable headers (unlike Response.redirect, whose headers
   * are immutable), so `res.headers.set(...)` after it works as in Next.
   *
   * @override
   * @param {string | URL} url
   * @param {number | ResponseInit} [statusOrInit]  307 by default.
   * @returns {NextResponse}
   * @throws {RangeError} when the status is not a redirect status.
   */
  static redirect(url, statusOrInit) {
    const init = typeof statusOrInit === "object" ? statusOrInit : {};
    const status = typeof statusOrInit === "number" ? statusOrInit : (init.status ?? 307);
    if (!REDIRECT_STATUSES.has(status)) {
      throw new RangeError(`NextResponse.redirect: invalid redirect status ${String(status)}`);
    }
    const headers = new Headers(init.headers);
    // Validates the URL the same way Response.redirect does (absolute only).
    headers.set("location", new URL(url).href);
    return new NextResponse(null, { ...init, status, headers });
  }

  /**
   * @param {string | URL} url
   * @param {ResponseInit} [init]
   * @returns {NextResponse}
   */
  static rewrite(url, init) {
    // Rewrites are handled by the middleware dispatch contract, not by a
    // standalone response construction. Return a marker that the
    // middleware caller recognizes.
    const headers = new Headers(init?.headers);
    headers.set("x-middleware-rewrite", String(url));
    return new NextResponse(null, { ...init, status: 200, headers });
  }

  /**
   * @param {ResponseInit} [init]
   * @returns {NextResponse}
   */
  static next(init) {
    // Same marker header Next sets, so a caller can tell "continue" apart
    // from a real 200 response.
    const headers = new Headers(init?.headers);
    headers.set("x-middleware-next", "1");
    return new NextResponse(null, { ...init, status: 200, headers });
  }
}

/**
 * @typedef {object} RequestCookiesView
 * @property {(name: string) => { name: string, value: string } | undefined} get
 * @property {(name?: string) => { name: string, value: string }[]} getAll
 * @property {(name: string) => boolean} has
 */

/**
 * The next.config slice NextURL reads (Next's NextConfig basePath / i18n /
 * trailingSlash).
 * @typedef {object} NextUrlConfig
 * @property {string} [basePath]
 * @property {{ locales: readonly string[], defaultLocale: string } | null} [i18n]
 * @property {boolean} [trailingSlash]
 */

/**
 * The path below a prefix, or null when the path is not under it (Next's
 * pathHasPrefix + removePathPrefix).
 * @param {string} path
 * @param {string} prefix
 * @returns {string | null}
 */
function belowPrefix(path, prefix) {
  if (path === prefix) return "/";
  return path.startsWith(prefix + "/") ? path.slice(prefix.length) : null;
}

// NextURL — Next's request.nextUrl: a URL whose pathname is the app path,
// without basePath or the locale prefix, which href puts back (Next's
// getNextPathnameInfo / formatNextPathnameInfo). Data-route (/_next/data)
// and domain-locale handling are left out: the legacy engine serves neither.
export class NextURL {
  /**
   * @param {string | URL} input
   * @param {{ nextConfig?: NextUrlConfig }} [options]
   */
  constructor(input, options = {}) {
    /** @private */
    this._options = options;
    /** @private */
    this._url = new URL(String(input));
    /** @private */
    this._basePath = "";
    /** @private @type {string | undefined} */
    this._locale = undefined;
    /** @private @type {string | undefined} */
    this._defaultLocale = undefined;
    /** @private */
    this._trailingSlash = false;
    this._analyze();
  }

  /** @private */
  _analyze() {
    const { basePath, i18n, trailingSlash } = this._options.nextConfig ?? {};
    let pathname = this._url.pathname;
    this._trailingSlash = pathname !== "/" ? pathname.endsWith("/") : Boolean(trailingSlash);
    this._basePath = "";
    if (basePath) {
      const below = belowPrefix(pathname, basePath);
      if (below !== null) {
        pathname = below;
        this._basePath = basePath;
      }
    }
    /** @type {string | undefined} */
    let detected;
    if (i18n) {
      const end = pathname.indexOf("/", 1);
      const first = pathname.slice(1, end === -1 ? undefined : end).toLowerCase();
      detected = i18n.locales.find((l) => l.toLowerCase() === first);
      if (detected) pathname = pathname.slice(detected.length + 1) || "/";
    }
    this._url.pathname = pathname;
    this._defaultLocale = i18n?.defaultLocale;
    this._locale = detected ?? this._defaultLocale;
  }

  /**
   * The full path: locale (unless it is the default) and basePath put back,
   * with the trailing slash the request had.
   * @private
   * @returns {string}
   */
  _formatPathname() {
    let pathname = this._url.pathname;
    const locale = this._locale;
    if (locale && locale.toLowerCase() !== this._defaultLocale?.toLowerCase()) {
      const lower = pathname.toLowerCase();
      const has = (/** @type {string} */ p) => lower === p || lower.startsWith(p + "/");
      if (!has("/api") && !has(`/${locale.toLowerCase()}`)) pathname = `/${locale}${pathname}`;
    }
    if (this._basePath) pathname = this._basePath + pathname;
    if (this._trailingSlash) return pathname.endsWith("/") ? pathname : pathname + "/";
    return pathname.replace(/\/$/, "") || "/";
  }

  get pathname() {
    return this._url.pathname;
  }
  set pathname(value) {
    this._url.pathname = value;
  }
  get basePath() {
    return this._basePath;
  }
  set basePath(value) {
    this._basePath = value.startsWith("/") ? value : `/${value}`;
  }
  get locale() {
    return this._locale ?? "";
  }
  /** @throws {TypeError} when the locale is not configured, like Next. */
  set locale(value) {
    const locales = this._options.nextConfig?.i18n?.locales ?? [];
    if (!this._locale || !locales.includes(value)) {
      throw new TypeError(`The NextURL configuration includes no locale "${value}"`);
    }
    this._locale = value;
  }
  get defaultLocale() {
    return this._defaultLocale;
  }
  get buildId() {
    return undefined;
  }
  get searchParams() {
    return this._url.searchParams;
  }
  get search() {
    return this._url.search;
  }
  set search(value) {
    this._url.search = value;
  }
  get hash() {
    return this._url.hash;
  }
  set hash(value) {
    this._url.hash = value;
  }
  get host() {
    return this._url.host;
  }
  set host(value) {
    this._url.host = value;
  }
  get hostname() {
    return this._url.hostname;
  }
  set hostname(value) {
    this._url.hostname = value;
  }
  get port() {
    return this._url.port;
  }
  set port(value) {
    this._url.port = value;
  }
  get protocol() {
    return this._url.protocol;
  }
  set protocol(value) {
    this._url.protocol = value;
  }
  get origin() {
    return this._url.origin;
  }
  get username() {
    return this._url.username;
  }
  get password() {
    return this._url.password;
  }
  get href() {
    return `${this.protocol}//${this.host}${this._formatPathname()}${this.search}${this.hash}`;
  }
  set href(value) {
    this._url = new URL(value);
    this._analyze();
  }
  /** @returns {string} */
  toString() {
    return this.href;
  }
  toJSON() {
    return this.href;
  }
  /** @returns {NextURL} */
  clone() {
    return new NextURL(this.href, this._options);
  }
}

/**
 * @typedef {RequestInit & { nextConfig?: NextUrlConfig }} NextRequestInit
 */

// NextRequest — extends Request with Next's nextUrl and cookie/geo/ip
// accessors. Next builds the one a route handler gets with the app's
// basePath / i18n / trailingSlash (init.nextConfig).
export class NextRequest extends Request {
  /**
   * @param {RequestInfo | URL} input
   * @param {NextRequestInit} [init]
   */
  constructor(input, init = {}) {
    const { nextConfig, ...requestInit } = init;
    super(input, requestInit);
    /** @private */
    this._nextUrl = new NextURL(this.url, { nextConfig: nextConfig ?? {} });
  }

  /** @returns {NextURL} */
  get nextUrl() {
    return this._nextUrl;
  }

  /** @returns {RequestCookiesView} */
  get cookies() {
    const map = parseCookieHeader(this.headers.get("cookie"));
    return {
      get: (name) => {
        const value = map.get(name);
        return value === undefined ? undefined : { name, value };
      },
      getAll: (name) => {
        if (name === undefined) return [...map].map(([n, value]) => ({ name: n, value }));
        const value = map.get(name);
        return value === undefined ? [] : [{ name, value }];
      },
      has: (name) => map.has(name),
    };
  }
  get ip() {
    return clientIp(this.headers);
  }
  get geo() {
    return {
      country: nonEmpty(this.headers.get("cf-ipcountry")),
      city: nonEmpty(this.headers.get("cf-ipcity")),
      region: nonEmpty(this.headers.get("cf-region")),
    };
  }
}

/**
 * @param {Request} request
 */
export function userAgent(request) {
  const ua = request.headers.get("user-agent") ?? "";
  return {
    ua,
    // Coarse bot detection — matches Next's exported shape.
    isBot: /bot|crawler|spider|slurp/i.test(ua),
    browser: {},
    device: {},
    engine: {},
    os: {},
    cpu: {},
  };
}

/**
 * @param {Request} request
 * @returns {string}
 */
export function ipAddress(request) {
  return clientIp(request.headers);
}
