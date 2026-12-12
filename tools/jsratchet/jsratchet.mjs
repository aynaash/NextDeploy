#!/usr/bin/env node
// @ts-check
// jsratchet keeps the JS runtime lint + type backlog moving one way: down.
// It is the JS counterpart of tools/lintratchet.
//
//   jsratchet check   fail if any (file, rule) count rose above .js-lint-baseline.json,
//                     or fell below it without the baseline being lowered
//   jsratchet bump    lower the baseline to the current counts; never raises
//   jsratchet record  overwrite the baseline with the current counts, up or down.
//                     Only after an eslint/typescript upgrade or a config change,
//                     never to make a failing check pass
//
// Inputs: ESLint JSON (`eslint -f json -o js-lint.json ...`) and plain tsc output
// (`tsc -p ... --pretty false > js-tsc.txt`), concatenated for both programs.
// Rules are keyed as the ESLint rule id, or "tsc/TSxxxx".
import { readFileSync, writeFileSync } from "node:fs";
import path from "node:path";
import { isMain } from "../jsenv/is-main.mjs";

/** @typedef {Record<string, Record<string, number>>} Counts file -> rule -> count */
/** @typedef {{ total: number, files: Counts }} Baseline */

/**
 * Count ESLint findings per (file, rule). Paths are made relative to root.
 * @param {string} json ESLint `-f json` output
 * @param {string} root
 * @returns {Counts}
 */
export function countEslint(json, root) {
  /** @type {Counts} */
  const out = {};
  /** @type {{ filePath: string, messages: { ruleId: string | null }[] }[]} */
  const results = JSON.parse(json);
  for (const r of results) {
    const file = path.relative(root, r.filePath).split(path.sep).join("/");
    for (const m of r.messages) add(out, file, m.ruleId ?? "eslint/parse-error");
  }
  return out;
}

/**
 * Count tsc errors per (file, code) from `--pretty false` output. tsc writes
 * nothing on a clean run, and indents the follow-on lines of a finding. Any
 * other line means tsc did not run (a Node error when typescript-7 is
 * missing), and is refused rather than counted as zero findings.
 * @param {string} text
 * @returns {Counts}
 */
export function countTsc(text) {
  /** @type {Counts} */
  const out = {};
  for (const line of text.split("\n")) {
    const m = /^(\S.*?)\(\d+,\d+\): error (TS\d+):/.exec(line);
    if (m?.[1] && m[2]) add(out, m[1], `tsc/${m[2]}`);
    else if (/^error (TS\d+):/.test(line)) add(out, "<global>", `tsc/${line.slice(6, line.indexOf(":"))}`);
    else if (line.trim() !== "" && !/^\s/.test(line)) {
      throw new Error(`not tsc output, so tsc did not run: ${line}`);
    }
  }
  return out;
}

/**
 * @param {Counts} c
 * @param {string} file
 * @param {string} rule
 */
function add(c, file, rule) {
  const f = (c[file] ??= {});
  f[rule] = (f[rule] ?? 0) + 1;
}

/**
 * @param {...Counts} parts
 * @returns {Baseline}
 */
export function merge(...parts) {
  /** @type {Counts} */
  const files = {};
  let total = 0;
  for (const p of parts) {
    for (const [file, rules] of Object.entries(p)) {
      for (const [rule, n] of Object.entries(rules)) {
        const f = (files[file] ??= {});
        f[rule] = (f[rule] ?? 0) + n;
        total += n;
      }
    }
  }
  return { total, files: sortCounts(files) };
}

/**
 * @param {Counts} c
 * @returns {Counts}
 */
function sortCounts(c) {
  /** @type {Counts} */
  const out = {};
  for (const file of Object.keys(c).sort()) {
    /** @type {Record<string, number>} */
    const rules = {};
    const src = c[file] ?? {};
    for (const rule of Object.keys(src).sort()) rules[rule] = src[rule] ?? 0;
    out[file] = rules;
  }
  return out;
}

/**
 * Compare current counts with the baseline.
 * @param {Baseline} base
 * @param {Baseline} cur
 * @returns {{ rose: string[], fell: string[] }}
 */
