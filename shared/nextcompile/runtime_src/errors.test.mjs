import { test } from "node:test";
import assert from "node:assert/strict";
import { serverError } from "./errors.mjs";

test("serverError never sends the stack or message to the client", async () => {
  const err = new Error("db password is hunter2");
  const logged = [];
  const orig = console.error;
  console.error = (...args) => logged.push(args.join(" "));
  try {
    const res = serverError(err, "test");
    const body = await res.text();
    assert.equal(res.status, 500);
    assert.equal(body, "Internal Server Error");
    assert.ok(!body.includes("hunter2"));
    assert.equal(res.headers.get("cache-control"), "no-store");
    const id = res.headers.get("x-nextdeploy-error-id");
    assert.ok(id, "error id header is set");
    // Full detail goes to the log, tagged with the same id.
    assert.ok(logged.some((l) => l.includes(id) && l.includes("hunter2")));
  } finally {
    console.error = orig;
  }
});
