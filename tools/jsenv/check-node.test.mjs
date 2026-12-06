// @ts-check
import { test } from "node:test";
import assert from "node:assert/strict";
import { REQUIRED_NODE, checkNode, compareVersions } from "./check-node.mjs";

test("compareVersions orders numerically, not lexically", () => {
  assert.ok(compareVersions("26.14.0", "26.9.0") > 0);
  assert.ok(compareVersions("v20.20.2", "26.14.0") < 0);
  assert.equal(compareVersions("26.14", "26.14.0"), 0);
});

test("checkNode is silent on the required version and newer", () => {
  const out = /** @type {string[]} */ ([]);
  assert.equal(checkNode(REQUIRED_NODE, (s) => out.push(s)), 0);
  assert.equal(checkNode("27.0.0", (s) => out.push(s)), 0);
  assert.deepEqual(out, []);
});

test("checkNode fails loudly on older Node, naming both versions and the fix", () => {
  const out = /** @type {string[]} */ ([]);
  assert.equal(checkNode("20.20.2", (s) => out.push(s)), 1);
  const msg = out.join("");
  assert.match(msg, /OUTDATED NODE/);
  assert.match(msg, /v20\.20\.2/);
  assert.ok(msg.includes(`nvm install ${REQUIRED_NODE}`));
});
