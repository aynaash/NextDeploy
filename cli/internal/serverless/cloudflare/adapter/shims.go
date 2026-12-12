package adapter

import "strconv"

// JavaScript sources the esbuild plugins inject into the Worker bundle.
//
// These strings are DATA: they are emitted byte-for-byte into worker.mjs.
// Lines longer than the Go line limit are split with `+` concatenation at a
// point that keeps the resulting bytes identical (shims_test.go pins them).

// legacyBannerJS is prepended to the legacy-engine Worker bundle.
const legacyBannerJS = "var __dirname = \"/\"; var __filename = \"/worker.mjs\"; " +
	"globalThis.__dirname = \"/\"; globalThis.__filename = \"/worker.mjs\"; " +
	"process.env.NEXT_RUNTIME = process.env.NEXT_RUNTIME || \"edge\";"

// nextServerBannerJS is prepended to the nextserver-engine Worker bundle.
const nextServerBannerJS = "var __dirname = \"/\"; var __filename = \"/worker.mjs\"; " +
	"globalThis.__dirname = \"/\"; globalThis.__filename = \"/worker.mjs\"; " +
	"if (typeof process !== \"undefined\" && process.env) { process.env.NODE_ENV = \"production\"; " +
	"process.env.NEXT_RUNTIME = process.env.NEXT_RUNTIME || \"nodejs\"; }"

// trimStubJS replaces packages the nextserver engine trims from the bundle
// (build tooling, native binaries) with an inert, infinitely chainable proxy
// that is not thenable, so awaiting it settles.
const trimStubJS = `
const stub = new Proxy(function() {}, {
	get: (_t, prop) => {
		if (prop === "__esModule") return true;
		if (prop === "default") return stub;
		// Not thenable: await on the stub must settle, not hang forever.
		if (prop === "then") return undefined;
		return stub;
	},
	apply: () => stub,
	construct: () => stub,
});
module.exports = stub;
`

// nativeRouteStubJS replaces next/dist/server/lib/native-route.external.js,
// Next 16.5's runtime for route.go routes and proxy.go: it runs Go binaries as
// child processes. Reached on Workers, it fails with an error that says so.
const nativeRouteStubJS = `
const message = "Next.js native routes (experimental.goRoutes route.go and proxy.go) run Go binaries as child " +
	"processes, which Cloudflare Workers cannot start. NextDeploy's Cloudflare engine does not support them: " +
	"use a route.ts / proxy.ts instead.";
class NativeRouteManager {
	constructor() {
		throw new Error(message);
	}
}
function observeNativeRouteWorkers() {
	throw new Error(message);
}
module.exports = { NativeRouteManager, observeNativeRouteWorkers };
`

// dynamicRequireHelper defines the runtime resolvers that rewritten dynamic
// `require(expr)` / `dynamicImportEsmDefault(expr)` calls delegate to.
const dynamicRequireHelper = `
const __ndDynRequire = (spec) => {
  if (typeof spec === "string" && spec.includes("__nextdeploy_cf_cache_handler__") ` +
	`&& globalThis.__nextdeployCacheHandler) {
    return globalThis.__nextdeployCacheHandler;
  }
  const loaded = globalThis.__nextdeployLoadModule?.(spec);
  if (loaded !== undefined) return loaded;
  const builtin = globalThis.__nextdeployLoadBuiltin?.(spec);
  if (builtin !== undefined) return builtin;
  if (typeof spec === "string" && spec.endsWith(".json") && globalThis.__nextdeployVFS?.files) {
    const clean = spec.replace(/\\/g, "/").replace(/^\/+/, "");
    const nextIdx = clean.indexOf(".next/");
    const key = nextIdx >= 0 ? clean.slice(nextIdx) : clean;
    if (Object.prototype.hasOwnProperty.call(globalThis.__nextdeployVFS.files, key)) {
      return JSON.parse(globalThis.__nextdeployVFS.files[key]);
    }
  }
  const err = new Error("Cannot find module '" + spec + "'");
  err.code = "MODULE_NOT_FOUND";
  throw err;
};
const __ndDynImport = async (spec) => {
  if (typeof spec === "string" && spec.includes("__nextdeploy_cf_cache_handler__") ` +
	`&& globalThis.__nextdeployCacheHandler) {
    return { default: globalThis.__nextdeployCacheHandler };
  }
  const loaded = globalThis.__nextdeployLoadModule?.(spec);
  if (loaded !== undefined) return loaded;
  const builtin = globalThis.__nextdeployLoadBuiltin?.(spec);
  if (builtin !== undefined) return { default: builtin, ...builtin };
  const err = new Error("Cannot find module '" + spec + "' ` +
	`(dynamic runtime import is not supported in Cloudflare Workers)");
  err.code = "MODULE_NOT_FOUND";
  throw err;
};
`

