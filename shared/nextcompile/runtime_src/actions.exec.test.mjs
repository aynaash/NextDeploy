// @ts-check
// Server Action EXECUTION tests — the recipe verified against real Next 14.2 /
// 15.1 builds: mod.__next_app__.require(moduleId)[actionId] resolves the action,
// and mod.renderToReadableStream encodes the Flight reply. Run: node --test
import { test } from "node:test";
import assert from "node:assert/strict";

import { resolveActionFn, encodeFlightReply, handleServerAction, handleFormAction as handleFormActionOrNull, formActionId } from "./actions.mjs";
import { cookies } from "./context.mjs";
import { revalidatePath } from "./cache.mjs";

/**
 * handleFormAction, for forms it must answer (never null).
 *
 * @param {Parameters<typeof handleFormActionOrNull>} args
 * @returns {Promise<Response>}
 */
async function handleFormAction(...args) {
  const res = await handleFormActionOrNull(...args);
  assert.ok(res, "handleFormAction answered null");
  return res;
}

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
 *   encoder?: ((value: unknown, clientModules: unknown, options?: unknown) => unknown) | null,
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
 * A readable action id of the 42-character length every Next server
 * reference id has: Next refuses no-JS forms that name any other.
 *
 * @param {string} name
 * @returns {string}
 */
function fid(name) {
  return name.padEnd(42, "0");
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

/** No vendored encoder: forces the hand-encoded fallback unless the module has one. */
const noVendor = () => Promise.resolve(null);

/**
 * @param {Request} request
 * @param {{ mod?: Record<string, unknown>, actionId?: string, actionManifest?: Parameters<typeof handleServerAction>[3], tables?: Parameters<typeof handleServerAction>[5], loadEncoder?: Parameters<typeof handleServerAction>[6], loadDecoder?: Parameters<typeof handleServerAction>[7], loadTemporaryReferences?: Parameters<typeof handleServerAction>[8], ctx?: ReturnType<typeof fakeCtx> }} [opts]
 * @returns {Promise<Response>}
 */
function run(request, { mod = fakePageModule({ wrapInDefault: true }), actionId = "act-add", actionManifest, tables, loadEncoder = noVendor, loadDecoder = noVendor, loadTemporaryReferences, ctx = fakeCtx() } = {}) {
  const loaders = { [ACTION_MODULE]: () => Promise.resolve(mod) };
  return handleServerAction(request, {}, ctx, actionManifest ?? manifestFor(actionId), loaders, tables, loadEncoder, loadDecoder, loadTemporaryReferences);
}

// ── resolveActionFn / encodeFlightReply ─────────────────────────────────────

void test("resolveActionFn: require() shape (direct exports)", async () => {
  assert.equal(typeof (await resolveActionFn(fakePageModule(), "42", "act-add")), "function");
});

void test("resolveActionFn: import() shape (exports under .default)", async () => {
  assert.equal(typeof (await resolveActionFn(fakePageModule({ wrapInDefault: true }), "42", "act-add")), "function");
});

void test("resolveActionFn: unknown moduleId / actionId / missing __next_app__ → undefined", async () => {
  const mod = fakePageModule();
  assert.equal(await resolveActionFn(mod, "999", "act-add"), undefined);
  assert.equal(await resolveActionFn(mod, "42", "nope"), undefined);
  assert.equal(await resolveActionFn({}, "42", "act-add"), undefined);
  assert.equal(await resolveActionFn(null, "42", "act-add"), undefined);
  assert.equal(await resolveActionFn({ __next_app__: { require: "nope" } }, "42", "act-add"), undefined);
});

void test("resolveActionFn: a throwing webpack require → undefined", async () => {
  const mod = {
    __next_app__: {
      require: () => {
        throw new Error("module factory missing");
      },
    },
  };
  assert.equal(await resolveActionFn(mod, "42", "act-add"), undefined);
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
  // Next's client reads the action result from the root's "a" field.
  assert.equal(await res.text(), '0:{"a":{"sum":5},"f":""}\n', "action executed and its result was Flight-encoded");
});

void test("handleServerAction: handles bound arguments in FormData", async () => {
  const form = new FormData();
  form.append("$ACTION_ARG_0", "10");
  form.append("$ACTION_ARG_1", "25");
  form.append("extra", "ignore");
  const res = await run(actionReq("act-add", { body: form, contentType: "" }));
  assert.equal(res.status, 200);
  assert.equal(await res.text(), '0:{"a":{"sum":35},"f":""}\n', "bound action executed with bound args");
});

void test("handleServerAction: handles Flight-encoded text body", async () => {
  const res = await run(actionReq("act-add", { body: "0:[7, 8]\n", contentType: "text/plain" }));
  assert.equal(res.status, 200);
  assert.equal(await res.text(), '0:{"a":{"sum":15},"f":""}\n', "Flight text body parsed into args");
});

void test("handleServerAction: hand-encodes a Flight reply when no Flight encoder exists", async () => {
  // Next's client rejects any action reply that is not text/x-component, so
  // the old JSON fallback could never deliver a result.
  const mod = fakePageModule({
    wrapInDefault: true,
    encoder: null,
    actions: { "act-odd": () => ({ s: "$money", u: undefined, n: null, list: ["$", 1] }) },
  });
  const res = await run(actionReq("act-odd"), { mod, actionId: "act-odd" });
  assert.equal(res.status, 200);
  assert.equal(res.headers.get("content-type"), "text/x-component");
  // Strings starting with "$" are escaped and undefined is "$undefined", as Flight writes them.
  assert.equal(await res.text(), '0:{"a":{"s":"$$money","u":"$undefined","n":null,"list":["$$",1]},"f":""}\n');
});

void test("handleServerAction: the default vendored loaders degrade to the hand-encoded reply when vendor is absent", async () => {
  // The source tree has no runtime_src/vendor build, so the real loaders
  // resolve to null and the action still answers.
  const mod = fakePageModule({ wrapInDefault: true, encoder: null });
  const loaders = { [ACTION_MODULE]: () => Promise.resolve(mod) };
  const res = await handleServerAction(actionReq("act-add"), {}, fakeCtx(), manifestFor("act-add"), loaders);
  assert.equal(res.status, 200);
  assert.equal(await res.text(), '0:{"a":{"sum":5},"f":""}\n');
});

void test("handleServerAction: a page module without an encoder uses the vendored one", async () => {
  const mod = fakePageModule({ wrapInDefault: true, encoder: null });
  const res = await run(actionReq("act-add"), { mod, loadEncoder: () => Promise.resolve(fakeFlight) });
  assert.equal(res.headers.get("content-type"), "text/x-component");
  assert.equal(await res.text(), '0:{"a":{"sum":5},"f":""}\n');
});

void test("handleServerAction: an action returning nothing answers a Flight undefined", async () => {
  const mod = fakePageModule({ wrapInDefault: true, encoder: null, actions: { "act-void": () => undefined } });
  const res = await run(actionReq("act-void"), { mod, actionId: "act-void" });
  assert.equal(res.status, 200);
  assert.equal(await res.text(), '0:{"a":"$undefined","f":""}\n');
});

void test("handleServerAction: decodes the body with the vendored decodeReply when it exists", async () => {
  /** @type {unknown[]} */
  const bodies = [];
  /** @type {NonNullable<Parameters<typeof handleServerAction>[7]>} */
  const loadDecoder = () =>
    Promise.resolve((body) => {
      bodies.push(body);
      return Promise.resolve([20, 22]);
    });
  const form = new FormData();
  form.append("0", '["$K1"]');
  const viaForm = await run(actionReq("act-add", { body: form, contentType: "" }), { loadDecoder });
  assert.equal(await viaForm.text(), '0:{"a":{"sum":42},"f":""}\n');
  const viaText = await run(actionReq("act-add", { body: '[1,"$D2020-01-01T00:00:00.000Z"]', contentType: "text/plain;charset=UTF-8" }), { loadDecoder });
  assert.equal(await viaText.text(), '0:{"a":{"sum":42},"f":""}\n');
  assert.ok(bodies[0] instanceof FormData, "multipart bodies reach decodeReply as FormData");
  assert.equal(bodies[1], '[1,"$D2020-01-01T00:00:00.000Z"]', "text bodies reach decodeReply as the string");
});

void test("handleServerAction: without decodeReply, the common encodeReply shapes still decode", async () => {
  /** @type {unknown[][]} */
  const calls = [];
  const mod = fakePageModule({
    wrapInDefault: true,
    actions: {
      "act-spy": (...args) => {
        calls.push(args);
        return null;
      },
    },
  });
  // fn(formData): encodeReply sends root ["$K1"] plus the fields prefixed "1_".
  const form = new FormData();
  form.append("0", '["$K1"]');
  form.append("1_email", "a@b.c");
  form.append("1_tag", "x");
  form.append("1_tag", "y");
  await run(actionReq("act-spy", { body: form, contentType: "" }), { mod, actionId: "act-spy" });
  const fd = calls[0]?.[0];
  assert.ok(fd instanceof FormData);
  assert.equal(fd.get("email"), "a@b.c");
  assert.deepEqual(fd.getAll("tag"), ["x", "y"]);
  // Plain args: dates, undefined, escaped "$" strings, special numbers, bigint.
  await run(
    actionReq("act-spy", { body: '["$D2020-01-01T00:00:00.000Z","$undefined","$$cash","$NaN","$-0","$n12"]', contentType: "text/plain" }),
    { mod, actionId: "act-spy" },
  );
  const [date, undef, cash, nan, negZero, big] = calls[1] ?? [];
  assert.ok(date instanceof Date && date.toISOString() === "2020-01-01T00:00:00.000Z");
  assert.equal(undef, undefined);
  assert.equal(cash, "$cash");
  assert.ok(Number.isNaN(nan));
  assert.ok(Object.is(negZero, -0));
  assert.equal(big, 12n);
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
        (await cookies()).set("seen", "1");
        return new Response(null, { status: 303, headers: { location: "/done" } });
      },
    },
  });
  const res = await run(actionReq("act-redirect"), { mod, actionId: "act-redirect" });
  assert.equal(res.status, 303);
  assert.equal(res.headers.get("location"), "/done");
  assert.match(res.headers.get("set-cookie") ?? "", /^seen=1/);
});

