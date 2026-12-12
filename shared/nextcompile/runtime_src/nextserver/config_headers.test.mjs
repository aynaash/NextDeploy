// @ts-check
// Tests for next.config headers() on responses the nextserver engine answers
// itself. Run with: node --test shared/nextcompile/runtime_src/nextserver/config_headers.test.mjs
// Expected values are what Next 16.4's router gives for the same rules
// (getPathMatch + matchHas + compileNonPath).

import { test } from "node:test";
import assert from "node:assert/strict";

import { compileNonPath, configHeadersFor, headerRules, sourceKeys, withConfigHeaders } from "./config_headers.mjs";

/**
 * A VFS holding one routes-manifest.json.
 * @param {Record<string, unknown>} manifest
 * @param {string} [key]
 */
function vfsWith(manifest, key = ".next/routes-manifest.json") {
  return { files: { [key]: JSON.stringify(manifest) }, dirs: {} };
}

const ALL = "^(?:/((?:[^/]+?)(?:/(?:[^/]+?))*))?(?:/)?$";

void test("every matching rule applies in order; a later value wins and set-cookie adds up", () => {
  const rules = headerRules(vfsWith({
    headers: [
      { source: "/:path*", regex: ALL, headers: [{ key: "X-Frame-Options", value: "DENY" }, { key: "Set-Cookie", value: "a=1" }] },
      { source: "/blog/:slug", regex: "^/blog(?:/([^/]+?))(?:/)?$", headers: [{ key: "x-frame-options", value: "SAMEORIGIN" }, { key: "set-cookie", value: "b=2" }] },
    ],
  }));
  assert.deepEqual(configHeadersFor(new Request("https://a.example/blog/hello"), rules), [
    ["x-frame-options", "SAMEORIGIN"],
    ["set-cookie", "a=1"],
    ["set-cookie", "b=2"],
  ]);
  assert.deepEqual(configHeadersFor(new Request("https://a.example/about"), rules), [["x-frame-options", "DENY"], ["set-cookie", "a=1"]]);
});

void test("path params and has captures are substituted; unknown colons stay literal", () => {
  const rules = headerRules(vfsWith({
    headers: [
      {
        source: "/docs/:section/:rest*",
        regex: "^/docs(?:/([^/]+?))(?:/((?:[^/]+?)(?:/(?:[^/]+?))*))?(?:/)?$",
        has: [{ type: "query", key: "lang", value: "(?<lang>en|fr)" }, { type: "header", key: "x-team" }],
        headers: [
          { key: "x-section", value: ":section" },
          { key: "x-rest", value: "https://cdn.example/:rest*" },
          { key: "x-lang", value: "lang=:lang team=:xteam time=12:00" },
        ],
      },
    ],
  }));
  const req = new Request("https://a.example/docs/api/v2/intro?lang=fr", { headers: { "x-team": "core" } });
  assert.deepEqual(configHeadersFor(req, rules), [
    ["x-section", "api"],
    ["x-rest", "https://cdn.example/v2/intro"],
    ["x-lang", "lang=fr team=core time=12:00"],
  ]);
  // has fails: no rule.
  assert.deepEqual(configHeadersFor(new Request("https://a.example/docs/api?lang=de", { headers: { "x-team": "core" } }), rules), []);
});

void test("missing, case sensitivity, basePath and i18n follow Next's router", () => {
  const missing = headerRules(vfsWith({
    headers: [{ source: "/:path*", regex: ALL, missing: [{ type: "cookie", key: "session" }], headers: [{ key: "x-anon", value: "1" }] }],
  }));
  assert.deepEqual(configHeadersFor(new Request("https://a.example/"), missing), [["x-anon", "1"]]);
  assert.deepEqual(configHeadersFor(new Request("https://a.example/", { headers: { cookie: "session=x" } }), missing), []);

  const insensitive = headerRules(vfsWith({ headers: [{ source: "/Admin", regex: "^/Admin(?:/)?$", headers: [{ key: "x-a", value: "1" }] }] }));
  assert.equal(configHeadersFor(new Request("https://a.example/admin/"), insensitive).length, 1);
  const sensitive = headerRules(vfsWith({ caseSensitive: true, headers: [{ source: "/Admin", regex: "^/Admin(?:/)?$", headers: [{ key: "x-a", value: "1" }] }] }));
  assert.equal(configHeadersFor(new Request("https://a.example/admin"), sensitive).length, 0);

  // Next's i18n sources carry the locale; the router tests the path with
  // the default locale inserted.
  const i18n = headerRules(vfsWith({
    basePath: "/docs",
    i18n: { locales: ["en", "fr"], defaultLocale: "en" },
    headers: [{ source: "/docs/:nextInternalLocale(en|fr)/about", regex: "^/docs(?:/(en|fr))/about(?:/)?$", headers: [{ key: "x-l", value: ":nextInternalLocale" }] }],
  }, "apps/web/.next/routes-manifest.json"));
  assert.deepEqual(configHeadersFor(new Request("https://a.example/docs/about"), i18n), [["x-l", "en"]]);
  assert.deepEqual(configHeadersFor(new Request("https://a.example/docs/fr/about"), i18n), [["x-l", "fr"]]);
});