// requireHookShimJS replaces next/dist/server/require-hook.js, which
// monkey-patches Node's Module.prototype.require (absent in Workers / ESM).
const requireHookShimJS = `
const hookPropertyMap = new Map();
const defaultOverrides = {};
function addHookAliases(aliases = []) {
  for (const [k, v] of aliases) hookPropertyMap.set(k, v);
}
module.exports = { addHookAliases, defaultOverrides, hookPropertyMap };
`

// configTSRequireHookShimJS replaces next/dist/build/next-config-ts/require-hook.js,
// which reads require.extensions at load time (undefined in workerd). It only
// serves next.config.ts transpilation, which never runs on Workers: the config
// arrives pre-resolved in __NEXT_PRIVATE_STANDALONE_CONFIG.
const configTSRequireHookShimJS = `
function unsupported() {
  throw new Error("next.config.ts transpilation is not available on Cloudflare Workers");
}
module.exports = { registerHook: unsupported, deregisterHook: unsupported, requireFromString: unsupported };
`

// serveStaticShimJS replaces next/dist/server/serve-static.js. The original
// loads Next's compiled send, whose depd dependency calls new Function at load
// time (eval is forbidden in workerd). router-server answers public/ files
// with serveStatic after middleware and i18n, so it hands the request to the
// runtime's send-compatible serveStatic (nextserver/serve_static.mjs, installed
// by installNextServerGlobals as globalThis.__nextdeployServeStatic), which
// reads the file through the VFS from R2. Without the driver it reports
// ENOENT. getContentType/getExtension keep working from a fixed table
// (image-optimizer's fallback path and serveStatic's Content-Type use them).
const serveStaticShimJS = `
const types = {
  avif: "image/avif", bmp: "image/bmp", css: "text/css", csv: "text/csv", gif: "image/gif",
  heic: "image/heic", htm: "text/html", html: "text/html", icns: "image/x-icns", ico: "image/x-icon",
  jpeg: "image/jpeg", jpg: "image/jpeg", js: "application/javascript", json: "application/json",
  jxl: "image/jxl", map: "application/json", mjs: "application/javascript", mp3: "audio/mpeg",
  mp4: "video/mp4", otf: "font/otf", pdf: "application/pdf", png: "image/png", svg: "image/svg+xml",
  tif: "image/tiff", tiff: "image/tiff", ttf: "font/ttf", txt: "text/plain", wasm: "application/wasm",
  webm: "video/webm", webmanifest: "application/manifest+json", webp: "image/webp", woff: "font/woff",
  woff2: "font/woff2", xml: "application/xml",
};
const extensions = {};
for (const [ext, type] of Object.entries(types)) {
  if (!(type in extensions)) extensions[type] = ext;
}
// Preferred extensions where a type has several, as send's mime answers.
extensions["image/jpeg"] = "jpeg";
extensions["text/html"] = "html";
extensions["image/tiff"] = "tiff";
function getContentType(extWithoutDot) {
  return types[String(extWithoutDot).toLowerCase()] || null;
}
function getExtension(contentType) {
  return extensions[String(contentType).split(";")[0].trim().toLowerCase()] || null;
}
function serveStatic(req, res, path, opts) {
  const serve = globalThis.__nextdeployServeStatic;
  if (typeof serve !== "function") {
    const err = new Error("No static file serving from the Worker VFS");
    err.code = "ENOENT";
    return Promise.reject(err);
  }
  return serve(req, res, path, opts, getContentType);
}
module.exports = { getContentType, getExtension, serveStatic };
`

