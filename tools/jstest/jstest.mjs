#!/usr/bin/env node
// @ts-check
// jstest runs the JS runtime test suites with Node's built-in runner. The file
// lists come from globs at run time, so tests other people add later are
// picked up without touching package.json.
//
//   jstest unit [--coverage]   every *.test.mjs / *.test.js except *.kumo.test.*
//                              (--coverage also writes coverage/js-lcov.info)
//
// Coverage: the processes write raw V8 coverage (NODE_V8_COVERAGE) to
// coverage/v8 and v8lcov.mjs merges it into the lcov file. Node's own
// --experimental-test-coverage merge is not used: it depends on the order it
// reads the per-process files in, so the same tree measured differently from
// run to run (see v8lcov.mjs).
//   jstest kumo                the *.kumo.test.* suites; needs KUMO_ENDPOINT,
//                              which `npm run test:aws` / `mage testKumo` set
import { spawnSync } from "node:child_process";
import { globSync, mkdirSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import path from "node:path";
import { buildLcov, readCoverageDir } from "./v8lcov.mjs";
import { isMain } from "../jsenv/is-main.mjs";

export const UNIT_GLOBS = [
  "shared/nextcompile/runtime_src/**/*.test.mjs",
  "internal/packaging/runtime/**/*.test.js",
  "internal/packaging/runtime/**/*.test.mjs",
  "cli/internal/cachehandler/**/*.test.mjs",
  "tools/**/*.test.mjs",
  "test/workerd/**/*.test.mjs",
  "frontend/lib/**/*.test.mjs",
];

export const KUMO_GLOBS = [
  "shared/nextcompile/runtime_src/**/*.kumo.test.*",
  "internal/packaging/runtime/**/*.kumo.test.*",
  "tools/**/*.kumo.test.*",
  "test/**/*.kumo.test.*",
];

// Coverage is measured on the shipped runtime only: every runtime_src module
// and the Lambda bridge. Tests, the build-time vendor dir and tooling are out.
export const COVERAGE_INCLUDE = [
  "shared/nextcompile/runtime_src/**/*.mjs",
  "internal/packaging/runtime/**/*.js",
  "cli/internal/cachehandler/**/*.cjs",
];
export const COVERAGE_EXCLUDE = ["**/*.test.mjs", "**/*.test.js", "**/*.dev.mjs", "shared/nextcompile/runtime_src/vendor/**"];
export const LCOV_PATH = "coverage/js-lcov.info";
/** Where the test processes leave raw V8 coverage; emptied before each run. */
export const V8_DIR = "coverage/v8";

/**
 * @param {string} file
 * @returns {boolean}
 */
export function isKumoTest(file) {
  return /\.kumo\.test\.[cm]?js$/.test(file);
}

/**
 * Expand globs relative to cwd into sorted, unique posix paths, never inside
 * node_modules.
 * @param {string[]} globs
 * @param {string} cwd
 * @returns {string[]}
 */
export function findFiles(globs, cwd) {
  const out = new Set();
  for (const g of globs) {
    for (const f of globSync(g, { cwd })) {
      const p = f.split(path.sep).join("/");
      if (!p.split("/").includes("node_modules")) out.add(p);
    }
  }
  return [...out].sort();
}

/**
 * @param {"unit" | "kumo"} suite
 * @param {string} cwd
 * @returns {string[]}
 */
export function suiteFiles(suite, cwd) {
  if (suite === "kumo") return findFiles(KUMO_GLOBS, cwd).filter(isKumoTest);
  return findFiles(UNIT_GLOBS, cwd).filter((f) => !isKumoTest(f));
}

/** Per-test timeout in milliseconds: a hung test fails instead of holding the run. */
export const TEST_TIMEOUT_MS = 60_000;

/**
 * Arguments for `node --test`. Coverage needs no flags: NODE_V8_COVERAGE in
 * the environment makes every process write its own raw coverage.
 * @param {string[]} files
 * @returns {string[]}
 */
export function nodeTestArgs(files) {
  return ["--test", `--test-timeout=${String(TEST_TIMEOUT_MS)}`, ...files];
}

/**
 * Merge the raw coverage in V8_DIR into LCOV_PATH and summarize it.
 * @param {string} cwd
 * @returns {string} a per-file summary for the console
 */
export function writeLcov(cwd) {
  const { lcov, files } = buildLcov({
    processes: readCoverageDir(path.join(cwd, V8_DIR)),
    cwd,
    include: COVERAGE_INCLUDE,
    exclude: COVERAGE_EXCLUDE,
    alsoFiles: findFiles(COVERAGE_INCLUDE, cwd),
    read: (rel) => readFileSync(path.join(cwd, rel), "utf8"),
  });
  writeFileSync(path.join(cwd, LCOV_PATH), lcov);
  const pctOf = (/** @type {number} */ hit, /** @type {number} */ found) => (found === 0 ? "100.00" : ((hit / found) * 100).toFixed(2));
  let out = "coverage (lines % / branches %):\n";
  const sum = { lf: 0, lh: 0, brf: 0, brh: 0 };
  for (const [f, c] of Object.entries(files)) {
    out += `  ${pctOf(c.lh, c.lf).padStart(6)} ${pctOf(c.brh, c.brf).padStart(6)}  ${f}\n`;
    sum.lf += c.lf;
    sum.lh += c.lh;
    sum.brf += c.brf;
    sum.brh += c.brh;
  }
  out += `  ${pctOf(sum.lh, sum.lf).padStart(6)} ${pctOf(sum.brh, sum.brf).padStart(6)}  all files -> ${LCOV_PATH}\n`;
  return out;
}

/**
 * @typedef {{
 *   cwd: string,
 *   env: Record<string, string | undefined>,
 *   stdout: (s: string) => void,
 *   stderr: (s: string) => void,
 *   run: (args: string[], env: Record<string, string | undefined>) => number,
 * }} IO
 */

/**
 * @param {string[]} argv
 * @param {IO} io
 * @returns {number} exit code
 */
export function main(argv, io) {
  const [suite, ...rest] = argv;
  const coverage = rest.includes("--coverage");
  const unknown = rest.filter((a) => a !== "--coverage");
  if ((suite !== "unit" && suite !== "kumo") || unknown.length > 0 || (coverage && suite !== "unit")) {
    io.stderr("usage: jstest unit [--coverage] | jstest kumo\n");
    return 2;
  }
  if (suite === "kumo" && !io.env["KUMO_ENDPOINT"]) {
    io.stderr("KUMO_ENDPOINT is not set. Run `npm run test:aws` (or `mage testKumo`), which starts kumo and sets it.\n");
    return 2;
  }
  const files = suiteFiles(suite, io.cwd);
  if (files.length === 0) {
    if (suite === "kumo") {
      io.stdout("jstest: no *.kumo.test.* files yet; nothing to run against kumo.\n");
      return 0;
    }
    io.stderr("jstest: no unit test files matched; the globs or the working directory are wrong.\n");
    return 1;
  }
  io.stdout(`jstest ${suite}: ${String(files.length)} files\n`);
  if (!coverage) return io.run(nodeTestArgs(files), io.env);
  const v8Dir = path.join(io.cwd, V8_DIR);
  rmSync(v8Dir, { recursive: true, force: true });
  mkdirSync(v8Dir, { recursive: true });
  const code = io.run(nodeTestArgs(files), { ...io.env, NODE_V8_COVERAGE: v8Dir });
  io.stdout(writeLcov(io.cwd));
  return code;
}

if (isMain(import.meta.url)) {
  process.exitCode = main(process.argv.slice(2), {
    cwd: process.cwd(),
    env: process.env,
    stdout: (s) => process.stdout.write(s),
    stderr: (s) => process.stderr.write(s),
    run: (args, env) => spawnSync(process.execPath, args, { stdio: "inherit", env }).status ?? 1,
  });
}
