// @ts-check
// Tests for the edge protection guard. Run with: node --test guard.test.mjs
// Uses Node's built-in test runner + Web Crypto (global in Node 18+), matching
// the Workers runtime the guard actually runs in.

import { beforeEach, mock, test } from "node:test";
import assert from "node:assert/strict";

import {
  pathMatches,
  matchesAny,
  ipDenied,
  ipMatches,
  parseIP,
  formatIP,
  rateLimitSubject,
  requestRoutes,
  readCookie,
  cookieOccurrences,
  expireCookieEverywhere,
  clientIP,
  timingSafeEqual,
  signSessionCookie,
  verifySessionCookie,
  checkRateLimit,
  resetRateLimitState,
  rateLimitStateSize,
  runGuard,
  withBasePath,
} from "./guard.mjs";
import { parseCookieHeader } from "./context.mjs";

// @cloudflare/workers-types declares `process` as any, so read the real
// Node process.env through a typed view.
const procEnv = /** @type {{ process: { env: Record<string, string | undefined> } }} */ (
  /** @type {unknown} */ (globalThis)
).process.env;

/** @typedef {import("./guard.mjs").ProtectionConfig} ProtectionConfig */
/** @typedef {import("./guard.mjs").RateLimitKV} RateLimitKV */

beforeEach(() => {
  resetRateLimitState();
});

// --- pathMatches -------------------------------------------------------------

void test("pathMatches: exact", () => {
  assert.ok(pathMatches("/login", "/login"));
  assert.ok(!pathMatches("/login", "/signin"));
});

void test("pathMatches: trailing /* matches prefix and children", () => {
  assert.ok(pathMatches("/app", "/app/*"));
  assert.ok(pathMatches("/app/settings", "/app/*"));
  assert.ok(pathMatches("/app/a/b", "/app/*"));
  assert.ok(!pathMatches("/application", "/app/*"));
});

void test("pathMatches: bare wildcard and middle wildcard", () => {
  assert.ok(pathMatches("/anything/here", "/*"));
  assert.ok(pathMatches("/api/webhooks/stripe", "/api/*/stripe"));
  assert.ok(!pathMatches("/api/webhooks/paypal", "/api/*/stripe"));
  assert.ok(pathMatches("/a/b/c/d", "/a/*/c/*"));
  assert.ok(pathMatches("/abc", "/a*b*c"));
  assert.ok(!pathMatches("/acb", "/a*b*c"));
  assert.ok(pathMatches("/x", "/x**"));
});

void test("pathMatches: regex metacharacters are literal", () => {
  assert.ok(pathMatches("/favicon.ico", "/favicon.ico"));
  assert.ok(!pathMatches("/faviconxico", "/favicon.ico"));
  assert.ok(pathMatches("/a(b)+c$", "/a(b)+c$"));
  assert.ok(!pathMatches("/abbc", "/a(b)+c"));
  assert.ok(!pathMatches("/x", "/[x]"));
});

void test("pathMatches: many-wildcard pattern on a long hostile path finishes", { timeout: 30_000 }, () => {
  // A backtracking regex built from this pattern is O(n^5) on this path; the
  // linear matcher answers at once. The timeout only guards against a hang.
  const hostile = "/" + "a/".repeat(20_000);
  assert.equal(pathMatches(hostile, "/*/*/*/*/*/zzz"), false);
});

void test("matchesAny", () => {
  assert.ok(matchesAny("/_next/static/x.js", ["/_next/*", "/login"]));
  assert.ok(!matchesAny("/app", ["/_next/*", "/login"]));
  assert.ok(!matchesAny("/app", undefined));
  assert.ok(!matchesAny("/app", []));
});

// --- requestRoutes -------------------------------------------------------------

void test("requestRoutes: raw, decoded, Next data and image targets", () => {
  /** @param {string} u */
  const flat = (u) => requestRoutes(new URL(u)).routes.flat();
  assert.ok(flat("https://x/%61dmin").includes("/admin"));
  assert.ok(flat("https://x/admin/").includes("/admin"));
  assert.ok(flat("https://x//admin//x").includes("/admin/x"));
  assert.ok(flat("https://x/a%2F..%2Fadmin").includes("/admin"));
  assert.ok(flat("https://x/_next/data/BUILD/admin/users.json").includes("/admin/users"));
  assert.ok(flat("https://x/_next/data/BUILD/index.json").includes("/"));
  assert.ok(flat("https://x/_next/image?url=%2Fadmin%2Fa.png&w=64").includes("/admin/a.png"));
  // Remote and protocol-relative image targets are not local routes.
  assert.ok(!flat("https://x/_next/image?url=https://cdn/admin/a.png").includes("/admin/a.png"));
  assert.ok(!flat("https://x/_next/image?url=//cdn/admin/a.png").includes("/admin/a.png"));
  assert.equal(requestRoutes(new URL("https://x/%E0")).malformed, true);
  assert.equal(requestRoutes(new URL("https://x/ok")).malformed, false);
  // An image target with a bad escape inside the url parameter is malformed too.
  assert.equal(requestRoutes(new URL("https://x/_next/image?url=%2Fadmin%2F%25E0.png&w=64")).malformed, true);
});

// --- IP parsing ----------------------------------------------------------------

void test("parseIP + formatIP canonicalise every spelling of an address", () => {
  /** @param {string} s */
  const canon = (s) => {
    const ip = parseIP(s);
    return ip ? formatIP(ip) : null;
  };
  assert.equal(canon("1.2.3.4"), "1.2.3.4");
  assert.equal(canon("::ffff:1.2.3.4"), "1.2.3.4");
  assert.equal(canon("::FFFF:102:304"), "1.2.3.4");
  assert.equal(canon("2001:0DB8:0000:0000:0000:0000:0000:0001"), "2001:db8::1");
  assert.equal(canon("2001:db8:0:0:1:0:0:1"), "2001:db8::1:0:0:1"); // first longest run
  assert.equal(canon("1:0:0:2:0:0:0:3"), "1:0:0:2::3"); // longest run wins
  assert.equal(canon("2001:db8:0:1:1:1:1:1"), "2001:db8:0:1:1:1:1:1"); // lone zero stays
  assert.equal(canon("::"), "::");
  assert.equal(canon("::1"), "::1");
  assert.equal(canon("1::"), "1::");
  assert.equal(canon("fe80::1%eth0"), "fe80::1"); // zone ID names an interface, not a host
  assert.equal(canon("::1.2.3.4"), "::102:304");
});

void test("parseIP rejects malformed addresses", () => {
  for (const bad of [
    "",
    "1.2.3",
    "1.2.3.4.5",
    "256.1.1.1",
    "1.2.3.-1",
    "1.2.3.4 ",
    "1.2.3.4:8080",
    "1::2::3",
    ":::",
    ":1:2:3:4:5:6:7",
    "1:2:3:4:5:6:7:8:9",
    "1:2:3:4:5:6:7",
    "1:2:3:4:5:6:7:8::",
    "12345::",
    "g::1",
    "1.2.3.4::",
    "1.2.3.4::1",
    "::1.2.3.4:1",
    "%eth0",
    "not-an-ip",
  ]) {
    assert.equal(parseIP(bad), null, bad);
  }
});

// --- ipDenied ----------------------------------------------------------------

void test("ipDenied: denylist blocks", () => {
  assert.ok(ipDenied("1.2.3.4", { deny: ["1.2.3.4"] }));
  assert.ok(!ipDenied("1.2.3.5", { deny: ["1.2.3.4"] }));
});

void test("ipDenied: non-empty allowlist is exclusive", () => {
  assert.ok(!ipDenied("9.9.9.9", { allow: ["9.9.9.9"] }));
  assert.ok(ipDenied("8.8.8.8", { allow: ["9.9.9.9"] }));
});

void test("ipDenied: deny wins over allow", () => {
  assert.ok(ipDenied("9.9.9.9", { allow: ["9.9.9.9"], deny: ["9.9.9.9"] }));
});