// edgeSandboxShimJS replaces next/dist/server/web/sandbox/index.js. Upstream,
// run() evaluates an Edge-runtime function (middleware.ts, edge routes) in a
// node:vm context built by the edge-runtime package; workerd has neither eval
// nor node:vm. run() hands the call to the runtime's edge sandbox
// (nextserver/edge_sandbox.mjs, installed by installNextServerGlobals as
// globalThis.__nextdeployEdgeSandbox), which evaluates the function's bundled
// files in the Worker's own Edge-runtime global scope. Without the driver it
// rejects, so a middleware is never skipped silently.
const edgeSandboxShimJS = `
const ErrorSource = Symbol("SandboxError");
function run(params) {
  const sandbox = globalThis.__nextdeployEdgeSandbox;
  if (typeof sandbox !== "function") {
    return Promise.reject(new Error("Edge-runtime function " + (params && params.name) +
      " cannot run: NextDeploy's edge sandbox is not installed"));
  }
  return sandbox(params);
}
function getRuntimeContext() {
  throw new Error("Next's edge-runtime VM context is not available in Cloudflare Workers");
}
function clearModuleContext() {}
module.exports = { ErrorSource, run, getRuntimeContext, clearModuleContext };
`

// nodeEnvironmentShimJS replaces next/dist/server/node-environment.js and
// keeps only the AsyncLocalStorage baseline that is safe in workerd.
const nodeEnvironmentShimJS = `
if (typeof globalThis.AsyncLocalStorage !== "function") {
  const { AsyncLocalStorage } = require("node:async_hooks");
  globalThis.AsyncLocalStorage = AsyncLocalStorage;
}
module.exports = {};
`

// loadManifestShimJS replaces next/dist/server/load-manifest.external.js,
// whose evalManifest uses vm.runInNewContext (forbidden in Workers).
const loadManifestShimJS = `
const fs = require("fs");
const pathMod = require("path");
const sharedCache = new Map();
function loadManifest(manifestPath, shouldCache = true, cache = sharedCache, skipParse = false, handleMissing = false) {
  const cached = shouldCache && cache && cache.get(manifestPath);
  if (cached) return cached;
  let manifest;
  if (handleMissing) {
    try {
      manifest = fs.readFileSync(manifestPath, "utf8");
    } catch {
      if (shouldCache && cache) cache.set(manifestPath, undefined);
      return undefined;
    }
  } else {
    manifest = fs.readFileSync(manifestPath, "utf8");
  }
  if (!skipParse) {
    manifest = JSON.parse(manifest);
  }
  if (shouldCache && cache) cache.set(manifestPath, manifest);
  return manifest;
}
function evalManifest(manifestPath, shouldCache = true, cache = sharedCache, handleMissing = false) {
  const cached = shouldCache && cache && cache.get(manifestPath);
  if (cached) return cached;
  globalThis.__RSC_MANIFEST = globalThis.__RSC_MANIFEST || {};
  const loaded = globalThis.__nextdeployLoadModule?.(manifestPath);
  if (loaded === undefined) {
    if (handleMissing) {
      if (shouldCache && cache) cache.set(manifestPath, undefined);
      return undefined;
    }
    const err = new Error("ENOENT: no such manifest '" + manifestPath + "'");
    err.code = "ENOENT";
    throw err;
  }
  const result = { __RSC_MANIFEST: globalThis.__RSC_MANIFEST };
  if (shouldCache && cache) cache.set(manifestPath, result);
  return result;
}
function evalManifestFromRelativePath({ projectDir, distDir, manifest, shouldCache, cache, handleMissing }) {
  const manifestPath = pathMod.join(projectDir || "/", distDir || ".next", manifest);
  return evalManifest(manifestPath, shouldCache, cache, handleMissing);
}
function loadManifestFromRelativePath({ projectDir, distDir, manifest, shouldCache, cache, skipParse, ` +
	`handleMissing, useEval }) {
  try {
    const manifestPath = pathMod.join(projectDir || "/", distDir || ".next", manifest);
    if (useEval) {
      return evalManifest(manifestPath, shouldCache, cache, handleMissing);
    }
    return loadManifest(manifestPath, shouldCache, cache, skipParse, handleMissing);
  } catch (err) {
    if (handleMissing) return undefined;
    throw err;
  }
}
function clearManifestCache(manifestPath, cache = sharedCache) {
  return cache ? cache.delete(manifestPath) : false;
}
module.exports = { loadManifest, evalManifest, evalManifestFromRelativePath, loadManifestFromRelativePath, ` +
	`clearManifestCache };
`

