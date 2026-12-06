// @ts-check
// nextcompile runtime — edge protection guard.
//
// Runs ahead of the app's own proxy.ts / middleware.ts (and all routing).
// Driven by the build-time _nextdeploy/protection.json (generated from
// nextdeploy.yml `cloudflare.protection`). Enforces, in order:
//
//   1. IP deny / allow  — exact addresses and IPv4/IPv6 CIDR blocks
//   2. Rate limit        — KV-backed, fixed 60s per-client window
//   3. Auth              — stateless HMAC session cookie (no DB round-trip, so
//                          it works identically for D1 or bring-your-own Postgres)
//
// runGuard() returns a Response to short-circuit the request, or null to let it
// proceed to the app. Every exported helper is pure (or takes its effects as
// arguments) so the whole policy can be unit-tested without a Worker.

/**
 * The protection.json contract (Go: shared/protection.Runtime). Go resolves
 * every default, so the fields marked required are always present there.
 * @typedef {object} ProtectionConfig
 * @property {number} [version]
 * @property {readonly string[]} [publicPaths]
 * @property {readonly string[]} [allow]
 * @property {readonly string[]} [deny]
 * @property {AuthConfig} [auth]
 * @property {RateLimitConfig} [rateLimit]
 * @property {boolean} [trustForwardedFor]
 */

/**
 * @typedef {object} AuthConfig
 * @property {string} secretEnv
 * @property {string} cookieName
 * @property {string} loginPath
 * @property {readonly string[]} protectedPaths
 */

/**
 * @typedef {object} RateLimitConfig
 * @property {string} [kvBinding]   KV namespace binding (fixed-window counter).
 * @property {string} [binding]     Native Cloudflare ratelimit binding; wins over kvBinding.
 * @property {number} requestsPerMinute
 * @property {readonly string[]} paths
 */

/**
 * The KV methods the rate limiter calls (a subset of KVNamespace).
 * @typedef {object} RateLimitKV
 * @property {(key: string) => Promise<string | null>} get
 * @property {(key: string, value: string, opts: { expirationTtl: number }) => Promise<unknown>} put
 */

/**
 * @typedef {object} WaitUntilCtx
 * @property {(p: Promise<unknown>) => void} waitUntil
 */

/**
 * @typedef {{ family: 4, value: number } | { family: 6, value: bigint }} ParsedIP
 */

// --- client IP ---------------------------------------------------------------

/**
 * Client IP, under an explicit trust model, in canonical form ("" if unknown).
 *
 * `cf-connecting-ip` is set by Cloudflare, which strips any inbound copy — so
 * it is trustworthy on CF and believed unconditionally. `x-forwarded-for` and
 * `x-real-ip` are NOT: off-Cloudflare (a direct origin, a different proxy)
 * they are client-controlled, and this value drives both the allow/deny gate
 * and the rate-limit bucket key. Forging them would satisfy an allowlist or
 * rotate out of a rate limit at will.
 *
 * So they are read only when the operator asserts a trusted proxy fronts the
 * app (`trustForwardedFor: true` in protection.json). Even then only the
 * RIGHT-most x-forwarded-for entry is believed: a proxy appends the address it
 * saw, so everything to its left arrived from the client and is forgeable.
 *
 * The value is parsed and re-printed canonically (IPv4-mapped IPv6 becomes
 * IPv4, zone IDs are dropped, IPv6 is RFC 5952 lower-case compressed), so one
 * client can't pick between spellings of its address to dodge a rule or a
 * rate-limit bucket. Anything that isn't an IP address yields "". Callers
 * must treat "" as "unknown IP", not as a matchable value.
 *
 * @param {Request} request
 * @param {{ trustForwardedFor?: boolean } | null | undefined} cfg
 * @returns {string}
 */
export function clientIP(request, cfg) {
  const cf = request.headers.get("cf-connecting-ip");
  if (cf) return canonicalIP(cf);
  if (cfg?.trustForwardedFor) {
    const xff = request.headers.get("x-forwarded-for");
    if (xff) return canonicalIP(xff.split(",").at(-1) ?? "");
    const xr = request.headers.get("x-real-ip");
    if (xr) return canonicalIP(xr);
  }
  return "";
}

