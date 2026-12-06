// @ts-check
// Tests for the linear-scan route matcher and the route context builder.
import { test } from "node:test";
import assert from "node:assert/strict";

import { matchDynamic, buildRouteContext } from "./route_match.mjs";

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

void test("matchDynamic leaves malformed escapes raw instead of throwing", () => {
  assert.deepEqual(matchDynamic("/blog/%E0%A4%A", table)?.params, { slug: "%E0%A4%A" });
});

void test("matchDynamic omits unmatched optional groups", () => {
  const r = matchDynamic("/docs", table);
  assert.ok(r);
  assert.equal(r.entry, table[1]);
  assert.deepEqual(r.params, {});
  assert.deepEqual(matchDynamic("/docs/a/b", table)?.params, { rest: "a/b" });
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
