// @ts-check
import { test } from "node:test";
import assert from "node:assert/strict";
import { middlewareMatches } from "./middleware_match.mjs";

/** @typedef {import("./middleware_match.mjs").MatcherRule} MatcherRule */

/**
 * @param {string} url
 * @param {Record<string, string>} [headers]
 * @returns {Request}
 */
const req = (url, headers = {}) => new Request(url, { headers });

void test("empty matchers → runs (no regression)", () => {
  assert.equal(middlewareMatches(req("https://x.com/anything"), []), true);
  assert.equal(middlewareMatches(req("https://x.com/anything"), undefined), true);
  assert.equal(middlewareMatches(req("https://x.com/anything"), null), true);
});

void test("path glob gates", () => {
  /** @type {MatcherRule[]} */
  const m = [{ pathname: "/app/*" }];
  assert.equal(middlewareMatches(req("https://x.com/app/settings"), m), true);
  assert.equal(middlewareMatches(req("https://x.com/app"), m), true);
  assert.equal(middlewareMatches(req("https://x.com/public/logo.png"), m), false);
});

void test("rule with no path constraint matches every path", () => {
  assert.equal(middlewareMatches(req("https://x.com/a/b"), [{}]), true);
});

void test("compiled regex pattern wins over pathname", () => {
  /** @type {MatcherRule[]} */
  const m = [{ pathname: "/never/*", pattern: "^/api/.*" }];
  assert.equal(middlewareMatches(req("https://x.com/api/users"), m), true);
  assert.equal(middlewareMatches(req("https://x.com/never/x"), m), false);
});

// Next's router does the same (resolve-routes: "can't decode so can't match
// it"): an undecodable path is matched only as written. The legacy dispatcher
// answers such a path 400 before any matcher runs; the matcher itself must
// still never throw on one.
void test("a path with an invalid escape is matched as written, without throwing", () => {
  /** @type {MatcherRule[]} */
  const m = [{ pathname: "/admin/:path*" }];
  assert.equal(middlewareMatches(req("https://x.com/admin/%zz"), m), true);
  assert.equal(middlewareMatches(req("https://x.com/%61dmin/%zz"), m), false);
});

void test("malformed pattern does not throw, and fails closed", () => {
  /** @type {MatcherRule[]} */
  const m = [{ pathname: "/app/*", pattern: "^/api/([" }];
  assert.equal(middlewareMatches(req("https://x.com/app/x"), m), true);
  // Before, the broken pattern fell back to the glob and skipped /api/x.
  assert.equal(middlewareMatches(req("https://x.com/api/x"), m), true);
});

void test("null and non-object rules never match", () => {
  assert.equal(middlewareMatches(req("https://x.com/"), [null, undefined]), false);
});

void test("has cookie present", () => {
  /** @type {MatcherRule[]} */
  const m = [{ pathname: "/app/*", has: [{ type: "cookie", key: "session" }] }];
  assert.equal(middlewareMatches(req("https://x.com/app", { cookie: "session=abc" }), m), true);
  assert.equal(middlewareMatches(req("https://x.com/app"), m), false);
});

void test("cookie parsing handles multiple pairs and spacing", () => {
  /** @type {MatcherRule[]} */
  const m = [{ pathname: "/*", has: [{ type: "cookie", key: "session", value: "abc" }] }];
  assert.equal(middlewareMatches(req("https://x.com/", { cookie: "a=1; session=abc; b=2" }), m), true);
  assert.equal(middlewareMatches(req("https://x.com/", { cookie: "a=1; sessionx=abc" }), m), false);
  assert.equal(middlewareMatches(req("https://x.com/", { cookie: "junk; session=abc" }), m), true);
});

void test("cookie values are percent-decoded", () => {
  /** @type {MatcherRule[]} */
  const m = [{ pathname: "/*", has: [{ type: "cookie", key: "lang", value: "pt br" }] }];
  assert.equal(middlewareMatches(req("https://x.com/", { cookie: "lang=pt%20br" }), m), true);
});

