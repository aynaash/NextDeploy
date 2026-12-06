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

void test("malformed pattern falls back to pathname, does not throw", () => {
  /** @type {MatcherRule[]} */
  const m = [{ pathname: "/app/*", pattern: "^/api/([" }];
  assert.equal(middlewareMatches(req("https://x.com/app/x"), m), true);
  assert.equal(middlewareMatches(req("https://x.com/api/x"), m), false);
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