void test("handleServerAction: redirect() answers x-action-redirect, the header Next's client follows", async () => {
  const mod = fakePageModule({
    wrapInDefault: true,
    actions: {
      "act-go": async () => {
        (await cookies()).set("flash", "saved");
        throw Object.assign(new Error("NEXT_REDIRECT"), { digest: "NEXT_REDIRECT;replace;/done?x=1;307;" });
      },
    },
  });
  const res = await run(actionReq("act-go"), { mod, actionId: "act-go" });
  assert.equal(res.status, 200, "a 3xx would make fetch follow it instead of the router");
  assert.equal(res.headers.get("x-action-redirect"), "/done?x=1;replace");
  assert.equal(res.headers.get("content-type"), "text/plain");
  assert.match(res.headers.get("set-cookie") ?? "", /^flash=saved/);
});

void test("handleServerAction: notFound() in a fetch action replies, as Next does, with a Flight reply whose result rejects with the digest", async () => {
  const digest = "NEXT_HTTP_ERROR_FALLBACK;404";
  /** @type {{ model: unknown, options: unknown }[]} */
  const seen = [];
  const encoder = (/** @type {unknown} */ model, /** @type {unknown} */ _cm, /** @type {unknown} */ options) => {
    seen.push({ model, options });
    return fakeFlight(null);
  };
  const mod = fakePageModule({
    wrapInDefault: true,
    encoder,
    actions: {
      "act-404": () => {
        throw Object.assign(new Error(digest), { digest });
      },
    },
  });
  const res = await run(actionReq("act-404"), { mod, actionId: "act-404" });
  // Next's action-handler: status from the error, body is Flight (the client
  // rejects anything else), and the action's promise rejects with the digest
  // so the page's not-found boundary renders.
  assert.equal(res.status, 404);
  assert.equal(res.headers.get("content-type"), "text/x-component");
  await res.text();
  const [{ model, options } = { model: null, options: null }] = seen;
  const reply = /** @type {{ a: Promise<unknown>, f: string }} */ (model);
  assert.ok(reply.a instanceof Promise);
  const reason = await reply.a.then(() => null, (/** @type {unknown} */ e) => e);
  assert.equal(/** @type {{ digest?: string }} */ (reason).digest, digest);
  const onError = /** @type {{ onError?: (e: unknown) => unknown }} */ (options).onError;
  assert.equal(onError?.(reason), digest, "React sends the digest only if onError returns it");
});

void test("handleServerAction: without an encoder, forbidden() still goes out as a rejected Flight promise", async () => {
  const digest = "NEXT_HTTP_ERROR_FALLBACK;403";
  const mod = fakePageModule({
    wrapInDefault: true,
    encoder: null,
    actions: {
      "act-403": () => {
        throw Object.assign(new Error(digest), { digest });
      },
    },
  });
  const res = await run(actionReq("act-403"), { mod, actionId: "act-403" });
  assert.equal(res.status, 403);
  assert.equal(res.headers.get("content-type"), "text/x-component");
  // Row 1 is the rejected promise "$@1" points at; E rows carry the digest.
  assert.equal(await res.text(), '0:{"a":"$@1","f":""}\n1:E{"digest":"NEXT_HTTP_ERROR_FALLBACK;403"}\n');
});