// fastSetImmediateShimJS replaces
// next/dist/server/node-environment-extensions/fast-set-immediate.external.js,
// which mutates require("node:timers").setImmediate at load time and throws
// on esbuild's read-only ESM namespace wrapper in Workers.
const fastSetImmediateShimJS = `
const unpatchedSetImmediate = typeof globalThis.setImmediate === "function"
  ? globalThis.setImmediate.bind(globalThis)
  : (fn, ...args) => setTimeout(fn, 0, ...args);
function DANGEROUSLY_runPendingImmediatesAfterCurrentTask() {}
function expectNoPendingImmediates() {}
class ImmediateTracker {
  hasPendingImmediates() { return false; }
  scheduleIdleCheck() {}
  onIdle(callback) {
    // Next's contract: idle is reported in a native immediate, after the
    // immediates already queued. Timer fallback where setImmediate is absent.
    let canceled = false;
    const run = () => { if (!canceled) callback(); };
    if (typeof globalThis.setImmediate === "function") {
      const id = globalThis.setImmediate(run);
      return () => { canceled = true; globalThis.clearImmediate(id); };
    }
    const id = setTimeout(run, 0);
    return () => { canceled = true; clearTimeout(id); };
  }
}
function runWithNativeImmediateTracking(_tracker, callback, ...args) {
  return callback(...args);
}
module.exports = {
  DANGEROUSLY_runPendingImmediatesAfterCurrentTask,
  expectNoPendingImmediates,
  unpatchedSetImmediate,
  ImmediateTracker,
  runWithNativeImmediateTracking,
};
`

// nodeStubJS stands in for Node built-ins workerd does not provide. A few
// well-known properties return plausible values; everything else is an
// inert, infinitely chainable proxy. Converting the proxy to a primitive (a
// stubbed call's result used as a number or string) throws an error that
// names the module, not V8's "Cannot convert object to primitive value".
// nodeStubSource prefixes it with the module's name.
const nodeStubJS = `
const noop = () => {};
const overrides = {
	__esModule: true,
	STATUS_CODES: {},
	METHODS: [],
	isatty: () => false,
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
	performance: globalThis.performance,
	PerformanceObserver: globalThis.PerformanceObserver,
	console: globalThis.console,
};
const toPrimitive = () => {
	throw new Error("node:" + stubbedModule + " is not available in Cloudflare Workers: " +
		"NextDeploy bundles a stub, and a value read from it was used as a number or string");
};
const stub = new Proxy(function() {}, {
	get: (_target, prop) => {
		if (prop === "default") return stub;
		// Not thenable: await on the stub must settle, not hang forever.
		if (prop === "then") return undefined;
		if (prop === Symbol.toPrimitive) return toPrimitive;
		if (Object.prototype.hasOwnProperty.call(overrides, prop)) return overrides[prop];
		return stub;
	},
	apply: () => stub,
	construct: () => stub,
});
module.exports = stub;
`

