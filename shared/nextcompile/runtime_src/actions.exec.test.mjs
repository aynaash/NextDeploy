// @ts-check
// Server Action EXECUTION tests — the recipe verified against real Next 14.2 /
// 15.1 builds: mod.__next_app__.require(moduleId)[actionId] resolves the action,
// and mod.renderToReadableStream encodes the Flight reply. Run: node --test
import { test } from "node:test";
import assert from "node:assert/strict";

import { resolveActionFn, encodeFlightReply, handleServerAction } from "./actions.mjs";
import { draftMode } from "./context.mjs";
import { revalidatePath } from "./cache.mjs";

const ORIGIN = "https://app.example.com";
const ACTION_MODULE = "app/page";

/**
 * Minimal stand-in for react-server-dom-webpack's renderToReadableStream: emit
 * the value as a Flight row-0 line, which is what the real encoder does.
 *
 * @param {unknown} value
 * @returns {ReadableStream}
 */
function fakeFlight(value) {
  const body = new Response(`0:${JSON.stringify(value)}\n`).body;
  assert.ok(body);
  return body;
}

/**
 * A module shaped exactly like a compiled Next page module: __next_app__.require
 * returns the action worker module (keyed by actionId), plus a Flight encoder.
 *
 * @param {{
 *   wrapInDefault?: boolean,
 *   encoder?: ((value: unknown, clientModules: unknown) => unknown) | null,
 *   actions?: Record<string, (...args: never[]) => unknown>,
 * }} [opts]
 * @returns {Record<string, unknown>}
 */
function fakePageModule({ wrapInDefault = false, encoder = fakeFlight, actions = {} } = {}) {
  const actionWorker = {
    "act-add": (/** @type {number} */ a, /** @type {number} */ b) => Promise.resolve({ sum: a + b }),
    "act-echo": (/** @type {unknown[]} */ ...args) => Promise.resolve(args),
    ...actions,
  };
  /** @type {Record<string, unknown>} */
  const exportsObj = {
    __next_app__: { require: (/** @type {string} */ id) => (id === "42" ? actionWorker : {}) },
  };
  if (encoder) exportsObj["renderToReadableStream"] = encoder;
  return wrapInDefault ? { default: exportsObj } : exportsObj;
}

/**
 * @param {string} actionId
 * @returns {{ actions: Record<string, { module: string, export: string, runtime: string }> }}
 */
function manifestFor(actionId) {
  return { actions: { [actionId]: { module: ACTION_MODULE, export: "42", runtime: "node" } } };
}

/**
 * A same-origin action POST.
 *
 * @param {string} actionId
 * @param {{ body?: BodyInit, contentType?: string, origin?: string | null, path?: string }} [opts]
 * @returns {Request}
 */
function actionReq(actionId, { body = "[2,3]", contentType = "application/json", origin = ORIGIN, path = "/" } = {}) {
  /** @type {Record<string, string>} */
  const headers = { "next-action": actionId };
  if (contentType) headers["content-type"] = contentType;
  if (origin !== null) headers["origin"] = origin;
  return new Request(ORIGIN + path, { method: "POST", headers, body });
}

/** A fake Worker ctx that records waitUntil promises. */
function fakeCtx() {
  /** @type {Promise<unknown>[]} */
  const pending = [];
  return {
    pending,
    /** @param {Promise<unknown>} p */
    waitUntil(p) {
      pending.push(p);
    },
  };
}

/** No vendored encoder: forces the JSON fallback unless the module has one. */
const noVendor = () => Promise.resolve(null);

/**
 * @param {Request} request
 * @param {{ mod?: Record<string, unknown>, actionId?: string, tables?: Parameters<typeof handleServerAction>[5], loadEncoder?: Parameters<typeof handleServerAction>[6], ctx?: ReturnType<typeof fakeCtx> }} [opts]
 * @returns {Promise<Response>}
 */
function run(request, { mod = fakePageModule({ wrapInDefault: true }), actionId = "act-add", tables, loadEncoder = noVendor, ctx = fakeCtx() } = {}) {
  const loaders = { [ACTION_MODULE]: () => Promise.resolve(mod) };
  return handleServerAction(request, {}, ctx, manifestFor(actionId), loaders, tables, loadEncoder);
}

// ── resolveActionFn / encodeFlightReply ─────────────────────────────────────

void test("resolveActionFn: require() shape (direct exports)", () => {
  assert.equal(typeof resolveActionFn(fakePageModule(), "42", "act-add"), "function");
});