void test("withConfigHeaders keeps the response's own headers, status and body", async () => {
  const rules = headerRules(vfsWith({
    headers: [{ source: "/:path*", regex: ALL, headers: [{ key: "content-security-policy", value: "frame-src 'self';" }, { key: "x-extra", value: "1" }] }],
  }));
  const own = new Response("img", { status: 200, headers: { "content-security-policy": "sandbox;" } });
  const res = withConfigHeaders(new Request("https://a.example/_next/image"), own, rules);
  assert.equal(res.headers.get("content-security-policy"), "sandbox;");
  assert.equal(res.headers.get("x-extra"), "1");
  assert.equal(await res.text(), "img");
  // An immutable redirect gets them too.
  const redirect = withConfigHeaders(new Request("https://a.example/x"), Response.redirect("https://a.example/login", 302), rules);
  assert.equal(redirect.status, 302);
  assert.equal(redirect.headers.get("x-extra"), "1");
  // Nothing to add: the same response.
  const none = new Response("x");
  assert.equal(withConfigHeaders(new Request("https://a.example/x"), none, headerRules(vfsWith({}))), none);
  assert.equal(withConfigHeaders(new Request("https://a.example/x"), none, headerRules(undefined)), none);
  assert.equal(withConfigHeaders(new Request("https://a.example/x"), none, headerRules({ files: { ".next/routes-manifest.json": "{" } })), none);
});

void test("sourceKeys and compileNonPath match path-to-regexp", () => {
  assert.deepEqual(sourceKeys("/a/:id(\\d+)/(.*)/:rest+"), [
    { name: "id", repeat: false, prefix: "/" },
    { name: 0, repeat: false, prefix: "/" },
    { name: "rest", repeat: true, prefix: "/" },
  ]);
  assert.equal(compileNonPath("https://x.example/:path*", { path: [] }), "https://x.example");
  assert.equal(compileNonPath("a.:ext", { ext: "png" }), "a.png");
  assert.equal(compileNonPath("max-age=:age, (x) {y} *z +q ?", { age: "60" }), "max-age=60, (x) {y} *z +q ?");
  assert.equal(compileNonPath("no params here", { a: "1" }), "no params here");
  // A backslash is literal whether or not the value has a param.
  assert.equal(compileNonPath("x\\\\y:id", { id: "42" }), "x\\\\y42");
  assert.equal(compileNonPath("a\\:id", { id: "42" }), "a\\42");
  assert.equal(compileNonPath("a\\b", { id: "42" }), "a\\b");
  assert.throws(() => compileNonPath(":id", { id: ["a", "b"] }));
  assert.throws(() => compileNonPath(":id+", { id: [] }));
});

void test("rules this runtime cannot use are skipped, never a crash; a value Next cannot compile drops that header", () => {
  const rules = headerRules(vfsWith({
    headers: [
      "not a rule",
      { source: "/x", regex: "(", headers: [{ key: "x-bad", value: "1" }] },
      { source: "/x", headers: [{ key: "x-no-regex", value: "1" }] },
      { regex: ALL, headers: [{ key: "x-no-source", value: "1" }, { key: 7, value: "dropped" }] },
      { source: "/:path*", regex: ALL, has: [{ type: "host" }, "junk"], headers: [{ key: "x-colon", value: "a: b" }, { key: "x-ok", value: "fine" }] },
      { source: "/:path*", regex: ALL, headers: [{ key: "x-plus", value: "x--ESCAPED_PARAM_PLUS :path" }] },
    ],
  }));
  assert.equal(rules.rules.length, 3);
  assert.deepEqual(configHeadersFor(new Request("https://a.example/x"), rules), [["x-no-source", "1"], ["x-ok", "fine"]]);
  // A manifest that is not an object has no rules.
  assert.equal(headerRules({ files: { ".next/routes-manifest.json": "[]" } }).rules.length, 0);
  assert.equal(headerRules({ files: { ".next/routes-manifest.json": 42 } }).rules.length, 0);
});

void test("withConfigHeaders adds set-cookie to the response's own", () => {
  const rules = headerRules(vfsWith({ headers: [{ source: "/:path*", regex: ALL, headers: [{ key: "set-cookie", value: "b=2" }] }] }));
  const res = withConfigHeaders(new Request("https://a.example/"), new Response("x", { headers: { "set-cookie": "a=1" } }), rules);
  assert.deepEqual(res.headers.getSetCookie(), ["a=1", "b=2"]);
});

void test("sourceKeys: escapes, a leading group, a '.' prefix and an unbalanced group", () => {
  assert.deepEqual(sourceKeys("(.*)"), [{ name: 0, repeat: false, prefix: "/" }]);
  assert.deepEqual(sourceKeys("/a\\:b/:name.:ext?"), [
    { name: "name", repeat: false, prefix: "/" },
    { name: "ext", repeat: false, prefix: "." },
  ]);
  assert.deepEqual(sourceKeys("/:p(\\d+"), [{ name: "p", repeat: false, prefix: "/" }]);
  assert.throws(() => compileNonPath("a: b", { "": "x" }), /Missing parameter name/);
  assert.equal(compileNonPath("/a.:b?", {}), "/a.:b?");
});