/**
 * @param {string} raw
 * @returns {string} canonical address, or "" when raw isn't one.
 */
function canonicalIP(raw) {
  const ip = parseIP(raw.trim());
  return ip ? formatIP(ip) : "";
}

// --- path matching -----------------------------------------------------------

/**
 * Anchored glob match for a single pathname pattern. "*" matches any run of
 * characters (including "/"); a trailing "/*" also matches the bare prefix, so
 * "/app/*" matches both "/app" and "/app/x/y". Patterns are full-path anchored.
 *
 * Linear-time wildcard matching (no RegExp): the path is attacker-chosen, and
 * a backtracking regex built from a multi-"*" pattern is polynomial in it.
 *
 * @param {string} path
 * @param {string} pattern
 * @returns {boolean}
 */
export function pathMatches(path, pattern) {
  if (pattern === path) return true;
  // "/app/*" should also match "/app"
  if (pattern.endsWith("/*") && path === pattern.slice(0, -2)) return true;
  return globMatch(path, pattern);
}

/**
 * @param {string} s
 * @param {string} pattern  "*" = any run of characters; everything else literal.
 * @returns {boolean}
 */
function globMatch(s, pattern) {
  let p = 0;
  let i = 0;
  let star = -1;
  let mark = 0;
  while (i < s.length) {
    const pc = pattern[p];
    if (pc === "*") {
      star = p;
      p++;
      mark = i;
    } else if (pc !== undefined && pc === s[i]) {
      p++;
      i++;
    } else if (star !== -1) {
      p = star + 1;
      mark++;
      i = mark;
    } else {
      return false;
    }
  }
  while (pattern[p] === "*") p++;
  return p === pattern.length;
}

/**
 * @param {string} path
 * @param {readonly string[] | null | undefined} patterns
 * @returns {boolean}
 */
export function matchesAny(path, patterns) {
  return patterns ? patterns.some((p) => pathMatches(path, p)) : false;
}

/**
 * Collapse repeated slashes, resolve "." / ".." segments and drop a trailing
 * slash, so equivalent spellings of one route compare equal.
 * @param {string} path
 * @returns {string}
 */
function normalizePath(path) {
  /** @type {string[]} */
  const out = [];
  for (const seg of path.split("/")) {
    if (seg === "" || seg === ".") continue;
    if (seg === "..") out.pop();
    else out.push(seg);
  }
  return "/" + out.join("/");
}

/**
 * @param {string} path
 * @returns {string[]} the spellings of one route a router may treat as equal.
 */
function spellings(path) {
  const n = normalizePath(path);
  return n === "/" ? [path, n] : [path, n, n + "/"];
}

const NEXT_DATA_ROUTE = /^\/_next\/data\/[^/]+(\/.+)\.json$/;

/**
 * Every route a layer behind the guard could resolve this URL to. Each entry
 * is one route identity, given as the spellings that all mean that route.
 *
 * The guard must judge the path the router acts on, not the raw text
 * (KICKOFF lesson 10). Next decodes percent-escapes, normalises trailing
 * slashes, serves a Pages Router page's props at /_next/data/<id>/<page>.json
 * and makes /_next/image fetch a local `url` internally (that internal fetch
 * never passes this guard). Matching the raw pathname alone let
 * "/admin/" or "/%61dmin" past an "/admin" rule and put every page's data
 * behind the always-public "/_next/*".
 *
 * `malformed` is true when the path holds an invalid percent-escape.
 *
 * @param {URL} url
 * @returns {{ routes: string[][], malformed: boolean }}
 */
