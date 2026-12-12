// @ts-check
import { test } from "node:test";
import assert from "node:assert/strict";
import { serverError, notFound, isNextNotFound, parseNextRedirect, nextHttpErrorStatus, httpErrorResponse, flightErrorDigest } from "./errors.mjs";

/**
 * Capture console.error output (each call joined to one line) during fn.
 *
 * @template T
 * @param {() => T} fn
 * @returns {{ result: T, logged: string[] }}
 */
function captureErrors(fn) {
  /** @type {string[]} */
  const logged = [];
  const orig = console.error;
  console.error = (/** @type {unknown[]} */ ...args) => {
    logged.push(args.map(String).join(" "));
  };
  try {
    return { result: fn(), logged };
  } finally {
    console.error = orig;
  }
}

void test("serverError never sends the stack or message to the client", async () => {
  const err = new Error("db password is hunter2");
  const { result: res, logged } = captureErrors(() => serverError(err, "test"));
  const body = await res.text();
  assert.equal(res.status, 500);
  assert.equal(body, "Internal Server Error");
  assert.ok(!body.includes("hunter2"));
  assert.equal(res.headers.get("cache-control"), "no-store");
  assert.equal(res.headers.get("content-type"), "text/plain; charset=utf-8");
  const id = res.headers.get("x-nextdeploy-error-id");
  assert.ok(id, "error id header is set");
  // Full detail goes to the log, tagged with the same id and the context.
  assert.ok(logged.some((l) => l.includes(id) && l.includes("hunter2") && l.includes("[test]")));
});

void test("serverError gives every error its own id and defaults the context", () => {
  const { result: a, logged } = captureErrors(() => serverError(new Error("a")));
  const { result: b } = captureErrors(() => serverError(new Error("b")));
  assert.notEqual(a.headers.get("x-nextdeploy-error-id"), b.headers.get("x-nextdeploy-error-id"));
  assert.ok(logged.some((l) => l.startsWith("[nextcompile]")));
});

// Bug: String(err) throws for a value with no string form (a null-prototype
// object), so serverError itself threw instead of returning the 500.
void test("serverError survives any thrown value", () => {
  const values = [Object.create(null), "plain string", 42, null, undefined, { toString: () => { throw new Error("no"); } }];
  for (const v of values) {
    const { result: res, logged } = captureErrors(() => serverError(v));
    assert.equal(res.status, 500);
    assert.equal(logged.length, 1);
  }
});

void test("serverError logs a non-Error value as text", () => {
  const { logged } = captureErrors(() => serverError("upstream said no"));
  assert.ok(logged.some((l) => l.includes("upstream said no")));
});

void test("notFound is a plain-text 404", async () => {
  const res = notFound();
  assert.equal(res.status, 404);
  assert.equal(res.headers.get("content-type"), "text/plain; charset=utf-8");
  assert.equal(await res.text(), "Not Found");
});

void test("isNextNotFound reads the digest, the message, or a thrown string", () => {
  assert.equal(isNextNotFound(Object.assign(new Error("x"), { digest: "NEXT_HTTP_ERROR_FALLBACK;404" })), true);
  assert.equal(isNextNotFound(new Error("NEXT_HTTP_ERROR_FALLBACK;404")), true);
  assert.equal(isNextNotFound("NEXT_HTTP_ERROR_FALLBACK;404"), true);
  assert.equal(isNextNotFound(new Error("NEXT_HTTP_ERROR_FALLBACK;403")), false);
  assert.equal(isNextNotFound(null), false);
});

void test("parseNextRedirect reads url, type and status, defaulting what is missing or odd", () => {
  assert.deepEqual(parseNextRedirect({ digest: "NEXT_REDIRECT;replace;/login;308;" }), { url: "/login", type: "replace", status: 308 });
  assert.deepEqual(parseNextRedirect({ digest: "NEXT_REDIRECT;push;/x;299;" }), { url: "/x", type: "push", status: 307 });
  assert.deepEqual(parseNextRedirect(new Error("NEXT_REDIRECT")), { url: "/", type: "push", status: 307 });
  assert.deepEqual(parseNextRedirect({ digest: "NEXT_REDIRECT;push;;303;" }), { url: "/", type: "push", status: 303 });
  assert.equal(parseNextRedirect(new Error("boom")), null);
});

