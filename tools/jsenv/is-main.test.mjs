// @ts-check
import { test } from "node:test";
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { mkdtempSync, mkdirSync, rmSync, symlinkSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import { pathToFileURL } from "node:url";

const isMainURL = pathToFileURL(path.join(import.meta.dirname, "is-main.mjs")).href;

/**
 * Run a script that prints whether isMain says it was run directly.
 * @param {string} dir where the script lives
 * @param {string} [runFrom] the path node is given, when it differs
 * @returns {string}
 */
function runScript(dir, runFrom) {
  const file = path.join(dir, "probe.mjs");
  writeFileSync(file, `import { isMain } from ${JSON.stringify(isMainURL)};\nprocess.stdout.write(String(isMain(import.meta.url)));\n`);
  return execFileSync(process.execPath, [runFrom ?? file], { encoding: "utf8" });
}

test("isMain is true for a script run directly from a plain path", (t) => {
  const root = mkdtempSync(path.join(tmpdir(), "ismain-"));
  t.after(() => rmSync(root, { recursive: true, force: true }));
  assert.equal(runScript(root), "true");
});

test("isMain is true when the path has a space (the file URL has %20)", (t) => {
  const root = mkdtempSync(path.join(tmpdir(), "ismain-"));
  t.after(() => rmSync(root, { recursive: true, force: true }));
  const dir = path.join(root, "sp ace");
  mkdirSync(dir);
  assert.equal(runScript(dir), "true");
});

test("isMain is true when run through a symlinked folder", (t) => {
  const root = mkdtempSync(path.join(tmpdir(), "ismain-"));
  t.after(() => rmSync(root, { recursive: true, force: true }));
  const real = path.join(root, "real");
  mkdirSync(real);
  symlinkSync(real, path.join(root, "link"));
  runScript(real);
  assert.equal(execFileSync(process.execPath, [path.join(root, "link", "probe.mjs")], { encoding: "utf8" }), "true");
});

test("isMain is false for an imported module", async () => {
  const { isMain } = await import("./is-main.mjs");
  assert.equal(isMain(import.meta.url, path.join(tmpdir(), "something-else.mjs")), false);
  assert.equal(isMain(import.meta.url, ""), false);
});