// Reviewer repro (round 8, M): Next's has / missing matcher (cookie@0.x
// parse) strips one pair of surrounding double quotes; ok="1" did not match
// a missing { cookie ok = 1 } rule here, so the middleware ran where Next
// skips it.
void test("a quoted cookie value matches like Next's cookie parser (bug: quotes kept)", () => {
  /** @type {MatcherRule[]} */
  const missing = [{ pathname: "/*", missing: [{ type: "cookie", key: "ok", value: "1" }] }];
  assert.equal(middlewareMatches(req("https://x.com/x", { cookie: 'ok="1"' }), missing), false);
  assert.equal(middlewareMatches(req("https://x.com/x", { cookie: "ok=1" }), missing), false);
  assert.equal(middlewareMatches(req("https://x.com/x", { cookie: "ok=1;\tok=2" }), missing), false, "the first occurrence wins");
  assert.equal(middlewareMatches(req("https://x.com/x", { cookie: "ok=2; ok=1" }), missing), true);
  /** @type {MatcherRule[]} */
  const has = [{ pathname: "/*", has: [{ type: "cookie", key: "r", value: "admin" }] }];
  assert.equal(middlewareMatches(req("https://x.com/x", { cookie: 'r="admin"' }), has), true);
  assert.equal(middlewareMatches(req("https://x.com/x", { cookie: 'r="%61dmin"' }), has), true, "unquoted, then decoded");
});

void test("a malformed cookie escape does not throw (was a 500 on every matched request)", () => {
  /** @type {MatcherRule[]} */
  const has = [{ pathname: "/*", has: [{ type: "cookie", key: "t", value: "%E0" }] }];
  assert.equal(middlewareMatches(req("https://x.com/", { cookie: "t=%E0" }), has), true);
  /** @type {MatcherRule[]} */
  const missing = [{ pathname: "/*", missing: [{ type: "cookie", key: "t" }] }];
  assert.equal(middlewareMatches(req("https://x.com/", { cookie: "t=%E0%A4%A" }), missing), false);
});

void test("missing cookie enforced", () => {
  /** @type {MatcherRule[]} */
  const m = [{ pathname: "/login", missing: [{ type: "cookie", key: "session" }] }];
  assert.equal(middlewareMatches(req("https://x.com/login"), m), true);
  assert.equal(middlewareMatches(req("https://x.com/login", { cookie: "session=abc" }), m), false);
});

void test("header value exact-match", () => {
  /** @type {MatcherRule[]} */
  const m = [{ pathname: "/*", has: [{ type: "header", key: "x-env", value: "prod" }] }];
  assert.equal(middlewareMatches(req("https://x.com/", { "x-env": "prod" }), m), true);
  assert.equal(middlewareMatches(req("https://x.com/", { "x-env": "dev" }), m), false);
  assert.equal(middlewareMatches(req("https://x.com/"), m), false);
});

void test("has/missing values are regexes, anchored the way Next anchors them", () => {
  /** @type {MatcherRule[]} */
  const has = [{ pathname: "/*", has: [{ type: "cookie", key: "role", value: "admin|staff" }] }];
  assert.equal(middlewareMatches(req("https://x.com/", { cookie: "role=staff" }), has), true);
  assert.equal(middlewareMatches(req("https://x.com/", { cookie: "role=admin" }), has), true);
  assert.equal(middlewareMatches(req("https://x.com/", { cookie: "role=guest" }), has), false);
  /** @type {MatcherRule[]} */
  const prefix = [{ pathname: "/*", has: [{ type: "header", key: "x-tenant", value: "team-.+" }] }];
  assert.equal(middlewareMatches(req("https://x.com/", { "x-tenant": "team-a" }), prefix), true);
  assert.equal(middlewareMatches(req("https://x.com/", { "x-tenant": "xteam-a" }), prefix), false);
  /** @type {MatcherRule[]} */
  const missing = [{ pathname: "/*", missing: [{ type: "query", key: "preview", value: "1|true" }] }];
  assert.equal(middlewareMatches(req("https://x.com/?preview=true"), missing), false);
  assert.equal(middlewareMatches(req("https://x.com/?preview=no"), missing), true);
  /** @type {MatcherRule[]} */
  const host = [{ pathname: "/*", has: [{ type: "host", value: "(?<sub>[a-z]+)\\.x\\.com" }] }];
  assert.equal(middlewareMatches(req("https://shop.x.com/"), host), true);
  assert.equal(middlewareMatches(req("https://x.com/"), host), false);
});

