// @ts-check
// Proves: every shipped runtime module loads at top level inside workerd, and
// the list was built from the filesystem (so new modules are covered without
// touching the harness).
import assert from "node:assert/strict";
import { expected, modules } from "../all_imports.mjs";
import { test } from "../t.mjs";

test("imports: every runtime_src module evaluates at top level in workerd", () => {
  assert.ok(expected.length > 0, "the generated import list is empty");
  assert.deepEqual(Object.keys(modules).sort(), [...expected].sort());
  for (const [name, ns] of Object.entries(modules)) {
    assert.equal(typeof ns, "object", name);
    assert.ok(Object.keys(ns).length > 0, `${name} has no exports`);
  }
});

test("imports: workerd forbids code generation from strings (lesson 2)", () => {
  // Guards the premise of the import test: if eval ever worked here, a module
  // that relies on it would pass this suite and still fail in production.
  assert.throws(() => (0, eval)("1+1"), EvalError);
  assert.throws(() => new Function("return 1"), EvalError);
});
