// @ts-check
import { test } from "node:test";
import assert from "node:assert/strict";
import { mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import { bump, compare, countEslint, countTsc, main, merge } from "./jsratchet.mjs";

const root = "/repo";
const eslintJSON = JSON.stringify([
  { filePath: "/repo/a.mjs", messages: [{ ruleId: "no-undef" }, { ruleId: "no-undef" }, { ruleId: null }] },
  { filePath: "/repo/b.js", messages: [] },
]);
const tscText = [
  "a.mjs(1,2): error TS7006: Parameter 'x' implicitly has an 'any' type.",
  "  continuation line that is not an error",
  "c.mjs(3,4): error TS2339: Property 'y' does not exist.",
  "error TS5083: Cannot read file.",
].join("\n");

test("counts eslint findings per file and rule, relative to root", () => {
  assert.deepEqual(countEslint(eslintJSON, root), { "a.mjs": { "no-undef": 2, "eslint/parse-error": 1 } });
});

test("counts tsc errors per file and code, including global errors", () => {
  assert.deepEqual(countTsc(tscText), {
    "a.mjs": { "tsc/TS7006": 1 },
    "c.mjs": { "tsc/TS2339": 1 },
    "<global>": { "tsc/TS5083": 1 },
  });
});

test("countTsc refuses output that is not tsc findings (tsc did not run)", () => {
  // What js-tsc.txt holds when typescript-7 is missing: a Node error, which
  // matches neither finding pattern and used to count as zero findings.
  const crash = [
    "node:internal/modules/cjs/loader:1386",
    "  throw err;",
    "Error: Cannot find module '/repo/node_modules/typescript-7/bin/tsc'",
  ].join("\n");
  assert.throws(() => countTsc(crash), /not tsc output/);
});

test("countTsc accepts empty output (a clean run)", () => {
  assert.deepEqual(countTsc(""), {});
  assert.deepEqual(countTsc("\n"), {});
});

test("merge sums counts and totals", () => {
  const m = merge(countEslint(eslintJSON, root), countTsc(tscText));
  assert.equal(m.total, 6);
  assert.equal(m.files["a.mjs"]?.["tsc/TS7006"], 1);
});

test("compare reports rises and falls separately", () => {
  const base = merge({ "a.mjs": { r: 2, s: 1 } });
  const cur = merge({ "a.mjs": { r: 1, t: 1 } });
  assert.deepEqual(compare(base, cur), {
    rose: ["a.mjs t: 0 -> 1"],
    fell: ["a.mjs r: 2 -> 1", "a.mjs s: 1 -> 0"],
  });
});

test("bump lowers but never raises", () => {
  const base = merge({ "a.mjs": { r: 2, s: 1 } });
  const cur = merge({ "a.mjs": { r: 5 }, "new.mjs": { q: 1 } });
  assert.deepEqual(bump(base, cur), { total: 2, files: { "a.mjs": { r: 2 } } });
});

test("main: record, check passes, check fails on a rise, bump after a fall", () => {
  const dir = mkdtempSync(path.join(tmpdir(), "jsratchet-"));
  const out = /** @type {string[]} */ ([]);
  const io = { cwd: dir, stdout: (/** @type {string} */ s) => out.push(s), stderr: (/** @type {string} */ s) => out.push(s) };
  const lint = (/** @type {number} */ n) =>
    writeFileSync(path.join(dir, "js-lint.json"), JSON.stringify([{ filePath: path.join(dir, "a.mjs"), messages: Array.from({ length: n }, () => ({ ruleId: "r" })) }]));
  writeFileSync(path.join(dir, "js-tsc.txt"), "");

  lint(2);
  assert.equal(main(["record"], io), 0);
  assert.equal(main(["check"], io), 0);
  lint(3);
  assert.equal(main(["check"], io), 1);
  lint(1);
  assert.equal(main(["check"], io), 1, "an unrecorded fall must fail so the baseline gets lowered");
  assert.equal(main(["bump"], io), 0);
  assert.equal(JSON.parse(readFileSync(path.join(dir, ".js-lint-baseline.json"), "utf8")).total, 1);
  assert.equal(main(["check"], io), 0);
});

test("main: usage and bad flags exit 2", () => {
  const io = { cwd: "/", stdout: () => undefined, stderr: () => undefined };
  assert.equal(main(["--bogus", "x"], io), 2);
  assert.equal(main(["check", "--nope", "x"], io), 2);
});

test("main: a tsc that did not run or a missing ESLint report fails the check", () => {
  const dir = mkdtempSync(path.join(tmpdir(), "jsratchet-"));
  const err = /** @type {string[]} */ ([]);
  const io = { cwd: dir, stdout: () => undefined, stderr: (/** @type {string} */ s) => err.push(s) };
  writeFileSync(path.join(dir, ".js-lint-baseline.json"), JSON.stringify({ total: 0, files: {} }));
  writeFileSync(path.join(dir, "js-lint.json"), "[]");
  writeFileSync(path.join(dir, "js-tsc.txt"), "Error: Cannot find module 'typescript-7/bin/tsc'\n");
  assert.equal(main(["check"], io), 1);
  assert.match(err.join(""), /tsc did not run/);

  writeFileSync(path.join(dir, "js-tsc.txt"), "");
  rmSync(path.join(dir, "js-lint.json"));
  assert.equal(main(["check"], io), 1, "ESLint crashed before writing its report");
});