void test("ipDenied: empty config allows all", () => {
  assert.ok(!ipDenied("1.1.1.1", {}));
});

void test("ipDenied: CIDR entries match, not just exact IPs", () => {
  // Operators write allow: ["10.0.0.0/8"] and expect it to work; before CIDR
  // support this silently matched nothing, so the allowlist denied everyone.
  assert.ok(!ipDenied("10.4.5.6", { allow: ["10.0.0.0/8"] }));
  assert.ok(ipDenied("11.4.5.6", { allow: ["10.0.0.0/8"] }));
  assert.ok(ipDenied("192.168.1.7", { deny: ["192.168.0.0/16"] }));
  assert.ok(!ipDenied("192.169.1.7", { deny: ["192.168.0.0/16"] }));
});

void test("ipDenied: unknown IP cannot satisfy an allowlist", () => {
  // "" means no trustworthy header was available. It must fail closed against
  // a non-empty allowlist rather than sneak through as a non-match.
  assert.ok(ipDenied("", { allow: ["1.2.3.4"] }));
  assert.ok(!ipDenied("", {}));
});

void test("ipDenied: a malformed CIDR entry never opens an allowlist", () => {
  // "10.0.0.0/" used to parse its prefix as Number("") === 0, i.e. /0, which
  // allowlisted every IPv4 address on the internet.
  for (const rule of ["10.0.0.0/", "10.0.0.0/ 8", "10.0.0.0/0x8", "10.0.0.0/1e1", "10.0.0.0/8.0", "10.0.0.0/-1"]) {
    assert.ok(ipDenied("203.0.113.9", { allow: [rule] }), rule);
    assert.ok(!ipMatches("10.1.2.3", rule), rule);
  }
});

void test("ipMatches: boundaries and malformed rules", () => {
  assert.ok(ipMatches("1.2.3.4", "1.2.3.4"));
  assert.ok(ipMatches("1.2.3.4", "1.2.3.4/32"));
  assert.ok(ipMatches("1.2.3.4", " 1.2.3.4 "));
  assert.ok(ipMatches("255.255.255.255", "0.0.0.0/0"));
  assert.ok(ipMatches("10.255.255.255", "10.0.0.0/8"));
  assert.ok(!ipMatches("11.0.0.0", "10.0.0.0/8"));
  assert.ok(!ipMatches("10.0.0.1", "10.0.0.0/33")); // out-of-range prefix
  assert.ok(!ipMatches("10.0.0.1", "10.0.0.0/abc"));
  assert.ok(!ipMatches("10.0.0.1", "not-an-ip/8"));
  assert.ok(!ipMatches("999.0.0.1", "999.0.0.0/8")); // octet > 255
  assert.ok(!ipMatches("", "10.0.0.0/8"));
  assert.ok(!ipMatches("not-an-ip", "not-an-ip")); // junk never matches, not even itself
  // IPv6 exact + CIDR support via 128-bit BigInt prefix masking.
  assert.ok(ipMatches("2001:db8::1", "2001:db8::1"));
  assert.ok(ipMatches("2001:0db8::1", "2001:db8::1"));
  assert.ok(ipMatches("2001:db8::2", "2001:db8::/32"));
  assert.ok(!ipMatches("2001:db9::2", "2001:db8::/32"));
  assert.ok(ipMatches("::1", "::/0"));
  assert.ok(ipMatches("2001:db8::1", "2001:db8::1/128"));
  assert.ok(!ipMatches("2001:db8::1", "2001:db8::/129"));
});

void test("ipMatches: IPv4-mapped IPv6 is the IPv4 address on both sides", () => {
  // A dual-stack proxy reports IPv4 clients as ::ffff:a.b.c.d. Before, that
  // spelling slipped past every IPv4 deny rule.
  assert.ok(ipMatches("::ffff:10.1.2.3", "10.0.0.0/8"));
  assert.ok(ipMatches("::ffff:6.6.6.6", "6.6.6.6"));
  assert.ok(ipMatches("10.1.2.3", "::ffff:10.0.0.0/104"));
  assert.ok(ipMatches("10.1.2.3", "::ffff:10.1.2.3"));
  assert.ok(ipDenied("::ffff:192.168.1.7", { deny: ["192.168.0.0/16"] }));
});

void test("ipMatches: IPv4 and IPv6 are separate families", () => {
  assert.ok(!ipMatches("1.2.3.4", "::/0"));
  assert.ok(!ipMatches("2001:db8::1", "0.0.0.0/0"));
  assert.ok(!ipMatches("::102:304", "1.2.3.4")); // IPv4-compatible is not IPv4-mapped
});

void test("ipMatches: zone IDs do not dodge a rule", () => {
  assert.ok(ipMatches("fe80::1%eth0", "fe80::1"));
  assert.ok(ipMatches("fe80::1%25x", "fe80::/10"));
});

// --- clientIP ------------------------------------------------------------------

/**
 * @param {Record<string, string>} headers
 * @returns {Request}
 */
function hdrs(headers) {
  return new Request("https://x/", { headers });
}

void test("clientIP prefers cf-connecting-ip regardless of trust config", () => {
  const req = hdrs({ "cf-connecting-ip": "1.1.1.1", "x-forwarded-for": "2.2.2.2" });
  assert.equal(clientIP(req, {}), "1.1.1.1");
  assert.equal(clientIP(req, { trustForwardedFor: true }), "1.1.1.1");
});

void test("clientIP ignores spoofable headers by default", () => {
  // Off-Cloudflare, x-forwarded-for is set by the client. Believing it lets an
  // attacker forge an allowlisted IP or rotate out of a rate-limit bucket.
  const req = hdrs({ "x-forwarded-for": "2.2.2.2", "x-real-ip": "3.3.3.3" });
  assert.equal(clientIP(req, {}), "");
  assert.equal(clientIP(req, undefined), "");
  assert.equal(clientIP(req, { trustForwardedFor: false }), "");
});

void test("clientIP under opt-in believes only the right-most x-forwarded-for entry", () => {
  // The trusted proxy appends the address it saw; everything left of it came
  // from the client. "9.9.9.9" here is the client's forgery.
  const req = hdrs({ "x-forwarded-for": "9.9.9.9, 2.2.2.2, 3.3.3.3" });
  assert.equal(clientIP(req, { trustForwardedFor: true }), "3.3.3.3");
  assert.equal(clientIP(hdrs({ "x-forwarded-for": " 4.4.4.4 " }), { trustForwardedFor: true }), "4.4.4.4");
});

void test("clientIP falls back to x-real-ip under opt-in", () => {
  const req = hdrs({ "x-real-ip": " 4.4.4.4 " });
  assert.equal(clientIP(req, { trustForwardedFor: true }), "4.4.4.4");
  assert.equal(clientIP(req, {}), "");
});

void test("clientIP returns canonical form, or unknown for junk", () => {
  assert.equal(clientIP(hdrs({ "cf-connecting-ip": "2001:DB8:0:0::1" }), {}), "2001:db8::1");
  assert.equal(clientIP(hdrs({ "cf-connecting-ip": "::ffff:1.2.3.4" }), {}), "1.2.3.4");
  assert.equal(clientIP(hdrs({ "cf-connecting-ip": "fe80::1%eth0" }), {}), "fe80::1");
  assert.equal(clientIP(hdrs({ "cf-connecting-ip": "evil" }), {}), "");
  assert.equal(clientIP(hdrs({ "x-forwarded-for": "1.1.1.1, junk" }), { trustForwardedFor: true }), "");
  assert.equal(clientIP(hdrs({ "x-forwarded-for": "1.1.1.1," }), { trustForwardedFor: true }), "");
});

// --- rate-limit subject ----------------------------------------------------------