void test("an invalid value regex falls back to an exact match; an empty value is absent", () => {
  /** @type {MatcherRule[]} */
  const bad = [{ pathname: "/*", has: [{ type: "header", key: "x-a", value: "([" }] }];
  assert.equal(middlewareMatches(req("https://x.com/", { "x-a": "([" }), bad), true);
  assert.equal(middlewareMatches(req("https://x.com/", { "x-a": "(" }), bad), false);
  // Next treats a present-but-empty value as not present.
  /** @type {MatcherRule[]} */
  const present = [{ pathname: "/*", has: [{ type: "cookie", key: "s" }] }];
  assert.equal(middlewareMatches(req("https://x.com/", { cookie: "s=" }), present), false);
});

void test("a header condition without a key is never present", () => {
  // `key` is omitempty in manifest.json. It used to be looked up as the
  // header literally named "undefined", which any client can send.
  /** @type {MatcherRule[]} */
  const m = [{ pathname: "/*", has: [{ type: "header" }] }];
  assert.equal(middlewareMatches(req("https://x.com/", { undefined: "1" }), m), false);
});

void test("query + host conditions", () => {
  /** @type {MatcherRule[]} */
  const q = [{ pathname: "/*", has: [{ type: "query", key: "beta", value: "1" }] }];
  assert.equal(middlewareMatches(req("https://x.com/?beta=1"), q), true);
  assert.equal(middlewareMatches(req("https://x.com/?beta=0"), q), false);

  /** @type {MatcherRule[]} */
  const h = [{ pathname: "/*", has: [{ type: "host", key: "", value: "admin.x.com" }] }];
  assert.equal(middlewareMatches(req("https://admin.x.com/"), h), true);
  assert.equal(middlewareMatches(req("https://x.com/"), h), false);
});

void test("unknown condition type never satisfies has, never triggers missing", () => {
  /** @type {MatcherRule[]} */
  const has = [{ pathname: "/*", has: [{ type: "bogus", key: "k" }] }];
  assert.equal(middlewareMatches(req("https://x.com/"), has), false);
  /** @type {MatcherRule[]} */
  const missing = [{ pathname: "/*", missing: [{ type: "bogus", key: "k" }] }];
  assert.equal(middlewareMatches(req("https://x.com/"), missing), true);
});

void test("all legs of a rule must hold (conjunction within a rule)", () => {
  /** @type {MatcherRule[]} */
  const m = [
    {
      pathname: "/dashboard/*",
      has: [{ type: "cookie", key: "session" }],
      missing: [{ type: "header", key: "x-skip" }],
    },
  ];
  assert.equal(middlewareMatches(req("https://x.com/dashboard", { cookie: "session=a" }), m), true);
  assert.equal(middlewareMatches(req("https://x.com/dashboard", { cookie: "session=a", "x-skip": "1" }), m), false);
  assert.equal(middlewareMatches(req("https://x.com/other", { cookie: "session=a" }), m), false);
});

void test("disjunction across rules", () => {
  /** @type {MatcherRule[]} */
  const m = [{ pathname: "/a/*" }, { pathname: "/b/*" }];
  assert.equal(middlewareMatches(req("https://x.com/b/1"), m), true);
  assert.equal(middlewareMatches(req("https://x.com/c/1"), m), false);
});

void test("a repeated query key is tested on its last value, like Next's matchHas", () => {
  /** @type {MatcherRule[]} */
  const has = [{ pathname: "/*", has: [{ type: "query", key: "role", value: "admin" }] }];
  assert.equal(middlewareMatches(req("https://x.com/a?role=guest&role=admin"), has), true);
  assert.equal(middlewareMatches(req("https://x.com/a?role=admin&role=guest"), has), false);
  /** @type {MatcherRule[]} */
  const missing = [{ pathname: "/*", missing: [{ type: "query", key: "role", value: "guest" }] }];
  // The last value is the one Next sees: a leading decoy must not skip the guard.
  assert.equal(middlewareMatches(req("https://x.com/a?role=admin&role=guest"), missing), false);
  assert.equal(middlewareMatches(req("https://x.com/a?role=guest&role=admin"), missing), true);
});

