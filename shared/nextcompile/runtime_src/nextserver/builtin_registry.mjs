// @ts-check
// Built-in Node.js module registry for Turbopack `Context.externalRequire`
// calls inside Next.js server chunks on Cloudflare Workers (`nodejs_compat`).
//
// Because esbuild marks `node:*` imports external, dynamic `require(expr)` calls
// inside `[turbopack]_runtime.js` cannot be resolved statically at bundle time.
// Importing these supported `node:*` modules here ensures esbuild emits valid
// static ESM imports and `__ndDynRequire` can return them synchronously.

import * as assertMod from "node:assert";
import * as asyncHooksMod from "node:async_hooks";
import * as bufferMod from "node:buffer";
import * as constantsMod from "node:constants";
import * as cryptoMod from "node:crypto";
import * as diagnosticsChannelMod from "node:diagnostics_channel";
import * as dnsMod from "node:dns";
import * as dnsPromisesMod from "node:dns/promises";
import * as eventsMod from "node:events";
import * as moduleMod from "node:module";
import * as netMod from "node:net";
import * as pathMod from "node:path";
import * as querystringMod from "node:querystring";
import * as streamMod from "node:stream";
import * as streamConsumersMod from "node:stream/consumers";
import * as streamPromisesMod from "node:stream/promises";
import * as stringDecoderMod from "node:string_decoder";
import * as timersMod from "node:timers";
import * as timersPromisesMod from "node:timers/promises";
import * as tlsMod from "node:tls";
import * as urlMod from "node:url";
import * as utilMod from "node:util";
import * as zlibMod from "node:zlib";

import fsShim, { promises as fsPromisesShim } from "./vfs_fs_shim.mjs";

/**
 * A `node:*` namespace import whose `default` export is the CommonJS module
 * object resolves to that object, so `require("x")` callers see the same
 * shape as in Node.
 *
 * @param {object} mod
 * @returns {unknown}
 */
function unwrapCjs(mod) {
  const def = "default" in mod ? mod.default : undefined;
  if (typeof def === "function" || (typeof def === "object" && def !== null)) {
    return def;
  }
  return mod;
}

/**
 * Globals read here that are optional in workerd (or missing from the
 * merged workers-types / @types/node global type): read as properties so a
 * missing one is `undefined`, never a ReferenceError.
 *
 * @type {typeof globalThis & {
 *   process?: unknown,
 *   console?: unknown,
 *   performance?: unknown,
 *   PerformanceObserver?: unknown,
 *   ByteLengthQueuingStrategy?: unknown,
 *   CountQueuingStrategy?: unknown,
 * }}
 */
const g = globalThis;

const osStub = {
  EOL: "\n",
  platform: () => "linux",
  arch: () => "x64",
  tmpdir: () => "/tmp",
  homedir: () => "/",
  hostname: () => "cloudflare-worker",
  cpus: () => [{ model: "workerd", speed: 1000 }],
  totalmem: () => 134217728,
  freemem: () => 67108864,
  networkInterfaces: () => ({}),
  constants: {},
};

/**
 * Resolve a Node built-in module specifier (with or without `node:` prefix).
 * Returns `undefined` when `spec` is not a registered built-in.
 *
 * @param {unknown} spec
 * @returns {unknown}
 */
export function loadBuiltinModule(spec) {
  if (typeof spec !== "string" || !spec) return undefined;
  const bare = spec.startsWith("node:") ? spec.slice(5) : spec;

  switch (bare) {
    case "fs":
      return fsShim;
    case "fs/promises":
      return fsPromisesShim;
    case "path":
      return unwrapCjs(pathMod);
    case "path/posix":
      return pathMod.posix;
    case "path/win32":
      return pathMod.win32;
    case "assert":
      return unwrapCjs(assertMod);
    case "assert/strict":
      return assertMod.strict;
    case "async_hooks":
      return unwrapCjs(asyncHooksMod);
    case "buffer":
      return unwrapCjs(bufferMod);
    case "constants":
      return unwrapCjs(constantsMod);
    case "crypto":
      return unwrapCjs(cryptoMod);
    case "diagnostics_channel":
      return unwrapCjs(diagnosticsChannelMod);
    case "dns":
      return unwrapCjs(dnsMod);
    case "dns/promises":
      return unwrapCjs(dnsPromisesMod);
    case "events":
      return unwrapCjs(eventsMod);
    case "module":
      return unwrapCjs(moduleMod);
    case "net":
      return unwrapCjs(netMod);
    case "querystring":
      return unwrapCjs(querystringMod);
    case "stream":
      return unwrapCjs(streamMod);
    case "stream/promises":
      return unwrapCjs(streamPromisesMod);
    case "stream/consumers":
      return unwrapCjs(streamConsumersMod);
    case "stream/web":
      return {
        ReadableStream,
        WritableStream,
        TransformStream,
        ByteLengthQueuingStrategy: g.ByteLengthQueuingStrategy,
        CountQueuingStrategy: g.CountQueuingStrategy,
      };
    case "string_decoder":
      return unwrapCjs(stringDecoderMod);
    case "sys":
      return unwrapCjs(utilMod);
    case "timers":
      return unwrapCjs(timersMod);
    case "timers/promises":
      return unwrapCjs(timersPromisesMod);
    case "tls":
      return unwrapCjs(tlsMod);
    case "url":
      return unwrapCjs(urlMod);
    case "util":
      return unwrapCjs(utilMod);
    case "util/types":
      return utilMod.types;
    case "zlib":
      return unwrapCjs(zlibMod);
    case "process":
      return g.process;
    case "console":
      return g.console;
    case "perf_hooks":
      return {
        performance: g.performance,
        PerformanceObserver: g.PerformanceObserver,
      };
    case "os":
      return osStub;
    default:
      return undefined;
  }
}
