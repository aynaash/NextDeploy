#!/usr/bin/env node
// @ts-check
// kumo.mjs runs commands against kumo, a local AWS emulator
// (github.com/sivchari/kumo): no account, no auth, in memory.
//
//   node tools/kumo/kumo.mjs -- <cmd> [args...] [-- <cmd> [args...]]...
//
// With KUMO_ENDPOINT already set (CI's service container), it waits for that
// endpoint to answer and runs the commands. Otherwise it starts kumo on a free
// port, waits until it answers, runs the commands, and always stops kumo after.
// Commands run in order, without a shell, and stop at the first failure. Each
// gets KUMO_ENDPOINT, AWS_ENDPOINT_URL and static test credentials, so an SDK
// call can never reach a real AWS account by accident.
//
// The binary: $KUMO_BIN, else `kumo` on PATH, else the pinned version in
// .cache/kumo/<version>/ (gitignored), installed with `go install` if missing.
import { spawn, spawnSync } from "node:child_process";
import { existsSync, mkdirSync } from "node:fs";
import net from "node:net";
import path from "node:path";
import { isMain } from "../jsenv/is-main.mjs";

export const KUMO_VERSION = "v0.33.1";
export const KUMO_MODULE = "github.com/sivchari/kumo/cmd/kumo";

/** Raised when kumo cannot start or never answers; carries its output. */
export class KumoStartError extends Error {
  /**
   * @param {string} message
   * @param {string} output
   */
  constructor(message, output) {
    super(`${message}\n--- kumo output ---\n${output || "(empty)"}\n--- end kumo output ---`);
    this.name = "KumoStartError";
    this.output = output;
  }
}

/**
 * Split argv on "--" into commands. Leading text before the first "--" is not
 * allowed, so a typo can't be mistaken for a command.
 * @param {string[]} argv
 * @returns {string[][] | null} null on bad usage
 */
export function parseCommands(argv) {
  if (argv[0] !== "--") return null;
  /** @type {string[][]} */
  const cmds = [];
  for (const a of argv) {
    if (a === "--") cmds.push([]);
    else cmds.at(-1)?.push(a);
  }
  return cmds.length > 0 && cmds.every((c) => c.length > 0) ? cmds : null;
}

/**
 * Environment for the commands run against kumo.
 * @param {Record<string, string | undefined>} env
 * @param {string} endpoint
 * @returns {Record<string, string | undefined>}
 */
export function commandEnv(env, endpoint) {
  return {
    ...env,
    KUMO_ENDPOINT: endpoint,
    AWS_ENDPOINT_URL: endpoint,
    AWS_ACCESS_KEY_ID: "test",
    AWS_SECRET_ACCESS_KEY: "test",
    AWS_REGION: "us-east-1",
    AWS_DEFAULT_REGION: "us-east-1",
    AWS_SESSION_TOKEN: undefined,
    AWS_PROFILE: undefined,
  };
}

/**
 * Find an executable on PATH.
 * @param {string} name
 * @param {string | undefined} pathEnv
 * @returns {string | undefined}
 */
export function which(name, pathEnv) {
  for (const dir of (pathEnv ?? "").split(path.delimiter)) {
    if (!dir) continue;
    const p = path.join(dir, name);
    if (existsSync(p)) return p;
  }
  return undefined;
}

/**
 * Resolve the kumo binary, installing the pinned version if needed.
 * @param {{ env: Record<string, string | undefined>, cwd: string, log: (s: string) => void, install: (gobin: string) => number }} o
 * @returns {string}
 */
export function resolveKumo(o) {
  const fromEnv = o.env["KUMO_BIN"];
  if (fromEnv) return fromEnv;
  const onPath = which("kumo", o.env["PATH"]);
  if (onPath) return onPath;
  const gobin = path.join(o.cwd, ".cache", "kumo", KUMO_VERSION);
  const cached = path.join(gobin, "kumo");
  if (existsSync(cached)) return cached;
  o.log(`kumo: installing ${KUMO_MODULE}@${KUMO_VERSION} into ${gobin}\n`);
  mkdirSync(gobin, { recursive: true });
  const code = o.install(gobin);
  if (code !== 0 || !existsSync(cached)) {
    throw new KumoStartError(`go install ${KUMO_MODULE}@${KUMO_VERSION} failed (exit ${String(code)}); install Go or set KUMO_BIN`, "");
  }
  return cached;
}

/** @returns {Promise<number>} a port that was free a moment ago */
export function freePort() {
  return new Promise((resolve, reject) => {
    const srv = net.createServer();
    srv.on("error", reject);
    srv.listen(0, "127.0.0.1", () => {
      const addr = srv.address();
      const port = typeof addr === "object" && addr ? addr.port : 0;
      srv.close(() => { resolve(port); });
    });
  });
}

/**
 * Poll until the endpoint answers any HTTP response.
 * @param {string} endpoint
 * @param {{ timeoutMs: number, alive: () => boolean, output: () => string }} o
 * @returns {Promise<void>}
 */