void test("presence of a repeated query key counts even when its values are empty, like Next", () => {
  /** @type {MatcherRule[]} */
  const has = [{ pathname: "/*", has: [{ type: "query", key: "debug" }] }];
  // Next parses ?debug=&debug= to an array, which is present; a single empty value is not.
  assert.equal(middlewareMatches(req("https://x.com/a?debug=&debug="), has), true);
  assert.equal(middlewareMatches(req("https://x.com/a?debug="), has), false);
});

void test("an absent query key or a malformed condition never counts as present", () => {
  /** @type {MatcherRule[]} */
  const has = [{ pathname: "/*", has: [{ type: "query", key: "role" }] }];
  assert.equal(middlewareMatches(req("https://x.com/a?other=1"), has), false);
  /** @type {MatcherRule[]} */
  const junk = [{ pathname: "/*", has: [/** @type {any} */ (null)] }];
  assert.equal(middlewareMatches(req("https://x.com/a"), junk), false);
});

// ── Real Next matcher syntax (round 3) ─────────────────────────────────────
// Before, `source` strings were compared as globs, so every matcher written
// the way Next documents it matched nothing and the middleware never ran.

void test("a Next path source with :path* matches the prefix and everything under it (bug: matched nothing)", () => {
  /** @type {MatcherRule[]} */
  const m = [{ pathname: "/dashboard/:path*" }];
  assert.equal(middlewareMatches(req("https://x.com/dashboard"), m), true);
  assert.equal(middlewareMatches(req("https://x.com/dashboard/settings"), m), true);
  assert.equal(middlewareMatches(req("https://x.com/dashboard/a/b"), m), true);
  assert.equal(middlewareMatches(req("https://x.com/dashboards"), m), false);
  assert.equal(middlewareMatches(req("https://x.com/other"), m), false);
});

void test("Next's negative-lookahead matcher runs on pages and skips assets (bug: matched nothing)", () => {
  /** @type {MatcherRule[]} */
  const m = [{ pathname: "/((?!api|_next/static|_next/image|favicon.ico).*)" }];
  assert.equal(middlewareMatches(req("https://x.com/"), m), true);
  assert.equal(middlewareMatches(req("https://x.com/account/settings"), m), true);
  assert.equal(middlewareMatches(req("https://x.com/api/users"), m), false);
  assert.equal(middlewareMatches(req("https://x.com/_next/static/chunks/a.js"), m), false);
  assert.equal(middlewareMatches(req("https://x.com/favicon.ico"), m), false);
});

void test("named params, + and ? modifiers follow path-to-regexp", () => {
  assert.equal(middlewareMatches(req("https://x.com/blog/hello"), [{ pathname: "/blog/:slug" }]), true);
  assert.equal(middlewareMatches(req("https://x.com/blog/a/b"), [{ pathname: "/blog/:slug" }]), false);
  assert.equal(middlewareMatches(req("https://x.com/docs"), [{ pathname: "/docs/:p+" }]), false);
  assert.equal(middlewareMatches(req("https://x.com/docs/a/b"), [{ pathname: "/docs/:p+" }]), true);
  assert.equal(middlewareMatches(req("https://x.com/shop"), [{ pathname: "/shop/:id?" }]), true);
  assert.equal(middlewareMatches(req("https://x.com/shop/1"), [{ pathname: "/shop/:id?" }]), true);
  assert.equal(middlewareMatches(req("https://x.com/shop/1/2"), [{ pathname: "/shop/:id?" }]), false);
  assert.equal(middlewareMatches(req("https://x.com/u/42"), [{ pathname: "/u/:id(\\d+)" }]), true);
  assert.equal(middlewareMatches(req("https://x.com/u/me"), [{ pathname: "/u/:id(\\d+)" }]), false);
  assert.equal(middlewareMatches(req("https://x.com/about"), [{ pathname: "/about" }]), true);
  assert.equal(middlewareMatches(req("https://x.com/about/"), [{ pathname: "/about" }]), true);
  assert.equal(middlewareMatches(req("https://x.com/about/team"), [{ pathname: "/about" }]), false);
});

