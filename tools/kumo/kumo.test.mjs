// @ts-check
import { test } from "node:test";
import assert from "node:assert/strict";
import { chmodSync, mkdirSync, mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import { KUMO_VERSION, KumoStartError, commandEnv, main, parseCommands, resolveKumo, startKumo, which } from "./kumo.mjs";

test("parseCommands splits on -- and rejects empty or unprefixed commands", () => {
  assert.deepEqual(parseCommands(["--", "go", "test", "./...", "--", "node", "x.mjs"]), [["go", "test", "./..."], ["node", "x.mjs"]]);
  assert.equal(parseCommands(["go", "test"]), null);
  assert.equal(parseCommands(["--"]), null);
  assert.equal(parseCommands(["--", "a", "--"]), null);
  assert.equal(parseCommands([]), null);
});

test("commandEnv points SDKs at kumo with static test credentials only", () => {
  const env = commandEnv({ PATH: "/bin", AWS_PROFILE: "prod", AWS_SESSION_TOKEN: "real", AWS_ACCESS_KEY_ID: "AKIAREAL" }, "http://127.0.0.1:9");
  assert.equal(env["KUMO_ENDPOINT"], "http://127.0.0.1:9");
  assert.equal(env["AWS_ENDPOINT_URL"], "http://127.0.0.1:9");
  assert.equal(env["AWS_ACCESS_KEY_ID"], "test");
  assert.equal(env["AWS_PROFILE"], undefined);
  assert.equal(env["AWS_SESSION_TOKEN"], undefined);
  assert.equal(env["PATH"], "/bin");
});

/**
 * @param {Record<string, string>} files name -> shell script body
 * @returns {string}
 */
function binDir(files) {
  const dir = mkdtempSync(path.join(tmpdir(), "kumo-test-"));
  for (const [name, body] of Object.entries(files)) {
    writeFileSync(path.join(dir, name), body);
    chmodSync(path.join(dir, name), 0o755);
  }
  return dir;
}

test("which finds an executable on PATH", () => {
  const dir = binDir({ kumo: "#!/bin/sh\n" });
  try {
    assert.equal(which("kumo", `/nonexistent${path.delimiter}${dir}`), path.join(dir, "kumo"));
    assert.equal(which("kumo", "/nonexistent"), undefined);
    assert.equal(which("kumo", undefined), undefined);
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});

test("resolveKumo: KUMO_BIN, then PATH, then the pinned cache, installing it if missing", () => {
  const cwd = mkdtempSync(path.join(tmpdir(), "kumo-cwd-"));
  const pathDir = binDir({ kumo: "#!/bin/sh\n" });
  try {
    const log = () => {};
    const noInstall = () => { throw new Error("must not install"); };
    assert.equal(resolveKumo({ env: { KUMO_BIN: "/opt/kumo" }, cwd, log, install: noInstall }), "/opt/kumo");
    assert.equal(resolveKumo({ env: { PATH: pathDir }, cwd, log, install: noInstall }), path.join(pathDir, "kumo"));
    /** @type {string[]} */
    const installs = [];
    const cached = path.join(cwd, ".cache", "kumo", KUMO_VERSION, "kumo");
    const install = (/** @type {string} */ gobin) => {
      installs.push(gobin);
      writeFileSync(path.join(gobin, "kumo"), "");
      return 0;
    };
    assert.equal(resolveKumo({ env: { PATH: "" }, cwd, log, install }), cached);
    assert.equal(resolveKumo({ env: { PATH: "" }, cwd, log, install }), cached);
    assert.equal(installs.length, 1, "the cached binary must be reused");
    const cwd2 = mkdtempSync(path.join(tmpdir(), "kumo-cwd-"));
    try {
      assert.throws(() => resolveKumo({ env: { PATH: "" }, cwd: cwd2, log, install: () => 1 }), KumoStartError);
    } finally {
      rmSync(cwd2, { recursive: true, force: true });
    }
  } finally {
    rmSync(cwd, { recursive: true, force: true });
    rmSync(pathDir, { recursive: true, force: true });
  }
});

test("startKumo: serves on KUMO_PORT until stopped", async () => {
  // A stand-in for kumo: any HTTP server on $KUMO_PORT.
  const server = `require("http").createServer((q, s) => s.end("ok")).listen(Number(process.env.KUMO_PORT), "127.0.0.1")`;
  const dir = binDir({ kumo: `#!/bin/sh\nexec "${process.execPath}" -e '${server}'\n` });
  try {
    const k = await startKumo(path.join(dir, "kumo"), process.env);
    const res = await fetch(k.endpoint);
    assert.equal(await res.text(), "ok");
    await k.stop();
    await assert.rejects(fetch(k.endpoint), TypeError);
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});

test("startKumo: a binary that exits fails loudly with its output", async () => {
  const dir = binDir({ kumo: "#!/bin/sh\necho 'listen: address already in use' >&2\nexit 3\n" });
  try {
    await assert.rejects(startKumo(path.join(dir, "kumo"), process.env), (/** @type {unknown} */ err) => {
      assert.ok(err instanceof KumoStartError);
      assert.ok(err.output.includes("address already in use"));
      return true;
    });
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});

test("startKumo: a missing binary fails with KumoStartError", async () => {
  await assert.rejects(startKumo(path.join(tmpdir(), "definitely-no-kumo-here"), process.env), KumoStartError);
});

/**
 * @param {Record<string, string>} env
 * @param {number[]} codes exit codes the fake commands return, in order
 */
function fakeIO(env, codes = []) {
  /** @type {{ cmd: string[], env: Record<string, string | undefined> }[]} */
  const runs = [];
  const log = /** @type {string[]} */ ([]);
  const state = { started: 0, stopped: 0, waited: /** @type {string[]} */ ([]) };
  return {
    runs,
    log,
    state,
    io: {
      cwd: "/nonexistent",
      env,
      stdout: (/** @type {string} */ s) => { log.push(s); },
      stderr: (/** @type {string} */ s) => { log.push(s); },
      run: (/** @type {string[]} */ cmd, /** @type {Record<string, string | undefined>} */ e) => { runs.push({ cmd, env: e }); return codes.shift() ?? 0; },
      start: async () => {
        state.started++;
        return { endpoint: "http://127.0.0.1:4566", stop: async () => { state.stopped++; } };
      },
      wait: async (/** @type {string} */ ep) => { state.waited.push(ep); },
      install: () => 1,
    },
  };
}

test("main: starts kumo, runs every command with the endpoint, stops kumo", async () => {
  const f = fakeIO({ KUMO_BIN: "/k" });
  assert.equal(await main(["--", "go", "test", "--", "node", "t.mjs"], f.io), 0);
  assert.deepEqual(f.runs.map((r) => r.cmd), [["go", "test"], ["node", "t.mjs"]]);
  assert.equal(f.runs[0]?.env["KUMO_ENDPOINT"], "http://127.0.0.1:4566");
  assert.deepEqual([f.state.started, f.state.stopped], [1, 1]);
});

test("main: stops at the first failing command and still stops kumo", async () => {
  const f = fakeIO({ KUMO_BIN: "/k" }, [4, 0]);
  assert.equal(await main(["--", "a", "--", "b"], f.io), 4);
  assert.equal(f.runs.length, 1);
  assert.equal(f.state.stopped, 1);
});

test("main: with KUMO_ENDPOINT set it waits for that endpoint and starts nothing", async () => {
  const f = fakeIO({ KUMO_ENDPOINT: "http://localhost:4566" });
  assert.equal(await main(["--", "a"], f.io), 0);
  assert.deepEqual(f.state.waited, ["http://localhost:4566"]);
  assert.equal(f.state.started, 0);
  assert.equal(f.runs[0]?.env["AWS_ENDPOINT_URL"], "http://localhost:4566");
});

test("main: fails loudly when kumo cannot start, and runs nothing", async () => {
  const f = fakeIO({ KUMO_BIN: "/k" });
  f.io.start = async () => { throw new KumoStartError("kumo exited", "boom output"); };
  assert.equal(await main(["--", "a"], f.io), 1);
  assert.equal(f.runs.length, 0);
  assert.ok(f.log.join("").includes("boom output"));
  const g = fakeIO({ KUMO_ENDPOINT: "http://localhost:1" });
  g.io.wait = async () => { throw new KumoStartError("no answer", ""); };
  assert.equal(await main(["--", "a"], g.io), 1);
  assert.equal(g.runs.length, 0);
});

test("main: bad usage exits 2", async () => {
  const f = fakeIO({});
  assert.equal(await main([], f.io), 2);
  assert.equal(await main(["a"], f.io), 2);
});

test("resolveKumo creates the cache dir before installing", () => {
  const cwd = mkdtempSync(path.join(tmpdir(), "kumo-cwd-"));
  try {
    let sawDir = false;
    assert.throws(() =>
      resolveKumo({
        env: { PATH: "" },
        cwd,
        log: () => {},
        install: (gobin) => {
          mkdirSync(gobin, { recursive: true });
          sawDir = true;
          return 0;
        },
      }),
    KumoStartError);
    assert.equal(sawDir, true);
  } finally {
    rmSync(cwd, { recursive: true, force: true });
  }
});