void test("handleServerAction: error replies Next's client reads as a message are exactly text/plain", async () => {
  // server-action-reducer: `res.status >= 400 && contentType === 'text/plain'`
  // shows the body; any parameter turns it into a generic message.
  const res = await run(actionReq("act-missing"), { actionManifest: { actions: {} } });
  assert.equal(res.status, 404);
  assert.equal(res.headers.get("content-type"), "text/plain");
  const bad = await run(actionReq("act-add", { body: "{nope", contentType: "application/json" }));
  assert.equal(bad.status, 400);
  assert.equal(bad.headers.get("content-type"), "text/plain");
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
  // Next's client reads [paths, tagRevalidated, cookieChanged] from x-action-revalidated.
  assert.equal(res.headers.get("x-action-revalidated"), "[[],1,0]");
  // No new RSC tree to send, so the URL asks the client to reload the page
  // (MPA navigation): "f" is what Next <= 16.0 reads, "n" what Next 16.4 reads.
  assert.equal(await res.text(), '0:{"a":{"ok":true},"f":"/","n":"/"}\n');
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

void test("handleServerAction: cross-origin, opaque and unparseable origins are 403; as in Next, a missing Origin or another scheme is not", async () => {
  for (const origin of ["https://evil.example.com", "null", "not a url"]) {
    const res = await run(actionReq("act-add", { origin }));
    assert.equal(res.status, 403, `origin ${origin}`);
  }
  for (const origin of [null, "http://app.example.com"]) {
    const res = await run(actionReq("act-add", { origin }));
    assert.equal(res.status, 200, `origin ${origin ?? "(none)"}`);
  }
});

void test("handleServerAction: an unknown action id is a 404 Next's client recognises", async () => {
  const res = await run(actionReq("act-missing"));
  assert.equal(res.status, 404);
  assert.equal(res.headers.get("cache-control"), "no-store");
  assert.equal(res.headers.get("x-nextjs-action-not-found"), "1");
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

// ── progressive-enhancement (no-JS) form actions ────────────────────────────

/**
 * A no-JS form POST: no Next-Action header, the action id in a field.
 * @param {FormData | string} body
 * @param {{ origin?: string, path?: string, contentType?: string }} [opts]
 * @returns {Request}
 */
function formReq(body, { origin = ORIGIN, path = "/signup?ref=x", contentType } = {}) {
  /** @type {Record<string, string>} */
  const headers = { origin };
  if (contentType) headers["content-type"] = contentType;
  return new Request(ORIGIN + path, { method: "POST", headers, body });
}

void test("formActionId finds $ACTION_ID_ in multipart POSTs, leaves the body readable, and, as Next, ignores urlencoded ones", async () => {
  const form = new FormData();
  form.append(`$ACTION_ID_${fid("act-add")}`, "");
  form.append("email", "a@b.c");
  const multipart = formReq(form);
  assert.equal(await formActionId(multipart), fid("act-add"));
  assert.equal((await multipart.formData()).get("email"), "a@b.c", "detection must not consume the body");
  assert.equal(await formActionId(formReq(`%24ACTION_ID_${fid("act-add")}=&x=1`, { contentType: "application/x-www-form-urlencoded" })), null);
  assert.equal(await formActionId(formReq("x=1", { contentType: "application/x-www-form-urlencoded" })), null);
  assert.equal(await formActionId(formReq('["x"]', { contentType: "text/plain" })), null);
  assert.equal(await formActionId(new Request(ORIGIN + "/", { method: "GET" })), null);
  const withHeader = new Request(ORIGIN + "/", { method: "POST", headers: { "next-action": fid("act-add") }, body: form });
  assert.equal(await formActionId(withHeader), null, "a fetch action is not a form action");
});

// Round 8 (G): the over-limit body is no longer searched for action field
// names (the byte heuristic was wrong both ways); the dispatcher decides by
// route and handleFormAction answers 413 for any page POST over the limit.
void test("formActionId: nothing over the cap is read as an action; handleFormAction 413s an over-limit form", async () => {
  const big = new FormData();
  big.append(`$ACTION_ID_${fid("a")}`, "");
  big.append("x", "y".repeat(2 * 1024 * 1024));
  assert.equal(await formActionId(formReq(big)), null);
  const small = new FormData();
  small.append(`$ACTION_ID_${fid("a")}`, "");
  small.append("x", "y".repeat(512 * 1024));
  assert.equal(await formActionId(formReq(small), 256 * 1024), null, "the configured limit applies");
  assert.equal(await formActionId(formReq(small)), fid("a"));
  const res = await handleFormAction(formReq(big), {}, fakeCtx(), manifestFor(fid("a")), {}, null);
  assert.equal(res.status, 413);
});

void test("formActionId: a multipart body that does not parse, or a stream that fails, is not an action", async () => {
  const garbage = formReq(`--x\r\nContent-Disposition: form-data; name="$ACTION_ID_${fid("a")}"\r\n\r\n`, { contentType: "multipart/form-data; boundary=x" });
  assert.equal(await formActionId(garbage), null);
  /** @type {RequestInit & { duplex: "half" }} */
  const init = {
    method: "POST",
    headers: { origin: ORIGIN, "content-type": "multipart/form-data; boundary=x" },
    body: new ReadableStream({
      pull: (c) => {
        c.error(new Error("client went away"));
      },
    }),
    duplex: "half",
  };
  const failing = new Request(ORIGIN + "/", init);
  assert.equal(await formActionId(failing), null);
  const notBytes = new Request(ORIGIN + "/", {
    ...init,
    body: new ReadableStream({
      start: (c) => {
        // Not bytes: a broken body source.
        c.enqueue(/** @type {never} */ ("--x--"));
        c.close();
      },
    }),
  });
  assert.equal(await formActionId(notBytes), null);
});

void test("handleFormAction runs the action with FormData and 303s back to the page", async () => {
  /** @type {unknown[]} */
  const got = [];
  const mod = fakePageModule({
    wrapInDefault: true,
    actions: {
      [fid("act-form")]: async (/** @type {FormData} */ fd) => {
        got.push(fd);
        (await cookies()).set("saved", "1");
      },
    },
  });
  const form = new FormData();
  form.append(`$ACTION_ID_${fid("act-form")}`, "");
  form.append("email", "a@b.c");
  const loaders = { [ACTION_MODULE]: () => Promise.resolve(mod) };
  const res = await handleFormAction(formReq(form), {}, fakeCtx(), manifestFor(fid("act-form")), loaders, fid("act-form"));
  assert.equal(res.status, 303);
  assert.equal(res.headers.get("location"), ORIGIN + "/signup?ref=x");
  assert.match(res.headers.get("set-cookie") ?? "", /^saved=1/);
  const fd = got[0];
  assert.ok(fd instanceof FormData);
  assert.equal(fd.get("email"), "a@b.c");
  assert.equal(fd.has(`$ACTION_ID_${fid("act-form")}`), false, "Next's markers are not user fields");
});

void test("handleFormAction: redirect() 303s to its raw target, as Next; a thrown error is a 500", async () => {
  const mod = fakePageModule({
    wrapInDefault: true,
    actions: {
      [fid("act-go")]: () => {
        throw Object.assign(new Error("NEXT_REDIRECT"), { digest: "NEXT_REDIRECT;push;/thanks;307;" });
      },
      [fid("act-boom")]: () => {
        throw new Error("boom");
      },
    },
  });
  const loaders = { [ACTION_MODULE]: () => Promise.resolve(mod) };
  /** @param {string} id */
  const post = (id) => {
    const form = new FormData();
    form.append(`$ACTION_ID_${id}`, "");
    return handleFormAction(formReq(form), {}, fakeCtx(), manifestFor(id), loaders, id);
  };
  const go = await post(fid("act-go"));
  assert.equal(go.status, 303);
  assert.equal(go.headers.get("location"), "/thanks");
  assert.equal((await post(fid("act-boom"))).status, 500);
});

void test("handleFormAction refuses cross-origin posts (403) and unknown ids (400, as Next)", async () => {
  const loaders = { [ACTION_MODULE]: () => Promise.resolve(fakePageModule({ wrapInDefault: true })) };
  const form = new FormData();
  form.append(`$ACTION_ID_${fid("act-add")}`, "");
  const cross = await handleFormAction(formReq(form, { origin: "https://evil.example" }), {}, fakeCtx(), manifestFor(fid("act-add")), loaders, fid("act-add"));
  assert.equal(cross.status, 403);
  const unknown = await handleFormAction(formReq(form), {}, fakeCtx(), manifestFor(fid("other")), loaders, fid("act-add"));
  assert.equal(unknown.status, 400);
  assert.equal(unknown.headers.get("x-nextjs-action-not-found"), "1");
});

void test("handleServerAction: the fallback decoder follows outlined parts, Map, Set and Blob in multipart replies", async () => {
  /** @type {unknown[][]} */
  const calls = [];
  const mod = fakePageModule({
    wrapInDefault: true,
    actions: {
      "act-spy": (...args) => {
        calls.push(args);
        return null;
      },
    },
  });
  const form = new FormData();
  form.append("0", '["$1","$Q2","$W3","$B4","$Infinity","$-Infinity","$Q5","$Zfoo"]');
  form.append("1", '{"inner":"$6"}');
  form.append("2", '[["k",1]]');
  form.append("3", "[1,2]");
  form.append("4", new Blob(["hi"], { type: "text/plain" }), "f.txt");
  form.append("5", '"not an array"');
  form.append("6", '"deep"');
  const res = await run(actionReq("act-spy", { body: form, contentType: "" }), { mod, actionId: "act-spy" });
  assert.equal(res.status, 200);
  const [outlined, map, set, blob, inf, negInf, notMap, unknownRef] = calls[0] ?? [];
  assert.deepEqual(outlined, { inner: "deep" });
  assert.ok(map instanceof Map && map.get("k") === 1);
  assert.ok(set instanceof Set && set.has(2));
  assert.ok(blob instanceof Blob);
  assert.equal(await blob.text(), "hi");
  assert.equal(inf, Infinity);
  assert.equal(negInf, -Infinity);
  assert.equal(notMap, "$Q5", "a Map part that is not an array stays the raw reference");
  assert.equal(unknownRef, "$Zfoo");
});

void test("handleServerAction: a reply whose parts reference themselves is refused, not followed forever", async () => {
  const form = new FormData();
  form.append("0", '["$1"]');
  form.append("1", '["$1"]');
  assert.equal((await run(actionReq("act-add", { body: form, contentType: "" }))).status, 400);
  const missingPart = new FormData();
  missingPart.append("0", '["$9"]');
  assert.equal((await run(actionReq("act-add", { body: missingPart, contentType: "" }))).status, 400);
});

void test("handleFormAction: a returned Response passes through; notFound() is a 404", async () => {
  const mod = fakePageModule({
    wrapInDefault: true,
    actions: {
      [fid("act-res")]: () => new Response("custom", { status: 202 }),
      [fid("act-404")]: () => {
        throw Object.assign(new Error("NEXT_HTTP_ERROR_FALLBACK;404"), { digest: "NEXT_HTTP_ERROR_FALLBACK;404" });
      },
    },
  });
  const loaders = { [ACTION_MODULE]: () => Promise.resolve(mod) };
  /** @param {string} id */
  const post = (id) => {
    const form = new FormData();
    form.append(`$ACTION_ID_${id}`, "");
    return handleFormAction(formReq(form), {}, fakeCtx(), manifestFor(id), loaders, id);
  };
  const res = await post(fid("act-res"));
  assert.equal(res.status, 202);
  assert.equal(await res.text(), "custom");
  assert.equal((await post(fid("act-404"))).status, 404);
});

void test("handleFormAction: an oversized form is a 413 and a malformed one a 400", async () => {
  const loaders = { [ACTION_MODULE]: () => Promise.resolve(fakePageModule({ wrapInDefault: true })) };
  const bigForm = new FormData();
  bigForm.append(`$ACTION_ID_${fid("act-add")}`, "");
  bigForm.append("x", "y".repeat(2 * 1024 * 1024));
  const big = formReq(bigForm);
  assert.equal((await handleFormAction(big, {}, fakeCtx(), manifestFor(fid("act-add")), loaders, fid("act-add"))).status, 413);
  const broken = formReq("--nope\r\n", { contentType: "multipart/form-data; boundary=zzz" });
  assert.equal((await handleFormAction(broken, {}, fakeCtx(), manifestFor(fid("act-add")), loaders, fid("act-add"))).status, 400);
});

// ── Reply protocol by Next version ──────────────────────────────────────────

/**
 * An action that revalidates (or not) and returns { ok: true }.
 *
 * @param {boolean} mutate
 * @returns {Record<string, unknown>}
 */
function mutatingModule(mutate) {
  return fakePageModule({
    wrapInDefault: true,
    actions: {
      "act-m": async () => {
        if (mutate) await revalidatePath("/x");
        return { ok: true };
      },
    },
  });
}

/**
 * @param {string | undefined} nextVersion
 * @param {boolean} mutate
 * @param {{ originalUrl?: string, path?: string }} [opts]
 */
async function replyFor(nextVersion, mutate, { originalUrl, path } = {}) {
  const tables = { manifest: { ...(nextVersion === undefined ? {} : { nextVersion }) }, ...(originalUrl ? { originalUrl } : {}) };
  const res = await run(actionReq("act-m", path ? { path } : {}), { mod: mutatingModule(mutate), actionId: "act-m", tables });
  return { header: res.headers.get("x-action-revalidated"), body: await res.text() };
}

void test("action reply: `f` is always present, so Next 16.0's normalizeFlightData never sees undefined", async () => {
  for (const v of [undefined, "16.0.10", "16.2.3", "16.4.6"]) {
    const { header, body } = await replyFor(v, false);
    assert.equal(body, '0:{"a":{"ok":true},"f":""}\n', `next ${String(v)}`);
    assert.equal(header, null, `next ${String(v)}: nothing changed, no header`);
  }
});

void test("action reply: Next >= 16.1 gets the numeric revalidation kind and no reload URL", async () => {
  for (const v of ["16.1.1", "16.2.3", "16.4.6", "17.0.0"]) {
    const { header, body } = await replyFor(v, true);
    // 1 = ActionDidRevalidateStaticAndDynamic: a soft RefreshAll, no reload.
    assert.equal(header, "1", `next ${v}`);
    assert.equal(body, '0:{"a":{"ok":true},"f":""}\n', `next ${v}`);
  }
});

void test("action reply: Next < 16.1 gets the array header and `f` as the reload URL", async () => {
  for (const v of ["15.5.28", "16.0.10"]) {
    const { header, body } = await replyFor(v, true);
    assert.equal(header, "[[],1,0]", `next ${v}`);
    assert.equal(body, '0:{"a":{"ok":true},"f":"/"}\n', `next ${v}`);
  }
});

void test("action reply: an unknown or unparseable version gets both shapes", async () => {
  for (const v of [undefined, "", "canary", "16.1.0-canary.3"]) {
    const { header, body } = await replyFor(v, true);
    assert.equal(header, "[[],1,0]", `next ${String(v)}`);
    assert.equal(body, '0:{"a":{"ok":true},"f":"/","n":"/"}\n', `next ${String(v)}`);
  }
});

void test("action reply: a package.json range picks a shape only when every version it allows reads it", async () => {
  // Ranges reach manifest.nextVersion when no installed next was found.
  /** @type {[string, string, string][]} */
  const cases = [
    // Every 16.x from 16.1.0 up, or every 16.1.x: the numeric kind.
    ["^16.1.0", "1", '0:{"a":{"ok":true},"f":""}\n'],
    ["~16.1.0", "1", '0:{"a":{"ok":true},"f":""}\n'],
    [">=16.2.0", "1", '0:{"a":{"ok":true},"f":""}\n'],
    ["^16.4.6", "1", '0:{"a":{"ok":true},"f":""}\n'],
    // Only versions below 16.1: the array header and `f`.
    ["^15.3.0", "[[],1,0]", '0:{"a":{"ok":true},"f":"/"}\n'],
    ["~16.0.10", "[[],1,0]", '0:{"a":{"ok":true},"f":"/"}\n'],
    ["=16.0.10", "[[],1,0]", '0:{"a":{"ok":true},"f":"/"}\n'],
    // Ranges spanning the 16.1 change: both shapes.
    ["^16.0.10", "[[],1,0]", '0:{"a":{"ok":true},"f":"/","n":"/"}\n'],
    [">=15.5.0", "[[],1,0]", '0:{"a":{"ok":true},"f":"/","n":"/"}\n'],
    [">=15.2.0 <17", "[[],1,0]", '0:{"a":{"ok":true},"f":"/","n":"/"}\n'],
  ];
  for (const [v, wantHeader, wantBody] of cases) {
    const { header, body } = await replyFor(v, true);
    assert.equal(header, wantHeader, `next ${v}`);
    assert.equal(body, wantBody, `next ${v}`);
  }
});

void test("action reply: the reload URL is the page the browser is on, not the middleware rewrite", async () => {
  const { body } = await replyFor("16.0.10", true, { originalUrl: ORIGIN + "/en/blog?page=2", path: "/blog-rewritten" });
  assert.equal(body, '0:{"a":{"ok":true},"f":"/en/blog?page=2"}\n');
});

// ── Fallback decoder: memoized, budgeted, O(1) $K ───────────────────────────

void test("fallback decoder: a 4-way fan-out 20 parts deep decodes once per part, fast", async () => {
  // Part i references part i+1 four times. Followed naively that is 4^20
  // (about 10^12) parses; memoized it is 21.
  const form = new FormData();
  form.append("0", '["$1"]');
  for (let i = 1; i < 20; i++) {
    const next = `$${(i + 1).toString(16)}`;
    form.append(String(i), JSON.stringify([next, next, next, next]));
  }
  form.append("20", '"leaf"');
  /** @type {unknown[]} */
  const got = [];
  const mod = fakePageModule({ wrapInDefault: true, actions: { "act-spy": (/** @type {unknown} */ a) => (got.push(a), null) } });
  const started = Date.now();
  const res = await run(actionReq("act-spy", { body: form, contentType: "" }), { mod, actionId: "act-spy" });
  assert.equal(res.status, 200);
  assert.ok(Date.now() - started < 1000, `took ${String(Date.now() - started)} ms`);
  /** @type {unknown} */
  let node = got[0];
  for (let i = 1; i < 20; i++) {
    assert.ok(Array.isArray(node) && node.length === 4);
    assert.equal(node[0], node[3], "an outlined part is decoded once and shared, as React does");
    node = node[0];
  }
  assert.equal(node, "leaf");
});

void test("fallback decoder: a reply over the work budget is a 400, not a stalled isolate", async () => {
  // One FormData of 2,000 fields referenced 600 times: 1.2 M entry copies.
  const form = new FormData();
  form.append("0", JSON.stringify(Array.from({ length: 600 }, () => "$K1")));
  for (let i = 0; i < 2000; i++) form.append(`1_f${String(i)}`, "v");
  const started = Date.now();
  const res = await run(actionReq("act-add", { body: form, contentType: "" }));
  assert.equal(res.status, 400);
  assert.match(await res.text(), /too large/);
  assert.ok(Date.now() - started < 2000, `took ${String(Date.now() - started)} ms`);
});

void test("fallback decoder: $K reads both FormData field prefixes, <id>_ (Next 16.0) and _<id>_ (Next 16.4)", async () => {
  /** @type {unknown[]} */
  const got = [];
  const mod = fakePageModule({ wrapInDefault: true, actions: { "act-spy": (/** @type {unknown} */ a) => (got.push(a), null) } });
  const old = new FormData();
  old.append("0", '["$K1"]');
  old.append("1_name", "ada");
  old.append("1_tag", "x");
  old.append("1_tag", "y");
  const current = new FormData();
  current.append("0", '["$K1"]');
  current.append("_1_name", "ada");
  current.append("_1_tag", "x");
  current.append("_1_tag", "y");
  for (const body of [old, current]) {
    got.length = 0;
    const res = await run(actionReq("act-spy", { body, contentType: "" }), { mod, actionId: "act-spy" });
    assert.equal(res.status, 200);
    const fd = got[0];
    assert.ok(fd instanceof FormData);
    assert.equal(fd.get("name"), "ada");
    assert.deepEqual(fd.getAll("tag"), ["x", "y"]);
    assert.deepEqual([...fd.keys()].sort(), ["name", "tag", "tag"]);
  }
});

// ── decodeReply options, async action modules ────────────────────────────────

void test("handleServerAction: one temporary reference set goes to decodeReply and to the reply encoder", async () => {
  const marker = { temporaryReferenceSet: true };
  /** @type {unknown[]} */
  const seen = [];
  /** @type {NonNullable<Parameters<typeof handleServerAction>[7]>} */
  const loadDecoder = () =>
    Promise.resolve((_body, _manifest, options) => {
      seen.push(options?.temporaryReferences);
      return Promise.resolve([1, 2]);
    });
  const mod = fakePageModule({
    wrapInDefault: true,
    encoder: (value, _clientModules, options) => {
      seen.push(isTempOptions(options) ? options.temporaryReferences : undefined);
      return fakeFlight(value);
    },
  });
  const form = new FormData();
  form.append("0", "[1,2]");
  const res = await run(actionReq("act-add", { body: form, contentType: "" }), {
    mod,
    loadDecoder,
    loadTemporaryReferences: () => Promise.resolve(marker),
  });
  assert.equal(res.status, 200);
  assert.deepEqual(seen, [marker, marker]);
  assert.equal(seen[0], seen[1]);
});

/**
 * @param {unknown} v
 * @returns {v is { temporaryReferences: unknown }}
 */
function isTempOptions(v) {
  return typeof v === "object" && v !== null && "temporaryReferences" in v;
}

void test("handleServerAction: urlencoded encodeReply bodies also go through decodeReply", async () => {
  /** @type {unknown[]} */
  const bodies = [];
  /** @type {NonNullable<Parameters<typeof handleServerAction>[7]>} */
  const loadDecoder = () =>
    Promise.resolve((body) => {
      bodies.push(body);
      return Promise.resolve([3, 4]);
    });
  const res = await run(actionReq("act-add", { body: "0=%5B3%2C4%5D", contentType: "application/x-www-form-urlencoded" }), { loadDecoder });
  assert.equal(await res.text(), '0:{"a":{"sum":7},"f":""}\n');
  assert.ok(bodies[0] instanceof FormData);
});

void test("handleServerAction: an async (ESM) action module is awaited", async () => {
  const actionWorker = { "act-add": (/** @type {number} */ a, /** @type {number} */ b) => ({ sum: a + b }) };
  const mod = { default: { __next_app__: { require: () => Promise.resolve(actionWorker) }, renderToReadableStream: fakeFlight } };
  const res = await run(actionReq("act-add"), { mod });
  assert.equal(res.status, 200);
  assert.equal(await res.text(), '0:{"a":{"sum":5},"f":""}\n');
  const rejecting = { __next_app__: { require: () => Promise.reject(new Error("chunk failed")) } };
  assert.equal(await resolveActionFn(rejecting, "42", "act-add"), undefined);
});

// ── Bound-args encryption key ────────────────────────────────────────────────

void test("handleServerAction: installs Next's manifests singleton with the encryption key before the action runs", async () => {
  const legacyKey = Symbol.for("next.server.action-manifests");
  const currentKey = Symbol.for("next.server.manifests");
  /** @type {Record<symbol, unknown>} */
  const g = globalThis;
  Reflect.deleteProperty(g, legacyKey);
  Reflect.deleteProperty(g, currentKey);
  /** @type {unknown[]} */
  const seen = [];
  const mod = fakePageModule({
    wrapInDefault: true,
    actions: {
      "act-closure": () => {
        seen.push(g[legacyKey], g[currentKey]);
        return null;
      },
    },
  });
  const clientManifest = { clientModules: { "a#": { id: "1", chunks: [], name: "" } }, rscModuleMapping: { 1: { "*": { id: "9", chunks: [], name: "*" } } }, edgeRscModuleMapping: {} };
  const tables = { staticTable: { "/": { loadClientManifest: () => Promise.resolve({ default: clientManifest }) } } };
  const actionManifest = { encryptionKey: "a2V5", actions: { "act-closure": { module: ACTION_MODULE, export: "42", runtime: "node" } } };
  try {
    const res = await run(actionReq("act-closure"), { mod, actionId: "act-closure", actionManifest, tables });
    assert.equal(res.status, 200);
    /**
     * @typedef {{
     *   serverActionsManifest: { encryptionKey?: string },
     *   serverModuleMap: Record<string, unknown>,
     *   clientReferenceManifestsPerPage: Record<string, unknown>,
     *   clientReferenceManifestsPerRoute: unknown,
     *   proxiedClientReferenceManifest: Record<string, unknown>,
     * }} Singleton
     */
    const [legacy, current] = /** @type {Singleton[]} */ (seen);
    assert.ok(legacy && current);
    // Next <= 16.3 (encryption-utils.js): read with no workStore, the
    // per-page manifests are merged.
    assert.equal(legacy.serverActionsManifest.encryptionKey, "a2V5");
    assert.deepEqual(legacy.clientReferenceManifestsPerPage["/"], clientManifest);
    assert.deepEqual(legacy.serverModuleMap["act-closure"], { id: "42", name: "act-closure", chunks: [] });
    // Next 16.4 (manifests-singleton.js).
    assert.equal(current.serverActionsManifest.encryptionKey, "a2V5");
    assert.deepEqual(current.proxiedClientReferenceManifest["rscModuleMapping"], clientManifest.rscModuleMapping);
    assert.ok(current.clientReferenceManifestsPerRoute instanceof Map);
    assert.deepEqual(current.serverModuleMap["act-closure"], { id: "42", name: "act-closure", chunks: [] });
  } finally {
    Reflect.deleteProperty(g, legacyKey);
    Reflect.deleteProperty(g, currentKey);
  }
});

void test("handleServerAction: a manifests singleton the app already set is left alone", async () => {
  const legacyKey = Symbol.for("next.server.action-manifests");
  /** @type {Record<symbol, unknown>} */
  const g = globalThis;
  const theirs = { serverActionsManifest: { encryptionKey: "theirs" } };
  g[legacyKey] = theirs;
  try {
    const res = await run(actionReq("act-add"), { actionManifest: { ...manifestFor("act-add"), encryptionKey: "ours" } });
    assert.equal(res.status, 200);
    assert.equal(g[legacyKey], theirs);
    assert.deepEqual(theirs, { serverActionsManifest: { encryptionKey: "theirs" } });
  } finally {
    Reflect.deleteProperty(g, legacyKey);
    Reflect.deleteProperty(g, Symbol.for("next.server.manifests"));
  }
});

// ── Control flow keeps context, honours basePath and the original URL ───────

void test("handleServerAction: notFound()/forbidden()/unauthorized() keep the cookies the action set", async () => {
  for (const [status, digest] of /** @type {const} */ ([[404, "NEXT_HTTP_ERROR_FALLBACK;404"], [403, "NEXT_HTTP_ERROR_FALLBACK;403"], [401, "NEXT_HTTP_ERROR_FALLBACK;401"]])) {
    const mod = fakePageModule({
      wrapInDefault: true,
      actions: {
        "act-deny": async () => {
          (await cookies()).set("trail", "1");
          throw Object.assign(new Error(digest), { digest });
        },
      },
    });
    const res = await run(actionReq("act-deny"), { mod, actionId: "act-deny" });
    assert.equal(res.status, status);
    assert.match(res.headers.get("set-cookie") ?? "", /^trail=1/, `status ${String(status)}`);
  }
});

void test("handleFormAction: redirect() targets stay raw, as Next; the 303 back uses the original URL; forbidden() renders not-found", async () => {
  const mod = fakePageModule({
    wrapInDefault: true,
    actions: {
      [fid("act-go")]: () => {
        throw Object.assign(new Error("NEXT_REDIRECT"), { digest: "NEXT_REDIRECT;push;/thanks;307;" });
      },
      [fid("act-away")]: () => {
        throw Object.assign(new Error("NEXT_REDIRECT"), { digest: "NEXT_REDIRECT;push;https://pay.example/c;307;" });
      },
      [fid("act-stay")]: () => null,
      [fid("act-forbid")]: async () => {
        (await cookies()).set("trail", "1");
        throw Object.assign(new Error("NEXT_HTTP_ERROR_FALLBACK;403"), { digest: "NEXT_HTTP_ERROR_FALLBACK;403" });
      },
    },
  });
  const loaders = { [ACTION_MODULE]: () => Promise.resolve(mod) };
  const tables = { manifest: { basePath: "/docs" }, originalUrl: ORIGIN + "/docs/en/signup?ref=x" };
  /** @param {string} id */
  const post = (id) => {
    const form = new FormData();
    form.append(`$ACTION_ID_${id}`, "");
    const manifest = { actions: { [id]: { module: ACTION_MODULE, export: "42", runtime: "node" } } };
    return handleFormAction(formReq(form, { path: "/docs/signup-rewritten" }), {}, fakeCtx(), manifest, loaders, id, tables);
  };
  assert.equal((await post(fid("act-go"))).headers.get("location"), "/thanks");
  assert.equal((await post(fid("act-away"))).headers.get("location"), "https://pay.example/c");
  assert.equal((await post(fid("act-stay"))).headers.get("location"), ORIGIN + "/docs/en/signup?ref=x");
  const forbid = await post(fid("act-forbid"));
  assert.equal(forbid.status, 404);
  assert.match(forbid.headers.get("set-cookie") ?? "", /^trail=1/);
});

// ── Client manifest lookup ───────────────────────────────────────────────────

void test("handleServerAction: finds the client manifest under basePath, with a trailing slash, and on dynamic routes", async () => {
  /** @type {unknown[]} */
  const seen = [];
  const mod = fakePageModule({
    wrapInDefault: true,
    encoder: (value, clientModules) => {
      seen.push(clientModules);
      return fakeFlight(value);
    },
  });
  const staticModules = { "app/s.js#": { id: "1", chunks: [], name: "" } };
  const dynamicModules = { "app/d.js#": { id: "2", chunks: [], name: "" } };
  /** @type {string[]} */
  const asked = [];
  const tables = {
    manifest: { basePath: "/docs" },
    staticTable: { "/about": { loadClientManifest: () => Promise.resolve({ default: { clientModules: staticModules } }) } },
    /** @param {string} pathname */
    routeEntryFor: (pathname) => {
      asked.push(pathname);
      return pathname === "/blog/hello" ? { loadClientManifest: () => Promise.resolve({ clientModules: dynamicModules }) } : undefined;
    },
  };
  await run(actionReq("act-add", { path: "/docs/about/" }), { mod, tables });
  await run(actionReq("act-add", { path: "/docs/blog/hello" }), { mod, tables });
  assert.deepEqual(seen, [staticModules, dynamicModules]);
  assert.deepEqual(asked, ["/blog/hello"]);
});

void test("handleServerAction: an unparseable original URL falls back to the request URL", async () => {
  const { body } = await replyFor("16.0.10", true, { originalUrl: "not a url" });
  assert.equal(body, '0:{"a":{"ok":true},"f":"/"}\n');
});

void test("handleServerAction: a client manifest module that is not an object means empty clientModules", async () => {
  /** @type {unknown[]} */
  const seen = [];
  const mod = fakePageModule({
    wrapInDefault: true,
    encoder: (value, clientModules) => {
      seen.push(clientModules);
      return fakeFlight(value);
    },
  });
  const tables = { staticTable: { "/": { loadClientManifest: () => Promise.resolve(null) } } };
  assert.equal((await run(actionReq("act-add"), { mod, tables })).status, 200);
  assert.deepEqual(seen, [{}]);
});

void test("fallback decoder: a chain of outlined parts deeper than the limit is a 400", async () => {
  const form = new FormData();
  form.append("0", '["$1"]');
  for (let i = 1; i < 40; i++) form.append(String(i), JSON.stringify([`$${(i + 1).toString(16)}`]));
  form.append("40", "1");
  assert.equal((await run(actionReq("act-add", { body: form, contentType: "" }))).status, 400);
});

void test("fallback decoder: a FormData reference with no fields is an empty FormData", async () => {
  /** @type {unknown[]} */
  const got = [];
  const mod = fakePageModule({ wrapInDefault: true, actions: { "act-spy": (/** @type {unknown} */ a) => (got.push(a), null) } });
  const form = new FormData();
  form.append("0", '["$K5"]');
  form.append("note", "not a reply field");
  assert.equal((await run(actionReq("act-spy", { body: form, contentType: "" }), { mod, actionId: "act-spy" })).status, 200);
  const fd = got[0];
  assert.ok(fd instanceof FormData);
  assert.deepEqual([...fd.keys()], []);
});

void test("handleServerAction: client manifests are keyed by route pattern; unmatched paths record nothing", async () => {
  const legacyKey = Symbol.for("next.server.action-manifests");
  const currentKey = Symbol.for("next.server.manifests");
  /** @type {Record<symbol, unknown>} */
  const g = globalThis;
  Reflect.deleteProperty(g, legacyKey);
  Reflect.deleteProperty(g, currentKey);
  const cm = { clientModules: {} };
  const dynamic = { route: "/blog/[slug]", loadClientManifest: () => Promise.resolve({ default: cm }) };
  const tables = {
    staticTable: {},
    routeEntryFor: (/** @type {string} */ p) => (p.startsWith("/blog/") ? dynamic : undefined),
  };
  try {
    for (const path of ["/blog/a", "/blog/b", "/nope-1", "/nope-2"]) {
      const res = await run(actionReq("act-add", { path }), { tables });
      assert.equal(res.status, 200);
    }
    const legacy = /** @type {{ clientReferenceManifestsPerPage: Record<string, unknown> }} */ (g[legacyKey]);
    const current = /** @type {{ clientReferenceManifestsPerRoute: Map<string, unknown> }} */ (g[currentKey]);
    assert.deepEqual(Object.keys(legacy.clientReferenceManifestsPerPage), ["/blog/[slug]"]);
    assert.deepEqual([...current.clientReferenceManifestsPerRoute.keys()], ["/blog/[slug]"]);
  } finally {
    Reflect.deleteProperty(g, legacyKey);
    Reflect.deleteProperty(g, currentKey);
  }
});

void test("handleServerAction: the Flight onError sends control-flow digests as is and a logged hash for other errors", async () => {
  /** @type {((e: unknown) => unknown) | undefined} */
  let onError;
  const encoder = (/** @type {unknown} */ _m, /** @type {unknown} */ _cm, /** @type {unknown} */ options) => {
    onError = /** @type {{ onError?: (e: unknown) => unknown }} */ (options).onError;
    return fakeFlight(null);
  };
  const mod = fakePageModule({ wrapInDefault: true, encoder });
  await (await run(actionReq("act-add"), { mod })).text();
  assert.ok(onError);
  const redirect = Object.assign(new Error("NEXT_REDIRECT"), { digest: "NEXT_REDIRECT;push;/x;307;" });
  assert.equal(onError(redirect), "NEXT_REDIRECT;push;/x;307;");
  // Older builds put the marker in the message only.
  assert.equal(onError(new Error("NEXT_HTTP_ERROR_FALLBACK;404")), "NEXT_HTTP_ERROR_FALLBACK;404");
  const orig = console.error;
  /** @type {string[]} */
  const logged = [];
  console.error = (/** @type {unknown[]} */ ...args) => {
    logged.push(args.map(String).join(" "));
  };
  try {
    assert.equal(logged.length, 0);
    onError(redirect);
    assert.equal(logged.length, 0, "control flow is not logged as an error");
    // Any other error is logged with a hashed digest; the client sees the
    // digest, never the message.
    const digest = onError(new Error("db down"));
    assert.equal(typeof digest, "string");
    assert.match(String(digest), /^\d+$/);
    assert.ok(!String(digest).includes("db down"));
    assert.ok(logged.some((l) => l.includes(String(digest)) && l.includes("db down")));
  } finally {
    console.error = orig;
  }
});

void test("handleServerAction: a thrown control-flow string still replies with a rejected Flight promise", async () => {
  const mod = fakePageModule({
    wrapInDefault: true,
    encoder: null,
    actions: {
      "act-401": async () => {
        (await cookies()).set("trail", "1");
        /** @type {unknown} */
        const thrown = "NEXT_HTTP_ERROR_FALLBACK;401";
        throw thrown;
      },
    },
  });
  const res = await run(actionReq("act-401"), { mod, actionId: "act-401" });
  assert.equal(res.status, 401);
  assert.match(res.headers.get("set-cookie") ?? "", /^trail=1/);
  // Cookies changed, no nextVersion known: f and n carry the reload path.
  assert.equal(await res.text(), '0:{"a":"$@1","f":"/","n":"/"}\n1:E{"digest":"NEXT_HTTP_ERROR_FALLBACK;401"}\n');
});

// ── Server references as arguments ("$h") ───────────────────────────────────

// Real encodeReply([serverRef, "x"]) and encodeReply([serverRef.bind(null, 5)])
// output, captured from the compiled client in Next 16.0.10 and 16.4.6 (the
// two write these bodies byte for byte alike). A server reference travels as
// "$h<n>": field n holds { id, bound }, and bound args sit in another field.
const REAL_SERVER_REF_BODY = [
  ["1", '{"id":"7f00aa11","bound":null}'],
  ["0", '["$h1","x"]'],
];
const REAL_BOUND_REF_BODY = [
  ["2", '{"id":"7f00aa11","bound":"$@1"}'],
  ["0", '["$h2"]'],
  ["1", "[5]"],
];

/**
 * A decodeReply that resolves server references the way React's does (both
 * Next's compiled build and the npm one): look the id up in the server module
 * map passed in, then require the module through the bundler require global
 * and read the export the map names, awaiting an async module. Anything else
 * in the body is plain JSON.
 *
 * @param {string | FormData} body
 * @param {Record<string, unknown>} bundlerConfig
 * @returns {Promise<unknown>}
 */
async function referenceResolvingDecoder(body, bundlerConfig) {
  assert.ok(body instanceof FormData);
  const field = (/** @type {string} */ k) => {
    const raw = body.get(k);
    if (typeof raw !== "string") throw new TypeError(`field ${k} is not text`);
    return /** @type {unknown} */ (JSON.parse(raw));
  };
  /** @param {unknown} v */
  const revive = async (v) => {
    if (typeof v !== "string" || !v.startsWith("$h")) return v;
    const ref = /** @type {{ id: string, bound: string | null }} */ (field(v.slice(2)));
    const entry = /** @type {{ id: unknown, name: string, async?: boolean } | undefined} */ (bundlerConfig[ref.id]);
    if (!entry) throw new Error(`Could not find the module "${ref.id}" in the React Server Manifest.`);
    /** @type {Record<string, unknown>} */
    const g = globalThis;
    const req = /** @type {(id: unknown) => unknown} */ (g["__next_require__"]);
    const loaded = req(entry.id);
    const mod = /** @type {Record<string, (...a: unknown[]) => unknown>} */ (entry.async ? await loaded : loaded);
    const fn = mod[entry.name];
    assert.ok(fn, `module ${String(entry.id)} has no export ${entry.name}`);
    const bound = ref.bound ? /** @type {unknown[]} */ (field(ref.bound.slice(2))) : [];
    return fn.bind(null, ...bound);
  };
  const root = /** @type {unknown[]} */ (field("0"));
  return Promise.all(root.map(revive));
}

/**
 * A page whose action worker lives in a Turbopack-style registry: a Map keyed
 * by the NUMERIC moduleId, where "134228" is not the same key as 134228.
 *
 * @param {boolean} [asyncWorker]
 * @returns {{ mod: Record<string, unknown>, manifest: import("./action_manifests.mjs").ActionManifest }}
 */
function turbopackPage(asyncWorker = false) {
  const worker = {
    "act-call": async (/** @type {(...a: unknown[]) => Promise<unknown>} */ fn, /** @type {unknown[]} */ ...rest) => ({ got: await fn(), rest }),
    "7f00aa11": (/** @type {unknown} */ n) => Promise.resolve(`target:${String(n)}`),
  };
  /** @type {Map<unknown, typeof worker>} */
  const registry = new Map([[134228, worker]]);
  const require = (/** @type {unknown} */ id) => {
    const m = registry.get(id);
    if (!m) throw new Error(`Module ${JSON.stringify(id)} not found`);
    return asyncWorker ? Promise.resolve(m) : m;
  };
  const entry = { module: ACTION_MODULE, export: "134228", numericExport: true, async: asyncWorker, runtime: "node" };
  return {
    mod: { __next_app__: { require }, renderToReadableStream: fakeFlight },
    manifest: { actions: { "act-call": entry, "7f00aa11": entry } },
  };
}

/**
 * @param {string[][]} fields
 * @returns {FormData}
 */
function formOf(fields) {
  const fd = new FormData();
  for (const [k, v] of fields) fd.append(String(k), String(v));
  return fd;
}

void test("handleServerAction: a server function passed as an argument resolves (real Next 16.0.10 / 16.4.6 bodies)", async () => {
  for (const asyncWorker of [false, true]) {
    const { mod, manifest } = turbopackPage(asyncWorker);
    /** @type {NonNullable<Parameters<typeof handleServerAction>[7]>} */
    const loadDecoder = () => Promise.resolve(referenceResolvingDecoder);
    const plain = await run(actionReq("act-call", { body: formOf(REAL_SERVER_REF_BODY), contentType: "" }), { mod, actionManifest: manifest, loadDecoder });
    assert.equal(plain.status, 200, await plain.clone().text());
    assert.equal(await plain.text(), '0:{"a":{"got":"target:undefined","rest":["x"]},"f":""}\n');
    const bound = await run(actionReq("act-call", { body: formOf(REAL_BOUND_REF_BODY), contentType: "" }), { mod, actionManifest: manifest, loadDecoder });
    assert.equal(await bound.text(), '0:{"a":{"got":"target:5","rest":[]},"f":""}\n');
  }
});

void test("handleServerAction: requires a numeric moduleId as a number (Turbopack's Map registry)", async () => {
  const { mod, manifest } = turbopackPage();
  const res = await run(actionReq("7f00aa11", { body: "[7]" }), { mod, actionManifest: manifest });
  assert.equal(res.status, 200, await res.clone().text());
  assert.equal(await res.text(), '0:{"a":"target:7","f":""}\n');
});

void test("parseArgs hands decodeReply a prototype-free server module map", async () => {
  const { parseArgs } = await import("./actions.mjs");
  /** @type {unknown[]} */
  const maps = [];
  /** @type {import("./actions.mjs").ReplyDecoder} */
  const spy = (_body, map) => {
    maps.push(map);
    return Promise.resolve([]);
  };
  await parseArgs(new Request(ORIGIN, { method: "POST", body: "[]", headers: { "content-type": "text/plain" } }), spy);
  await parseArgs(new Request(ORIGIN, { method: "POST", body: formOf([["0", "[]"]]) }), spy);
  for (const map of maps) {
    assert.equal(Object.getPrototypeOf(map), null);
    // "constructor" is not a module just because Object.prototype has one.
    assert.equal(/** @type {Record<string, unknown>} */ (map).constructor, undefined);
  }
});

void test("installModuleLoading sets the require globals React's decoder calls, and leaves a foreign __webpack_require__ alone", async () => {
  const { installModuleLoading } = await import("./actions.mjs");
  /** @type {Record<string, unknown>} */
  const g = globalThis;
  const saved = { next: g["__next_require__"], webpack: g["__webpack_require__"] };
  try {
    Reflect.deleteProperty(g, "__next_require__");
    Reflect.deleteProperty(g, "__webpack_require__");
    const first = () => "first";
    const second = () => "second";
    installModuleLoading({ default: { __next_app__: { require: first } } });
    assert.equal(g["__next_require__"], first);
    assert.equal(g["__webpack_require__"], first);
    // The page that runs last sets them, as Next's app-render does.
    installModuleLoading({ __next_app__: { require: second } });
    assert.equal(g["__next_require__"], second);
    assert.equal(g["__webpack_require__"], second);
    // A page with no require changes nothing.
    installModuleLoading({ __next_app__: {} });
    assert.equal(g["__next_require__"], second);
    // A __webpack_require__ some other code defined is never replaced.
    const foreign = () => "foreign";
    g["__webpack_require__"] = foreign;
    installModuleLoading({ __next_app__: { require: first } });
    assert.equal(g["__webpack_require__"], foreign);
    assert.equal(g["__next_require__"], first);
  } finally {
    g["__next_require__"] = saved.next;
    g["__webpack_require__"] = saved.webpack;
    if (saved.next === undefined) Reflect.deleteProperty(g, "__next_require__");
    if (saved.webpack === undefined) Reflect.deleteProperty(g, "__webpack_require__");
  }
});