void test("source matchers sit under basePath, as Next prefixes them (bug: never matched under basePath)", () => {
  /** @type {MatcherRule[]} */
  const m = [{ pathname: "/dashboard/:path*" }];
  const opts = { basePath: "/docs" };
  assert.equal(middlewareMatches(req("https://x.com/docs/dashboard/x"), m, opts), true);
  assert.equal(middlewareMatches(req("https://x.com/docs/other"), m, opts), false);
  assert.equal(middlewareMatches(req("https://x.com/docs/admin"), [{ pathname: "/admin/*" }], opts), true);
});

void test("the regexp Next compiled into its build manifest is used as is", () => {
  // From a real Next 16 functions-config-manifest.json (basePath-free build).
  const regexp =
    "^(?:\\/(_next\\/data\\/[^/]{1,}))?(?:\\/((?!_next\\/static|_next\\/image|favicon.ico).*))(\\.json|\\.rsc|\\.segments\\/.+\\.segment\\.rsc)?[\\/#\\?]?$";
  /** @type {MatcherRule[]} */
  const m = [{ pathname: "/((?!_next/static|_next/image|favicon.ico).*)", pattern: regexp }];
  assert.equal(middlewareMatches(req("https://x.com/about"), m), true);
  assert.equal(middlewareMatches(req("https://x.com/_next/static/x.js"), m), false);
  // The compiled pattern already carries basePath, so it is not prefixed again.
  const based = [{ pattern: "^/docs(?:\\/((?!api).*))[\\/#\\?]?$" }];
  assert.equal(middlewareMatches(req("https://x.com/docs/page"), based, { basePath: "/docs" }), true);
});

void test("an i18n matcher matches a default-locale path that carries no locale prefix", () => {
  // Next compiles i18n matchers with a required locale segment and runs them
  // on the locale-prefixed path; a default-locale request has no prefix here.
  /** @type {MatcherRule[]} */
  const m = [{ pattern: "^(?:\\/((?!_next\\/)[^/.]{1,}))(?:\\/account(?:\\/((?:[^\\/#\\?]+?)(?:\\/(?:[^\\/#\\?]+?))*))?)[\\/#\\?]?$" }];
  const opts = { defaultLocale: "en", locales: ["en", "fr"] };
  assert.equal(middlewareMatches(req("https://x.com/fr/account/x"), m, opts), true);
  assert.equal(middlewareMatches(req("https://x.com/account/x"), m, opts), true);
  assert.equal(middlewareMatches(req("https://x.com/home"), m, opts), false);
});

void test("a matcher that can't be compiled runs the middleware (fails closed)", () => {
  // A malformed compiled pattern, and source syntax this runtime does not
  // compile ({} groups), must never silently skip auth middleware.
  assert.equal(middlewareMatches(req("https://x.com/api/x"), [{ pathname: "/app/*", pattern: "^/api/([" }]), true);
  assert.equal(middlewareMatches(req("https://x.com/zzz"), [{ pathname: "/a{-:b}?" }]), true);
  assert.equal(middlewareMatches(req("https://x.com/zzz"), [{ pathname: "/a/(unclosed" }]), true);
});

void test("source compilation edge cases follow path-to-regexp or fail closed", async () => {
  const { sourceToRegex } = await import("./middleware_match.mjs");
  // The root source matches only the root (and its /index forms).
  const root = [{ pathname: "/" }];
  assert.equal(middlewareMatches(req("https://x.com/"), root), true);
  assert.equal(middlewareMatches(req("https://x.com/index"), root), true);
  assert.equal(middlewareMatches(req("https://x.com/about"), root), false);
  // An escaped character is a literal.
  assert.equal(middlewareMatches(req("https://x.com/a+b"), [{ pathname: "/a\\+b" }]), true);
  assert.equal(middlewareMatches(req("https://x.com/aab"), [{ pathname: "/a\\+b" }]), false);
  // A group with no "/" before it has no prefix; with one, the prefix is optional with "?".
  assert.equal(middlewareMatches(req("https://x.com/v12"), [{ pathname: "/v(\\d+)" }]), true);
  assert.equal(middlewareMatches(req("https://x.com/vx"), [{ pathname: "/v(\\d+)" }]), false);
  assert.equal(middlewareMatches(req("https://x.com/v12"), [{ pathname: "/v(\\d)+" }]), true);
  assert.equal(middlewareMatches(req("https://x.com/v1v2"), [{ pathname: "/v(\\d)+" }]), false);
  assert.equal(middlewareMatches(req("https://x.com/f"), [{ pathname: "/f.:ext?" }]), true);
  assert.equal(middlewareMatches(req("https://x.com/f.js"), [{ pathname: "/f.:ext?" }]), true);
  // Uncompilable sources: null here, so the middleware runs.
  assert.equal(sourceToRegex("no-slash", ""), null);
  assert.equal(sourceToRegex("/a\\", ""), null);
  assert.equal(sourceToRegex("/:", ""), null);
  assert.equal(sourceToRegex("/a?", ""), null);
  assert.equal(sourceToRegex("/()", ""), null);
  assert.equal(middlewareMatches(req("https://x.com/zzz"), [{ pathname: "/:" }]), true);
});