void test("parseNextRedirect keeps a ';' inside the URL and reads the status from the end, like Next", () => {
  // Next: url = split(';').slice(2, -2).join(';'), status = at(-2).
  assert.deepEqual(parseNextRedirect({ digest: "NEXT_REDIRECT;replace;/a;b=1?x=1;308;" }), { url: "/a;b=1?x=1", type: "replace", status: 308 });
  assert.deepEqual(parseNextRedirect({ digest: "NEXT_REDIRECT;push;/search?q=a;b;c;307;" }), { url: "/search?q=a;b;c", type: "push", status: 307 });
});

void test("nextHttpErrorStatus maps notFound / forbidden / unauthorized digests to 404 / 403 / 401", () => {
  assert.equal(nextHttpErrorStatus({ digest: "NEXT_HTTP_ERROR_FALLBACK;404" }), 404);
  assert.equal(nextHttpErrorStatus(Object.assign(new Error("x"), { digest: "NEXT_HTTP_ERROR_FALLBACK;403" })), 403);
  assert.equal(nextHttpErrorStatus(new Error("NEXT_HTTP_ERROR_FALLBACK;401")), 401);
  assert.equal(nextHttpErrorStatus({ digest: "NEXT_HTTP_ERROR_FALLBACK;500" }), null);
  assert.equal(nextHttpErrorStatus(new Error("boom")), null);
  assert.equal(nextHttpErrorStatus(null), null);
});

void test("httpErrorResponse: the text and status of each access fallback", async () => {
  for (const [status, text] of /** @type {const} */ ([[404, "Not Found"], [403, "Forbidden"], [401, "Unauthorized"]])) {
    const res = httpErrorResponse(status);
    assert.equal(res.status, status);
    assert.equal(await res.text(), text);
    assert.equal(res.headers.get("cache-control"), "no-store");
  }
});

void test("flightErrorDigest: Next's digest for an ordinary error, logged with the error, never its message", () => {
  const err = new Error("boom");
  err.stack = "Error: boom\n    at Page (app/page.tsx:3:9)";
  // Reference values from next/dist/compiled/string-hash (Next 16.4.6).
  const { result, logged } = captureErrors(() => flightErrorDigest(err, "test"));
  assert.equal(result, "849238220");
  assert.equal(logged.length, 1);
  assert.ok(logged[0]?.includes("[test] digest 849238220") && logged[0].includes("at Page"));
  assert.equal(captureErrors(() => flightErrorDigest("thrown string")).result, "2866558600");
  // UTF-16 code units, and long input, hash as in Next.
  assert.equal(captureErrors(() => flightErrorDigest("é😀" + "x".repeat(5000))).result, "62306193");
  // No stack: the message alone, as in Next.
  const bare = new Error("thrown string");
  Reflect.deleteProperty(bare, "stack");
  assert.equal(captureErrors(() => flightErrorDigest(bare)).result, "2866558600");
  // A digest the error already carries is kept, and still logged.
  const carried = captureErrors(() => flightErrorDigest(Object.assign(new Error("x"), { digest: "123" })));
  assert.equal(carried.result, "123");
  assert.equal(carried.logged.length, 1);
});

void test("flightErrorDigest: control flow and Next's signals keep their digest unlogged; a disconnect is ignored", () => {
  const cases = /** @type {const} */ ([
    [Object.assign(new Error("x"), { digest: "NEXT_REDIRECT;push;/x;307;" }), "NEXT_REDIRECT;push;/x;307;"],
    [new Error("NEXT_HTTP_ERROR_FALLBACK;404"), "NEXT_HTTP_ERROR_FALLBACK;404"],
    ["NEXT_HTTP_ERROR_FALLBACK;401", "NEXT_HTTP_ERROR_FALLBACK;401"],
    [Object.assign(new Error("x"), { digest: "BAILOUT_TO_CLIENT_SIDE_RENDERING" }), "BAILOUT_TO_CLIENT_SIDE_RENDERING"],
    [Object.assign(new Error("x"), { digest: "DYNAMIC_SERVER_USAGE" }), "DYNAMIC_SERVER_USAGE"],
    [Object.assign(new Error("gone"), { name: "AbortError" }), undefined],
  ]);
  for (const [err, want] of cases) {
    const { result, logged } = captureErrors(() => flightErrorDigest(err));
    assert.equal(result, want);
    assert.equal(logged.length, 0);
  }
});
