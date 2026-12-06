// @ts-check
// Unit tests for the workerd harness helpers (run by `npm test`; the workerd
// suite itself is `npm run test:workerd`).
import { test } from "node:test";
import assert from "node:assert/strict";
import { mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import { fileURLToPath } from "node:url";
import {
  WorkerdStartError,
  allImportsSource,
  buildConfig,
  isDevOnlyRuntimeFile,
  listRuntimeModules,
  parseListenPort,
  prepareRun,
} from "./harness.mjs";

/**
 * @param {Record<string, string>} files
 * @returns {string}
 */
function tree(files) {
  const dir = mkdtempSync(path.join(tmpdir(), "harness-test-"));
  for (const [rel, body] of Object.entries(files)) {
    mkdirSync(path.dirname(path.join(dir, rel)), { recursive: true });
    writeFileSync(path.join(dir, rel), body);
  }
  return dir;
}

test("isDevOnlyRuntimeFile matches the Go rule", () => {
  assert.equal(isDevOnlyRuntimeFile("guard.test.mjs"), true);
  assert.equal(isDevOnlyRuntimeFile("route_trie.dev.mjs"), true);
  assert.equal(isDevOnlyRuntimeFile("guard.mjs"), false);
  assert.equal(isDevOnlyRuntimeFile("nextserver/http_bridge.mjs"), false);
});

test("listRuntimeModules finds shipped modules in subdirectories, skips tests, dev and vendor", () => {
  const dir = tree({
    "a.mjs": "",
    "a.test.mjs": "",
    "b.dev.mjs": "",
    "sub/c.mjs": "",
    "sub/deeper/d.mjs": "",
    "vendor/react/index.mjs": "",
    "vendor/README.md": "",
    "notes.txt": "",
  });
  try {
    assert.deepEqual(listRuntimeModules(dir), ["a.mjs", "sub/c.mjs", "sub/deeper/d.mjs"]);
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});

test("allImportsSource imports every module relative to the harness directory", () => {
  const src = allImportsSource(["a.mjs", "sub/c.mjs"], "harness");
  assert.ok(src.includes('import * as m0 from "../runtime_src/a.mjs";'));
  assert.ok(src.includes('import * as m1 from "../runtime_src/sub/c.mjs";'));
  assert.ok(src.includes('export const expected = ["a.mjs","sub/c.mjs"];'));
});

test("buildConfig embeds modules relative to the config, first module is main", () => {
  const cfg = buildConfig({
    modules: [
      { name: "harness/main.mjs", file: "/x/harness/main.mjs" },
      { name: "runtime_src/a.mjs", file: "/x/src/a.mjs" },
    ],
    compatibilityDate: "2025-09-01",
    compatibilityFlags: ["nodejs_compat"],
    cacheDir: "/tmp/c",
    configDir: "/x/cfg",
  });
  assert.ok(cfg.indexOf('"harness/main.mjs"') < cfg.indexOf('"runtime_src/a.mjs"'));
  assert.ok(cfg.includes('esModule = embed "../harness/main.mjs"'));
  assert.ok(cfg.includes('compatibilityDate = "2025-09-01"'));
  assert.ok(cfg.includes('compatibilityFlags = ["nodejs_compat"]'));
  assert.ok(cfg.includes('cacheApiOutbound = "cache"'));
  assert.ok(cfg.includes('cache = (path = "/tmp/c")'));
  assert.ok(cfg.includes('address = "127.0.0.1:0"'));
});

test("buildConfig with no flags writes an empty list", () => {
  const cfg = buildConfig({ modules: [], compatibilityDate: "2026-12-01", compatibilityFlags: [], cacheDir: "/c", configDir: "/d" });
  assert.ok(cfg.includes("compatibilityFlags = [],"));
});

test("parseListenPort reads the named socket and tolerates partial lines", () => {
  assert.equal(parseListenPort('{"event":"listen","socket":"http","port":4321}\n', "http"), 4321);
  assert.equal(parseListenPort('{"event":"listen","socket":"other","port":1}\n{"event":"listen","socket":"http","port":2}\n', "http"), 2);
  assert.equal(parseListenPort('{"event":"listen","sock', "http"), undefined);
  assert.equal(parseListenPort("", "http"), undefined);
});

test("WorkerdStartError carries stderr and exit code in a loud message", () => {
  const err = new WorkerdStartError("boom", "service main: Uncaught Error", 1);
  assert.ok(err instanceof Error);
  assert.equal(err.name, "WorkerdStartError");
  assert.equal(err.stderr, "service main: Uncaught Error");
  assert.equal(err.exitCode, 1);
  assert.ok(err.message.includes("service main: Uncaught Error"));
  assert.ok(new WorkerdStartError("x", "", null).message.includes("(empty)"));
});

test("prepareRun writes a config that names every runtime module and fake vendor module", () => {
  const here = path.dirname(fileURLToPath(import.meta.url));
  const runtimeDir = tree({ "a.mjs": "export const a = 1;", "n/b.mjs": "export const b = 2;", "a.test.mjs": "" });
  const run = prepareRun({ runtimeDir, harnessDir: here, compatibilityDate: "2026-12-01", compatibilityFlags: [] });
  try {
    assert.deepEqual(run.modules, ["a.mjs", "n/b.mjs"]);
    const cfg = readFileSync(run.configPath, "utf8");
    for (const name of ["harness/main.mjs", "harness/all_imports.mjs", "harness/t.mjs", "runtime_src/a.mjs", "runtime_src/n/b.mjs", "runtime_src/vendor/react-dom/server.edge.mjs"]) {
      assert.ok(cfg.includes(`name = "${name}"`), name);
    }
    assert.ok(!cfg.includes("a.test.mjs"), "a test file was embedded");
    assert.ok(cfg.indexOf("harness/main.mjs") < cfg.indexOf("harness/all_imports.mjs"), "main must be the first module");
  } finally {
    run.cleanup();
    rmSync(runtimeDir, { recursive: true, force: true });
  }
});

