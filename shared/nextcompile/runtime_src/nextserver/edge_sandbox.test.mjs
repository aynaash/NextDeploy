// @ts-check
// edge_sandbox.mjs runs an Edge-runtime function (Next 16's middleware.ts) the
// way Next's web/sandbox run() does, from the files the build bundled.
//
// Smoke repro (Next 16.0.10 / 16.4.6 / 16.5.1 Turbopack on Cloudflare): the
// bundle trimmed Next's edge-runtime VM, so NextNodeServer never ran the
// app's middleware.ts and /private/* answered 404 instead of its 401.
// Run with: node --test shared/nextcompile/runtime_src/nextserver/edge_sandbox.test.mjs

import { test, beforeEach } from "node:test";
import assert from "node:assert/strict";
import { PassThrough } from "node:stream";

import { resetEdgeSandboxForTests, runEdgeFunction } from "./edge_sandbox.mjs";

/**
 * @typedef {{ url: string, body: ReadableStream<Uint8Array> | undefined }} SeenRequest
 * @typedef {(input: { request: SeenRequest }) => Promise<{ response?: Response, waitUntil?: Promise<unknown> }>} Handler
 */

/**
 * @type {typeof globalThis & {
 *   _ENTRIES?: { middleware_middleware?: unknown, middleware_odd?: unknown },
 *   __nextdeployLoadModule?: (spec: string) => unknown,
 * }}
 */
const g = globalThis;

/** A chunk with no side effect of its own. */
const pushChunk = () => undefined;

/** @type {string[]} */
let evaluatedFiles = [];
/** @type {Record<string, () => void>} */
let files = {};

/**
 * Files laid out like a Turbopack edge build: two chunks pushed first, the
 * runtime chunk last registers self._ENTRIES.middleware_<name> as a promise
 * of the module, whose default export is Next's adapter.
 *
 * @param {Handler} handler
 */
function turbopackLike(handler) {
  return {
    "/.next/server/edge/chunks/wrapper.js": pushChunk,
    "/.next/server/edge/chunks/root.js": pushChunk,
    "/.next/server/edge/chunks/turbopack-runtime.js": () => {
      g._ENTRIES ??= {};
      g._ENTRIES.middleware_middleware = Promise.resolve({ default: handler });
    },
  };
}

beforeEach(() => {
  resetEdgeSandboxForTests();
  delete g._ENTRIES;
  evaluatedFiles = [];
  files = {};
  g.__nextdeployLoadModule = (/** @type {string} */ p) => {
    const fn = files[p];
    if (!fn) return undefined;
    evaluatedFiles.push(p);
    fn();
    return {};
  };
});

const paths = ["/.next/server/edge/chunks/wrapper.js", "/.next/server/edge/chunks/root.js", "/.next/server/edge/chunks/turbopack-runtime.js"];

/**
 * @param {string} method
 * @param {{ body?: { cloneBodyStream: () => PassThrough, finalize: () => Promise<void> } }} [extra]
 */
function request(method, extra = {}) {
  return { url: "http://localhost:3000/private/x", method, headers: { cookie: "a=1" }, ...extra };
}

void test("runs the function's files in manifest order, once, and returns its response", async () => {
  /** @type {SeenRequest[]} */
  const seen = [];
  files = turbopackLike(({ request: req }) => {
    seen.push(req);
    const response = new Response("MW-DENIED", { status: 401, headers: { "content-length": "9", "x-mw": "1" } });
    return Promise.resolve({ response, waitUntil: Promise.resolve() });
  });
  const params = { name: "middleware", paths, edgeFunctionEntry: { env: { __NEXT_BUILD_ID: "b1" } }, request: request("GET") };
  const first = await runEdgeFunction(params);
  assert.equal(first.response.status, 401);
  assert.equal(await first.response.text(), "MW-DENIED");
  assert.equal(first.response.headers.get("content-length"), null, "Next's sandbox strips content-length");
  assert.equal(first.response.headers.get("x-mw"), "1");
  const [req] = seen;
  assert.ok(req);
  assert.equal(req.url, "http://localhost:3000/private/x");
  assert.equal(req.body, undefined);
  /** @type {unknown} */
  const proc = Reflect.get(globalThis, "process");
  const env = /** @type {{ env: { __NEXT_BUILD_ID?: string } }} */ (proc).env;
  assert.equal(env.__NEXT_BUILD_ID, "b1");
  await runEdgeFunction(params);
  assert.deepEqual(evaluatedFiles, paths, "files are evaluated once, in manifest order");
});

void test("a POST body reaches the function as a Web stream and is finalized", async () => {
  let finalized = false;
  const body = {
    cloneBodyStream() {
      const s = new PassThrough();
      s.end("payload");
      return s;
    },
    finalize() {
      finalized = true;
      return Promise.resolve();
    },
  };
  files = turbopackLike(async ({ request: req }) => ({ response: new Response(await new Response(req.body).text()) }));
  const res = await runEdgeFunction({ name: "middleware", paths, request: request("POST", { body }) });
  assert.equal(await res.response.text(), "payload");
  assert.ok(finalized);
});

void test("a middleware that cannot run fails loudly, never silently", async () => {
  // A file missing from the bundle.
  await assert.rejects(
    runEdgeFunction({ name: "middleware", paths: ["/.next/server/edge/chunks/gone.js"], request: request("GET") }),
    /gone\.js is not in the Worker bundle/,
  );
  // Files that never register the entry.
  files = { "/.next/server/edge/chunks/a.js": pushChunk };
  await assert.rejects(
    runEdgeFunction({ name: "middleware", paths: ["/.next/server/edge/chunks/a.js"], request: request("GET") }),
    /did not register self\._ENTRIES\.middleware_middleware/,
  );
  // An entry without a callable default export.
  g._ENTRIES = { middleware_odd: Promise.resolve({}) };
  files = { "/.next/server/edge/chunks/b.js": pushChunk };
  await assert.rejects(
    runEdgeFunction({ name: "odd", paths: ["/.next/server/edge/chunks/b.js"], request: request("GET") }),
    /no callable default export/,
  );
  // A function that returns no response.
  files = turbopackLike(() => Promise.resolve({}));
  await assert.rejects(runEdgeFunction({ name: "middleware", paths, request: request("GET") }), /did not return a response/);
  // WebAssembly bindings.
  await assert.rejects(
    runEdgeFunction({ name: "middleware", paths, edgeFunctionEntry: { wasm: [{}] }, request: request("GET") }),
    /WebAssembly/,
  );
  // No module loader at all.
  resetEdgeSandboxForTests();
  delete g.__nextdeployLoadModule;
  await assert.rejects(runEdgeFunction({ name: "middleware", paths, request: request("GET") }), /not in the Worker bundle/);
});
