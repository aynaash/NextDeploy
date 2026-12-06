package adapter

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
// (build tooling, native binaries) with an inert, infinitely chainable proxy.
const trimStubJS = `
const stub = new Proxy(function() {}, {
	get: (_t, prop) => {
		if (prop === "__esModule") return true;
		if (prop === "default") return stub;
		return stub;
	},
	apply: () => stub,
	construct: () => stub,
});
module.exports = stub;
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
// time (eval is forbidden in workerd). router-server only uses serveStatic for
// public/ and .next/static files on disk; the Worker serves those from
// ASSETS/R2 before Next runs and the VFS holds none, so serveStatic reports
// ENOENT and router-server falls through. getContentType/getExtension keep
// working from a fixed table (image-optimizer's fallback path uses them).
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
function serveStatic() {
  const err = new Error("No static file serving from the Worker VFS");
  err.code = "ENOENT";
  return Promise.reject(err);
}
module.exports = { getContentType, getExtension, serveStatic };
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
// inert, infinitely chainable proxy.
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
const stub = new Proxy(function() {}, {
	get: (_target, prop) => {
		if (prop === "default") return stub;
		if (Object.prototype.hasOwnProperty.call(overrides, prop)) return overrides[prop];
		return stub;
	},
	apply: () => stub,
	construct: () => stub,
});
module.exports = stub;
`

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
