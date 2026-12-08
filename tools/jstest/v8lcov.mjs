// @ts-check
// v8lcov turns the raw V8 coverage files that NODE_V8_COVERAGE leaves behind
// (one per process) into an lcov file, with a merge that does not depend on
// the order the files are read in.
//
// Why not `node --test --experimental-test-coverage`? Its merge across
// processes (mergeCoverageRanges in lib/internal/test_runner/coverage.js)
// keeps an uncovered (count 0) range only if the process merged after it
// reports an overlapping uncovered range too. It reads the per-process files
// in directory order, which follows pids and timestamps, so whether a never
// taken branch is counted at all changed from run to run: guard.mjs flipped
// between 332/342 and 332/344 branches on an unchanged tree.
//
// The merge here: every distinct block (startOffset, endOffset) any process
// reported is a block of the file. A process that did not report a block gave
// it the count of its innermost range that contains it, which is exactly what
// V8 means by leaving a block out (its count equals its parent's), or 0 when
// the enclosing code never ran. An instance that doesn't list the block's
// function at all gives 0. A block's merged count is the sum over all
// processes and module instances (query-string imports load the same file
// again). Sums and set unions don't care about order.
//
// Line and branch numbers otherwise follow Node's own lcov reporter, so the
// coverage baseline stays comparable: LF is every line of the file, a branch
// is every range of a function with block coverage, and the node:coverage
// ignore / disable / enable comments are honoured. For one process the output
// matches Node's lcov record for record. Source maps are not applied: the
// runtime is plain .mjs/.js.
import { readFileSync, readdirSync } from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";

/** @typedef {{ startOffset: number, endOffset: number, count: number }} V8Range */
/** @typedef {{ functionName: string, isBlockCoverage: boolean, ranges: V8Range[] }} V8Function */
/** @typedef {{ url: string, functions: V8Function[] }} V8Script */
/** @typedef {{ line: number, start: number, end: number, empty: boolean, ignore: boolean }} SrcLine */
/** @typedef {{ line: number, count: number }} LineCount */
/**
 * @typedef {{
 *   lines: LineCount[],
 *   branches: LineCount[],
 *   lf: number, lh: number, brf: number, brh: number,
 * }} FileCoverage
 */

const COVERAGE_FILE = /^coverage-\d+-\d{13}-\d+\.json$/;
const IGNORE_NEXT = /\/\* node:coverage ignore next (?<count>\d+ )?\*\//;
const STATUS = /\/\* node:coverage (?<status>enable|disable) \*\//;

/**
 * Split source into lines the way Node's coverage does: offsets include the
 * line break in the next line's start, a line's end excludes it.
 * @param {string} source
 * @returns {SrcLine[]}
 */
export function sourceLines(source) {
  /** @type {SrcLine[]} */
  const out = [];
  let offset = 0;
  let ignoreCount = 0;
  let enabled = true;
  for (const [i, text] of source.split(/(?<=\r?\n)/u).entries()) {
    const nl = /\r?\n$/u.exec(text)?.[0].length ?? 0;
    const line = { line: i + 1, start: offset, end: offset + text.length - nl, empty: text.length === nl, ignore: false };
    offset += text.length;
    if (ignoreCount > 0) {
      ignoreCount--;
      line.ignore = true;
    } else if (!enabled) {
      line.ignore = true;
    }
    if (!line.ignore) {
      const m = IGNORE_NEXT.exec(text);
      if (m) ignoreCount = Number.parseInt(m.groups?.["count"] ?? "1", 10);
    }
    const status = STATUS.exec(text)?.groups?.["status"];
    if (status) {
      ignoreCount = 0;
      enabled = status === "enable";
    }
    out.push(line);
  }
  return out;
}

/**
 * The lines a range touches, as Node maps them: from the line holding its
 * start, while lines start before its end.
 * @param {SrcLine[]} lines
 * @param {number} start
 * @param {number} end
 * @returns {SrcLine[]}
 */
function rangeLines(lines, start, end) {
  let lo = 0;
  let hi = lines.length - 1;
  while (lo <= hi) {
    const mid = (lo + hi) >> 1;
    const l = /** @type {SrcLine} */ (lines[mid]);
    if (start >= l.start && start <= l.end) {
      /** @type {SrcLine[]} */
      const out = [];
      for (let k = mid; k < lines.length && /** @type {SrcLine} */ (lines[k]).start < end; k++) out.push(/** @type {SrcLine} */ (lines[k]));
      return out;
    }
    if (start > l.end) lo = mid + 1;
    else hi = mid - 1;
  }
  return [];
}

/**
 * @typedef {{ start: number, end: number, count: number, order: number }} FlatRange
 */

/**
 * The count one instance gives to [start, end): its innermost range that
 * contains it (ranges sorted innermost first), or 0 if none does.
 * @param {FlatRange[]} sorted
 * @param {number} start
 * @param {number} end
 * @returns {number}
 */
function countIn(sorted, start, end) {
  for (const r of sorted) if (r.start <= start && r.end >= end) return r.count;
  return 0;
}

/**
 * Merge every instance of one file and compute its lcov numbers.
 * @param {string} source file contents
 * @param {V8Function[][]} instances the functions of each loaded instance
 *   (one per process and per module URL); empty when the file never loaded
 * @returns {FileCoverage}
 */