export function requestRoutes(url) {
  const raw = url.pathname;
  /** @type {string[][]} */
  const routes = [spellings(raw)];
  let malformed = false;
  /** @type {string[]} */
  const decodedForms = [];
  try {
    const decoded = decodeURIComponent(raw);
    if (decoded !== raw) {
      routes.push(spellings(decoded));
      decodedForms.push(decoded);
    }
  } catch {
    malformed = true;
  }
  for (const form of [raw, ...decodedForms]) {
    const data = NEXT_DATA_ROUTE.exec(normalizePath(form));
    const page = data?.[1];
    if (page !== undefined) routes.push(spellings(page === "/index" ? "/" : page));
  }
  if (normalizePath(raw) === "/_next/image") {
    const target = url.searchParams.get("url") ?? "";
    // Only same-origin targets ("/x", not "//host/x") are fetched internally.
    if (target.startsWith("/") && !target.startsWith("//") && !target.startsWith("/\\")) {
      const local = new URL(target, url.origin).pathname;
      routes.push(spellings(local));
      try {
        routes.push(spellings(decodeURIComponent(local)));
      } catch {
        malformed = true;
      }
    }
  }
  return { routes, malformed };
}

/**
 * A request is public only if EVERY route it may resolve to is public (some
 * spelling of each matches publicPaths) and its encoding is valid.
 * @param {{ routes: string[][], malformed: boolean }} req
 * @param {readonly string[] | null | undefined} patterns
 * @returns {boolean}
 */
function allRoutesMatch(req, patterns) {
  if (req.malformed) return false;
  return req.routes.every((forms) => forms.some((f) => matchesAny(f, patterns)));
}

/**
 * A rule applies if ANY route the request may resolve to matches it.
 * @param {{ routes: string[][] }} req
 * @param {readonly string[] | null | undefined} patterns
 * @returns {boolean}
 */
function anyRouteMatches(req, patterns) {
  return req.routes.some((forms) => forms.some((f) => matchesAny(f, patterns)));
}

// --- IP parsing --------------------------------------------------------------

/**
 * Parse a dotted-quad IPv4 address to its 32-bit integer form, or null if it
 * isn't one.
 * @param {string} ip
 * @returns {number | null}
 */
function ipv4ToInt(ip) {
  const parts = ip.split(".");
  if (parts.length !== 4) return null;
  let n = 0;
  for (const part of parts) {
    if (!/^\d{1,3}$/.test(part)) return null;
    const octet = Number(part);
    if (octet > 255) return null;
    n = n * 256 + octet;
  }
  return n;
}

/**
 * Parse an IPv6 address (with `::` compression and an optional trailing
 * dotted-quad) into its eight 16-bit groups, or null if invalid. A zone ID
 * ("%eth0") is dropped: it names a local interface, not a different host.
 * @param {string} ip
 * @returns {number[] | null}
 */
function ipv6Groups(ip) {
  const pct = ip.indexOf("%");
  const clean = (pct === -1 ? ip : ip.slice(0, pct)).toLowerCase();
  const halves = clean.split("::");
  if (halves.length > 2) return null;
  const compressed = halves.length === 2;

  /**
   * @param {string} side
   * @param {boolean} last  whether this side ends the address (may hold a v4 tail)
   * @returns {number[] | null}
   */
  const parseSide = (side, last) => {
    if (side === "") return [];
    const tokens = side.split(":");
    /** @type {number[]} */
    const groups = [];
    for (const [i, tok] of tokens.entries()) {
      if (tok.includes(".")) {
        if (!last || i !== tokens.length - 1) return null;
        const v4 = ipv4ToInt(tok);
        if (v4 === null) return null;
        groups.push(Math.floor(v4 / 65536), v4 % 65536);
      } else {
        if (!/^[0-9a-f]{1,4}$/.test(tok)) return null;
        groups.push(parseInt(tok, 16));
      }
    }
    return groups;
  };

  const left = parseSide(halves[0] ?? "", !compressed);
  if (left === null) return null;
  if (!compressed) return left.length === 8 ? left : null;
  const right = parseSide(halves[1] ?? "", true);
  if (right === null) return null;
  const missing = 8 - (left.length + right.length);
  if (missing < 1) return null;
  return [...left, ...Array.from({ length: missing }, () => 0), ...right];
}