void test("rateLimitSubject: IPv4 per address, IPv6 per /64", () => {
  assert.equal(rateLimitSubject("1.2.3.4"), "1.2.3.4");
  assert.equal(rateLimitSubject("2001:db8:1:2:aaaa::1"), "2001:db8:1:2::/64");
  assert.equal(rateLimitSubject("2001:db8:1:2:ffff:ffff:ffff:ffff"), "2001:db8:1:2::/64");
  assert.notEqual(rateLimitSubject("2001:db8:1:3::1"), rateLimitSubject("2001:db8:1:2::1"));
  assert.equal(rateLimitSubject(""), "");
  assert.equal(rateLimitSubject("junk"), "");
});

// --- readCookie / timingSafeEqual ----------------------------------------------

void test("readCookie", () => {
  assert.equal(readCookie("a=1; session=abc.def; b=2", "session"), "abc.def");
  assert.equal(readCookie("a=1;session=x", "session"), "x");
  assert.equal(readCookie("", "session"), "");
  assert.equal(readCookie("other=1", "session"), "");
  assert.equal(readCookie("session", "session"), "true", "a bare name, as the app reads it");
});

void test("timingSafeEqual", () => {
  assert.ok(timingSafeEqual("abc", "abc"));
  assert.ok(!timingSafeEqual("abc", "abd"));
  assert.ok(!timingSafeEqual("abc", "abcd"));
  assert.ok(timingSafeEqual("", ""));
});

// --- session cookie sign/verify ---------------------------------------------

void test("sign then verify round-trips", async () => {
  // exp is mandatory — a validly-signed but exp-less cookie is rejected
  // (no expiry = no revocation path for a stateless session).
  const cookie = await signSessionCookie({ sub: "user-1", exp: 9999999999 }, "s3cret");
  assert.ok(await verifySessionCookie(cookie, "s3cret"));
});

void test("valid signature but no exp → rejected", async () => {
  const cookie = await signSessionCookie({ sub: "user-1" }, "s3cret");
  assert.ok(!(await verifySessionCookie(cookie, "s3cret")));
});

void test("valid signature but non-numeric or non-object payload → rejected", async () => {
  for (const payload of [{ exp: "9999999999" }, { exp: null }, null, 42, "str", [9999999999]]) {
    const cookie = await signSessionCookie(payload, "s3cret");
    assert.ok(!(await verifySessionCookie(cookie, "s3cret")), JSON.stringify(payload));
  }
});

void test("verify fails with wrong secret", async () => {
  const cookie = await signSessionCookie({ sub: "user-1", exp: 9999999999 }, "s3cret");
  assert.ok(!(await verifySessionCookie(cookie, "other")));
});

