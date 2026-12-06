// @ts-check
// `npm run test:workerd`: runs runtime_src inside the real workerd binary at
// every compat config we support, and checks the harness fails loudly when
// workerd cannot start. Each in-Worker test becomes a node:test subtest.
//
// Configs (see WORKERD-VS-NODE.md lesson 1):
//   2026-12-01, no flags         config.LatestCFCompatDate; nodejs_compat is built in
//   2025-09-01 + nodejs_compat   minNextServerCompatDate, the oldest date the
//                                compat gate accepts for the NextServer engine
import { describe, test, after, before } from "node:test";
import assert from "node:assert/strict";
import { mkdtempSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import { fileURLToPath } from "node:url";
import workerd from "workerd";
import { WorkerdStartError, buildConfig, prepareRun, startWorkerd } from "./harness.mjs";

const here = path.dirname(fileURLToPath(import.meta.url));
const root = path.resolve(here, "../..");
const runtimeDir = path.join(root, "shared/nextcompile/runtime_src");
/** @type {string} */
const binary = /** @type {any} */ (workerd).default;

export const CONFIGS = [
  { date: "2026-12-01", flags: /** @type {string[]} */ ([]) },
  { date: "2025-09-01", flags: ["nodejs_compat"] },
];

/** @typedef {import("./worker/t.mjs").TestResult} TestResult */

for (const cfg of CONFIGS) {
  const label = `workerd ${String(workerd.version)} @ ${cfg.date}${cfg.flags.length ? ` +${cfg.flags.join(",")}` : ""}`;
  // Start workerd and fetch the results before registering subtests, so each
  // in-Worker test shows up by name.
  const run = prepareRun({ runtimeDir, harnessDir: here, compatibilityDate: cfg.date, compatibilityFlags: cfg.flags });
  /** @type {TestResult[] | null} */
  let results = null;
  /** @type {unknown} */
  let startupError = null;
  let stderr = "";
  try {
    const wd = await startWorkerd({ binary, configPath: run.configPath });
    try {
      const res = await fetch(`http://127.0.0.1:${String(wd.port)}/run`);
      const body = await res.text();
      if (res.status !== 200) {
        throw new Error(`harness Worker answered ${String(res.status)}: ${body.slice(0, 2000)}`);
      }
      results = JSON.parse(body);
    } finally {
      await wd.stop();
      stderr = wd.stderr();
    }
  } catch (err) {
    startupError = err;
  } finally {
    run.cleanup();
  }

  describe(label, () => {
    test(`starts with all ${String(run.modules.length)} runtime modules imported at top level`, () => {
      if (startupError) {
        const msg = startupError instanceof Error ? startupError.message : String(startupError);
        assert.fail(`${msg}${stderr ? `\n--- workerd stderr ---\n${stderr}` : ""}`);
      }
    });
    for (const r of results ?? []) {
      if (r.status === "todo") {
        test(r.name, { todo: r.reason ?? true }, () => {});
        continue;
      }
      test(r.name, () => {
        if (r.status === "fail" && r.error) {
          const e = new Error(`[in workerd] ${r.error.name}: ${r.error.message}\n${r.error.stack}`);
          e.name = r.error.name;
          throw e;
        }
      });
    }
  });
}

describe("workerd harness fails loudly", () => {
  /** @type {string} */
  let dir = "";
  before(() => {
    dir = mkdtempSync(path.join(tmpdir(), "nextdeploy-workerd-bad-"));
  });
  after(async () => {
    const { rmSync } = await import("node:fs");
    rmSync(dir, { recursive: true, force: true });
  });

  /**
   * @param {string} source main module source
   * @param {string} date
   * @returns {string} config path
   */
  const writeWorker = (source, date) => {
    const sub = mkdtempSync(path.join(dir, "w-"));
    const main = path.join(sub, "main.mjs");
    writeFileSync(main, source);
    const configPath = path.join(sub, "config.capnp");
    writeFileSync(
      configPath,
      buildConfig({ modules: [{ name: "main.mjs", file: main }], compatibilityDate: date, compatibilityFlags: [], cacheDir: sub, configDir: sub }),
    );
    return configPath;
  };

  test("an unsupported compat date rejects with WorkerdStartError and workerd's stderr", async () => {
    const configPath = writeWorker('export default { fetch() { return new Response("x"); } };', "2999-01-01");
    await assert.rejects(startWorkerd({ binary, configPath, timeoutMs: 10000 }), (/** @type {unknown} */ err) => {
      assert.ok(err instanceof WorkerdStartError);
      assert.ok(err.stderr.length > 0, "stderr was not captured");
      assert.ok(err.message.includes(err.stderr), "stderr is not in the error message");
      return true;
    });
  });

  test("a module-scope timer stops the Worker from starting (lesson 3)", async () => {
    const configPath = writeWorker('setTimeout(() => {}, 1); export default { fetch() { return new Response("x"); } };', "2026-12-01");
    let wd;
    try {
      wd = await startWorkerd({ binary, configPath, timeoutMs: 10000 });
    } catch (err) {
      assert.ok(err instanceof WorkerdStartError);
      assert.ok(err.stderr.length > 0);
      return;
    }
    // workerd kept serving: the Worker itself must refuse requests.
    try {
      const res = await fetch(`http://127.0.0.1:${String(wd.port)}/`);
      assert.notEqual(res.status, 200, "a Worker with a module-scope timer served a request");
    } finally {
      await wd.stop();
    }
  });

  test("a missing binary rejects with WorkerdStartError", async () => {
    const configPath = writeWorker('export default { fetch() { return new Response("x"); } };', "2026-12-01");
    await assert.rejects(startWorkerd({ binary: path.join(dir, "no-such-workerd"), configPath }), WorkerdStartError);
  });
});