/**
 * @param {readonly number[]} groups
 * @returns {bigint}
 */
function groupsToBigInt(groups) {
  let val = 0n;
  for (const g of groups) val = (val << 16n) | BigInt(g);
  return val;
}

/**
 * True for ::ffff:a.b.c.d (IPv4-mapped IPv6).
 * @param {readonly number[]} g
 * @returns {boolean}
 */
function isV4Mapped(g) {
  return g[0] === 0 && g[1] === 0 && g[2] === 0 && g[3] === 0 && g[4] === 0 && g[5] === 0xffff;
}

/**
 * Parse an address. IPv4-mapped IPv6 is returned as IPv4, so "::ffff:1.2.3.4"
 * and "1.2.3.4" are the same client.
 * @param {string} ip
 * @returns {ParsedIP | null}
 */
export function parseIP(ip) {
  if (!ip.includes(":")) {
    const v4 = ipv4ToInt(ip);
    return v4 === null ? null : { family: 4, value: v4 };
  }
  const g = ipv6Groups(ip);
  if (!g) return null;
  if (isV4Mapped(g)) return { family: 4, value: (g[6] ?? 0) * 65536 + (g[7] ?? 0) };
  return { family: 6, value: groupsToBigInt(g) };
}

/**
 * Canonical text form: dotted quad, or RFC 5952 IPv6.
 * @param {ParsedIP} ip
 * @returns {string}
 */
export function formatIP(ip) {
  if (ip.family === 4) {
    const n = ip.value;
    return [n >>> 24, (n >>> 16) & 255, (n >>> 8) & 255, n & 255].join(".");
  }
  /** @type {number[]} */
  const groups = [];
  for (let shift = 112n; shift >= 0n; shift -= 16n) groups.push(Number((ip.value >> shift) & 0xffffn));
  // Longest run of two or more zero groups becomes "::" (first one on a tie).
  let bestStart = -1;
  let bestLen = 1;
  for (let i = 0; i < 8; ) {
    if (groups[i] !== 0) {
      i++;
      continue;
    }
    let j = i;
    while (j < 8 && groups[j] === 0) j++;
    if (j - i > bestLen) {
      bestStart = i;
      bestLen = j - i;
    }
    i = j;
  }
  const hex = groups.map((g) => g.toString(16));
  if (bestStart === -1) return hex.join(":");
  return hex.slice(0, bestStart).join(":") + "::" + hex.slice(bestStart + bestLen).join(":");
}

/**
 * Parse an allow/deny entry: an address or a CIDR block. IPv4 rules written
 * in mapped form ("::ffff:10.0.0.0/104") become the IPv4 rule they denote.
 * @param {string} rule
 * @returns {{ ip: ParsedIP, bits: number } | null}
 */
function parseRule(rule) {
  const trimmed = rule.trim();
  const slash = trimmed.indexOf("/");
  if (slash < 0) {
    const ip = parseIP(trimmed);
    return ip ? { ip, bits: ip.family === 4 ? 32 : 128 } : null;
  }
  const baseStr = trimmed.slice(0, slash);
  const bitsStr = trimmed.slice(slash + 1);
  if (!/^\d{1,3}$/.test(bitsStr)) return null;
  const bits = Number(bitsStr);
  if (!baseStr.includes(":")) {
    const v4 = ipv4ToInt(baseStr);
    if (v4 === null || bits > 32) return null;
    return { ip: { family: 4, value: v4 }, bits };
  }
  const g = ipv6Groups(baseStr);
  if (!g || bits > 128) return null;
  if (isV4Mapped(g) && bits >= 96) {
    return { ip: { family: 4, value: (g[6] ?? 0) * 65536 + (g[7] ?? 0) }, bits: bits - 96 };
  }
  return { ip: { family: 6, value: groupsToBigInt(g) }, bits };
}

