// @ts-check
import { test } from "node:test";
import assert from "node:assert/strict";
import { existsSync, mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import { LCOV_PATH, V8_DIR, findFiles, isKumoTest, main, nodeTestArgs, suiteFiles } from "./jstest.mjs";

/**
 * @param {string[]} files
 * @returns {string}
 */
function tree(files) {
  const dir = mkdtempSync(path.join(tmpdir(), "jstest-"));
  for (const f of files) {
    mkdirSync(path.dirname(path.join(dir, f)), { recursive: true });
    writeFileSync(path.join(dir, f), "");
  }
  return dir;
}

const FILES = [
  "shared/nextcompile/runtime_src/a.test.mjs",
  "shared/nextcompile/runtime_src/nextserver/b.test.mjs",
  "shared/nextcompile/runtime_src/a.mjs",
  "internal/packaging/runtime/bridge.test.js",
  "internal/packaging/runtime/bridge.kumo.test.js",
  "internal/packaging/runtime/bridge.js",
  "tools/x/x.test.mjs",
  "tools/node_modules/y/y.test.mjs",
  "test/workerd/harness.test.mjs",
  "test/workerd/workerd.suite.mjs",
  "frontend/z.test.mjs",
];

test("isKumoTest matches .kumo.test.{js,mjs,cjs} only", () => {
  assert.equal(isKumoTest("a/bridge.kumo.test.js"), true);
  assert.equal(isKumoTest("a/b.kumo.test.mjs"), true);
  assert.equal(isKumoTest("a/b.kumo.test.cjs"), true);
  assert.equal(isKumoTest("a/b.test.js"), false);
  assert.equal(isKumoTest("a/kumo.mjs"), false);
});

test("unit suite: every test file in scope, nested ones too, never kumo or node_modules", () => {
  const dir = tree(FILES);
  try {
    assert.deepEqual(suiteFiles("unit", dir), [
      "internal/packaging/runtime/bridge.test.js",
      "shared/nextcompile/runtime_src/a.test.mjs",
      "shared/nextcompile/runtime_src/nextserver/b.test.mjs",
      "test/workerd/harness.test.mjs",
      "tools/x/x.test.mjs",
    ]);
    assert.deepEqual(suiteFiles("kumo", dir), ["internal/packaging/runtime/bridge.kumo.test.js"]);
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});

test("findFiles dedupes overlapping globs", () => {
  const dir = tree(["tools/a.test.mjs"]);
  try {
    assert.deepEqual(findFiles(["tools/**/*.test.mjs", "tools/*.mjs"], dir), ["tools/a.test.mjs"]);
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});

test("nodeTestArgs: node --test with a timeout and the files, no coverage flags", () => {
  assert.deepEqual(nodeTestArgs(["a.test.mjs"]), ["--test", "--test-timeout=60000", "a.test.mjs"]);
});

/**
 * @param {string} cwd
 * @param {Record<string, string>} [env]
 */
function fakeIO(cwd, env = {}) {
  /** @type {string[][]} */
  const runs = [];
  /** @type {Record<string, string | undefined>[]} */
  const envs = [];
  const out = /** @type {string[]} */ ([]);
  const err = /** @type {string[]} */ ([]);
  return {
    runs,
    envs,
    out,
    err,
    io: {
      cwd,
      env,
      stdout: (/** @type {string} */ s) => { out.push(s); },
      stderr: (/** @type {string} */ s) => { err.push(s); },
      run: (/** @type {string[]} */ args, /** @type {Record<string, string | undefined>} */ e) => {
        runs.push(args);
        envs.push(e);
        return 0;
      },
    },
  };
}

test("main: unit runs node --test with the files and returns its exit code", () => {
  const dir = tree(FILES);
  try {
    const f = fakeIO(dir);
    assert.equal(main(["unit"], f.io), 0);
    assert.equal(f.runs.length, 1);
    assert.equal(f.runs[0]?.[0], "--test");
    assert.ok(f.runs[0]?.includes("internal/packaging/runtime/bridge.test.js"));
    assert.equal(f.envs[0]?.["NODE_V8_COVERAGE"], undefined);
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});

test("main: unit --coverage collects raw V8 coverage in a fresh dir and writes the lcov", () => {
  const dir = tree(FILES);
  try {
    const stale = path.join(dir, V8_DIR, "coverage-1-1234567890123-0.json");
    mkdirSync(path.dirname(stale), { recursive: true });
    writeFileSync(stale, "{ not json, and must be gone before the run }");
    const fc = fakeIO(dir);
    assert.equal(main(["unit", "--coverage"], fc.io), 0);
    assert.equal(fc.runs[0]?.[0], "--test");
    assert.equal(fc.envs[0]?.["NODE_V8_COVERAGE"], path.join(dir, V8_DIR));
    assert.equal(existsSync(stale), false);
    // Nothing ran, so the one runtime file in scope is at 0%.
    const lcov = readFileSync(path.join(dir, LCOV_PATH), "utf8");
    assert.deepEqual([...lcov.matchAll(/^SF:(.*)$/gm)].map((m) => m[1]), ["internal/packaging/runtime/bridge.js", "shared/nextcompile/runtime_src/a.mjs"]);
    assert.ok(fc.out.join("").includes("all files -> coverage/js-lcov.info"));
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});

test("main: kumo refuses to run without KUMO_ENDPOINT", () => {
  const dir = tree(FILES);
  try {
    const f = fakeIO(dir);
    assert.equal(main(["kumo"], f.io), 2);
    assert.equal(f.runs.length, 0);
    const g = fakeIO(dir, { KUMO_ENDPOINT: "http://127.0.0.1:1" });
    assert.equal(main(["kumo"], g.io), 0);
    assert.deepEqual(g.runs[0], ["--test", "--test-timeout=60000", "internal/packaging/runtime/bridge.kumo.test.js"]);
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});

test("main: kumo with no suites yet passes with a notice; unit with none fails", () => {
  const dir = tree([]);
  try {
    const k = fakeIO(dir, { KUMO_ENDPOINT: "http://127.0.0.1:1" });
    assert.equal(main(["kumo"], k.io), 0);
    assert.equal(k.runs.length, 0);
    const u = fakeIO(dir);
    assert.equal(main(["unit"], u.io), 1);
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});

test("main: bad usage exits 2", () => {
  const f = fakeIO("/");
  assert.equal(main([], f.io), 2);
  assert.equal(main(["bogus"], f.io), 2);
  assert.equal(main(["unit", "--nope"], f.io), 2);
  assert.equal(main(["kumo", "--coverage"], f.io), 2);
});
