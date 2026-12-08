// @ts-check
import { test } from "node:test";
import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import { mkdirSync, mkdtempSync, readFileSync, realpathSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import { pathToFileURL } from "node:url";
import { buildLcov, fileCoverage, lcovRecord, readCoverageDir, sourceLines } from "./v8lcov.mjs";

/** @typedef {import("./v8lcov.mjs").V8Function} V8Function */

// function f(x) { if (x) { a } else { b } } with V8-style ranges.
const SRC = ["function f(x) {", "  if (x) {", "    return 1;", "  }", "  return 2;", "}", "f(1);", ""].join("\n");
const fnStart = SRC.indexOf("function f");
const fnEnd = SRC.indexOf("}\nf(1)") + 1;
const thenStart = SRC.indexOf("{\n    return 1");
const thenEnd = SRC.indexOf("}\n  return 2") + 1;
// The code after the if: V8 reports it as its own block when its count
// differs from the function's.
const afterStart = thenEnd;

/**
 * @param {number} top
 * @param {V8Function} [f]
 * @returns {V8Function[]}
 */
const script = (top, f) => [{ functionName: "", isBlockCoverage: true, ranges: [{ startOffset: 0, endOffset: SRC.length, count: top }] }, ...(f ? [f] : [])];

/**
 * @param {number} calls
 * @param {{ then?: number, after?: number }} blocks counts of the blocks V8 reported
 * @returns {V8Function}
 */
function f(calls, blocks) {
  const ranges = [{ startOffset: fnStart, endOffset: fnEnd, count: calls }];
  if (blocks.then !== undefined) ranges.push({ startOffset: thenStart, endOffset: thenEnd, count: blocks.then });
  if (blocks.after !== undefined) ranges.push({ startOffset: afterStart, endOffset: fnEnd, count: blocks.after });
  return { functionName: "f", isBlockCoverage: true, ranges };
}

/**
 * @template T
 * @param {T[]} a
 * @returns {T[][]}
 */
function perms(a) {
  if (a.length <= 1) return [a];
  return a.flatMap((x, i) => perms([...a.slice(0, i), ...a.slice(i + 1)]).map((p) => [x, ...p]));
}

test("sourceLines splits like Node: offsets, CRLF, empty lines, ignore comments", () => {
  const lines = sourceLines("a\r\n\nb /* node:coverage ignore next */\nc\n/* node:coverage disable */\nd\n/* node:coverage enable */\ne");
  assert.deepEqual(
    lines.map((l) => [l.line, l.start, l.end, l.empty, l.ignore]),
    [
      [1, 0, 1, false, false],
      [2, 3, 3, true, false],
      [3, 4, 37, false, false],
      [4, 38, 39, false, true],
      [5, 40, 67, false, false],
      [6, 68, 69, false, true],
      // The enable comment's own line is still inside the disabled stretch.
      [7, 70, 96, false, true],
      [8, 97, 98, false, false],
    ],
  );
});

test("fileCoverage: one instance counts lines and branches like Node's reporter", () => {
  // f(1) once: the then-block ran, the code after the if didn't.
  const c = fileCoverage(SRC, [script(1, f(1, { after: 0 }))]);
  assert.deepEqual(c.branches, [
    { line: 1, count: 1 },
    { line: 1, count: 1 },
    { line: 4, count: 0 },
  ]);
  assert.equal(c.brf, 3);
  assert.equal(c.brh, 2);
  assert.equal(c.lf, 7, "LF is every line, as in Node's lcov");
  assert.deepEqual(
    c.lines.filter((l) => l.count === 0).map((l) => l.line),
    [5, 6],
  );
});

test("fileCoverage: a block an instance left out takes that instance's parent count", () => {
  // Instance A: f(0) once, so the then-block is 0. Instance B: f(1) three
  // times; V8 drops the then-block (count 3 = the function's) and reports
  // the code after the if at 0. Summed: then 3, after 1, both covered.
  const a = script(1, f(1, { then: 0 }));
  const b = script(1, f(3, { after: 0 }));
  const c = fileCoverage(SRC, [a, b]);
  assert.equal(c.brf, 4);
  assert.equal(c.brh, 4);
  assert.deepEqual(
    c.lines.filter((l) => l.count === 0),
    [],
  );
});

test("fileCoverage: an uncovered block survives whatever the instance order", () => {
  // The bug in Node's merge: the code after the if is 0 in the one instance
  // that called f, and the other instances never ran f at all (function-level
  // range only, or no entry for f). Node kept or dropped that block depending
  // on which process file it read last.
  const ran = script(1, f(2, { after: 0 }));
  const loadedOnly = script(1, { functionName: "f", isBlockCoverage: false, ranges: [{ startOffset: fnStart, endOffset: fnEnd, count: 0 }] });
  const noEntry = script(1);
  const results = new Set(perms([ran, loadedOnly, noEntry, structuredClone(noEntry)]).map((order) => JSON.stringify(fileCoverage(SRC, order))));
  assert.equal(results.size, 1);
  const c = /** @type {import("./v8lcov.mjs").FileCoverage} */ (JSON.parse([...results][0] ?? "{}"));
  assert.equal(c.brf, 3);
  assert.equal(c.brh, 2, "the code after the if never ran in any instance");
});

test("fileCoverage: a file nothing loaded is all uncovered with no branches", () => {
  const c = fileCoverage(SRC, []);
  assert.equal(c.lh, 0);
  assert.equal(c.lf, 7);
  assert.equal(c.brf, 0);
});

test("fileCoverage: node:coverage ignore makes an untaken branch count as covered", () => {
  const coverage = (/** @type {string} */ src) => {
    const thenS = src.indexOf("{\n    return 1");
    const thenE = src.indexOf("}\n  return 2") + 1;
    return fileCoverage(src, [
      [
        { functionName: "", isBlockCoverage: true, ranges: [{ startOffset: 0, endOffset: src.length, count: 1 }] },
        { functionName: "f", isBlockCoverage: true, ranges: [{ startOffset: 0, endOffset: src.indexOf("}\nf(1)") + 1, count: 1 }, { startOffset: thenS, endOffset: thenE, count: 0 }] },
      ],
    ]);
  };
  const plain = coverage(SRC);
  assert.ok(plain.brh < plain.brf, "without the comment the untaken branch is a miss");
  const c = coverage(SRC.replace("  if (x) {", "  /* node:coverage ignore next 3 */\n  if (x) {"));
  assert.equal(c.brh, c.brf);
  assert.equal(c.lh, c.lf);
});

test("lcovRecord writes what jscovratchet reads", () => {
  const c = fileCoverage(SRC, [script(1, f(1, { after: 0 }))]);
  const rec = lcovRecord("a.mjs", c);
  assert.ok(rec.startsWith("TN:\nSF:a.mjs\nBRDA:1,0,0,1\n"));
  assert.ok(rec.includes("BRF:3\nBRH:2\n"));
  assert.ok(rec.includes("DA:5,0\n"));
  assert.ok(rec.endsWith("LH:5\nLF:7\nend_of_record\n"));
});

test("buildLcov: one record per in-scope file, query-string instances merged, sorted", () => {
  const cwd = "/repo";
  const url = (/** @type {string} */ rel, q = "") => pathToFileURL(path.join(cwd, rel)).href + q;
  const { lcov, files } = buildLcov({
    processes: [
      [
        { url: url("src/b.mjs"), functions: script(1, f(1, { after: 0 })) },
        { url: url("src/b.mjs", "?fresh=1"), functions: script(1, f(1, { then: 0 })) },
        { url: url("src/b.test.mjs"), functions: script(1) },
        { url: "node:fs", functions: script(1) },
      ],
      [{ url: url("elsewhere/c.mjs"), functions: script(1) }],
    ],
    cwd,
    include: ["src/**/*.mjs"],
    exclude: ["**/*.test.mjs"],
    alsoFiles: ["src/a.mjs", "src/b.mjs", "src/a.test.mjs"],
    read: () => SRC,
  });
  assert.deepEqual(Object.keys(files), ["src/a.mjs", "src/b.mjs"]);
  assert.equal(files["src/a.mjs"]?.lh, 0, "never loaded");
  assert.equal(files["src/b.mjs"]?.brh, files["src/b.mjs"]?.brf, "each instance took one arm; merged, both are covered");
  assert.deepEqual([...lcov.matchAll(/^SF:(.*)$/gm)].map((m) => m[1]), ["src/a.mjs", "src/b.mjs"]);
});

test("end to end: raw coverage from two node processes merges into both arms", () => {
  // realpath: V8 reports resolved paths (macOS tmpdir is behind a symlink).
  const dir = realpathSync(mkdtempSync(path.join(tmpdir(), "v8lcov-")));
  try {
    const cov = path.join(dir, "cov");
    mkdirSync(cov);
    writeFileSync(path.join(dir, "m.mjs"), SRC.replace("f(1);\n", "f(Number(process.argv[2]));\n"));
    for (const arg of ["0", "1"]) {
      const r = spawnSync(process.execPath, [path.join(dir, "m.mjs"), arg], { env: { ...process.env, NODE_V8_COVERAGE: cov } });
      assert.equal(r.status, 0);
    }
    const processes = readCoverageDir(cov);
    assert.equal(processes.length, 2);
    const { files } = buildLcov({ processes, cwd: dir, include: ["*.mjs"], exclude: [], alsoFiles: [], read: (rel) => readFileSync(path.join(dir, rel), "utf8") });
    const m = files["m.mjs"];
    assert.ok(m);
    assert.equal(m.brh, m.brf);
    assert.equal(m.lh, m.lf);
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});
