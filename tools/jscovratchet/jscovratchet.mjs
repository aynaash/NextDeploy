#!/usr/bin/env node
// @ts-check
// jscovratchet keeps JS runtime test coverage moving one way: up. It is the JS
// counterpart of tools/covratchet, per file instead of per package.
//
//   jscovratchet check   fail if any file (or the total) lost line or branch
//                        coverage, if a shipped runtime file has no coverage
//                        and no baseline entry (a new untested file), or if
//                        coverage ran ahead of the baseline (run bump)
//   jscovratchet bump    raise .js-coverage-baseline.json to current coverage;
//                        never lowers a value, drops files that are gone
//   jscovratchet record  overwrite the baseline with current coverage, up or
//                        down. Only for a deliberate reset (e.g. after merging
//                        branches that each bumped), never to pass a check
//
// Input: the lcov file `npm run test:coverage` writes (coverage/js-lcov.info).
// Shipped runtime files are every non-test .mjs under runtime_src (minus the
// build-time vendor/ dir) and every non-test .js in internal/packaging/runtime.
import { existsSync, readFileSync, readdirSync, writeFileSync } from "node:fs";
import path from "node:path";
import { isMain } from "../jsenv/is-main.mjs";

/** @typedef {{ lines: number, branches: number }} FileCov percentages, 2 decimals */
/** @typedef {{ total: FileCov, files: Record<string, FileCov> }} Baseline */
/** @typedef {{ lf: number, lh: number, brf: number, brh: number }} Counts */

// A drop smaller than the slack doesn't fail; bump never lowers a value, so
// drift can never add up past one slack. STALE_TOL is how far coverage may run
// ahead before check demands a bump, which keeps the floor rising.
export const SLACK_FILE = 0.5;
export const SLACK_TOTAL = 0.1;
export const STALE_TOL = 1.0;

export const RUNTIME_DIRS = [
  { dir: "shared/nextcompile/runtime_src", ext: ".mjs" },
  { dir: "internal/packaging/runtime", ext: ".js" },
  { dir: "cli/internal/cachehandler", ext: ".cjs" },
];

/**
 * @param {number} hit
 * @param {number} found
 * @returns {number}
 */
export function pct(hit, found) {
  if (found === 0) return 100;
  return Math.round((hit / found) * 10000) / 100;
}

/**
 * Parse lcov into per-file counts. Paths are made relative to root.
 *
 * A file can appear in several records (one per module instance: a test that
 * imports a fresh copy, or a separate test process). `npm run test:coverage`
 * writes one record per file (tools/jstest/v8lcov.mjs merges the raw V8 data
 * by source offset, which is exact), but an lcov from elsewhere, such as
 * `node --test --experimental-test-coverage`, can carry several, and only
 * lines survive in lcov, so the merge here is by source line:
 *
 * - a line (DA) counts as hit if any record hit it;
 * - branches (BRDA) are grouped by line, because V8 block ids are numbered
 *   per record and don't match across records. Where every record that has
 *   branches on a line has the same number there, they are taken to be the
 *   same branches in the same order (both come from the same source) and a
 *   branch is hit if any record hit it at that position. Where the numbers
 *   differ (V8 leaves out a block whose count equals its parent's, so records
 *   can disagree), positions can't be matched: the line has as many branches
 *   as the most any record found and as many hit as the most any record hit,
 *   which can under-count but never over-count.
 *
 * Every step is a max or an OR, so the record order doesn't matter. A file
 * with a single record keeps that record's LF/LH/BRF/BRH totals.
 *
 * @param {string} text
 * @param {string} root
 * @returns {Record<string, Counts>}
 */
