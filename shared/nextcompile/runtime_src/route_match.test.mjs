// @ts-check
// Tests for the linear-scan route matcher and the route context builder.
import { test } from "node:test";
import assert from "node:assert/strict";

import {
  matchDynamic,
  buildRouteContext,
  syncCompatPromise,
  searchParamsRecord,
  decodeSegment,
  hasMalformedSegment,
  routeLookupKey,
  PathDecodeError,
} from "./route_match.mjs";

const table = [
  { route: "/blog/[slug]", pattern: /^\/blog\/([^/]+)\/?$/, paramNames: ["slug"] },
  { route: "/docs/[[...rest]]", pattern: /^\/docs(?:\/(.+?))?\/?$/, paramNames: ["rest"] },
];

void test("matchDynamic returns the first matching entry with decoded params", () => {
  const r = matchDynamic("/blog/hello%20world", table);
  assert.ok(r);
  assert.equal(r.entry, table[0]);
  assert.deepEqual(r.params, { slug: "hello world" });
});

void test("matchDynamic without a route keeps every param a single string", () => {
  const legacy = [{ pattern: /^\/files\/(.+)$/, paramNames: ["path"] }];
  assert.deepEqual(matchDynamic("/files/a/b", legacy)?.params, { path: "a/b" });
});

// Next's route matcher throws DecodeError (a 400) for a param it cannot
// decode; left raw, "/%61dmin/x%" routed as team "admin" past rules the guard
// and the middleware matchers could not apply to it.
void test("matchDynamic throws PathDecodeError on a malformed escape, as Next's matcher does", () => {
  assert.throws(() => matchDynamic("/blog/%E0%A4%A", table), PathDecodeError);
  assert.throws(() => decodeSegment("x%"), PathDecodeError);
  assert.equal(decodeSegment("caf%C3%A9"), "café");
});

void test("hasMalformedSegment finds an invalid escape in any segment", () => {
  for (const p of ["/x/%zz", "/%61dmin/x%", "/%E0%A4%A", "/a/%C3/%A9"]) assert.equal(hasMalformedSegment(p), true, p);
  for (const p of ["/", "/a/b", "/caf%C3%A9", "/a%2Fb/%25"]) assert.equal(hasMalformedSegment(p), false, p);
});

void test("routeLookupKey decodes each segment and re-escapes path delimiters like Next", () => {
  assert.equal(routeLookupKey("/caf%C3%A9"), "/café");
  assert.equal(routeLookupKey("/about%20us"), "/about us");
  assert.equal(routeLookupKey("/blog/a%2Fb"), "/blog/a%2Fb", "%2F stays inside its segment");
  assert.equal(routeLookupKey("/q/a%3Fb%23c"), "/q/a%3Fb%23c");
  assert.equal(routeLookupKey("/x/%252F"), "/x/%252F", "an encoded %2F stays encoded once more");
  assert.equal(routeLookupKey("/100%25"), "/100%");
  assert.equal(routeLookupKey("/plain/path"), "/plain/path");
  assert.throws(() => routeLookupKey("/a/%zz"), PathDecodeError);
});

void test("matchDynamic omits unmatched optional groups", () => {
  const r = matchDynamic("/docs", table);
  assert.ok(r);
  assert.equal(r.entry, table[1]);
  assert.deepEqual(r.params, {});
  assert.deepEqual(matchDynamic("/docs/a/b%2Fc", table)?.params, { rest: ["a", "b/c"] });
});

void test("syncCompatPromise resolves to the values and mirrors only safe keys", async () => {
  const values = { slug: "a", then: "x", status: "fulfilled", value: "pwn", reason: "r", catch: "c", finally: "f" };
  const p = syncCompatPromise(values);
  assert.equal(await p, values);
  assert.equal(Reflect.get(p, "slug"), "a");
  for (const k of ["then", "catch", "finally"]) assert.equal(typeof Reflect.get(p, k), "function", k);
  for (const k of ["status", "value", "reason"]) assert.equal(Object.hasOwn(p, k), false, k);
});

void test("searchParamsRecord turns repeated keys into arrays and keeps odd names own", () => {
  const r = searchParamsRecord(new URLSearchParams("q=a&q=b&one=1&__proto__=x&empty="));
  assert.deepEqual(r, { q: ["a", "b"], one: "1", ["__proto__"]: "x", empty: "" });
  assert.equal(Object.getPrototypeOf(r), Object.prototype);
  assert.equal(Object.hasOwn(r, "__proto__"), true);
});

void test("matchDynamic returns null when nothing matches", () => {
  assert.equal(matchDynamic("/nope", table), null);
  assert.equal(matchDynamic("/blog", []), null);
});

void test("buildRouteContext carries params and the URL's search params", () => {
  const url = new URL("https://x/blog/a?q=1");
  const ctx = buildRouteContext(url, { slug: "a" });
  assert.deepEqual(ctx.params, { slug: "a" });
  assert.equal(ctx.searchParams.get("q"), "1");
  assert.deepEqual(buildRouteContext(url, null).params, {});
  assert.deepEqual(buildRouteContext(url, undefined).params, {});
});