export async function waitReady(endpoint, o) {
  const deadline = Date.now() + o.timeoutMs;
  while (Date.now() < deadline) {
    if (!o.alive()) throw new KumoStartError(`kumo exited before ${endpoint} answered`, o.output());
    try {
      await fetch(endpoint, { signal: AbortSignal.timeout(1000) });
      return;
    } catch {
      await new Promise((r) => setTimeout(r, 100));
    }
  }
  throw new KumoStartError(`kumo did not answer at ${endpoint} within ${String(o.timeoutMs)}ms`, o.output());
}

/**
 * Start kumo on a free port.
 * @param {string} bin
 * @param {Record<string, string | undefined>} env
 * @returns {Promise<{ endpoint: string, stop: () => Promise<void> }>}
 */
export async function startKumo(bin, env) {
  const port = await freePort();
  const endpoint = `http://127.0.0.1:${String(port)}`;
  let output = "";
  let exited = false;
  const child = spawn(bin, [], { env: { ...env, KUMO_PORT: String(port) }, stdio: ["ignore", "pipe", "pipe"] });
  child.stdout.setEncoding("utf8");
  child.stderr.setEncoding("utf8");
  child.stdout.on("data", (/** @type {string} */ d) => { output += d; });
  child.stderr.on("data", (/** @type {string} */ d) => { output += d; });
  const done = new Promise((resolve) => {
    child.on("close", () => { exited = true; resolve(undefined); });
  });
  /** @type {Error | null} */
  let spawnError = null;
  child.on("error", (err) => { spawnError = err; exited = true; });
  const stop = async () => {
    if (!exited) child.kill("SIGTERM");
    await Promise.race([done, new Promise((r) => setTimeout(r, 5000))]);
    if (!exited) child.kill("SIGKILL");
  };
  try {
    await waitReady(endpoint, { timeoutMs: 15000, alive: () => !exited, output: () => (spawnError ? `${String(spawnError)}\n${output}` : output) });
  } catch (err) {
    await stop();
    throw err;
  }
  return { endpoint, stop };
}

/**
 * @typedef {{
 *   cwd: string,
 *   env: Record<string, string | undefined>,
 *   stdout: (s: string) => void,
 *   stderr: (s: string) => void,
 *   run: (cmd: string[], env: Record<string, string | undefined>) => number,
 *   start: (bin: string, env: Record<string, string | undefined>) => Promise<{ endpoint: string, stop: () => Promise<void> }>,
 *   wait: (endpoint: string) => Promise<void>,
 *   install: (gobin: string) => number,
 * }} IO
 */

/**
 * @param {string[]} argv
 * @param {IO} io
 * @returns {Promise<number>} exit code
 */
export async function main(argv, io) {
  const cmds = parseCommands(argv);
  if (!cmds) {
    io.stderr("usage: node tools/kumo/kumo.mjs -- <cmd> [args...] [-- <cmd> [args...]]...\n");
    return 2;
  }
  let endpoint = io.env["KUMO_ENDPOINT"] ?? "";
  /** @type {() => Promise<void>} */
  let stop = async () => {};
  try {
    if (endpoint) {
      io.stdout(`kumo: using KUMO_ENDPOINT=${endpoint}\n`);
      await io.wait(endpoint);
    } else {
      const bin = resolveKumo({ env: io.env, cwd: io.cwd, log: io.stdout, install: io.install });
      const started = await io.start(bin, io.env);
      endpoint = started.endpoint;
      stop = started.stop;
      io.stdout(`kumo: started ${bin} at ${endpoint}\n`);
    }
  } catch (err) {
    io.stderr(`kumo: could not start or reach kumo.\n${err instanceof Error ? err.message : String(err)}\n`);
    await stop();
    return 1;
  }
  try {
    const env = commandEnv(io.env, endpoint);
    for (const cmd of cmds) {
      io.stdout(`kumo: running ${cmd.join(" ")}\n`);
      const code = io.run(cmd, env);
      if (code !== 0) {
        io.stderr(`kumo: \`${cmd.join(" ")}\` failed with exit ${String(code)}\n`);
        return code;
      }
    }
    return 0;
  } finally {
    await stop();
  }
}

if (isMain(import.meta.url)) {
  process.exitCode = await main(process.argv.slice(2), {
    cwd: process.cwd(),
    env: process.env,
    stdout: (s) => process.stdout.write(s),
    stderr: (s) => process.stderr.write(s),
    run: (cmd, env) => {
      const [bin, ...args] = cmd;
      // "node" means this Node, so a suite runs on the version check-node approved.
      const r = spawnSync(bin === "node" ? process.execPath : (bin ?? ""), args, { stdio: "inherit", env });
      if (r.error) process.stderr.write(`kumo: ${r.error.message}\n`);
      return r.status ?? 1;
    },
    start: startKumo,
    wait: (endpoint) => waitReady(endpoint, { timeoutMs: 30000, alive: () => true, output: () => "" }),
    install: (gobin) =>
      spawnSync("go", ["install", `${KUMO_MODULE}@${KUMO_VERSION}`], { stdio: "inherit", env: { ...process.env, GOBIN: gobin } }).status ?? 1,
  });
}
