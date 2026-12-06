// @ts-check
import { test } from "node:test";
import assert from "node:assert/strict";
import { serverError, notFound } from "./errors.mjs";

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