void test("resolveActionFn: import() shape (exports under .default)", () => {
  assert.equal(typeof resolveActionFn(fakePageModule({ wrapInDefault: true }), "42", "act-add"), "function");
});

void test("resolveActionFn: unknown moduleId / actionId / missing __next_app__ → undefined", () => {
  const mod = fakePageModule();
  assert.equal(resolveActionFn(mod, "999", "act-add"), undefined);
  assert.equal(resolveActionFn(mod, "42", "nope"), undefined);
  assert.equal(resolveActionFn({}, "42", "act-add"), undefined);
  assert.equal(resolveActionFn(null, "42", "act-add"), undefined);
  assert.equal(resolveActionFn({ __next_app__: { require: "nope" } }, "42", "act-add"), undefined);
});

void test("resolveActionFn: a throwing webpack require → undefined", () => {
  const mod = {
    __next_app__: {
      require: () => {
        throw new Error("module factory missing");
      },
    },
  };
  assert.equal(resolveActionFn(mod, "42", "act-add"), undefined);
});

void test("encodeFlightReply: encodes via the module's renderToReadableStream", async () => {
  const stream = encodeFlightReply(fakePageModule(), { sum: 5 });
  assert.ok(stream, "expected a stream");
  assert.equal(await new Response(stream).text(), '0:{"sum":5}\n');
});

void test("encodeFlightReply: undefined results are encoded as null", async () => {
  const stream = encodeFlightReply(fakePageModule(), undefined);
  assert.ok(stream);
  assert.equal(await new Response(stream).text(), "0:null\n");
});

void test("encodeFlightReply: null when no encoder is available", () => {
  assert.equal(encodeFlightReply({ __next_app__: {} }, { x: 1 }), null);
});

void test("encodeFlightReply: uses the fallback encoder when the module has none", async () => {
  const stream = encodeFlightReply({ __next_app__: {} }, { x: 1 }, {}, fakeFlight);
  assert.ok(stream);
  assert.equal(await new Response(stream).text(), '0:{"x":1}\n');
});

void test("encodeFlightReply: null when the encoder throws or returns a non-stream", () => {
  const throwing = fakePageModule({
    encoder: () => {
      throw new TypeError("cannot encode");
    },
  });
  assert.equal(encodeFlightReply(throwing, { x: 1 }), null);
  assert.equal(encodeFlightReply(fakePageModule({ encoder: () => "not a stream" }), { x: 1 }), null);
});

// ── handleServerAction: the happy paths ─────────────────────────────────────

void test("handleServerAction: resolves, executes, and returns a Flight reply", async () => {
  const res = await run(actionReq("act-add"));
  assert.equal(res.status, 200);
  assert.equal(res.headers.get("content-type"), "text/x-component");
  assert.equal(await res.text(), '0:{"sum":5}\n', "action executed and its result was Flight-encoded");
});

void test("handleServerAction: handles bound arguments in FormData", async () => {
  const form = new FormData();
  form.append("$ACTION_ARG_0", "10");
  form.append("$ACTION_ARG_1", "25");
  form.append("extra", "ignore");
  const res = await run(actionReq("act-add", { body: form, contentType: "" }));
  assert.equal(res.status, 200);
  assert.equal(await res.text(), '0:{"sum":35}\n', "bound action executed with bound args");
});

void test("handleServerAction: handles Flight-encoded text body", async () => {
  const res = await run(actionReq("act-add", { body: "0:[7, 8]\n", contentType: "text/plain" }));
  assert.equal(res.status, 200);
  assert.equal(await res.text(), '0:{"sum":15}\n', "Flight text body parsed into args");
});

void test("handleServerAction: falls back to JSON when no Flight encoder exists", async () => {
  const mod = fakePageModule({ wrapInDefault: true, encoder: null });
  const res = await run(actionReq("act-add"), { mod });
  assert.equal(res.status, 200);
  assert.equal(res.headers.get("content-type"), "application/json");
  assert.equal(res.headers.get("x-nextcompile-action-response"), "json");
  assert.deepEqual(await res.json(), { sum: 5 });
});

void test("handleServerAction: the default vendored-encoder loader degrades to JSON when vendor is absent", async () => {
  // The source tree has no runtime_src/vendor build, so the real loader
  // resolves to null and the action still answers.
  const mod = fakePageModule({ wrapInDefault: true, encoder: null });
  const loaders = { [ACTION_MODULE]: () => Promise.resolve(mod) };
  const res = await handleServerAction(actionReq("act-add"), {}, fakeCtx(), manifestFor("act-add"), loaders);
  assert.equal(res.status, 200);
  assert.deepEqual(await res.json(), { sum: 5 });
});