void test("an unparseable request URL runs the middleware", () => {
  const bogus = /** @type {Request} */ (/** @type {unknown} */ ({ url: "not a url", headers: new Headers() }));
  assert.equal(middlewareMatches(bogus, [{ pathname: "/a/:p*" }]), true);
});

void test("an i18n app: a source-only matcher always runs; a compiled one is tried with the default locale", () => {
  const opts = { defaultLocale: "en", basePath: "/b" };
  assert.equal(middlewareMatches(req("https://x.com/b/zzz"), [{ pathname: "/account/:p*" }], opts), true);
  const m = [{ pattern: "^\\/b(?:\\/((?!_next\\/)[^/.]{1,}))(?:\\/account)[\\/#\\?]?$" }];
  assert.equal(middlewareMatches(req("https://x.com/b/account"), m, opts), true);
  assert.equal(middlewareMatches(req("https://x.com/b"), m, opts), false);
  assert.equal(middlewareMatches(req("https://x.com/account"), [{ pattern: "^(?:\\/(en|fr))\\/$" }], { defaultLocale: "en" }), false);
  assert.equal(middlewareMatches(req("https://x.com/"), [{ pattern: "^(?:\\/(en|fr))[\\/#\\?]?$" }], { defaultLocale: "en" }), true);
});

// Bug: an i18n pattern was also tried on the raw path, where its required
// locale group accepted ANY first segment, so "/blog/account" ran the
// "/account" middleware as if "blog" were a locale. Next (resolve-routes)
// keeps a configured locale prefix (case-insensitively) and otherwise
// inserts the default locale, then tests that one path.
void test("i18n: only a configured locale is a locale prefix; anything else gets the default locale", () => {
  // Next 16's compiled regexp for matcher "/account/:path*" with i18n on.
  /** @type {MatcherRule[]} */
  const m = [{ pattern: "^(?:\\/((?!_next\\/)[^/.]{1,}))(?:\\/account(?:\\/((?:[^\\/#\\?]+?)(?:\\/(?:[^\\/#\\?]+?))*))?)[\\/#\\?]?$" }];
  const opts = { defaultLocale: "en", locales: ["en", "fr"] };
  assert.equal(middlewareMatches(req("https://x.com/blog/account"), m, opts), false, "blog is not a locale");
  assert.equal(middlewareMatches(req("https://x.com/de/account"), m, opts), false, "de is not configured");
  assert.equal(middlewareMatches(req("https://x.com/fr/account/x"), m, opts), true);
  assert.equal(middlewareMatches(req("https://x.com/FR/account"), m, opts), true, "locale match is case-insensitive");
  assert.equal(middlewareMatches(req("https://x.com/account"), m, opts), true, "default locale inserted");
  // Without a locale list the default locale is the only one.
  assert.equal(middlewareMatches(req("https://x.com/blog/account"), m, { defaultLocale: "en" }), false);
  // Under basePath the locale sits after it.
  const based = [{ pattern: "^\\/b(?:\\/((?!_next\\/)[^/.]{1,}))(?:\\/account)[\\/#\\?]?$" }];
  const bopts = { basePath: "/b", defaultLocale: "en", locales: ["en", "fr"] };
  assert.equal(middlewareMatches(req("https://x.com/b/blog/account"), based, bopts), false);
  assert.equal(middlewareMatches(req("https://x.com/b/fr/account"), based, bopts), true);
  assert.equal(middlewareMatches(req("https://x.com/b/account"), based, bopts), true);
});