/**
 * Does `ip` match the list entry `rule`? Supports exact addresses, IPv4 CIDR
 * blocks ("10.0.0.0/8") and IPv6 CIDR blocks ("2001:db8::/32"). Addresses
 * compare by value, so every spelling of one address matches. IPv4 and IPv6
 * are separate families (as in Go's netip): an IPv6 rule never matches an
 * IPv4 client, except that IPv4-mapped IPv6 counts as IPv4 on both sides.
 * @param {string} ip
 * @param {string} rule
 * @returns {boolean}
 */
export function ipMatches(ip, rule) {
  if (!ip || !rule) return false;
  const addr = parseIP(ip.trim());
  const r = parseRule(rule);
  if (!addr || !r) return false;
  if (addr.family === 4 && r.ip.family === 4) {
    if (r.bits === 0) return true;
    // `<<` masks its count to 5 bits, so /0 is special-cased above.
    const mask = (0xffffffff << (32 - r.bits)) >>> 0;
    return (addr.value & mask) >>> 0 === (r.ip.value & mask) >>> 0;
  }
  if (addr.family === 6 && r.ip.family === 6) {
    const shift = BigInt(128 - r.bits);
    return addr.value >> shift === r.ip.value >> shift;
  }
  return false;
}

/**
 * @param {string} ip
 * @param {readonly string[] | null | undefined} list
 * @returns {boolean}
 */
function listMatches(ip, list) {
  return list ? list.some((rule) => ipMatches(ip, rule)) : false;
}

/**
 * IP gating. An allowlist, when non-empty, is exclusive: anything not on it is
 * denied. The denylist always blocks. Deny wins over allow. Entries may be
 * exact addresses or CIDR blocks.
 *
 * An unknown IP ("" — no trustworthy header, see clientIP) can never satisfy
 * an allowlist, so a non-empty allowlist fails closed rather than letting an
 * unidentifiable client through.
 *
 * @param {string} ip
 * @param {{ allow?: readonly string[], deny?: readonly string[] }} cfg
 * @returns {boolean}
 */
export function ipDenied(ip, cfg) {
  if (listMatches(ip, cfg.deny)) return true;
  if (cfg.allow && cfg.allow.length > 0 && !listMatches(ip, cfg.allow)) return true;
  return false;
}

/**
 * The rate-limit identity for a client. IPv4 is one address; IPv6 is its /64,
 * because a single subscriber is normally handed a whole /64 and could rotate
 * through 2^64 addresses to get a fresh bucket per request.
 * @param {string} ip  canonical address from clientIP, or "".
 * @returns {string}
 */
export function rateLimitSubject(ip) {
  const parsed = ip ? parseIP(ip) : null;
  if (!parsed) return "";
  if (parsed.family === 4) return formatIP(parsed);
  const prefix = (parsed.value >> 64n) << 64n;
  return formatIP({ family: 6, value: prefix }) + "/64";
}

// --- cookies + HMAC ------------------------------------------------------------

/**
 * Read one cookie value from a Cookie header string.
 * @param {string} cookieHeader
 * @param {string} name
 * @returns {string}
 */
export function readCookie(cookieHeader, name) {
  if (!cookieHeader) return "";
  for (const pair of cookieHeader.split(/;\s*/)) {
    const eq = pair.indexOf("=");
    if (eq < 0) continue;
    if (pair.slice(0, eq).trim() === name) return pair.slice(eq + 1).trim();
  }
  return "";
}

// --- base64url + HMAC (Web Crypto: available in Workers and Node 18+) ---------

/**
 * @param {string} s
 * @returns {Uint8Array}
 */
function b64urlDecodeToBytes(s) {
  const b64 = s.replace(/-/g, "+").replace(/_/g, "/") + "=".repeat((4 - (s.length % 4)) % 4);
  const bin = atob(b64);
  const out = new Uint8Array(bin.length);
  for (let i = 0; i < bin.length; i++) out[i] = bin.charCodeAt(i);
  return out;
}

/**
 * @param {Uint8Array} bytes
 * @returns {string}
 */