void test("verify fails on tampered payload", async () => {
  const cookie = await signSessionCookie({ sub: "user-1", exp: 9999999999 }, "s3cret");
  const sig = cookie.split(".")[1] ?? "";
  const b64url = btoa('{"sub":"admin","exp":9999999999}').replace(/\+/g, "-").replace(/\//g, "_").replace(/=+$/, "");
  const forged = `${b64url}.${sig}`;
  assert.ok(!(await verifySessionCookie(forged, "s3cret")));
});

void test("verify enforces exp", async () => {
  const past = await signSessionCookie({ sub: "u", exp: 1000 }, "s3cret");
  assert.ok(!(await verifySessionCookie(past, "s3cret", 2000 * 1000)));
  assert.ok(await verifySessionCookie(past, "s3cret", 1000 * 1000)); // inclusive at the second
  const future = await signSessionCookie({ sub: "u", exp: 9999999999 }, "s3cret");
  assert.ok(await verifySessionCookie(future, "s3cret"));
});

void test("verify rejects malformed / empty", async () => {
  assert.ok(!(await verifySessionCookie("", "s")));
  assert.ok(!(await verifySessionCookie("nodot", "s")));
  assert.ok(!(await verifySessionCookie(".sigonly", "s")));
  assert.ok(!(await verifySessionCookie("a.b", "")));
  assert.ok(!(await verifySessionCookie("a.b", undefined)));
});

/**
 * Sign an arbitrary payload string the way signSessionCookie signs its JSON.
 * @param {string} payload
 * @param {string} secret
 */
async function signRaw(payload, secret) {
  const enc = new TextEncoder();
  const key = await crypto.subtle.importKey("raw", enc.encode(secret), { name: "HMAC", hash: "SHA-256" }, false, ["sign"]);
  const sig = new Uint8Array(await crypto.subtle.sign("HMAC", key, enc.encode(payload)));
  const b64 = btoa(String.fromCharCode(...sig)).replace(/\+/g, "-").replace(/\//g, "_").replace(/=+$/, "");
  return `${payload}.${b64}`;
}

void test("verify rejects a correctly signed payload that is not base64url JSON", async () => {
  for (const payload of [btoa("not json").replace(/=+$/, ""), "!!!"]) {
    assert.ok(!(await verifySessionCookie(await signRaw(payload, "s3cret"), "s3cret")), payload);
  }
});

void test("verify fails closed when the secret is not a string", async () => {
  // A secretEnv that names a KV/R2 binding used to be stringified into the
  // HMAC key "[object Object]", which anyone can sign with.
  const binding = { get: () => undefined, put: () => undefined };
  const forged = await signSessionCookie({ sub: "admin", exp: 9999999999 }, "[object Object]");
  assert.ok(!(await verifySessionCookie(forged, binding)));
  assert.ok(!(await verifySessionCookie(forged, 123)));
});

// --- rate limit --------------------------------------------------------------

/** @returns {RateLimitKV & { store: Map<string, string>, puts: number }} */
function fakeKV() {
  /** @type {Map<string, string>} */
  const store = new Map();
  const kv = {
    store,
    puts: 0,
    /** @param {string} k */
    get(k) {
      return Promise.resolve(store.get(k) ?? null);
    },
    /**
     * @param {string} k
     * @param {string} v
     */
    put(k, v) {
      kv.puts += 1;
      store.set(k, v);
      return Promise.resolve();
    },
  };
  return kv;
}

void test("checkRateLimit counts up then trips at the limit", async () => {
  const kv = fakeKV();
  const now = 60_000 * 100; // fixed window
  let res = await checkRateLimit(kv, "1.1.1.1", 2, now);
  assert.deepEqual([res.limited, res.count], [false, 1]);
  res = await checkRateLimit(kv, "1.1.1.1", 2, now);
  assert.deepEqual([res.limited, res.count], [false, 2]);
  res = await checkRateLimit(kv, "1.1.1.1", 2, now);
  assert.equal(res.limited, true);
});

void test("checkRateLimit isolates by subject and window", async () => {
  const kv = fakeKV();
  const now = 60_000 * 100;
  await checkRateLimit(kv, "1.1.1.1", 1, now);
  // different subject, same window — fresh counter
  let res = await checkRateLimit(kv, "2.2.2.2", 1, now);
  assert.equal(res.limited, false);
  // same subject, next window — fresh counter
  res = await checkRateLimit(kv, "1.1.1.1", 1, now + 60_000);
  assert.equal(res.limited, false);
});

void test("checkRateLimit coalesces rapid kv.put calls within 1.1s while still enforcing limit", async () => {
  const kv = fakeKV();
  const now = 60_000 * 150;
  const r1 = await checkRateLimit(kv, "1.1.1.1", 2, now);
  const r2 = await checkRateLimit(kv, "1.1.1.1", 2, now + 100);
  const r3 = await checkRateLimit(kv, "1.1.1.1", 2, now + 200);
  assert.deepEqual([r1.limited, r1.count], [false, 1]);
  assert.deepEqual([r2.limited, r2.count], [false, 2]);
  assert.equal(r3.limited, true);
  assert.equal(kv.puts, 1, "rapid bursts within 1.1s should only write to KV once");

  const r4 = await checkRateLimit(kv, "1.1.1.1", 5, now + 1200);
  assert.deepEqual([r4.limited, r4.count], [false, 3]);
  assert.equal(kv.puts, 2, "a write past the 1.1s cooldown persists the updated count");
});

void test("checkRateLimit degrades gracefully when kv.put throws 429 Too Many Requests", async () => {
  /** @type {RateLimitKV} */
  const kv = {
    get: () => Promise.resolve(null),
    put: () => Promise.reject(new Error("KV PUT failed: 429 Too Many Requests")),
  };
  const now = 60_000 * 160;
  const r1 = await checkRateLimit(kv, "1.1.1.1", 2, now);
  const r2 = await checkRateLimit(kv, "1.1.1.1", 2, now + 10);
  const r3 = await checkRateLimit(kv, "1.1.1.1", 2, now + 20);
  assert.deepEqual([r1.limited, r1.count], [false, 1]);
  assert.deepEqual([r2.limited, r2.count], [false, 2]);
  assert.equal(r3.limited, true);
});

void test("checkRateLimit degrades gracefully when kv.get throws", async () => {
  /** @type {RateLimitKV} */
  const kv = {
    get: () => Promise.reject(new Error("KV GET failed: transient error")),
    put: () => Promise.resolve(),
  };
  const now = 60_000 * 170;
  const r1 = await checkRateLimit(kv, "1.1.1.1", 1, now);
  const r2 = await checkRateLimit(kv, "1.1.1.1", 1, now + 50);
  assert.deepEqual([r1.limited, r1.count], [false, 1]);
  assert.equal(r2.limited, true);
});

void test("module state: interleaved clients keep separate counts", async () => {
  const kv = fakeKV();
  const now = 60_000 * 400;
  // A and B alternate in one isolate; neither borrows the other's budget.
  const order = ["A", "B", "A", "B", "A", "B"];
  /** @type {Record<string, boolean[]>} */
  const seen = { A: [], B: [] };
  for (const [i, who] of order.entries()) {
    const res = await checkRateLimit(kv, who === "A" ? "1.1.1.1" : "2.2.2.2", 2, now + i);
    seen[who]?.push(res.limited);
  }
  assert.deepEqual(seen, { A: [false, false, true], B: [false, false, true] });
});

void test("module state: a fresh isolate rebuilds counts from KV", async () => {
  const kv = fakeKV();
  const now = 60_000 * 500;
  // Spaced past the put cooldown so every count reaches KV.
  await checkRateLimit(kv, "1.1.1.1", 3, now);
  await checkRateLimit(kv, "1.1.1.1", 3, now + 1200);

  // Eviction: a new module instance starts with empty local state.
  const fresh = await import(new URL("./guard.mjs?isolate=2", import.meta.url).href).then(
    (/** @type {typeof import("./guard.mjs")} */ m) => m,
  );
  assert.equal(fresh.rateLimitStateSize(), 0);
  const r3 = await fresh.checkRateLimit(kv, "1.1.1.1", 3, now + 2400);
  assert.deepEqual([r3.limited, r3.count], [false, 3]);
  const r4 = await fresh.checkRateLimit(kv, "1.1.1.1", 3, now + 3600);
  assert.equal(r4.limited, true);
  // The old instance's state is untouched by the new one.
  assert.equal(rateLimitStateSize(), 1);
});

void test("module state: local buckets are capped", async () => {
  /** @type {RateLimitKV} */
  const kv = { get: () => Promise.resolve(null), put: () => Promise.resolve() };
  const old = 60_000 * 600;
  for (let i = 0; i < 100; i++) await checkRateLimit(kv, `old-${String(i)}`, 10, old);
  const now = old + 60_000;
  for (let i = 0; i < 5000; i++) await checkRateLimit(kv, `c-${String(i)}`, 10, now);
  assert.ok(rateLimitStateSize() <= 4096, `size ${String(rateLimitStateSize())}`);
  // Newest clients survive pruning; the oldest are dropped first.
  const last = await checkRateLimit(kv, "c-4999", 1, now);
  assert.equal(last.limited, true);
});

// --- runGuard orchestration --------------------------------------------------

/** @type {ProtectionConfig} */
const baseCfg = {
  version: 1,
  publicPaths: ["/_next/*", "/login"],
  rateLimit: { kvBinding: "RATE_LIMIT", requestsPerMinute: 1, paths: ["/*"] },
  auth: { secretEnv: "AUTH_SECRET", cookieName: "session", loginPath: "/login", protectedPaths: ["/app/*"] },
};

/**
 * @param {string} path
 * @param {Record<string, string>} [headers]
 * @returns {Request}
 */
function req(path, headers = {}) {
  return new Request("https://example.com" + path, { headers });
}

void test("runGuard supports native Cloudflare ratelimit binding", async () => {
  /** @type {ProtectionConfig} */
  const cfg = {
    version: 1,
    publicPaths: [],
    rateLimit: { binding: "API_LIMITER", requestsPerMinute: 60, paths: ["/api/*"] },
  };
  /** @type {string[]} */
  const keys = [];
  const env = {
    API_LIMITER: {
      /** @param {{ key: string }} opts */
      limit({ key }) {
        keys.push(key);
        return Promise.resolve({ success: keys.length <= 1 });
      },
    },
  };
  const h = { "cf-connecting-ip": "1.2.3.4" };
  assert.equal(await runGuard(req("/api/data", h), env, null, cfg), null);
  const r2 = await runGuard(req("/api/data", h), env, null, cfg);
  assert.equal(r2?.status, 429);
  assert.deepEqual(keys, ["1.2.3.4", "1.2.3.4"]);
});

void test("runGuard: native binding keys IPv6 clients by /64 and unknown clients together", async () => {
  /** @type {ProtectionConfig} */
  const cfg = { publicPaths: [], rateLimit: { binding: "L", requestsPerMinute: 1, paths: ["/*"] } };
  /** @type {string[]} */
  const keys = [];
  const env = {
    L: {
      /** @param {{ key: string }} opts */
      limit({ key }) {
        keys.push(key);
        return Promise.resolve({ success: true });
      },
    },
  };
  await runGuard(req("/", { "cf-connecting-ip": "2001:db8:1:2::1" }), env, null, cfg);
  await runGuard(req("/", { "cf-connecting-ip": "2001:db8:1:2::ffff" }), env, null, cfg);
  await runGuard(req("/"), env, null, cfg);
  assert.deepEqual(keys, ["2001:db8:1:2::/64", "2001:db8:1:2::/64", "anonymous"]);
});

void test("runGuard: native binding that is missing or not a limiter → 503; non-true success → 429", async () => {
  /** @type {ProtectionConfig} */
  const cfg = { publicPaths: [], rateLimit: { binding: "L", requestsPerMinute: 1, paths: ["/*"] } };
  assert.equal((await runGuard(req("/"), {}, null, cfg))?.status, 503);
  assert.equal((await runGuard(req("/"), { L: { limit: 1 } }, null, cfg))?.status, 503);
  const weird = { L: { limit: () => Promise.resolve({ success: "yes" }) } };
  assert.equal((await runGuard(req("/"), weird, null, cfg))?.status, 429);
});

void test("runGuard schedules kv.put via ctx.waitUntil and does not 500 on KV 429", async () => {
  /** @type {Promise<unknown>[]} */
  const scheduled = [];
  const ctx = {
    /** @param {Promise<unknown>} p */
    waitUntil(p) {
      scheduled.push(p);
    },
  };
  /** @type {RateLimitKV} */
  const kv = {
    get: () => Promise.resolve(null),
    put: () => Promise.reject(new Error("KV PUT failed: 429 Too Many Requests")),
  };
  const out = await runGuard(req("/", { "cf-connecting-ip": "1.1.1.1" }), { RATE_LIMIT: kv }, ctx, baseCfg, 60_000 * 180);
  assert.equal(out, null);
  assert.equal(scheduled.length, 1);
  await scheduled[0];
});

void test("runGuard: public path bypasses all", async () => {
  const out = await runGuard(req("/login"), {}, null, baseCfg);
  assert.equal(out, null);
});

void test("runGuard: denied IP → 403", async () => {
  const cfg = { ...baseCfg, deny: ["6.6.6.6"] };
  const out = await runGuard(req("/app/x", { "cf-connecting-ip": "6.6.6.6" }), {}, null, cfg);
  assert.equal(out?.status, 403);
});

void test("runGuard: XFF spoofing cannot satisfy an allowlist", async () => {
  /** @type {ProtectionConfig} */
  const off = { publicPaths: [], allow: ["9.9.9.9"] };
  const spoof = { "x-forwarded-for": "9.9.9.9" };
  assert.equal((await runGuard(req("/", spoof), {}, null, off))?.status, 403);
  /** @type {ProtectionConfig} */
  const on = { ...off, trustForwardedFor: true };
  // Behind a trusted proxy the client prepends the allowlisted IP; the proxy
  // appends the real one.
  const prepended = { "x-forwarded-for": "9.9.9.9, 6.6.6.6" };
  assert.equal((await runGuard(req("/", prepended), {}, null, on))?.status, 403);
  assert.equal(await runGuard(req("/", { "x-forwarded-for": "6.6.6.6, 9.9.9.9" }), {}, null, on), null);
});

void test("runGuard: IPv4-mapped spelling cannot dodge a deny rule", async () => {
  const cfg = { ...baseCfg, deny: ["6.6.6.0/24"] };
  const out = await runGuard(req("/", { "cf-connecting-ip": "::ffff:6.6.6.6" }), {}, null, cfg);
  assert.equal(out?.status, 403);
});

void test("runGuard: over rate limit → 429", async () => {
  const env = { RATE_LIMIT: fakeKV() };
  const now = 60_000 * 200;
  // "/" is not auth-protected, which isolates the rate-limit branch.
  const first = await runGuard(req("/", { "cf-connecting-ip": "1.1.1.1" }), env, null, baseCfg, now);
  assert.equal(first, null);
  const second = await runGuard(req("/", { "cf-connecting-ip": "1.1.1.1" }), env, null, baseCfg, now);
  assert.equal(second?.status, 429);
  assert.equal(second.headers.get("retry-after"), "60");
});

void test("runGuard: IPv6 clients rotating inside one /64 share a bucket", async () => {
  const env = { RATE_LIMIT: fakeKV() };
  const now = 60_000 * 210;
  const a = await runGuard(req("/", { "cf-connecting-ip": "2001:db8:5:6::1" }), env, null, baseCfg, now);
  assert.equal(a, null);
  const b = await runGuard(req("/", { "cf-connecting-ip": "2001:db8:5:6::2" }), env, null, baseCfg, now);
  assert.equal(b?.status, 429);
  const other = await runGuard(req("/", { "cf-connecting-ip": "2001:db8:5:7::1" }), env, null, baseCfg, now);
  assert.equal(other, null);
});

void test("runGuard: KV binding missing or not a KV namespace → 503", async () => {
  assert.equal((await runGuard(req("/"), {}, null, baseCfg))?.status, 503);
  assert.equal((await runGuard(req("/"), { RATE_LIMIT: "a string" }, null, baseCfg))?.status, 503);
  assert.equal((await runGuard(req("/"), { RATE_LIMIT: { get: () => null } }, null, baseCfg))?.status, 503);
});

void test("runGuard: a rate limit with neither binding nor kvBinding fails closed", async () => {
  /** @type {ProtectionConfig} */
  const cfg = { publicPaths: [], rateLimit: { requestsPerMinute: 1, paths: ["/*"] } };
  assert.equal((await runGuard(req("/"), { RATE_LIMIT: new Map() }, null, cfg))?.status, 503);
});

void test("runGuard: a non-positive requestsPerMinute fails closed", async () => {
  for (const rpm of [0, -1, 1.5, Number.NaN]) {
    /** @type {ProtectionConfig} */
    const cfg = { publicPaths: [], rateLimit: { kvBinding: "RATE_LIMIT", requestsPerMinute: rpm, paths: ["/*"] } };
    const out = await runGuard(req("/"), { RATE_LIMIT: fakeKV() }, null, cfg);
    assert.equal(out?.status, 503, String(rpm));
  }
});

void test("runGuard: protected path without cookie → 401 for API", async () => {
  const env = { RATE_LIMIT: fakeKV(), AUTH_SECRET: "s3cret" };
  const out = await runGuard(req("/app/data", { "cf-connecting-ip": "1.1.1.1", accept: "application/json" }), env, null, baseCfg, 60_000 * 300);
  assert.equal(out?.status, 401);
});

void test("runGuard: protected path without cookie → 302 redirect for HTML", async () => {
  const env = { RATE_LIMIT: fakeKV(), AUTH_SECRET: "s3cret" };
  const out = await runGuard(req("/app/data", { "cf-connecting-ip": "1.1.1.1", accept: "text/html" }), env, null, baseCfg, 60_000 * 301);
  assert.equal(out?.status, 302);
  assert.equal(out.headers.get("location"), "https://example.com/login?next=%2Fapp%2Fdata");
});

void test("runGuard: protected path with valid cookie → passes", async () => {
  const env = { RATE_LIMIT: fakeKV(), AUTH_SECRET: "s3cret" };
  const cookie = await signSessionCookie({ sub: "u1", exp: 9999999999 }, "s3cret");
  const out = await runGuard(
    req("/app/data", { "cf-connecting-ip": "1.1.1.1", accept: "text/html", cookie: `session=${cookie}` }),
    env,
    null,
    baseCfg,
    60_000 * 302,
  );
  assert.equal(out, null);
});

void test("runGuard: secret falls back to process.env", async () => {
  /** @type {ProtectionConfig} */
  const cfg = { publicPaths: [], auth: { secretEnv: "GUARD_TEST_SECRET", cookieName: "s", loginPath: "/login", protectedPaths: ["/*"] } };
  const cookie = await signSessionCookie({ exp: 9999999999 }, "from-process");
  procEnv["GUARD_TEST_SECRET"] = "from-process";
  try {
    assert.equal(await runGuard(req("/x", { cookie: `s=${cookie}` }), {}, null, cfg), null);
  } finally {
    delete procEnv["GUARD_TEST_SECRET"];
  }
  assert.equal((await runGuard(req("/x", { cookie: `s=${cookie}` }), {}, null, cfg))?.status, 401);
});

void test("runGuard: a secretEnv bound to a non-string fails closed", async () => {
  /** @type {ProtectionConfig} */
  const cfg = { publicPaths: [], auth: { secretEnv: "KV", cookieName: "s", loginPath: "/login", protectedPaths: ["/*"] } };
  const kv = fakeKV();
  const forged = await signSessionCookie({ exp: 9999999999 }, "[object Object]");
  const out = await runGuard(req("/x", { cookie: `s=${forged}` }), { KV: kv }, null, cfg);
  assert.equal(out?.status, 401);
});

/** @type {ProtectionConfig} */
const authOnly = {
  publicPaths: ["/_next/*", "/favicon.ico", "/login"],
  auth: { secretEnv: "AUTH_SECRET", cookieName: "session", loginPath: "/login", protectedPaths: ["/admin", "/admin/*", "/private/*"] },
};

void test("runGuard: equivalent spellings of a protected path are still protected", async () => {
  const env = { AUTH_SECRET: "s3cret" };
  for (const path of ["/admin", "/admin/", "/%61dmin", "/%61dmin/users", "//admin", "/admin//users", "/x/%2E%2E/admin", "/a%2F..%2Fadmin"]) {
    const out = await runGuard(req(path), env, null, authOnly);
    assert.equal(out?.status, 401, path);
  }
});

void test("runGuard: /_next/data and /_next/image cannot reach protected pages through the public /_next/*", async () => {
  const env = { AUTH_SECRET: "s3cret" };
  for (const path of [
    "/_next/data/BUILD/admin.json",
    "/_next/data/BUILD/admin/users.json",
    "/_next/data/BUILD/%61dmin.json",
    "/_next/image?url=%2Fprivate%2Fpayslip.png&w=640&q=75",
    "/_next/image?url=/private/%2E%2E/private/x.png&w=64",
  ]) {
    const out = await runGuard(req(path), env, null, authOnly);
    assert.equal(out?.status, 401, path);
  }
  const cookie = await signSessionCookie({ exp: 9999999999 }, "s3cret");
  const authed = await runGuard(req("/_next/data/BUILD/admin.json", { cookie: `session=${cookie}` }), env, null, authOnly);
  assert.equal(authed, null);
});

void test("runGuard: public assets stay public", async () => {
  const deny = { ...authOnly, deny: ["0.0.0.0/0"] };
  for (const path of [
    "/_next/static/chunks/main.js",
    "/_next/static/css/a%20b.css",
    "/_next/image?url=https%3A%2F%2Fcdn.example%2Fa.png&w=64",
    "/_next/data/BUILD/blog.json",
    "/login",
    "/login/",
    "/favicon.ico",
  ]) {
    const out = await runGuard(req(path, { "cf-connecting-ip": "1.2.3.4" }), {}, null, path.includes("blog") ? authOnly : deny);
    assert.equal(out, null, path);
  }
});

void test("runGuard: malformed percent-encoding is never public", async () => {
  /** @type {ProtectionConfig} */
  const cfg = { publicPaths: ["/*"], deny: ["1.2.3.4"] };
  const out = await runGuard(req("/%E0%A4%A", { "cf-connecting-ip": "1.2.3.4" }), {}, null, cfg);
  assert.equal(out?.status, 400);
});

// The guard decodes the whole path; when that threw it judged only the raw
// spelling, so "/%61dmin/x/%zz" matched no "/admin/*" rule while a router
// decoding segment by segment reached team "admin". Malformed now fails
// closed (Next answers 400 too), with or without a cookie.
void test("runGuard: a malformed escape anywhere in the path fails closed, never past an auth rule", async () => {
  for (const path of ["/%61dmin/x/%zz", "/%61dmin/x%", "/_next/image?url=%2F%2561dmin%2Fx%25zz.png"]) {
    const out = await runGuard(req(path, { accept: "application/json" }), { AUTH_SECRET: "s" }, null, {
      publicPaths: ["/_next/*"],
      auth: { secretEnv: "AUTH_SECRET", cookieName: "session", loginPath: "/login", protectedPaths: ["/admin/*"] },
    });
    assert.equal(out?.status, 400, path);
  }
});

// Reviewer repro (round 8, K): the guard split on /;\s*/ and trimmed names,
// the app (Next's RequestCookies) splits on /; */ and keeps them as written,
// so "nd=FORGED; nd =VALID" and "nd=FORGED;\tnd=VALID" passed the guard on
// VALID while the app read FORGED. The guard now parses like the app and
// fails closed on any header naming the session cookie twice.
void test("readCookie parses like the app and refuses a session cookie named twice in any spelling (bug: guard VALID, app FORGED)", () => {
  for (const header of ["s=attacker; s=victim", "s=FORGED; s =VALID", "s=FORGED;\ts=VALID", "s=VALID; s=%zz", "s; s=VALID"]) {
    assert.equal(readCookie(header, "s"), "", header);
  }
  assert.equal(readCookie("a=1; s=only", "s"), "only");
  assert.equal(readCookie("a=1;  s=v%2Fx", "s"), "v/x", "the value decoded as the app decodes it");
  assert.equal(readCookie("a=1", "s"), "");
  // What the app reads for a header the guard accepts.
  assert.equal(readCookie("a=1; s=tok.sig", "s"), parseCookieHeader("a=1; s=tok.sig").get("s"));
});

// Reviewer repro (round 8 follow-up, 1): the duplicate count lowercased the
// names, so Spring's "SESSION" on a parent domain next to this app's
// "session" refused a valid session the app itself reads, and the refusal was
// a plain login redirect: the user logged in, came back, and was refused again.
void test("readCookie counts duplicates case-sensitively on trimmed names (bug: SESSION=x; session=VALID refused)", async () => {
  assert.equal(readCookie("SESSION=x; session=VALID", "session"), "VALID");
  assert.equal(readCookie("session=VALID; Session=o", "session"), "VALID");
  assert.equal(readCookie("s=FORGED; S=VALID", "s"), parseCookieHeader("s=FORGED; S=VALID").get("s"));
  assert.equal(cookieOccurrences("SESSION=x; session=a;\tsession =b; Session", "session"), 2);
  assert.equal(cookieOccurrences("", "session"), 0);

  const valid = await signSessionCookie({ exp: 9999999999 }, "k");
  /** @type {ProtectionConfig} */
  const cfg = { publicPaths: [], auth: { secretEnv: "AUTH_SECRET", cookieName: "session", loginPath: "/login", protectedPaths: ["/*"] } };
  assert.equal(await runGuard(req("/app", { cookie: `SESSION=spring; session=${valid}` }), { AUTH_SECRET: "k" }, null, cfg), null);
});

void test("runGuard: a refused duplicate session cookie is logged and expired everywhere, so login recovers (bug: silent login loop)", async () => {
  const valid = await signSessionCookie({ exp: 9999999999 }, "k");
  /** @type {ProtectionConfig} */
  const cfg = { publicPaths: [], auth: { secretEnv: "AUTH_SECRET", cookieName: "session", loginPath: "/login", protectedPaths: ["/*"] } };
  const warn = mock.method(console, "warn", () => undefined);
  const r = new Request("https://app.example.com/a/b", { headers: { cookie: `session=old; session=${valid}`, accept: "text/html" } });
  const html = await runGuard(r, { AUTH_SECRET: "k" }, null, cfg);
  const api = await runGuard(req("/x", { cookie: "session=1; session =2" }), { AUTH_SECRET: "k" }, null, cfg);
  const warned = warn.mock.calls.map((c) => c.arguments);
  warn.mock.restore();
  assert.equal(html?.status, 302);
  assert.equal(html.headers.get("location"), "https://app.example.com/login?next=%2Fa%2Fb");
  const set = html.headers.getSetCookie();
  for (const path of ["/", "/a", "/a/", "/a/b", "/a/b/"]) {
    for (const domain of ["", "; Domain=app.example.com", "; Domain=example.com"]) {
      const want = `session=; Path=${path}${domain}; Max-Age=0; Expires=Thu, 01 Jan 1970 00:00:00 GMT; Secure`;
      assert.ok(set.includes(want), want);
    }
  }
  assert.equal(set.length, 15);
  assert.equal(api?.status, 401);
  assert.ok(api.headers.getSetCookie().includes("session=; Path=/; Max-Age=0; Expires=Thu, 01 Jan 1970 00:00:00 GMT; Secure"));
  assert.equal(warned.length, 2);
  const line = String(warned[0]?.[0]);
  assert.match(line, /"session" sent 2 times/);
  assert.ok(!line.includes(valid) && !line.includes("old"), "never the values");

  // A plain miss expires nothing and logs nothing.
  const miss = await runGuard(req("/x", { accept: "text/html" }), { AUTH_SECRET: "k" }, null, cfg);
  assert.equal(miss?.status, 302);
  assert.deepEqual(miss.headers.getSetCookie(), []);
});

void test("expireCookieEverywhere: http, IP and single-label hosts", () => {
  assert.deepEqual(expireCookieEverywhere(new URL("http://localhost:3000/"), "s"), ["s=; Path=/; Max-Age=0; Expires=Thu, 01 Jan 1970 00:00:00 GMT"]);
  assert.deepEqual(expireCookieEverywhere(new URL("http://10.0.0.1/"), "s"), ["s=; Path=/; Max-Age=0; Expires=Thu, 01 Jan 1970 00:00:00 GMT"]);
  assert.equal(expireCookieEverywhere(new URL("http://[::1]/x"), "s").length, 3);
  assert.equal(expireCookieEverywhere(new URL("https://h/" + "x/".repeat(20)), "s").length, 17, "path depth capped");
});

void test("runGuard: null cfg is a no-op", async () => {
  assert.equal(await runGuard(req("/app/x"), {}, null, null), null);
});

// --- basePath, public-path spelling, login redirect ---------------------------

/** @type {ProtectionConfig} */
const adminOnly = {
  publicPaths: ["/_next/*", "/login"],
  auth: { secretEnv: "AUTH_SECRET", cookieName: "session", loginPath: "/login", protectedPaths: ["/admin/*"] },
};

void test("runGuard: basePath, a protected app path is guarded behind its basePath", async () => {
  /** @type {ProtectionConfig} */
  const cfg = { ...adminOnly, basePath: "/docs" };
  for (const path of ["/docs/admin", "/docs/admin/", "/docs/%61dmin/x", "/docs//admin"]) {
    const out = await runGuard(req(path, { accept: "application/json" }), { AUTH_SECRET: "s" }, null, cfg);
    assert.equal(out?.status, 401, path);
  }
});

void test("runGuard: basePath, rules written with the basePath prefix still apply", async () => {
  /** @type {ProtectionConfig} */
  const cfg = {
    ...adminOnly,
    basePath: "/docs",
    auth: { secretEnv: "AUTH_SECRET", cookieName: "session", loginPath: "/login", protectedPaths: ["/docs/admin/*"] },
  };
  for (const path of ["/docs/admin", "/admin"]) {
    const out = await runGuard(req(path, { accept: "application/json" }), { AUTH_SECRET: "s" }, null, cfg);
    assert.equal(out?.status, 401, path);
  }
});

void test("runGuard: basePath, a path outside the basePath is judged as the app path it may reach", async () => {
  /** @type {ProtectionConfig} */
  const cfg = { ...adminOnly, basePath: "/docs" };
  const out = await runGuard(req("/admin", { accept: "application/json" }), { AUTH_SECRET: "s" }, null, cfg);
  assert.equal(out?.status, 401);
});

void test("runGuard: basePath, public paths are public under the basePath", async () => {
  /** @type {ProtectionConfig} */
  const cfg = { ...adminOnly, basePath: "/docs", deny: ["0.0.0.0/0"] };
  for (const path of ["/docs/_next/static/chunks/main.js", "/docs/login", "/docs/_next/image?url=https%3A%2F%2Fcdn.example%2Fa.png&w=64"]) {
    const out = await runGuard(req(path, { "cf-connecting-ip": "1.2.3.4" }), {}, null, cfg);
    assert.equal(out, null, path);
  }
  for (const path of ["/docs/page", "/docs/_next/image?url=%2Fdocs%2Fpage&w=64"]) {
    const out = await runGuard(req(path, { "cf-connecting-ip": "1.2.3.4" }), {}, null, cfg);
    assert.equal(out?.status, 403, path);
  }
});

void test("requestRoutes: basePath strips to the app path and adds prefixed forms", () => {
  const { routes } = requestRoutes(new URL("https://x/docs/_next/data/B/admin.json"), "/docs");
  const flat = routes.flat();
  assert.ok(flat.includes("/admin"));
  assert.ok(flat.includes("/docs/admin"));
  assert.deepEqual(requestRoutes(new URL("https://x/docs"), "/docs").routes[0], ["/", "/", "/docs"]);
});

void test("withBasePath adds basePath only when both are set", () => {
  /** @type {ProtectionConfig} */
  const cfg = { publicPaths: [] };
  assert.equal(withBasePath(cfg, undefined), cfg);
  assert.equal(withBasePath(cfg, ""), cfg);
  assert.equal(withBasePath(null, "/docs"), null);
  assert.deepEqual(withBasePath(cfg, "/docs"), { publicPaths: [], basePath: "/docs" });
});

void test("runGuard: basePath, the login redirect stays inside the basePath", async () => {
  /** @type {ProtectionConfig} */
  const cfg = { ...adminOnly, basePath: "/docs" };
  const out = await runGuard(req("/docs/admin?tab=keys", { accept: "text/html" }), { AUTH_SECRET: "s" }, null, cfg);
  assert.equal(out?.status, 302);
  // next is the app path: Next's redirect() and router.push add the basePath
  // again, so a basePath-prefixed next would land on /docs/docs/admin.
  assert.equal(out.headers.get("location"), "https://example.com/docs/login?next=%2Fadmin%3Ftab%3Dkeys");
  /** @type {ProtectionConfig} */
  const all = {
    basePath: "/docs",
    publicPaths: ["/_next/*", "/login"],
    auth: { secretEnv: "AUTH_SECRET", cookieName: "session", loginPath: "/login", protectedPaths: ["/*"] },
  };
  const root = await runGuard(req("/docs", { accept: "text/html" }), { AUTH_SECRET: "s" }, null, all);
  assert.equal(root?.headers.get("location"), "https://example.com/docs/login?next=%2F");
});

void test("runGuard: /_next/image can't reach a protected file through any same-origin spelling", async () => {
  /** @type {ProtectionConfig} */
  const cfg = {
    publicPaths: ["/_next/*", "/login"],
    auth: { secretEnv: "AUTH_SECRET", cookieName: "session", loginPath: "/login", protectedPaths: ["/private/*"] },
  };
  const env = { AUTH_SECRET: "s3cret" };
  for (const path of [
    "/_next/image?url=../private/report.png&w=640&q=75",
    "/_next/image?url=%5Cprivate%5Creport.png&w=640&q=75",
    "/_next/image?url=https://example.com/private/report.png&w=640&q=75",
    "/_next/image?url=https%3A%2F%2Fexample.com%2Fprivate%2F%2572eport.png&w=640&q=75",
  ]) {
    const out = await runGuard(req(path), env, null, cfg);
    assert.equal(out?.status, 401, path);
  }
  // No url, or one no URL parser accepts: nothing of the app is read.
  assert.equal(await runGuard(req("/_next/image?w=64&q=75"), env, null, cfg), null);
  assert.equal(await runGuard(req("/_next/image?url=http%3A%2F%2F%5B&w=64&q=75"), env, null, cfg), null);
  // Another host's /private is not this app's file.
  assert.equal(await runGuard(req("/_next/image?url=https://cdn.example/private/x.png&w=64&q=75"), env, null, cfg), null);
});

void test("runGuard: an un-normalised spelling never makes a route public", async () => {
  // "/_next/..%2Fadmin" matches "/_next/*" as raw text but decodes to /admin.
  for (const path of ["/_next/..%2Fadmin", "/_next/%2E%2E/admin", "/login/..%2Fadmin"]) {
    const out = await runGuard(req(path, { accept: "application/json" }), { AUTH_SECRET: "s" }, null, adminOnly);
    assert.equal(out?.status, 401, path);
  }
});

void test("runGuard: login redirect keeps the query and never yields a scheme-relative next", async () => {
  const env = { AUTH_SECRET: "s3cret" };
  const withQuery = await runGuard(req("/admin/users?page=2", { accept: "text/html" }), env, null, adminOnly);
  assert.equal(withQuery?.headers.get("location"), "https://example.com/login?next=%2Fadmin%2Fusers%3Fpage%3D2");

  /** @type {ProtectionConfig} */
  const all = {
    publicPaths: ["/login"],
    auth: { secretEnv: "AUTH_SECRET", cookieName: "session", loginPath: "/login", protectedPaths: ["/*"] },
  };
  /** @type {[string, string][]} */
  const cases = [
    ["//evil.com/admin", "/evil.com/admin"],
    ["///evil.com/admin", "/evil.com/admin"],
    ["/\\evil.com/admin", "/evil.com/admin"],
  ];
  for (const [path, next] of cases) {
    const out = await runGuard(req(path, { accept: "text/html" }), env, null, all);
    const loc = new URL(out?.headers.get("location") ?? "");
    assert.equal(loc.origin, "https://example.com", path);
    assert.equal(loc.searchParams.get("next"), next, path);
  }
});

// --- i18n locale prefix -------------------------------------------------------
//
// Next serves "/fr/admin" as page "/admin" (case-insensitively: "/FR/admin"
// too) and its props at /_next/data/<id>/fr/admin.json. Checked against a real
// Next 16.4.6 Pages app with i18n { locales: ["en","fr"], defaultLocale: "en" }:
// /admin, /fr/admin, /FR/admin, /En/admin and /en/admin/settings all render
// the admin page with 200.

/** @type {ProtectionConfig} */
const i18nAdmin = {
  publicPaths: ["/_next/*", "/login"],
  auth: { secretEnv: "AUTH_SECRET", cookieName: "session", loginPath: "/login", protectedPaths: ["/admin", "/admin/*"] },
};
const i18nManifest = { locales: ["en", "fr"], defaultLocale: "en" };

void test("runGuard: i18n, a locale-prefixed path is judged as the page it renders (bug: /fr/admin got past an /admin rule)", async () => {
  const cfg = withBasePath(i18nAdmin, "", i18nManifest);
  const env = { AUTH_SECRET: "s" };
  for (const path of [
    "/admin",
    "/fr/admin",
    "/en/admin",
    "/FR/admin",
    "/en/admin/settings",
    "/fr/admin/",
    "/%66r/admin",
    "/_next/data/BID/fr/admin.json",
    "/_next/data/BID/en/admin/settings.json",
    "/_next/data/BID/admin.json",
    "/_next/image?url=%2Ffr%2Fadmin%2Freport.png&w=64&q=75",
  ]) {
    const out = await runGuard(req(path, { accept: "application/json" }), env, null, cfg);
    assert.equal(out?.status, 401, path);
  }
  // A first segment that is not a locale is left alone.
  for (const path of ["/francais/admin", "/fr", "/fr/blog", "/_next/data/BID/fr.json"]) {
    assert.equal(await runGuard(req(path, { accept: "application/json" }), env, null, cfg), null, path);
  }
});

void test("runGuard: i18n under a basePath strips the basePath, then the locale", async () => {
  const cfg = withBasePath(i18nAdmin, "/docs", i18nManifest);
  for (const path of ["/docs/fr/admin", "/docs/_next/data/BID/fr/admin.json", "/docs/en/admin/settings"]) {
    const out = await runGuard(req(path, { accept: "application/json" }), { AUTH_SECRET: "s" }, null, cfg);
    assert.equal(out?.status, 401, path);
  }
  const html = await runGuard(req("/docs/fr/admin?x=1", { accept: "text/html" }), { AUTH_SECRET: "s" }, null, cfg);
  assert.equal(html?.headers.get("location"), "https://example.com/docs/login?next=%2Ffr%2Fadmin%3Fx%3D1");
});

void test("runGuard: i18n, domain locales are stripped too", async () => {
  const cfg = withBasePath(i18nAdmin, "", {
    locales: ["en"],
    defaultLocale: "en",
    domains: [{ domain: "example.nl", defaultLocale: "nl-NL", locales: ["nl-BE"] }],
  });
  for (const path of ["/nl-nl/admin", "/nl-BE/admin/x"]) {
    const out = await runGuard(req(path, { accept: "application/json" }), { AUTH_SECRET: "s" }, null, cfg);
    assert.equal(out?.status, 401, path);
  }
});

void test("runGuard: i18n, a locale path's rule never makes the page path public", async () => {
  /** @type {ProtectionConfig} */
  const cfg = { ...withBasePath(i18nAdmin, "", i18nManifest), publicPaths: ["/fr/*"] };
  const out = await runGuard(req("/fr/admin", { accept: "application/json" }), { AUTH_SECRET: "s" }, null, cfg);
  assert.equal(out?.status, 401);
});

void test("runGuard: i18n, rate-limit paths apply to the locale-prefixed page (bug: /fr/login was never limited)", async () => {
  /** @type {ProtectionConfig} */
  const cfg = withBasePath(
    { publicPaths: [], rateLimit: { kvBinding: "RATE_LIMIT", requestsPerMinute: 1, paths: ["/login"] } },
    "",
    i18nManifest,
  );
  const env = { RATE_LIMIT: fakeKV() };
  const h = { "cf-connecting-ip": "9.9.9.9" };
  assert.equal(await runGuard(req("/fr/login", h), env, null, cfg, 0), null);
  const second = await runGuard(req("/en/login", h), env, null, cfg, 0);
  assert.equal(second?.status, 429);
});

void test("requestRoutes: a locale path adds the page path as its own route", () => {
  const { routes } = requestRoutes(new URL("https://x/fr/admin"), "", ["fr"]);
  assert.deepEqual(routes, [
    ["/fr/admin", "/fr/admin", "/fr/admin/"],
    ["/admin", "/admin", "/admin/"],
  ]);
  assert.deepEqual(requestRoutes(new URL("https://x/fr/admin"), "").routes.length, 1);
});

void test("withBasePath adds i18n locales, lower-cased, with domain locales", () => {
  /** @type {ProtectionConfig} */
  const cfg = { publicPaths: [] };
  assert.equal(withBasePath(cfg, "", null), cfg);
  assert.equal(withBasePath(cfg, "", { locales: [] }), cfg);
  assert.deepEqual(withBasePath(cfg, "", { locales: ["en-US", "fr"], defaultLocale: "en-US", domains: [{ locales: ["nl"], defaultLocale: "de" }] }), {
    publicPaths: [],
    locales: ["en-us", "fr", "nl", "de"],
  });
  assert.deepEqual(withBasePath(cfg, "/docs", { locales: ["fr"] }), { publicPaths: [], basePath: "/docs", locales: ["fr"] });
});

void test("withBasePath takes locales from the default locale and from domains without a locales list", () => {
  /** @type {ProtectionConfig} */
  const cfg = { publicPaths: [] };
  const out = withBasePath(cfg, "", {
    defaultLocale: "EN",
    domains: [{ domain: "example.fr", defaultLocale: "fr" }, { domain: "example.de", defaultLocale: "de", locales: ["de-AT", ""] }],
  });
  assert.deepEqual(out, { publicPaths: [], locales: ["en", "fr", "de-at", "de"] });
  assert.equal(withBasePath(cfg, "", { defaultLocale: "" }), cfg);
});

// --- login page and letter case ------------------------------------------------

void test("runGuard: the login page skips the session check, not the IP rules or rate limit (bug: unlimited login attempts)", async () => {
  /** @type {ProtectionConfig} */
  const cfg = {
    publicPaths: ["/_next/*"],
    deny: ["6.6.6.6"],
    auth: { secretEnv: "AUTH_SECRET", cookieName: "session", loginPath: "/login", protectedPaths: ["/*"] },
    rateLimit: { kvBinding: "RL", requestsPerMinute: 3, paths: ["/login"] },
  };
  const env = { AUTH_SECRET: "s3cret", RL: { get: () => Promise.resolve(null), put: () => Promise.resolve() } };
  /** @param {string} path @param {string} ip */
  const post = async (path, ip) =>
    (await runGuard(new Request("https://example.com" + path, { method: "POST", headers: { "cf-connecting-ip": ip } }), env, null, cfg))?.status ?? "pass";

  const attempts = [];
  for (let i = 0; i < 5; i++) attempts.push(await post("/login", "1.1.1.1"));
  assert.deepEqual(attempts, ["pass", "pass", "pass", 429, 429]);
  assert.equal(await post("/login", "6.6.6.6"), 403);
  assert.equal(await post("/account", "2.2.2.2"), 401);
});

void test("runGuard: rules match in any letter case, public paths only as written (bug: /ADMIN skipped /admin/*)", async () => {
  /** @type {ProtectionConfig} */
  const cfg = {
    publicPaths: ["/Docs"],
    auth: { secretEnv: "AUTH_SECRET", cookieName: "session", loginPath: "/login", protectedPaths: ["/Admin/*", "/docs"] },
  };
  /** @param {string} path */
  const status = async (path) => (await runGuard(new Request("https://example.com" + path), { AUTH_SECRET: "s" }, null, cfg))?.status ?? "pass";
  assert.equal(await status("/ADMIN/x"), 401);
  assert.equal(await status("/admin/x"), 401);
  assert.equal(await status("/Docs"), "pass");
  assert.equal(await status("/DOCS"), 401);
});