void test("handleServerAction: a page module without an encoder uses the vendored one", async () => {
  const mod = fakePageModule({ wrapInDefault: true, encoder: null });
  const res = await run(actionReq("act-add"), { mod, loadEncoder: () => Promise.resolve(fakeFlight) });
  assert.equal(res.headers.get("content-type"), "text/x-component");
  assert.equal(await res.text(), '0:{"sum":5}\n');
});

void test("handleServerAction: an action returning nothing answers JSON with an empty body", async () => {
  const mod = fakePageModule({ wrapInDefault: true, encoder: null, actions: { "act-void": () => undefined } });
  const res = await run(actionReq("act-void"), { mod, actionId: "act-void" });
  assert.equal(res.status, 200);
  assert.equal(await res.text(), "");
});

void test("handleServerAction: passes the route's clientModules to the encoder", async () => {
  /** @type {unknown} */
  let seen;
  const mod = fakePageModule({
    wrapInDefault: true,
    encoder: (value, clientModules) => {
      seen = clientModules;
      return fakeFlight(value);
    },
  });
  const clientModules = { "app/button.js#": { id: "7", chunks: [], name: "" } };
  const tables = {
    staticTable: { "/form": { loadClientManifest: () => Promise.resolve({ default: { clientModules } }) } },
  };
  const res = await run(actionReq("act-add", { path: "/form" }), { mod, tables });
  assert.equal(res.status, 200);
  assert.deepEqual(seen, clientModules);
});

void test("handleServerAction: a client manifest that fails to load means empty clientModules", async () => {
  /** @type {unknown} */
  let seen;
  const mod = fakePageModule({
    wrapInDefault: true,
    encoder: (value, clientModules) => {
      seen = clientModules;
      return fakeFlight(value);
    },
  });
  const tables = {
    staticTable: { "/": { loadClientManifest: () => Promise.reject(new Error("missing chunk")) } },
  };
  const res = await run(actionReq("act-add"), { mod, tables });
  assert.equal(res.status, 200);
  assert.deepEqual(seen, {});
});

// ── handleServerAction: Response passthrough, cookies, revalidation ─────────

void test("handleServerAction: a returned Response passes through with context cookies merged", async () => {
  const mod = fakePageModule({
    wrapInDefault: true,
    actions: {
      "act-redirect": async () => {
        (await draftMode()).enable();
        return new Response(null, { status: 303, headers: { location: "/done" } });
      },
    },
  });
  const res = await run(actionReq("act-redirect"), { mod, actionId: "act-redirect" });
  assert.equal(res.status, 303);
  assert.equal(res.headers.get("location"), "/done");
  assert.match(res.headers.get("set-cookie") ?? "", /__prerender_bypass=1/);
});

void test("handleServerAction: a returned Response with no context changes is returned as-is", async () => {
  const original = new Response("ok", { status: 201 });
  const mod = fakePageModule({ wrapInDefault: true, actions: { "act-raw": () => original } });
  const res = await run(actionReq("act-raw"), { mod, actionId: "act-raw" });
  assert.equal(res, original);
});

void test("handleServerAction: revalidatePath sets revalidation headers and warms ISR pages", async () => {
  const mod = fakePageModule({
    wrapInDefault: true,
    actions: {
      "act-mutate": async () => {
        await revalidatePath("/blog");
        await revalidatePath("/not-isr");
        return { ok: true };
      },
    },
  });
  /** @type {string[]} */
  const warmed = [];
  const tables = {
    manifest: { routes: { isr: { "/blog": "blog.html" } } },
    warmISRPath: (/** @type {string} */ path, /** @type {string} */ origin) => {
      warmed.push(origin + path);
      return Promise.resolve();
    },
  };
  const ctx = fakeCtx();
  const res = await run(actionReq("act-mutate"), { mod, actionId: "act-mutate", tables, ctx });
  assert.equal(res.status, 200);
  assert.equal(res.headers.get("x-nextjs-revalidate"), "1");
  assert.equal(res.headers.get("x-nextcompile-revalidated-paths"), "/blog,/not-isr");
  assert.equal(res.headers.get("cache-control"), "no-store, must-revalidate");
  await Promise.all(ctx.pending);
  assert.deepEqual(warmed, [ORIGIN + "/blog"], "only ISR routes are warmed");
});

