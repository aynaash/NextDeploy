// @ts-check
// Proves: the Request/Response/Headers and WebCrypto behaviour the runtime
// relies on holds in workerd: subclassing Request/Response (next/server shim),
// Response.redirect, header semantics, crypto.randomUUID in serverError, HMAC
// session cookies via crypto.subtle, and R2 Range responses (206).
import assert from "node:assert/strict";
import { NextRequest, NextResponse, ipAddress } from "../../runtime_src/next_shims/server.mjs";
import { notFound, serverError } from "../../runtime_src/errors.mjs";
import { clientIP, signSessionCookie, verifySessionCookie } from "../../runtime_src/guard.mjs";
import { serveStaticFromR2, serveRootPublicFromR2 } from "../../runtime_src/serve.mjs";
import { fakeR2 } from "../fakes.mjs";
import { test } from "../t.mjs";

test("web api: NextResponse and NextRequest subclass workerd's Response and Request", async () => {
  const next = NextResponse.next({ headers: { "x-mw": "1" } });
  assert.ok(next instanceof Response);
  assert.ok(next instanceof NextResponse);
  assert.equal(next.status, 200);
  assert.equal(next.headers.get("x-mw"), "1");
  const json = NextResponse.json({ a: 1 }, { status: 202 });
  assert.equal(json.status, 202);
  assert.equal(json.headers.get("content-type")?.split(";")[0], "application/json");
  assert.deepEqual(await json.json(), { a: 1 });
  const redirect = NextResponse.redirect(new URL("https://app.test/login"));
  assert.equal(redirect.status, 307);
  assert.equal(redirect.headers.get("location"), "https://app.test/login");
  assert.throws(() => NextResponse.redirect("https://app.test/x", 200), RangeError);

  const req = new NextRequest("https://app.test/p", {
    headers: { cookie: "a=1; theme=dark%20blue", "cf-connecting-ip": "203.0.113.9", "cf-ipcountry": "KE" },
  });
  assert.ok(req instanceof Request);
  assert.equal(req.cookies.get("theme")?.value, "dark blue");
  assert.equal(req.cookies.get("none"), undefined);
  assert.equal(req.ip, "203.0.113.9");
  assert.equal(req.geo.country, "KE");
  assert.equal(ipAddress(req), "203.0.113.9");
});

test("web api: clientIP ignores X-Forwarded-For unless a trusted proxy is declared", () => {
  const req = new Request("https://app.test/", { headers: { "x-forwarded-for": "198.51.100.1, 10.0.0.1" } });
  assert.equal(clientIP(req, {}), "");
  // Right-most entry: the one our trusted proxy appended. The left-most is
  // whatever the client sent, so trusting it let clients forge their IP.
  assert.equal(clientIP(req, { trustForwardedFor: true }), "10.0.0.1");
});

test("web api: notFound and serverError build the documented responses", async () => {
  const nf = notFound();
  assert.equal(nf.status, 404);
  const prev = console.error;
  console.error = () => {};
  try {
    const a = serverError(new Error("secret path /srv/app"));
    const b = serverError(new Error("x"));
    assert.equal(a.status, 500);
    assert.equal(a.headers.get("cache-control"), "no-store");
    const id = a.headers.get("x-nextdeploy-error-id") ?? "";
    assert.match(id, /^[0-9a-f-]{36}$/, "expected a crypto.randomUUID() error id");
    assert.notEqual(id, b.headers.get("x-nextdeploy-error-id"));
    assert.ok(!(await a.text()).includes("/srv/app"), "the error detail leaked into the body");
  } finally {
    console.error = prev;
  }
});

test("web api: session cookies sign and verify with crypto.subtle HMAC", async () => {
  const now = Date.UTC(2026, 11, 6);
  const exp = Math.floor(now / 1000) + 60;
  const cookie = await signSessionCookie({ sub: "u1", exp }, "s3cret");
  assert.equal(await verifySessionCookie(cookie, "s3cret", now), true);
  assert.equal(await verifySessionCookie(cookie, "other", now), false);
  assert.equal(await verifySessionCookie(`${cookie.slice(0, -2)}xx`, "s3cret", now), false);
  assert.equal(await verifySessionCookie(cookie, "s3cret", now + 120_000), false);
  const noExp = await signSessionCookie({ sub: "u1" }, "s3cret");
  assert.equal(await verifySessionCookie(noExp, "s3cret", now), false);
});

test("web api: R2 static serving answers a Range with 206 and Content-Range", async () => {
  const env = { ASSETS: fakeR2({ "_next/static/abc/app.js": { body: "0123456789", contentType: "text/javascript" } }) };
  const full = await serveStaticFromR2(env, "/_next/static/abc/app.js", new Request("https://app.test/_next/static/abc/app.js"));
  assert.ok(full);
  assert.equal(full.status, 200);
  assert.equal(full.headers.get("cache-control"), "public, max-age=31536000, immutable");
  assert.equal(await full.text(), "0123456789");
  const part = await serveStaticFromR2(env, "/_next/static/abc/app.js", new Request("https://app.test/x", { headers: { range: "bytes=2-4" } }));
  assert.ok(part);
  assert.equal(part.status, 206);
  assert.equal(part.headers.get("content-range"), "bytes 2-4/10");
  assert.equal(await part.text(), "234");
  assert.equal(await serveStaticFromR2(env, "/_next/static/abc/missing.js"), null);
});

test("web api: root public files are only the listed public/ files", async () => {
  const env = {
    ASSETS: fakeR2({
      "robots.txt": { body: "User-agent: *" },
      "dashboard.html": { body: "<p>secret</p>" },
      "admin.html": { body: "<p>admin</p>" },
      "isr-tag-map.json": { body: "{}" },
    }),
  };
  const manifest = { routes: { static: ["/admin"], ssg: { "/dashboard": "dashboard.html" } }, publicFiles: ["robots.txt"] };
  const robots = await serveRootPublicFromR2(env, "/robots.txt", manifest, undefined);
  assert.equal(await robots?.text(), "User-agent: *");
  for (const p of ["/dashboard.html", "/admin.html", "/isr-tag-map.json"]) {
    assert.equal(await serveRootPublicFromR2(env, p, manifest, undefined), null, p);
  }
});

test("web api: HEAD on a root public file has the headers and no body", async () => {
  const env = { ASSETS: fakeR2({ "robots.txt": { body: "User-agent: *" } }) };
  const head = await serveRootPublicFromR2(env, "/robots.txt", { publicFiles: ["robots.txt"] }, new Request("https://app.test/robots.txt", { method: "HEAD" }));
  assert.ok(head);
  assert.equal(head.status, 200);
  assert.equal(head.body, null);
  assert.equal(head.headers.get("content-length"), "13");
  assert.deepEqual(env.ASSETS.gets, []);
});