export function parseLcov(text, root) {
  /** @typedef {{ lines: Map<string, boolean>, branches: Map<string, boolean[][]>, totals: Counts | null, records: number }} FileAcc */
  /** @type {Map<string, FileAcc>} */
  const merged = new Map();
  /** @type {FileAcc | null} */
  let cur = null;
  /** @type {Counts} */
  let totals = { lf: 0, lh: 0, brf: 0, brh: 0 };
  /** @type {Map<string, boolean[]>} BRDA taken flags of the current record, by line, in order */
  let recBranches = new Map();
  for (const raw of text.split("\n")) {
    const line = raw.trim();
    if (line.startsWith("SF:")) {
      const p = line.slice(3);
      const file = (path.isAbsolute(p) ? path.relative(root, p) : p).split(path.sep).join("/");
      cur = merged.get(file) ?? { lines: new Map(), branches: new Map(), totals: null, records: 0 };
      cur.records++;
      recBranches = new Map();
      merged.set(file, cur);
      totals = { lf: 0, lh: 0, brf: 0, brh: 0 };
    } else if (cur !== null && line === "end_of_record") {
      cur.totals = totals;
      for (const [ln, taken] of recBranches) {
        const list = cur.branches.get(ln) ?? [];
        list.push(taken);
        cur.branches.set(ln, list);
      }
      cur = null;
    } else if (cur !== null) {
      const da = /^DA:(\d+),(\d+)/.exec(line);
      const brda = /^BRDA:(\d+),([^,]+),([^,]+),(.+)$/.exec(line);
      const tot = /^(LF|LH|BRF|BRH):(\d+)$/.exec(line);
      if (da?.[1] && da[2] !== undefined) {
        cur.lines.set(da[1], (cur.lines.get(da[1]) ?? false) || Number(da[2]) > 0);
      } else if (brda?.[1] && brda[2] && brda[3] && brda[4]) {
        const here = recBranches.get(brda[1]) ?? [];
        here.push(brda[4] !== "-" && Number(brda[4]) > 0);
        recBranches.set(brda[1], here);
      } else if (tot?.[1] && tot[2]) {
        const key = /** @type {keyof Counts} */ (tot[1].toLowerCase());
        totals[key] = Number(tot[2]);
      }
    }
  }
  /** @type {Record<string, Counts>} */
  const out = {};
  for (const f of [...merged.keys()].sort()) {
    const m = /** @type {FileAcc} */ (merged.get(f));
    if (m.records === 1 || (m.lines.size === 0 && m.branches.size === 0)) {
      out[f] = m.totals ?? { lf: 0, lh: 0, brf: 0, brh: 0 };
      continue;
    }
    let lh = 0;
    for (const hit of m.lines.values()) if (hit) lh++;
    let brf = 0;
    let brh = 0;
    for (const records of m.branches.values()) {
      const { found, hit } = mergeLineBranches(records);
      brf += found;
      brh += hit;
    }
    out[f] = { lf: m.lines.size, lh, brf, brh };
  }
  return out;
}

/**
 * Merge the branches several records report on one source line (see
 * parseLcov): by position when they agree on how many there are, else the
 * most found and the most hit.
 * @param {boolean[][]} records taken flags per record, in record order
 * @returns {{ found: number, hit: number }}
 */
export function mergeLineBranches(records) {
  const sizes = new Set(records.map((r) => r.length));
  if (sizes.size === 1) {
    const n = records[0]?.length ?? 0;
    let hit = 0;
    for (let i = 0; i < n; i++) if (records.some((r) => r[i] === true)) hit++;
    return { found: n, hit };
  }
  let found = 0;
  let hit = 0;
  for (const r of records) {
    found = Math.max(found, r.length);
    hit = Math.max(hit, r.filter(Boolean).length);
  }
  return { found, hit };
}

/**
 * @param {Record<string, Counts>} counts
 * @returns {Baseline}
 */
export function toBaseline(counts) {
  /** @type {Record<string, FileCov>} */
  const files = {};
  const sum = { lf: 0, lh: 0, brf: 0, brh: 0 };
  for (const f of Object.keys(counts).sort()) {
    const c = /** @type {Counts} */ (counts[f]);
    files[f] = { lines: pct(c.lh, c.lf), branches: pct(c.brh, c.brf) };
    sum.lf += c.lf;
    sum.lh += c.lh;
    sum.brf += c.brf;
    sum.brh += c.brh;
  }
  return { total: { lines: pct(sum.lh, sum.lf), branches: pct(sum.brh, sum.brf) }, files };
}

/**
 * Shipped runtime files on disk, relative to root.
 * @param {string} root
 * @returns {string[]}
 */
export function listRuntimeFiles(root) {
  /** @type {string[]} */
  const out = [];
  for (const { dir, ext } of RUNTIME_DIRS) {
    const abs = path.join(root, dir);
    if (!existsSync(abs)) continue;
    for (const e of readdirSync(abs, { recursive: true, withFileTypes: true })) {
      if (!e.isFile() || !e.name.endsWith(ext)) continue;
      const rel = path.relative(root, path.join(e.parentPath, e.name)).split(path.sep).join("/");
      if (/\.(test|dev)\.m?js$/.test(rel) || rel.includes("/vendor/")) continue;
      out.push(rel);
    }
  }
  return out.sort();
}

/**
 * Compare current coverage with the baseline.
 * @param {Baseline} base
 * @param {Baseline} cur
 * @param {string[]} runtimeFiles shipped files on disk
 * @returns {{ regressions: string[], stale: string[] }}
 */
export function compare(base, cur, runtimeFiles) {
  /** @type {string[]} */ const regressions = [];
  /** @type {string[]} */ const stale = [];
  for (const k of /** @type {const} */ (["lines", "branches"])) {
    if (cur.total[k] < base.total[k] - SLACK_TOTAL) regressions.push(`total ${k}: ${fmt(base.total[k])} -> ${fmt(cur.total[k])}`);
    else if (cur.total[k] > base.total[k] + STALE_TOL) stale.push(`total ${k}: baseline ${fmt(base.total[k])}, now ${fmt(cur.total[k])}`);
  }
  for (const f of runtimeFiles) {
    if (!cur.files[f] && !base.files[f]) regressions.push(`${f}: new runtime file with no coverage data (is it loaded by any test?)`);
  }
  for (const f of Object.keys(cur.files).sort()) {
    const now = /** @type {FileCov} */ (cur.files[f]);
    const floor = base.files[f];
    if (!floor) {
      if (now.lines === 0) regressions.push(`${f}: new runtime file with no tests (0% lines)`);
      else stale.push(`${f}: new file at ${fmt(now.lines)} lines / ${fmt(now.branches)} branches, not in baseline`);
      continue;
    }
    for (const k of /** @type {const} */ (["lines", "branches"])) {
      if (now[k] < floor[k] - SLACK_FILE) regressions.push(`${f} ${k}: ${fmt(floor[k])} -> ${fmt(now[k])}`);
      else if (now[k] > floor[k] + STALE_TOL) stale.push(`${f} ${k}: baseline ${fmt(floor[k])}, now ${fmt(now[k])}`);
    }
  }
  for (const f of Object.keys(base.files).sort()) {
    if (!cur.files[f]) stale.push(`${f}: in baseline but has no coverage data (deleted or renamed?)`);
  }
  return { regressions, stale };
}