function bytesToB64url(bytes) {
  let bin = "";
  for (const b of bytes) bin += String.fromCharCode(b);
  return btoa(bin).replace(/\+/g, "-").replace(/\//g, "_").replace(/=+$/, "");
}

/**
 * @param {string} message
 * @param {string} secret
 * @returns {Promise<string>}
 */
async function hmacSign(message, secret) {
  const enc = new TextEncoder();
  const key = await crypto.subtle.importKey("raw", enc.encode(secret), { name: "HMAC", hash: "SHA-256" }, false, [
    "sign",
  ]);
  const sig = await crypto.subtle.sign("HMAC", key, enc.encode(message));
  return bytesToB64url(new Uint8Array(sig));
}

/**
 * Constant-time string compare to avoid signature timing leaks.
 * @param {string} a
 * @param {string} b
 * @returns {boolean}
 */
export function timingSafeEqual(a, b) {
  if (a.length !== b.length) return false;
  let diff = 0;
  for (let i = 0; i < a.length; i++) diff |= a.charCodeAt(i) ^ b.charCodeAt(i);
  return diff === 0;
}

/**
 * Mint a stateless session cookie value: "<payloadB64url>.<HMAC-SHA256(payload)>".
 * The app's login handler (or better-auth adapter) uses this to issue the cookie
 * the guard later verifies. Pass an `exp` (unix seconds) in payloadObj to expire.
 * @param {unknown} payloadObj
 * @param {string} secret
 * @returns {Promise<string>}
 */
export async function signSessionCookie(payloadObj, secret) {
  const payload = bytesToB64url(new TextEncoder().encode(JSON.stringify(payloadObj)));
  const sig = await hmacSign(payload, secret);
  return `${payload}.${sig}`;
}

/**
 * Verify a stateless session cookie of the form "<payloadB64url>.<sigB64url>"
 * where sig = HMAC-SHA256(payloadB64url, secret). The decoded payload must be
 * JSON with a numeric `exp` (unix seconds), and expiry is enforced.
 *
 * `secret` is typed unknown because it comes straight from an env binding: a
 * secretEnv that names a non-string binding (a KV namespace, say) must fail
 * closed, not be stringified into the HMAC key "[object Object]".
 *
 * @param {string} value
 * @param {unknown} secret
 * @param {number} [nowMs]
 * @returns {Promise<boolean>}
 */
export async function verifySessionCookie(value, secret, nowMs = Date.now()) {
  if (!value || typeof secret !== "string" || secret === "") return false;
  const dot = value.lastIndexOf(".");
  if (dot <= 0) return false;
  const payload = value.slice(0, dot);
  const sig = value.slice(dot + 1);
  const expected = await hmacSign(payload, secret);
  if (!timingSafeEqual(sig, expected)) return false;
  // Require a numeric `exp`. A validly-signed cookie with no expiry would be
  // valid forever with no revocation path (stateless — no DB check), so an
  // opaque or exp-less payload is rejected. The scaffold's session issuer must
  // always set `exp`.
  /** @type {unknown} */
  let data;
  try {
    data = JSON.parse(new TextDecoder().decode(b64urlDecodeToBytes(payload)));
  } catch {
    return false;
  }
  if (!data || typeof data !== "object" || !("exp" in data)) return false;
  const { exp } = data;
  if (typeof exp !== "number" || !Number.isFinite(exp)) return false;
  return exp * 1000 >= nowMs;
}

// --- rate limit ----------------------------------------------------------------

const KV_PUT_COOLDOWN_MS = 1100;
const MAX_LOCAL_BUCKETS = 4096;

/**
 * Per-isolate counters. Module state in workerd outlives a request, is shared
 * by every client this isolate serves, and vanishes on eviction, so it is only
 * a best-effort cache in front of KV: it holds no secrets, never decides alone
 * across isolates, and is capped at MAX_LOCAL_BUCKETS entries.
 * @type {Map<string, { count: number, lastPutMs: number, windowId: number }>}
 */
const isolateRateLimitState = new Map();

export function resetRateLimitState() {
  isolateRateLimitState.clear();
}

/** @returns {number} live local buckets (for tests: proves the cap holds). */
export function rateLimitStateSize() {
  return isolateRateLimitState.size;
}

/** @param {number} currentWindowId */
function pruneLocalBuckets(currentWindowId) {
  if (isolateRateLimitState.size <= MAX_LOCAL_BUCKETS) return;
  for (const [k, entry] of isolateRateLimitState) {
    if (entry.windowId < currentWindowId) {
      isolateRateLimitState.delete(k);
    }
  }
  while (isolateRateLimitState.size > MAX_LOCAL_BUCKETS) {
    const oldestKey = isolateRateLimitState.keys().next().value;
    if (oldestKey === undefined) break;
    isolateRateLimitState.delete(oldestKey);
  }
}

/**
 * @param {unknown} err
 * @returns {unknown}
 */
function errText(err) {
  return err instanceof Error ? err.message : err;
}

/**
 * Fixed-window per-client rate limit. Counter key is bucketed per 60s so it
 * self-expires; we set a 120s TTL as a safety margin. Coalesces kv.put writes
 * to at most once per 1.1s per key per isolate (staying under Cloudflare KV's
 * 1 write/sec/key limit) and degrades gracefully if KV returns 429. Returns
 * whether the request is over the limit.
 *
 * @param {RateLimitKV} kv
 * @param {string} subject  client identity (see rateLimitSubject).
 * @param {number} limit    requests allowed per window.
 * @param {number} nowMs
 * @param {WaitUntilCtx | null | undefined} [ctx]
 * @returns {Promise<{ limited: boolean, count: number }>}
 */
export async function checkRateLimit(kv, subject, limit, nowMs, ctx = null) {
  const windowId = Math.floor(nowMs / 60000);
  const key = `rl:${subject}:${String(windowId)}`;
  const local = isolateRateLimitState.get(key);

  let kvCount = 0;
  try {
    kvCount = parseInt((await kv.get(key)) ?? "0", 10) || 0;
  } catch (err) {
    console.warn(`rate_limit kv.get failed for ${key}:`, errText(err));
  }

  const current = Math.max(kvCount, local ? local.count : 0);
  if (current >= limit) return { limited: true, count: current };

  const nextCount = current + 1;
  const shouldPut = !local || nowMs - local.lastPutMs >= KV_PUT_COOLDOWN_MS;
  isolateRateLimitState.set(key, {
    count: nextCount,
    lastPutMs: shouldPut ? nowMs : local.lastPutMs,
    windowId,
  });
  pruneLocalBuckets(windowId);

  if (shouldPut) {
    const putPromise = Promise.resolve()
      .then(() => kv.put(key, String(nextCount), { expirationTtl: 120 }))
      .catch((/** @type {unknown} */ err) => {
        console.warn(`rate_limit kv.put failed for ${key}:`, errText(err));
      });
    if (ctx && typeof ctx.waitUntil === "function") {
      ctx.waitUntil(putPromise);
    } else {
      await putPromise;
    }
  }

  return { limited: false, count: nextCount };
}

/**
 * @param {unknown} v
 * @returns {v is RateLimitKV}
 */
function isRateLimitKV(v) {
  if (typeof v !== "object" || v === null) return false;
  return "get" in v && typeof v.get === "function" && "put" in v && typeof v.put === "function";
}

/**
 * @param {unknown} v
 * @returns {v is { limit: (opts: { key: string }) => Promise<unknown> }}
 */
function isNativeLimiter(v) {
  return typeof v === "object" && v !== null && "limit" in v && typeof v.limit === "function";
}

/**
 * @param {unknown} outcome
 * @returns {boolean}
 */
function limiterAllowed(outcome) {
  return typeof outcome === "object" && outcome !== null && "success" in outcome && outcome.success === true;
}

/**
 * process.env is a fallback secret source: dispatcher.mjs mirrors string
 * bindings into it, and nodejs_compat may populate it. Absent without compat.
 * @param {string} name
 * @returns {string | undefined}
 */
function processEnv(name) {
  const g = /** @type {{ process?: { env?: Record<string, string | undefined> } }} */ (
    /** @type {unknown} */ (globalThis)
  );
  return g.process?.env?.[name];
}

function tooManyRequests() {
  return new Response("Too Many Requests", { status: 429, headers: { "retry-after": "60" } });
}

/**
 * Apply the protection policy to a request.
 * @param {Request} request
 * @param {Record<string, unknown> | null | undefined} env
 * @param {WaitUntilCtx | null | undefined} ctx
 * @param {ProtectionConfig | null | undefined} cfg
 * @param {number} [nowMs]
 * @returns {Promise<Response | null>} Response to short-circuit, or null to continue.
 */
export async function runGuard(request, env, ctx, cfg, nowMs = Date.now()) {
  if (!cfg) return null;
  const url = new URL(request.url);
  const path = url.pathname;
  const routes = requestRoutes(url);

  // Public paths bypass everything (also covers /_next/*, login, etc.), but
  // only when every route the request could reach is public.
  if (allRoutesMatch(routes, cfg.publicPaths)) return null;

  const ip = clientIP(request, cfg);

  // 1. IP gate.
  if (ipDenied(ip, cfg)) return new Response("Forbidden", { status: 403 });

  // 2. Rate limit (native Cloudflare ratelimit binding or KV-backed fixed window).
  const rl = cfg.rateLimit;
  if (rl && anyRouteMatches(routes, rl.paths)) {
    const subject = rateLimitSubject(ip);
    if (rl.binding) {
      const limiter = env?.[rl.binding];
      if (!isNativeLimiter(limiter)) {
        console.error(`rate_limit binding "${rl.binding}" not bound`);
        return new Response("Service Unavailable", { status: 503 });
      }
      if (!limiterAllowed(await limiter.limit({ key: subject || "anonymous" }))) {
        return tooManyRequests();
      }
    } else {
      const kv = rl.kvBinding ? env?.[rl.kvBinding] : undefined;
      if (!isRateLimitKV(kv)) {
        // Misconfig: the binding is declared in protection config but not bound
        // (or bound to something that isn't KV). Fail CLOSED rather than
        // silently un-limit — a missing binding must not quietly disable a rate
        // limit meant to throttle brute-force/login abuse.
        console.error(`rate_limit kvBinding "${rl.kvBinding ?? ""}" not bound to a KV namespace`);
        return new Response("Service Unavailable", { status: 503 });
      }
      if (!Number.isInteger(rl.requestsPerMinute) || rl.requestsPerMinute < 1) {
        console.error(`rate_limit requestsPerMinute must be a positive integer`);
        return new Response("Service Unavailable", { status: 503 });
      }
      // An unknown IP ("") keys one shared bucket. That is deliberate: with no
      // trustworthy client identity the only safe options are one shared limit
      // or no limit, and no limit is worse. On Cloudflare cf-connecting-ip is
      // always present, so this is the off-CF / misconfigured path.
      const { limited } = await checkRateLimit(kv, subject, rl.requestsPerMinute, nowMs, ctx);
      if (limited) return tooManyRequests();
    }
  }

  // 3. Auth.
  const auth = cfg.auth;
  if (auth && anyRouteMatches(routes, auth.protectedPaths)) {
    const secret = env?.[auth.secretEnv] ?? processEnv(auth.secretEnv);
    const cookie = readCookie(request.headers.get("cookie") ?? "", auth.cookieName);
    const ok = await verifySessionCookie(cookie, secret, nowMs);
    if (!ok) {
      const accept = request.headers.get("accept") ?? "";
      if (accept.includes("text/html")) {
        const to = new URL(auth.loginPath, url.origin);
        to.searchParams.set("next", path);
        return Response.redirect(to.toString(), 302);
      }
      return new Response("Unauthorized", { status: 401 });
    }
  }

  return null;
}