// nodeOSStubJS stands in for node:os. Every member Node documents is present
// (Next 16.5 sizes its worker pool from os.availableParallelism() when it
// loads its config); one Node adds later is a function that throws an error
// naming it, never a chainable proxy that fails as "Cannot convert object to
// primitive value". Keep in step with osStub in
// shared/nextcompile/runtime_src/nextserver/builtin_registry.mjs.
const nodeOSStubJS = `
const cpu = { model: "workerd", speed: 1000, times: { user: 0, nice: 0, sys: 0, idle: 0, irq: 0 } };
const os = {
	EOL: "\n",
	devNull: "/dev/null",
	constants: { signals: {}, errno: {}, priority: { PRIORITY_LOW: 19, PRIORITY_BELOW_NORMAL: 10, PRIORITY_NORMAL: 0,
		PRIORITY_ABOVE_NORMAL: -7, PRIORITY_HIGH: -14, PRIORITY_HIGHEST: -20 }, dlopen: {} },
	availableParallelism: () => 1,
	arch: () => "x64",
	cpus: () => [cpu],
	endianness: () => "LE",
	freemem: () => 67108864,
	getPriority: () => 0,
	homedir: () => "/",
	hostname: () => "cloudflare-worker",
	loadavg: () => [0, 0, 0],
	machine: () => "x86_64",
	networkInterfaces: () => ({}),
	platform: () => "linux",
	release: () => "",
	setPriority: () => {},
	tmpdir: () => "/tmp",
	totalmem: () => 134217728,
	type: () => "Linux",
	uptime: () => 0,
	userInfo: () => ({ uid: -1, gid: -1, username: "worker", homedir: "/", shell: null }),
	version: () => "",
};
const missing = (name) => () => {
	throw new Error("os." + name + "() is not available in Cloudflare Workers (NextDeploy stubs node:os)");
};
const proxy = new Proxy(os, {
	get: (target, prop) => {
		if (prop === "default") return proxy;
		if (prop === "__esModule") return true;
		if (typeof prop === "symbol" || prop === "then" || Object.prototype.hasOwnProperty.call(target, prop)) {
			return target[prop];
		}
		return missing(prop);
	},
});
module.exports = proxy;
`

// nodeStubSource returns the stub module for one stubbed built-in.
func nodeStubSource(specifier string) string {
	if specifier == "os" {
		return nodeOSStubJS
	}

	return "const stubbedModule = " + strconv.Quote(specifier) + ";" + nodeStubJS
}

// nodeNativeBridgeJS re-exports a workerd-native `node:*` module as ESM.
// %q is the prefixed specifier.
const nodeNativeBridgeJS = "import * as mod from %q;\nexport default (mod.default ?? mod);\nexport * from %q;\n"

// nodeNativeRequireJS is what require("<builtin>") returns. A CommonJS require
// of an ESM bridge yields its namespace object, but Node returns the module's
// own export: require("stream") IS the Stream class, require("events") IS
// EventEmitter. Code that subclasses them (util.inherits(X, require("stream")),
// as Next's compiled send does) breaks on a namespace, so a function default
// is returned as itself. Object-shaped modules (util, path) keep the namespace.
// %q is the ESM bridge specifier (nodeNativeESMPrefix + "node:<mod>").
const nodeNativeRequireJS = "const ns = require(%q);\n" +
	"module.exports = typeof ns.default === \"function\" ? ns.default : ns;\n"

// rawBodyShimJS replaces next/dist/compiled/raw-body/index.js, which the
// Pages Router API runtime loads to read every pages/api request body. The
// compiled copy bundles http-errors, whose depd calls new Function when it
// loads: workerd refuses ("Code generation from strings disallowed"), Next
// catches that as a body error and every pages/api route answered
// 400 "Invalid body". getRawBody hands the call to the runtime's raw-body
// (nextserver/raw_body.mjs, installed by installNextServerGlobals as
// globalThis.__nextdeployRawBody). Without the driver it fails the read, so
// a body is never silently empty.
const rawBodyShimJS = `
function getRawBody(stream, options, callback) {
  const read = globalThis.__nextdeployRawBody;
  if (typeof read === "function") return read(stream, options, callback);
  const err = new Error("No request body reader: NextDeploy's raw-body is not installed");
  const done = typeof options === "function" ? options : callback;
  if (typeof done !== "function") return Promise.reject(err);
  done(err);
  return undefined;
}
module.exports = getRawBody;
`
