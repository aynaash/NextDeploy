#!/usr/bin/env node
// @ts-check
// jstest runs the JS runtime test suites with Node's built-in runner. The file
// lists come from globs at run time, so tests other people add later are
// picked up without touching package.json.
//
//   jstest unit [--coverage]   every *.test.mjs / *.test.js except *.kumo.test.*
//                              (--coverage also writes coverage/js-lcov.info)
//   jstest kumo                the *.kumo.test.* suites; needs KUMO_ENDPOINT,
//                              which `npm run test:aws` / `mage testKumo` set
import { spawnSync } from "node:child_process";
import { globSync, mkdirSync } from "node:fs";
import path from "node:path";

export const UNIT_GLOBS = [
  "shared/nextcompile/runtime_src/**/*.test.mjs",
  "internal/packaging/runtime/**/*.test.js",
  "internal/packaging/runtime/**/*.test.mjs",
  "tools/**/*.test.mjs",
  "test/workerd/**/*.test.mjs",
];

export const KUMO_GLOBS = [
  "shared/nextcompile/runtime_src/**/*.kumo.test.*",
  "internal/packaging/runtime/**/*.kumo.test.*",
  "tools/**/*.kumo.test.*",
  "test/**/*.kumo.test.*",
];

// Coverage is measured on the shipped runtime only: every runtime_src module
// and the Lambda bridge. Tests, the build-time vendor dir and tooling are out.
export const COVERAGE_INCLUDE = ["shared/nextcompile/runtime_src/**/*.mjs", "internal/packaging/runtime/**/*.js"];
export const COVERAGE_EXCLUDE = ["**/*.test.mjs", "**/*.test.js", "**/*.dev.mjs", "shared/nextcompile/runtime_src/vendor/**"];
export const LCOV_PATH = "coverage/js-lcov.info";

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
 * Arguments for `node --test`.
 * @param {string[]} files
 * @param {{ coverage: boolean }} o
 * @returns {string[]}
 */
export function nodeTestArgs(files, o) {
  const args = ["--test", `--test-timeout=${String(TEST_TIMEOUT_MS)}`];
  if (o.coverage) {
    args.push("--experimental-test-coverage", "--test-coverage-include-all");
    for (const g of COVERAGE_INCLUDE) args.push(`--test-coverage-include=${g}`);
    for (const g of COVERAGE_EXCLUDE) args.push(`--test-coverage-exclude=${g}`);
    args.push("--test-reporter=spec", "--test-reporter-destination=stdout", "--test-reporter=lcov", `--test-reporter-destination=${LCOV_PATH}`);
  }
  args.push(...files);
  return args;
}

/**
 * @typedef {{
 *   cwd: string,
 *   env: Record<string, string | undefined>,
 *   stdout: (s: string) => void,
 *   stderr: (s: string) => void,
 *   run: (args: string[]) => number,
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
  if (coverage) mkdirSync(path.join(io.cwd, path.dirname(LCOV_PATH)), { recursive: true });
  io.stdout(`jstest ${suite}: ${String(files.length)} files\n`);
  return io.run(nodeTestArgs(files, { coverage }));
}

if (import.meta.url === `file://${process.argv[1] ?? ""}`) {
  process.exitCode = main(process.argv.slice(2), {
    cwd: process.cwd(),
    env: process.env,
    stdout: (s) => process.stdout.write(s),
    stderr: (s) => process.stderr.write(s),
    run: (args) => spawnSync(process.execPath, args, { stdio: "inherit" }).status ?? 1,
  });
}