export function fileCoverage(source, instances) {
  const lines = sourceLines(source);
  /** @type {Map<string, { start: number, end: number, branch: boolean, fn: string }>} */
  const blocks = new Map();
  /** @type {{ ranges: FlatRange[], fns: Set<string> }[]} */
  const sortedInstances = [];
  for (const fns of instances) {
    /** @type {FlatRange[]} */
    const flat = [];
    /** @type {Set<string>} */
    const fnKeys = new Set();
    for (const fn of fns) {
      const head = fn.ranges[0];
      if (!head) continue;
      const fnKey = `${String(head.startOffset)}:${String(head.endOffset)}`;
      fnKeys.add(fnKey);
      for (const r of fn.ranges) {
        flat.push({ start: r.startOffset, end: r.endOffset, count: r.count, order: flat.length });
        const key = `${String(r.startOffset)}:${String(r.endOffset)}`;
        const b = blocks.get(key);
        if (b) b.branch ||= fn.isBlockCoverage;
        else blocks.set(key, { start: r.startOffset, end: r.endOffset, branch: fn.isBlockCoverage, fn: fnKey });
      }
    }
    // Innermost first; for the same extent the later range wins, as it does
    // when Node paints line counts range by range.
    flat.sort((a, b) => a.end - a.start - (b.end - b.start) || b.order - a.order);
    sortedInstances.push({ ranges: flat, fns: fnKeys });
  }
  // An instance that doesn't list a block's function at all says nothing
  // about it: count 0 there, never the count of an enclosing function, which
  // would claim code ran that may never have.
  const merged = [...blocks.values()]
    .map((b) => ({
      ...b,
      count: sortedInstances.reduce((sum, inst) => sum + (inst.fns.has(b.fn) ? countIn(inst.ranges, b.start, b.end) : 0), 0),
    }))
    .sort((a, b) => a.start - b.start || b.end - a.end);

  /** @type {LineCount[]} */
  const branches = [];
  let brh = 0;
  for (const b of merged) {
    if (!b.branch) continue;
    const touched = rangeLines(lines, b.start, b.end);
    const first = touched[0];
    if (!first) continue;
    branches.push({ line: first.line, count: b.count });
    if (b.count !== 0 || touched.every((l) => l.ignore)) brh++;
  }

  // A line takes the count of the innermost block that holds all of it.
  // Blocks are few hundred per file at most, so a scan per line is fine.
  const bySize = [...merged].sort((a, b) => a.end - a.start - (b.end - b.start) || a.start - b.start);
  const fileEnd = lines.at(-1)?.end ?? 0;
  const untested = instances.length === 0 ? [{ start: 0, end: fileEnd, count: 0 }] : [];
  /** @type {LineCount[]} */
  const lineCounts = [];
  let lh = 0;
  for (const l of lines) {
    const holder = [...bySize, ...untested].find((b) => b.start <= l.start && b.end >= l.end);
    const count = holder ? holder.count : l.empty ? 1 : 0;
    if (!l.ignore) lineCounts.push({ line: l.line, count });
    if (count > 0 || l.ignore) lh++;
  }
  return { lines: lineCounts, branches, lf: lines.length, lh, brf: branches.length, brh };
}

/**
 * @param {string} file
 * @param {FileCoverage} c
 * @returns {string}
 */
export function lcovRecord(file, c) {
  let s = `TN:\nSF:${file}\n`;
  for (const [i, b] of c.branches.entries()) s += `BRDA:${String(b.line)},${String(i)},0,${String(b.count)}\n`;
  s += `BRF:${String(c.brf)}\nBRH:${String(c.brh)}\n`;
  for (const l of c.lines) s += `DA:${String(l.line)},${String(l.count)}\n`;
  s += `LH:${String(c.lh)}\nLF:${String(c.lf)}\nend_of_record\n`;
  return s;
}

/**
 * Read every per-process coverage file in dir (sorted by name, though the
 * result doesn't depend on it).
 * @param {string} dir
 * @returns {V8Script[][]}
 */
export function readCoverageDir(dir) {
  return readdirSync(dir)
    .filter((f) => COVERAGE_FILE.test(f))
    .sort()
    .map((f) => /** @type {{ result: V8Script[] }} */ (JSON.parse(readFileSync(path.join(dir, f), "utf8"))).result);
}

/**
 * @param {string} rel posix path relative to cwd
 * @param {string[]} include
 * @param {string[]} exclude
 * @returns {boolean}
 */
export function inScope(rel, include, exclude) {
  if (rel.startsWith("../") || path.isAbsolute(rel)) return false;
  return include.some((g) => path.matchesGlob(rel, g)) && !exclude.some((g) => path.matchesGlob(rel, g));
}

/**
 * Build the lcov text for every in-scope file: the ones the processes loaded,
 * plus `alsoFiles` (every file in scope on disk) at 0% when nothing loaded
 * them. Records are sorted by path.
 * @param {{
 *   processes: V8Script[][],
 *   cwd: string,
 *   include: string[],
 *   exclude: string[],
 *   alsoFiles: string[],
 *   read: (rel: string) => string,
 * }} o
 * @returns {{ lcov: string, files: Record<string, FileCoverage> }}
 */
export function buildLcov(o) {
  /** @type {Map<string, V8Function[][]>} */
  const byFile = new Map();
  for (const f of o.alsoFiles) if (inScope(f, o.include, o.exclude)) byFile.set(f, []);
  for (const scripts of o.processes) {
    for (const s of scripts) {
      if (!s.url.startsWith("file:")) continue;
      const rel = path.relative(o.cwd, fileURLToPath(s.url)).split(path.sep).join("/");
      if (!inScope(rel, o.include, o.exclude)) continue;
      const list = byFile.get(rel) ?? [];
      list.push(s.functions);
      byFile.set(rel, list);
    }
  }
  /** @type {Record<string, FileCoverage>} */
  const files = {};
  let lcov = "";
  for (const rel of [...byFile.keys()].sort()) {
    const c = fileCoverage(o.read(rel), /** @type {V8Function[][]} */ (byFile.get(rel)));
    files[rel] = c;
    lcov += lcovRecord(rel, c);
  }
  return { lcov, files };
}
