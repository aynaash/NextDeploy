// @ts-check
// Behaviour tests for the node:* built-in registry used by Turbopack's
// externalRequire inside Next.js server chunks.
// Run with: node --test shared/nextcompile/runtime_src/nextserver/builtin_registry.test.mjs

import { test } from "node:test";
import assert from "node:assert/strict";
import * as pathMod from "node:path";

import { loadBuiltinModule } from "./builtin_registry.mjs";
import fsShim, { promises as fsPromises } from "./vfs_fs_shim.mjs";

/**
 * Read a member of a module the registry returned, failing the test when the
 * module is not an object.
 *
 * @param {unknown} mod
 * @param {string} member
 * @returns {unknown}
 */
function memberOf(mod, member) {
  assert.ok(typeof mod === "object" || typeof mod === "function", `module for ${member} is ${typeof mod}`);
  assert.ok(mod !== null);
  return /** @type {Record<string, unknown>} */ (mod)[member];
}

/**
 * @param {unknown} fn
 * @param {...unknown} args
 * @returns {unknown}
 */
function call(fn, ...args) {
  assert.equal(typeof fn, "function");
  return Reflect.apply(/** @type {(...a: unknown[]) => unknown} */ (fn), undefined, args);
}

/**
 * Call `obj[name](...args)` with `obj` as `this`.
 *
 * @param {unknown} obj
 * @param {string} name
 * @param {...unknown} args
 * @returns {unknown}
 */
function callMethod(obj, name, ...args) {
  const fn = memberOf(obj, name);
  assert.equal(typeof fn, "function");
  return Reflect.apply(/** @type {(...a: unknown[]) => unknown} */ (fn), obj, args);
}

void test("fs and fs/promises resolve to the VFS shims, with or without the node: prefix", () => {
  assert.equal(loadBuiltinModule("fs"), fsShim);
  assert.equal(loadBuiltinModule("node:fs"), fsShim);
  assert.equal(loadBuiltinModule("fs/promises"), fsPromises);
  assert.equal(loadBuiltinModule("node:fs/promises"), fsPromises);
});

void test("path, path/posix and path/win32 work when called", () => {
  assert.equal(call(memberOf(loadBuiltinModule("path"), "join"), "a", "b"), "a/b");
  assert.equal(loadBuiltinModule("path/posix"), pathMod.posix);
  assert.equal(call(memberOf(loadBuiltinModule("node:path/win32"), "join"), "a", "b"), "a\\b");
});

void test("assert, assert/strict and util/types resolve to working functions", () => {
  assert.throws(() => call(loadBuiltinModule("assert/strict"), false), assert.AssertionError);
  assert.throws(() => call(memberOf(loadBuiltinModule("assert"), "strictEqual"), 1, 2), assert.AssertionError);
  assert.equal(call(memberOf(loadBuiltinModule("util/types"), "isDate"), new Date()), true);
  assert.equal(loadBuiltinModule("sys"), loadBuiltinModule("util"));
});

void test("crypto, buffer and zlib built-ins are callable", () => {
  const hash = call(memberOf(loadBuiltinModule("crypto"), "createHash"), "sha256");
  assert.equal(callMethod(hash, "update", "x"), hash);
  assert.equal(callMethod(hash, "digest", "hex"), "2d711642b726b04401627ca9fbac32f5c8530fb1903cc4db02258717921a4881");
  const BufferCtor = memberOf(loadBuiltinModule("buffer"), "Buffer");
  assert.equal(typeof memberOf(BufferCtor, "from"), "function");
  assert.equal(typeof memberOf(loadBuiltinModule("node:zlib"), "gzipSync"), "function");
});

void test("stream/web and perf_hooks expose the Web globals", () => {
  const web = loadBuiltinModule("stream/web");
  assert.equal(memberOf(web, "ReadableStream"), ReadableStream);
  assert.equal(memberOf(web, "TransformStream"), TransformStream);
  const perf = loadBuiltinModule("node:perf_hooks");
  assert.equal(typeof callMethod(memberOf(perf, "performance"), "now"), "number");
});

void test("process, console and the os stub resolve", () => {
  assert.equal(loadBuiltinModule("process"), globalThis.process);
  assert.equal(loadBuiltinModule("console"), console);
  const os = loadBuiltinModule("os");
  assert.equal(call(memberOf(os, "platform")), "linux");
  assert.equal(call(memberOf(os, "tmpdir")), "/tmp");
  assert.equal(memberOf(os, "EOL"), "\n");
});

// Smoke repro (Next 16.5.1): config-shared.js calls os.availableParallelism()
// when router-server loads; the stub lacked it, so every request was a 500
// "Cannot convert object to primitive value".
void test("the os stub answers every member Next 16.0-16.5 calls, and names a missing one", () => {
  const os = loadBuiltinModule("node:os");
  assert.equal(call(memberOf(os, "availableParallelism")), 1);
  assert.equal(/** @type {unknown[]} */ (call(memberOf(os, "cpus"))).length, 1);
  for (const name of ["homedir", "tmpdir", "platform", "totalmem", "freemem", "networkInterfaces", "setPriority"]) {
    assert.equal(typeof memberOf(os, name), "function", name);
  }
  assert.equal(typeof memberOf(os, "constants"), "object");
  assert.throws(() => call(memberOf(os, "someFutureApi")), /os\.someFutureApi\(\) is not available in Cloudflare Workers/);
  // An ESM default import of the stub is the stub; it is not a thenable.
  assert.equal(memberOf(os, "default"), os);
  assert.equal(memberOf(os, "then"), undefined);
});

void test("the remaining registered built-ins resolve to objects", () => {
  for (const spec of [
    "async_hooks",
    "constants",
    "diagnostics_channel",
    "dns",
    "dns/promises",
    "events",
    "module",
    "net",
    "querystring",
    "stream",
    "stream/promises",
    "stream/consumers",
    "string_decoder",
    "timers",
    "timers/promises",
    "tls",
    "url",
  ]) {
    const mod = loadBuiltinModule(`node:${spec}`);
    assert.ok(typeof mod === "object" || typeof mod === "function", spec);
    assert.ok(mod !== null, spec);
  }
  assert.equal(typeof memberOf(loadBuiltinModule("timers/promises"), "setTimeout"), "function");
});

void test("unknown and non-string specifiers return undefined", () => {
  assert.equal(loadBuiltinModule("nonexistent-pkg"), undefined);
  assert.equal(loadBuiltinModule("node:child_process"), undefined);
  assert.equal(loadBuiltinModule(""), undefined);
  assert.equal(loadBuiltinModule(42), undefined);
  assert.equal(loadBuiltinModule(null), undefined);
});
