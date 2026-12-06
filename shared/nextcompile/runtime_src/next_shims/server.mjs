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

// NextRequest — extends Request with cookie/geo/ip accessors that Next's
// types expose. Keep it minimal; apps rarely need more than cookies.
export class NextRequest extends Request {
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