export function compare(base, cur) {
  /** @type {string[]} */ const rose = [];
  /** @type {string[]} */ const fell = [];
  const files = new Set([...Object.keys(base.files), ...Object.keys(cur.files)]);
  for (const file of [...files].sort()) {
    const b = base.files[file] ?? {};
    const c = cur.files[file] ?? {};
    for (const rule of [...new Set([...Object.keys(b), ...Object.keys(c)])].sort()) {
      const bn = b[rule] ?? 0;
      const cn = c[rule] ?? 0;
      if (cn > bn) rose.push(`${file} ${rule}: ${String(bn)} -> ${String(cn)}`);
      else if (cn < bn) fell.push(`${file} ${rule}: ${String(bn)} -> ${String(cn)}`);
    }
  }
  return { rose, fell };
}

/**
 * Lower every baseline count to the current one; never raise.
 * @param {Baseline} base
 * @param {Baseline} cur
 * @returns {Baseline}
 */
export function bump(base, cur) {
  /** @type {Counts} */
  const files = {};
  for (const [file, rules] of Object.entries(base.files)) {
    for (const [rule, bn] of Object.entries(rules)) {
      const n = Math.min(bn, cur.files[file]?.[rule] ?? 0);
      if (n > 0) (files[file] ??= {})[rule] = n;
    }
  }
  return merge(files);
}

/**
 * @param {string[]} argv
 * @param {{ cwd: string, stdout: (s: string) => void, stderr: (s: string) => void }} io
 * @returns {number} exit code
 */
export function main(argv, io) {
  const [cmd, ...rest] = argv;
  /** @type {Record<string, string>} */
  const opt = { eslint: "js-lint.json", tsc: "js-tsc.txt", baseline: ".js-lint-baseline.json" };
  for (let i = 0; i < rest.length; i += 2) {
    const k = rest[i]?.replace(/^-+/, "");
    const v = rest[i + 1];
    if (!k || v === undefined || !(k in opt)) {
      io.stderr(`unknown or incomplete flag: ${String(rest[i])}\n`);
      return 2;
    }
    opt[k] = v;
  }
  const at = (/** @type {string} */ p) => path.resolve(io.cwd, p);
  const baselinePath = at(opt["baseline"] ?? "");
  /** @type {Baseline} */
  let cur;
  try {
    cur = merge(
      countEslint(readFileSync(at(opt["eslint"] ?? ""), "utf8"), io.cwd),
      countTsc(readFileSync(at(opt["tsc"] ?? ""), "utf8")),
    );
  } catch (err) {
    io.stderr(`jsratchet: cannot read the lint results: ${err instanceof Error ? err.message : String(err)}\n`);
    return 1;
  }
  const write = (/** @type {Baseline} */ b) => {
    writeFileSync(baselinePath, `${JSON.stringify(b, null, 2)}\n`);
  };

  switch (cmd) {
    case "record":
      write(cur);
      io.stdout(`recorded ${String(cur.total)} findings\n`);
      return 0;
    case "bump": {
      /** @type {Baseline} */
      const base = JSON.parse(readFileSync(baselinePath, "utf8"));
      const next = bump(base, cur);
      write(next);
      io.stdout(`baseline ${String(base.total)} -> ${String(next.total)}\n`);
      return 0;
    }
    case "check": {
      /** @type {Baseline} */
      const base = JSON.parse(readFileSync(baselinePath, "utf8"));
      const { rose, fell } = compare(base, cur);
      for (const r of rose) io.stderr(`ROSE ${r}\n`);
      for (const f of fell) io.stderr(`FELL ${f} (run npm run ratchet:bump)\n`);
      io.stdout(`findings ${String(cur.total)} (baseline ${String(base.total)})\n`);
      return rose.length > 0 || fell.length > 0 ? 1 : 0;
    }
    default:
      io.stderr("usage: jsratchet check|bump|record [--eslint js-lint.json] [--tsc js-tsc.txt] [--baseline .js-lint-baseline.json]\n");
      return 2;
  }
}

if (isMain(import.meta.url)) {
  process.exitCode = main(process.argv.slice(2), {
    cwd: process.cwd(),
    stdout: (s) => process.stdout.write(s),
    stderr: (s) => process.stderr.write(s),
  });
}