/**
 * @param {number} n
 * @returns {string}
 */
function fmt(n) {
  return `${n.toFixed(2)}%`;
}

/**
 * Raise every value to the current one where coverage improved; never lower.
 * Files without current data are dropped; new files are added.
 * @param {Baseline} base
 * @param {Baseline} cur
 * @returns {Baseline}
 */
export function bump(base, cur) {
  /** @type {Record<string, FileCov>} */
  const files = {};
  for (const f of Object.keys(cur.files).sort()) {
    const c = /** @type {FileCov} */ (cur.files[f]);
    const b = base.files[f];
    files[f] = b ? { lines: Math.max(b.lines, c.lines), branches: Math.max(b.branches, c.branches) } : c;
  }
  return {
    total: { lines: Math.max(base.total.lines, cur.total.lines), branches: Math.max(base.total.branches, cur.total.branches) },
    files,
  };
}

/**
 * @param {string[]} argv
 * @param {{ cwd: string, stdout: (s: string) => void, stderr: (s: string) => void }} io
 * @returns {number} exit code
 */
export function main(argv, io) {
  const [cmd, ...rest] = argv;
  /** @type {Record<string, string>} */
  const opt = { lcov: "coverage/js-lcov.info", baseline: ".js-coverage-baseline.json" };
  for (let i = 0; i < rest.length; i += 2) {
    const k = rest[i]?.replace(/^-+/, "");
    const v = rest[i + 1];
    if (!k || v === undefined || !(k in opt)) {
      io.stderr(`unknown or incomplete flag: ${String(rest[i])}\n`);
      return 2;
    }
    opt[k] = v;
  }
  if (cmd !== "check" && cmd !== "bump" && cmd !== "record") {
    io.stderr("usage: jscovratchet check|bump|record [--lcov coverage/js-lcov.info] [--baseline .js-coverage-baseline.json]\n");
    return 2;
  }
  const at = (/** @type {string} */ p) => path.resolve(io.cwd, p);
  const lcovPath = at(opt["lcov"] ?? "");
  if (!existsSync(lcovPath)) {
    io.stderr(`no coverage at ${String(opt["lcov"])}: run \`npm run test:coverage\` first\n`);
    return 1;
  }
  const cur = toBaseline(parseLcov(readFileSync(lcovPath, "utf8"), io.cwd));
  const baselinePath = at(opt["baseline"] ?? "");
  const write = (/** @type {Baseline} */ b) => {
    writeFileSync(baselinePath, `${JSON.stringify(b, null, 2)}\n`);
  };
  const summary = `lines ${fmt(cur.total.lines)}, branches ${fmt(cur.total.branches)} over ${String(Object.keys(cur.files).length)} files`;

  if (cmd === "record") {
    write(cur);
    io.stdout(`recorded ${summary}\n`);
    return 0;
  }
  if (!existsSync(baselinePath)) {
    io.stderr(`no baseline at ${String(opt["baseline"])}: run \`npm run coverage:record\` once\n`);
    return 1;
  }
  /** @type {Baseline} */
  const base = JSON.parse(readFileSync(baselinePath, "utf8"));
  if (cmd === "bump") {
    const next = bump(base, cur);
    write(next);
    io.stdout(`baseline lines ${fmt(base.total.lines)} -> ${fmt(next.total.lines)}, branches ${fmt(base.total.branches)} -> ${fmt(next.total.branches)}\n`);
    return 0;
  }
  const { regressions, stale } = compare(base, cur, listRuntimeFiles(io.cwd));
  for (const r of regressions) io.stderr(`DROP ${r}\n`);
  for (const s of stale) io.stderr(`STALE ${s} (run npm run coverage:bump)\n`);
  io.stdout(`coverage ${summary} (baseline lines ${fmt(base.total.lines)}, branches ${fmt(base.total.branches)})\n`);
  return regressions.length > 0 || stale.length > 0 ? 1 : 0;
}

if (isMain(import.meta.url)) {
  process.exitCode = main(process.argv.slice(2), {
    cwd: process.cwd(),
    stdout: (s) => process.stdout.write(s),
    stderr: (s) => process.stderr.write(s),
  });
}
