// @ts-check
// Tests for the next/server shim.
import { test } from "node:test";
import assert from "node:assert/strict";

import { NextResponse, NextRequest, userAgent, ipAddress, after } from "./server.mjs";
import { after as contextAfter } from "../context.mjs";

void test("after is re-exported from context.mjs", () => {
  assert.equal(after, contextAfter);
});

// ── NextResponse ─────────────────────────────────────────────────────────────

void test("NextResponse.json returns a NextResponse with the JSON body and init", async () => {
  const res = NextResponse.json({ ok: true }, { status: 201, headers: { "x-a": "1" } });
  assert.ok(res instanceof NextResponse);
  assert.equal(res.status, 201);
  assert.equal(res.headers.get("x-a"), "1");
  assert.match(res.headers.get("content-type") ?? "", /application\/json/);
  assert.deepEqual(await res.json(), { ok: true });
});

void test("NextResponse.redirect defaults to 307 and sets Location", () => {
  const res = NextResponse.redirect("https://a.example/to");
  assert.ok(res instanceof NextResponse);
  assert.equal(res.status, 307);
  assert.equal(res.headers.get("location"), "https://a.example/to");
});

// Bug: the shim returned Response.redirect(), whose headers are immutable
// (TypeError on set, in workerd and Node), and ignored an init object.
void test("NextResponse.redirect has mutable headers and honours a status or an init", () => {
  const res = NextResponse.redirect(new URL("https://a.example/x"), 301);
  assert.equal(res.status, 301);
  res.headers.set("x-after", "1");
  assert.equal(res.headers.get("x-after"), "1");

  const withInit = NextResponse.redirect("https://a.example/y", { status: 308, headers: { "x-init": "1" } });
  assert.equal(withInit.status, 308);
  assert.equal(withInit.headers.get("x-init"), "1");
  assert.equal(withInit.headers.get("location"), "https://a.example/y");
});

void test("NextResponse.redirect rejects a non-redirect status and a relative URL", () => {
  assert.throws(() => NextResponse.redirect("https://a.example/", 200), RangeError);
  assert.throws(() => NextResponse.redirect("https://a.example/", { status: 404 }), RangeError);
  assert.throws(() => NextResponse.redirect("/relative"), TypeError);
});

void test("NextResponse.rewrite marks the rewrite target and keeps init headers", () => {
  const res = NextResponse.rewrite(new URL("https://a.example/inner"), { headers: { "x-a": "1" } });
  assert.equal(res.status, 200);
  assert.equal(res.headers.get("x-middleware-rewrite"), "https://a.example/inner");
  assert.equal(res.headers.get("x-a"), "1");
});

void test("NextResponse.next marks continue and keeps init headers", () => {
  const res = NextResponse.next({ headers: { "x-a": "1" } });
  assert.equal(res.status, 200);
  assert.equal(res.headers.get("x-middleware-next"), "1");
  assert.equal(res.headers.get("x-a"), "1");
  assert.equal(NextResponse.next().headers.get("x-middleware-next"), "1");
});

// ── NextRequest ──────────────────────────────────────────────────────────────

// Bug: cookies.get split each pair on every "=", truncating base64/JWT values
// ("abc==" → "abc"), and threw URIError on a malformed escape.
void test("NextRequest.cookies keeps '=' in values and survives bad escapes", () => {
  const req = new NextRequest("https://a.example/", {
    headers: { cookie: "token=abc==; bad=%zz; name=J%C3%B6rg" },
  });
  assert.deepEqual(req.cookies.get("token"), { name: "token", value: "abc==" });
  assert.deepEqual(req.cookies.get("bad"), { name: "bad", value: "%zz" });
  assert.deepEqual(req.cookies.get("name"), { name: "name", value: "Jörg" });
  assert.equal(req.cookies.get("missing"), undefined);
  assert.equal(req.cookies.has("token"), true);
  assert.deepEqual(req.cookies.getAll("token"), [{ name: "token", value: "abc==" }]);
  assert.deepEqual(req.cookies.getAll("missing"), []);
  assert.equal(req.cookies.getAll().length, 3);
});

void test("NextRequest.ip and geo read Cloudflare headers", () => {
  const req = new NextRequest("https://a.example/", {
    headers: { "cf-connecting-ip": "203.0.113.9", "cf-ipcountry": "KE", "cf-ipcity": "", "cf-region": "Nairobi" },
  });
  assert.equal(req.ip, "203.0.113.9");
  assert.deepEqual(req.geo, { country: "KE", city: undefined, region: "Nairobi" });
  assert.equal(new NextRequest("https://a.example/").ip, "");
});

// Bug: X-Forwarded-For is "client, proxy…"; the whole list came back as the IP.
void test("the client IP is the first X-Forwarded-For entry", () => {
  const req = new NextRequest("https://a.example/", {
    headers: { "x-forwarded-for": " 198.51.100.7 , 10.0.0.1" },
  });
  assert.equal(req.ip, "198.51.100.7");
  assert.equal(ipAddress(req), "198.51.100.7");
});

void test("ipAddress prefers CF-Connecting-IP, then X-Forwarded-For, then X-Real-IP", () => {
  const h = (/** @type {Record<string, string>} */ headers) => new Request("https://a.example/", { headers });
  assert.equal(ipAddress(h({ "cf-connecting-ip": "1.1.1.1", "x-forwarded-for": "2.2.2.2" })), "1.1.1.1");
  assert.equal(ipAddress(h({ "x-forwarded-for": "2.2.2.2", "x-real-ip": "3.3.3.3" })), "2.2.2.2");
  assert.equal(ipAddress(h({ "x-real-ip": "3.3.3.3" })), "3.3.3.3");
  assert.equal(ipAddress(h({})), "");
});

void test("userAgent returns the UA and a coarse bot flag", () => {
  const bot = userAgent(new Request("https://a.example/", { headers: { "user-agent": "Googlebot/2.1" } }));
  assert.equal(bot.ua, "Googlebot/2.1");
  assert.equal(bot.isBot, true);
  const human = userAgent(new Request("https://a.example/", { headers: { "user-agent": "Mozilla/5.0" } }));
  assert.equal(human.isBot, false);
  assert.equal(userAgent(new Request("https://a.example/")).ua, "");
});
