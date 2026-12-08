// @ts-check
// Next's edge sandbox (next/dist/server/web/sandbox) for the nextserver engine.
//
// NextNodeServer runs Edge-runtime code — middleware.ts (Next 16 builds it
// for the Edge runtime) and edge API routes / pages — through
// require("./web/sandbox").run(params). Upstream, run() builds a node:vm
// context with the edge-runtime package and evaluates the function's files
// in it; a Worker has neither eval nor node:vm, so the adapter replaces
// web/sandbox/index.js with a shim whose run() calls
// globalThis.__nextdeployEdgeSandbox, installed by the driver: this module.
//
// Workers already are an Edge runtime, so the function's files (the
// `files` Next lists for it in server/middleware-manifest.json, bundled into
// the Worker through the chunk registry) are evaluated in the Worker's own
// global scope, in manifest order: Turbopack's chunks push themselves onto
// globalThis.TURBOPACK and the last one boots the chunk runtime; webpack's
// edge-runtime-webpack.js and middleware.js do the same on self.webpackChunk.
// Either way the function registers itself on self._ENTRIES under
// `middleware_<name>`, and run() calls its default export exactly as the
// upstream sandbox does.
//
// A file missing from the bundle, or an entry that never registers, throws a
// named error: a middleware that cannot run must never be skipped silently.

/**
 * @typedef {object} EdgeBody
 * @property {() => import("node:stream").Readable} cloneBodyStream
 * @property {() => Promise<void>} finalize
 */

/**
 * @typedef {object} EdgeRequest
 * @property {string} url
 * @property {string} method
 * @property {Record<string, string | string[] | undefined>} headers
 * @property {EdgeBody | undefined} [body]
 */

/**
 * @typedef {object} EdgeFunctionEntry
 * @property {Record<string, string> | undefined} [env]
 * @property {unknown[] | undefined} [wasm]
 */

/**
 * @typedef {object} EdgeRunParams
 * @property {string} name
 * @property {string[]} paths absolute paths of the function's files, in manifest order
 * @property {EdgeFunctionEntry | undefined} [edgeFunctionEntry]
 * @property {EdgeRequest} request
 */

/** @typedef {{ response: Response, waitUntil?: Promise<unknown> }} EdgeRunResult */

/**
 * @type {typeof globalThis & {
 *   __nextdeployLoadModule?: ((spec: string) => unknown) | undefined,
 *   _ENTRIES?: Record<string, unknown> | undefined,
 * }}
 */
const g = globalThis;

// Next's sandbox strips these from the function's response.
const FORBIDDEN_HEADERS = ["content-length", "content-encoding", "transfer-encoding"];

/** Files already evaluated in this isolate. @type {Set<string>} */
const evaluated = new Set();

/**
 * Evaluate the function's files in manifest order, once per isolate.
 *
 * @param {EdgeRunParams} params
 */
function loadFunctionFiles(params) {
  const load = g.__nextdeployLoadModule;
  for (const file of params.paths) {
    if (evaluated.has(file)) continue;
    if (typeof load !== "function" || load(file) === undefined) {
      throw new Error(
        `Edge function "${params.name}": ${file} is not in the Worker bundle, so it cannot run. ` +
          "Rebuild and redeploy; if it persists, report it to NextDeploy with your Next.js version.",
      );
    }
    evaluated.add(file);
  }
}

/**
 * Give the function the build-time env Next passes its sandbox
 * (__NEXT_BUILD_ID, preview-mode and Server Actions keys) where the Worker's
 * env does not already set them.
 *
 * @param {Record<string, string> | undefined} env
 */
function applyBuildEnv(env) {
  /** @type {unknown} */
  const proc = Reflect.get(globalThis, "process");
  if (!env || typeof proc !== "object" || proc === null) return;
  /** @type {unknown} */
  const target = Reflect.get(proc, "env");
  if (typeof target !== "object" || target === null) return;
  for (const [key, value] of Object.entries(env)) {
    if (Reflect.get(target, key) === undefined) Reflect.set(target, key, value);
  }
}

/**
 * A Web ReadableStream over a Node Readable request body.
 *
 * @param {import("node:stream").Readable} readable
 * @returns {ReadableStream<Uint8Array>}
 */
function toWebStream(readable) {
  const encoder = new TextEncoder();
  return new ReadableStream({
    start(controller) {
      readable.on("data", (/** @type {unknown} */ chunk) => {
        controller.enqueue(typeof chunk === "string" ? encoder.encode(chunk) : new Uint8Array(/** @type {ArrayBufferLike} */ (chunk)));
      });
      readable.on("end", () => {
        controller.close();
      });
      readable.on("error", (/** @type {unknown} */ err) => {
        controller.error(err);
      });
    },
    cancel() {
      readable.destroy();
    },
  });
}

/**
 * The function's handler: the default export of what it registered on
 * self._ENTRIES.
 *
 * @param {string} name
 * @returns {Promise<(input: { request: unknown }) => Promise<EdgeRunResult | undefined>>}
 */
async function entryHandler(name) {
  const key = `middleware_${name}`;
  const entry = g._ENTRIES?.[key];
  if (entry === undefined) {
    throw new Error(`Edge function "${name}" did not register self._ENTRIES.${key} when its files were evaluated.`);
  }
  const mod = /** @type {{ default?: unknown } | null | undefined} */ (await Promise.resolve(entry));
  const handler = mod?.default;
  if (typeof handler !== "function") {
    throw new Error(`Edge function "${name}" has no callable default export.`);
  }
  return /** @type {(input: { request: unknown }) => Promise<EdgeRunResult | undefined>} */ (handler);
}

/**
 * Run one Edge-runtime function for a request, as Next's sandbox run() does.
 *
 * @param {EdgeRunParams} params
 * @returns {Promise<EdgeRunResult>}
 */
export async function runEdgeFunction(params) {
  const wasm = params.edgeFunctionEntry?.wasm ?? [];
  if (wasm.length > 0) {
    throw new Error(`Edge function "${params.name}" binds WebAssembly modules, which NextDeploy's edge sandbox cannot load.`);
  }
  applyBuildEnv(params.edgeFunctionEntry?.env);
  loadFunctionFiles(params);
  const handler = await entryHandler(params.name);
  const method = params.request.method.toUpperCase();
  const body = method === "GET" || method === "HEAD" ? undefined : params.request.body?.cloneBodyStream();
  try {
    const result = await handler({
      request: {
        ...params.request,
        url: new URL(params.request.url).toString(),
        body: body ? toWebStream(body) : undefined,
      },
    });
    if (!result?.response) throw new Error(`Edge function "${params.name}" did not return a response`);
    for (const name of FORBIDDEN_HEADERS) result.response.headers.delete(name);
    return result;
  } finally {
    await params.request.body?.finalize();
  }
}

/** Forget evaluated files (for unit tests). */
export function resetEdgeSandboxForTests() {
  evaluated.clear();
}