void test("handleServerAction: a failing ISR warm-up never rejects the waitUntil promise", async () => {
  const mod = fakePageModule({
    wrapInDefault: true,
    actions: {
      "act-mutate": async () => {
        await revalidatePath("/blog");
        return null;
      },
    },
  });
  const tables = {
    manifest: { routes: { isr: { "/blog": "blog.html" } } },
    warmISRPath: () => Promise.reject(new Error("origin down")),
  };
  const ctx = fakeCtx();
  const res = await run(actionReq("act-mutate"), { mod, actionId: "act-mutate", tables, ctx });
  assert.equal(res.status, 200);
  assert.equal(ctx.pending.length, 1);
  await Promise.all(ctx.pending);
});

// Bug: revalidatePath() takes app-supplied paths that can carry request data.
// A CR/LF/NUL in one made Headers.set throw (workerd and Node) after the
// action had already run: the mutation happened but the client got a 500.
// Non-ASCII threw in Node; workerd sent it raw. Both are percent-encoded now.
void test("handleServerAction: control and non-ASCII chars in revalidated paths are percent-encoded, not a 500", async () => {
  const path = "/posts/a\r\nb\u0000/ブログ/ü";
  const mod = fakePageModule({
    wrapInDefault: true,
    actions: {
      "act-mutate": async () => {
        await revalidatePath(path);
        return { ok: true };
      },
    },
  });
  const res = await run(actionReq("act-mutate"), { mod, actionId: "act-mutate" });
  assert.equal(res.status, 200);
  const header = res.headers.get("x-nextcompile-revalidated-paths") ?? "";
  assert.match(header, /^[\x20-\x7e]+$/, "header must be printable ASCII");
  assert.equal(decodeURIComponent(header), path);
});

// ── handleServerAction: rejections ──────────────────────────────────────────

void test("handleServerAction: missing Next-Action header is a 400", async () => {
  const request = new Request(ORIGIN + "/", { method: "POST", headers: { origin: ORIGIN }, body: "[]" });
  const res = await handleServerAction(request, {}, fakeCtx(), manifestFor("act-add"), {});
  assert.equal(res.status, 400);
});

void test("handleServerAction: cross-origin, missing-origin, and protocol-mismatch POSTs are 403", async () => {
  for (const origin of ["https://evil.example.com", null, "http://app.example.com", "null", "not a url"]) {
    const res = await run(actionReq("act-add", { origin }));
    assert.equal(res.status, 403, `origin ${String(origin)}`);
  }
});

void test("handleServerAction: an unknown action id is a 404", async () => {
  const res = await run(actionReq("act-missing"));
  assert.equal(res.status, 404);
  assert.equal(res.headers.get("cache-control"), "no-store");
});

// Bug: the manifest lookup read inherited properties, so these ids resolved
// to Object.prototype members and answered 500 ("no loader is wired")
// instead of 404.
void test("handleServerAction: Object.prototype member names are unknown actions (404)", async () => {
  for (const id of ["constructor", "__proto__", "toString", "hasOwnProperty"]) {
    const res = await run(actionReq(id));
    assert.equal(res.status, 404, id);
  }
});

void test("handleServerAction: a manifest entry without a loader is a 500", async () => {
  const res = await handleServerAction(actionReq("act-add"), {}, fakeCtx(), manifestFor("act-add"), {}, undefined, noVendor);
  assert.equal(res.status, 500);
});

void test("handleServerAction: an action the module can't resolve is a 500", async () => {
  const res = await run(actionReq("act-add"), { mod: { default: {} } });
  assert.equal(res.status, 500);
});

void test("handleServerAction: an oversized body is a 413", async () => {
  const request = actionReq("act-add", { body: JSON.stringify(["x".repeat(2 * 1024 * 1024)]) });
  const res = await run(request);
  assert.equal(res.status, 413);
});

void test("handleServerAction: an unparseable or unsupported body is a 400", async () => {
  assert.equal((await run(actionReq("act-add", { body: "{nope" }))).status, 400);
  assert.equal((await run(actionReq("act-add", { contentType: "application/xml", body: "<a/>" }))).status, 400);
  const form = new FormData();
  form.append("$ACTION_ARG_99999999", "1");
  assert.equal((await run(actionReq("act-add", { body: form, contentType: "" }))).status, 400);
});

void test("handleServerAction: an action that throws is a generic 500 with an error id", async () => {
  const mod = fakePageModule({
    wrapInDefault: true,
    actions: {
      "act-boom": () => {
        throw new Error("db password is hunter2");
      },
    },
  });
  const res = await run(actionReq("act-boom"), { mod, actionId: "act-boom" });
  assert.equal(res.status, 500);
  assert.ok(res.headers.get("x-nextdeploy-error-id"));
  assert.ok(!(await res.text()).includes("hunter2"), "the error message must not reach the client");
});
