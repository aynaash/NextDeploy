// @ts-check
import { test } from "node:test";
import assert from "node:assert/strict";
import { mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import { SLACK_FILE, STALE_TOL, bump, compare, listRuntimeFiles, main, mergeLineBranches, parseLcov, pct, toBaseline } from "./jscovratchet.mjs";

/**
 * @param {string} file
 * @param {number} lf
 * @param {number} lh
 * @param {number} brf
 * @param {number} brh
 */
const rec = (file, lf, lh, brf, brh) => `TN:\nSF:${file}\nDA:1,1\nLF:${String(lf)}\nLH:${String(lh)}\nBRF:${String(brf)}\nBRH:${String(brh)}\nend_of_record\n`;

test("pct rounds to 2 decimals and treats nothing-to-cover as 100", () => {
  assert.equal(pct(1, 3), 33.33);
  assert.equal(pct(2, 3), 66.67);
  assert.equal(pct(0, 0), 100);
  assert.equal(pct(0, 5), 0);
});

test("parseLcov reads per-file counts and relativizes absolute paths", () => {
  const text = rec("/repo/a.mjs", 10, 5, 4, 1) + rec("b/c.mjs", 2, 2, 0, 0) + "garbage line\n";
  assert.deepEqual(parseLcov(text, "/repo"), {
    "a.mjs": { lf: 10, lh: 5, brf: 4, brh: 1 },
    "b/c.mjs": { lf: 2, lh: 2, brf: 0, brh: 0 },
  });
});

test("parseLcov merges several records for one file by line and branch", () => {
  // Two module instances of x.mjs: each hit a different line and branch.
  const one = "SF:/repo/x.mjs\nDA:1,3\nDA:2,0\nDA:3,0\nBRDA:1,0,0,2\nBRDA:1,0,1,0\nLF:3\nLH:1\nBRF:2\nBRH:1\nend_of_record\n";
  const two = "SF:/repo/x.mjs\nDA:1,0\nDA:2,5\nDA:3,0\nBRDA:1,0,0,0\nBRDA:1,0,1,-\nLF:3\nLH:1\nBRF:2\nBRH:0\nend_of_record\n";
  // Before the merge, the last record won: 1/3 lines, 0/2 branches.
  assert.deepEqual(parseLcov(one + two, "/repo"), { "x.mjs": { lf: 3, lh: 2, brf: 2, brh: 1 } });
  assert.deepEqual(parseLcov(two + one, "/repo"), { "x.mjs": { lf: 3, lh: 2, brf: 2, brh: 1 } });
});

test("parseLcov merges branches by line, since V8 block ids differ between records", () => {
  // The same two branches on line 9, reported under different block ids.
  const one = "SF:/repo/y.mjs\nDA:9,1\nBRDA:9,0,0,1\nBRDA:9,1,0,0\nend_of_record\n";
  const two = "SF:/repo/y.mjs\nDA:9,1\nBRDA:9,4,0,1\nBRDA:9,5,0,0\nBRDA:12,6,0,1\nend_of_record\n";
  assert.deepEqual(parseLcov(one + two, "/repo"), { "y.mjs": { lf: 1, lh: 1, brf: 3, brh: 2 } });
});

test("parseLcov unions hits by position when records agree on a line's branches", () => {
  // Each instance took a different arm of the same two-way branch on line 5:
  // both arms are covered. Taking the most hit by any one record said 1 of 2.
  const one = "SF:/repo/z.mjs\nDA:5,1\nBRDA:5,0,0,3\nBRDA:5,1,0,0\nend_of_record\n";
  const two = "SF:/repo/z.mjs\nDA:5,1\nBRDA:5,7,0,0\nBRDA:5,8,0,2\nend_of_record\n";
  assert.deepEqual(parseLcov(one + two, "/repo"), { "z.mjs": { lf: 1, lh: 1, brf: 2, brh: 2 } });
});

test("parseLcov falls back to the most found and most hit when records disagree on a line", () => {
  // V8 left a block out of the second record (its count equalled its
  // parent's), so positions on line 5 can't be matched.
  const one = "SF:/repo/z.mjs\nDA:5,1\nBRDA:5,0,0,3\nBRDA:5,1,0,0\nBRDA:5,2,0,0\nend_of_record\n";
  const two = "SF:/repo/z.mjs\nDA:5,1\nBRDA:5,0,0,2\nBRDA:5,1,0,2\nend_of_record\n";
  assert.deepEqual(parseLcov(one + two, "/repo"), { "z.mjs": { lf: 1, lh: 1, brf: 3, brh: 2 } });
});

test("parseLcov gives the same result for every record order", () => {
  const recs = [
    "SF:/repo/w.mjs\nDA:1,1\nDA:2,0\nBRDA:1,0,0,1\nBRDA:1,1,0,0\nBRDA:2,2,0,0\nend_of_record\n",
    "SF:/repo/w.mjs\nDA:1,0\nDA:2,4\nBRDA:1,0,0,0\nBRDA:1,1,0,1\nend_of_record\n",
    "SF:/repo/w.mjs\nDA:1,1\nDA:2,0\nBRDA:1,0,0,0\nBRDA:1,1,0,0\nBRDA:1,2,0,1\nBRDA:2,3,0,-\nend_of_record\n",
    "SF:/repo/other.mjs\nDA:1,1\nBRDA:1,0,0,1\nLF:1\nLH:1\nBRF:1\nBRH:1\nend_of_record\n",
  ];
  /** @param {string[]} a @returns {string[][]} */
  const perms = (a) => (a.length <= 1 ? [a] : a.flatMap((x, i) => perms([...a.slice(0, i), ...a.slice(i + 1)]).map((p) => [x, ...p])));
  const results = new Set(perms(recs).map((order) => JSON.stringify(parseLcov(order.join(""), "/repo"))));
  assert.equal(results.size, 1);
  // Line 1: the records disagree (2, 2 and 3 branches), so 3 found and 1 hit
  // (the most any one record hit). Line 2: 1 found, never hit.
  assert.deepEqual(JSON.parse([...results][0] ?? "{}"), {
    "w.mjs": { lf: 2, lh: 2, brf: 4, brh: 1 },
    "other.mjs": { lf: 1, lh: 1, brf: 1, brh: 1 },
  });
});

test("mergeLineBranches: positional OR on agreement, max on disagreement", () => {
  assert.deepEqual(mergeLineBranches([[true, false, false], [false, false, true]]), { found: 3, hit: 2 });
  assert.deepEqual(mergeLineBranches([[true, false], [true, true, false]]), { found: 3, hit: 2 });
  assert.deepEqual(mergeLineBranches([[false]]), { found: 1, hit: 0 });
  assert.deepEqual(mergeLineBranches([]), { found: 0, hit: 0 });
});

test("toBaseline computes per-file and total percentages", () => {
  const b = toBaseline({ "a.mjs": { lf: 10, lh: 5, brf: 4, brh: 1 }, "b.mjs": { lf: 10, lh: 10, brf: 0, brh: 0 } });
  assert.deepEqual(b.files["a.mjs"], { lines: 50, branches: 25 });
  assert.deepEqual(b.files["b.mjs"], { lines: 100, branches: 100 });
  assert.deepEqual(b.total, { lines: 75, branches: 25 });
});

/**
 * @param {Record<string, [number, number]>} files
 * @param {[number, number]} [total]
 * @returns {import("./jscovratchet.mjs").Baseline}
 */
function bl(files, total = [50, 50]) {
  /** @type {Record<string, { lines: number, branches: number }>} */
  const f = {};
  for (const [k, [l, b]] of Object.entries(files)) f[k] = { lines: l, branches: b };
  return { total: { lines: total[0], branches: total[1] }, files: f };
}

test("compare: a drop beyond the slack is a regression, within it is fine", () => {
  const base = bl({ "a.mjs": [80, 60] });
  assert.deepEqual(compare(base, bl({ "a.mjs": [80 - SLACK_FILE / 2, 60] }), ["a.mjs"]), { regressions: [], stale: [] });
  const r = compare(base, bl({ "a.mjs": [70, 60] }), ["a.mjs"]);
  assert.equal(r.regressions.length, 1);
  assert.ok(r.regressions[0]?.startsWith("a.mjs lines"));
  const br = compare(base, bl({ "a.mjs": [80, 50] }), ["a.mjs"]);
  assert.ok(br.regressions[0]?.startsWith("a.mjs branches"));
});

test("compare: total drops count too", () => {
  const r = compare(bl({}, [70, 70]), bl({}, [60, 70]), []);
  assert.deepEqual(r.regressions, ["total lines: 70.00% -> 60.00%"]);
});

test("compare: a new untested runtime file fails; a new tested one asks for a bump", () => {
  const base = bl({});
  const untested = compare(base, bl({ "new.mjs": [0, 100] }), ["new.mjs"]);
  assert.equal(untested.regressions.length, 1);
  const tested = compare(base, bl({ "new.mjs": [40, 100] }), ["new.mjs"]);
  assert.equal(tested.regressions.length, 0);
  assert.equal(tested.stale.length, 1);
});

test("compare: a runtime file on disk with no coverage data at all fails", () => {
  const r = compare(bl({}), bl({}), ["ghost.mjs"]);
  assert.equal(r.regressions.length, 1);
  assert.ok(r.regressions[0]?.startsWith("ghost.mjs"));
});

test("compare: an untested file already in the baseline is not a new failure", () => {
  assert.deepEqual(compare(bl({ "old.mjs": [0, 100] }), bl({ "old.mjs": [0, 100] }), ["old.mjs"]), { regressions: [], stale: [] });
});

test("compare: coverage running ahead and vanished files are stale", () => {
  const r = compare(bl({ "a.mjs": [50, 50], "gone.mjs": [10, 10] }), bl({ "a.mjs": [50 + STALE_TOL + 1, 50] }), ["a.mjs"]);
  assert.equal(r.regressions.length, 0);
  assert.equal(r.stale.length, 2);
});

test("bump raises, never lowers, adds new files and drops vanished ones", () => {
  const next = bump(bl({ "a.mjs": [80, 60], "gone.mjs": [1, 1] }, [70, 70]), bl({ "a.mjs": [70, 90], "new.mjs": [5, 5] }, [60, 80]));
  assert.deepEqual(next, bl({ "a.mjs": [80, 90], "new.mjs": [5, 5] }, [70, 80]));
});

test("listRuntimeFiles lists shipped files only", () => {
  const dir = mkdtempSync(path.join(tmpdir(), "jscov-"));
  try {
    for (const f of [
      "shared/nextcompile/runtime_src/a.mjs",
      "shared/nextcompile/runtime_src/a.test.mjs",
      "shared/nextcompile/runtime_src/x.dev.mjs",
      "shared/nextcompile/runtime_src/sub/b.mjs",
      "shared/nextcompile/runtime_src/vendor/react/index.mjs",
      "internal/packaging/runtime/bridge.js",
      "internal/packaging/runtime/bridge.test.js",
      "internal/packaging/runtime/bridge.kumo.test.js",
    ]) {
      mkdirSync(path.dirname(path.join(dir, f)), { recursive: true });
      writeFileSync(path.join(dir, f), "");
    }
    assert.deepEqual(listRuntimeFiles(dir), [
      "internal/packaging/runtime/bridge.js",
      "shared/nextcompile/runtime_src/a.mjs",
      "shared/nextcompile/runtime_src/sub/b.mjs",
    ]);
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});

test("main: record, check passes, check fails on a drop, bump raises after a gain", () => {
  const dir = mkdtempSync(path.join(tmpdir(), "jscov-main-"));
  try {
    mkdirSync(path.join(dir, "shared/nextcompile/runtime_src"), { recursive: true });
    writeFileSync(path.join(dir, "shared/nextcompile/runtime_src/a.mjs"), "");
    const out = /** @type {string[]} */ ([]);
    const io = { cwd: dir, stdout: (/** @type {string} */ s) => { out.push(s); }, stderr: (/** @type {string} */ s) => { out.push(s); } };
    const lcov = (/** @type {number} */ lh) => {
      mkdirSync(path.join(dir, "coverage"), { recursive: true });
      writeFileSync(path.join(dir, "coverage/js-lcov.info"), rec(path.join(dir, "shared/nextcompile/runtime_src/a.mjs"), 10, lh, 2, 1));
    };
    assert.equal(main(["check"], io), 1, "check without coverage must fail");
    lcov(5);
    assert.equal(main(["check"], io), 1, "check without a baseline must fail");
    assert.equal(main(["record"], io), 0);
    assert.equal(main(["check"], io), 0);
    lcov(3);
    assert.equal(main(["check"], io), 1);
    assert.equal(main(["bump"], io), 0);
    assert.equal(JSON.parse(readFileSync(path.join(dir, ".js-coverage-baseline.json"), "utf8")).files["shared/nextcompile/runtime_src/a.mjs"].lines, 50);
    lcov(9);
    assert.equal(main(["check"], io), 1, "stale baseline must fail");
    assert.equal(main(["bump"], io), 0);
    assert.equal(main(["check"], io), 0);
    assert.equal(main(["bogus"], io), 2);
    assert.equal(main(["check", "--nope", "x"], io), 2);
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});
