// @ts-check
// Server Action request handling against Next's own action-handler rules:
// no-JS (progressive enhancement) forms with bound arguments and
// useActionState, serverActions.bodySizeLimit / allowedOrigins, and the
// argument-count limit. Next 16.4.6 app-render/action-handler.js is the
// reference (16.0.10 behaves the same on every path tested here, except that
// it lacks the two-$ACTION_REF_ cap, a DoS fix, GHSA-m99w, this engine keeps).
import { test, mock } from "node:test";
import assert from "node:assert/strict";

import {
  formActionId,
  handleFormAction as handleFormActionOrNull,
  handleServerAction,
  isCsrfOriginAllowed,
  SERVER_ACTION_ARGS_LIMIT,
  MAX_ACTION_BODY_CEILING,
  DEFAULT_BODY_SIZE_LIMIT,
  BodyTooLargeError,
  actionBodyLimit,
  formDecoderOf,
  UNNAMED_FORM_ACTION,
} from "./actions.mjs";
import { cookies } from "./context.mjs";
import { dispatch } from "./dispatcher.mjs";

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
// A 42-character id, the length Next's server reference ids always have.
const ID = "7f" + "0".repeat(38) + "aa";

// The hidden fields each Next's compiled React renders into a no-JS form, as
// captured by rendering <form action={…}> with that Next's compiled
// react-dom/server.edge (Fizz) and react-server-dom-webpack/client.edge
// createServerReference(ID): `ref` plain, `ref.bind(null, {id: 42}, "x")`,
// and useActionState(boundRef, {count: 0}). Next 16.0.10 (React
// 19.3.0-canary-52684925-20251110) and 16.4.6 (19.3.0-canary-278794d7-20261002)
// render them byte for byte alike.
const FIELDS = {
  plain: [[`$ACTION_ID_${ID}`, ""]],
  bound: [
    ["$ACTION_REF_1", ""],
    ["$ACTION_1:0", `{"id":"${ID}","bound":"$@1"}`],
    ["$ACTION_1:1", '[{"id":42},"x"]'],
  ],
  stateful: [
    ["$ACTION_REF_1", ""],
    ["$ACTION_1:0", `{"id":"${ID}","bound":"$@1"}`],
    ["$ACTION_1:1", '[{"id":42},"x",{"count":0}]'],
    ["$ACTION_KEY", "k931820483"],
  ],
};
/** @type {Record<string, typeof FIELDS>} */
const REAL_FORMS = { "16.0.10": FIELDS, "16.4.6": FIELDS };

/**
 * React's decodeAction / decodeFormState (react-server-dom-webpack >= 19.2.8,
 * the decoder in Next 16.0.10's and 16.4.6's compiled React), reduced to the
 * JSON bound arguments these forms carry. Running the real compiled decoders
 * on REAL_FORMS gives the same calls: plain → fn(FormData{title}), bound →
 * fn({id: 42}, "x", FormData{title}), stateful → fn({id: 42}, "x", {count: 0},
 * FormData{title}) and formState [result, "k931820483", ID, 2].
 */
const reactFormDecoder = {
  /**
   * @param {FormData} body
   * @param {Record<string, unknown>} serverManifest
   * @returns {Promise<((...a: unknown[]) => unknown) | null>}
   */
  async decodeAction(body, serverManifest) {
    /** @type {string | null} */
    let key = null;
    for (const k of body.keys()) if (k.startsWith("$ACTION_REF_") || k.startsWith("$ACTION_ID_")) key = k;
    if (key === null) return null;
    const { id, bound } = key.startsWith("$ACTION_REF_") ? boundRef(body, key) : { id: key.slice(11), bound: [] };
    const entry = /** @type {{ id: unknown, name: string } | undefined} */ (serverManifest[id]);
    if (!entry) throw new Error(`Could not find the module "${id}" in the React Server Manifest.`);
    /** @type {Record<string, unknown>} */
    const g = globalThis;
    const req = /** @type {(id: unknown) => Promise<Record<string, (...a: unknown[]) => unknown>> | Record<string, (...a: unknown[]) => unknown>} */ (
      g["__next_require__"]
    );
    const fn = (await req(entry.id))[entry.name];
    assert.ok(fn);
    const fd = new FormData();
    for (const [k, v] of body) if (!k.startsWith("$ACTION_")) fd.append(k, v);
    return fn.bind(null, ...bound, fd);
  },
  /**
   * @param {unknown} result
   * @param {FormData} body
   * @returns {Promise<unknown>}
   */
  decodeFormState(result, body) {
    const keyPath = body.get("$ACTION_KEY");
    /** @type {string | null} */
    let ref = null;
    for (const k of body.keys()) if (k.startsWith("$ACTION_REF_")) ref = k;
    if (typeof keyPath !== "string" || ref === null) return Promise.resolve(null);
    const { id, bound } = boundRef(body, ref);
    return Promise.resolve([result, keyPath, id, bound.length - 1]);
  },
};

/**
 * The id and bound arguments a `$ACTION_REF_<n>` field's descriptor names.
 *
 * @param {FormData} body
 * @param {string} refKey
 * @returns {{ id: string, bound: unknown[] }}
 */
function boundRef(body, refKey) {
  const prefix = "$ACTION_" + refKey.slice(12) + ":";
  /** @param {string} key @returns {unknown} */
  const json = (key) => {
    const v = body.get(key);
    return typeof v === "string" ? /** @type {unknown} */ (JSON.parse(v)) : null;
  };
  const meta = /** @type {{ id: string, bound: string | null }} */ (json(prefix + "0"));
  const bound = meta.bound ? /** @type {unknown[]} */ (json(prefix + meta.bound.slice(2))) : [];
  return { id: meta.id, bound };
}

/** @returns {Promise<typeof reactFormDecoder>} */
const loadReactFormDecoder = () => Promise.resolve(reactFormDecoder);

/**
 * A compiled page module whose action worker (moduleId "42") holds `actions`.
 * @param {Record<string, (...args: never[]) => unknown>} actions
 */
function pageWith(actions) {
  return { default: { __next_app__: { require: (/** @type {string} */ id) => (id === "42" ? actions : {}) } } };
}

/** @param {string[]} ids */
function manifestFor(...ids) {
  return { actions: Object.fromEntries(ids.map((id) => [id, { module: ACTION_MODULE, export: "42", runtime: "node" }])) };
}

/**
 * @param {BodyInit} body
 * @param {{ origin?: string | null, path?: string, contentType?: string, headers?: Record<string, string> }} [opts]
 */
function formReq(body, { origin = ORIGIN, path = "/signup?ref=x", contentType, headers = {} } = {}) {
  /** @type {Record<string, string>} */
  const h = { ...headers };
  if (origin !== null) h["origin"] = origin;
  if (contentType) h["content-type"] = contentType;
  return new Request(ORIGIN + path, { method: "POST", headers: h, body });
}

/** @param {string[][]} fields */
function formOf(fields) {
  const fd = new FormData();
  for (const [k, v] of fields) fd.append(String(k), String(v));
  return fd;
}

function fakeCtx() {
  return { waitUntil: (/** @type {Promise<unknown>} */ p) => void p.catch(() => undefined) };
}

/**
 * Tables whose page render records the formState it was handed.
 * @param {Record<string, unknown>} [extra]
 */
function renderingTables(extra = {}) {
  /** @type {{ formState: unknown, request: Request }[]} */
  const renders = [];
  return {
    renders,
    tables: {
      manifest: {},
      /** @param {Request} request @param {unknown} formState */
      renderActionPage: (request, formState) => {
        renders.push({ request, formState });
        return Promise.resolve(new Response("<html>page</html>", { status: 200, headers: { "content-type": "text/html; charset=utf-8" } }));
      },
      renderNotFound: () => Promise.resolve(new Response("<html>not found</html>", { status: 404, headers: { "content-type": "text/html" } })),
      ...extra,
    },
  };
}

/**
 * @param {Request} request
 * @param {Record<string, (...args: never[]) => unknown>} actions
 * @param {Record<string, unknown>} tables
 * @param {string[]} [ids]
 */
async function postForm(request, actions, tables, ids = [ID]) {
  const id = await formActionId(request.clone());
  assert.ok(id, "formActionId should find the action");
  const loaders = { [ACTION_MODULE]: () => Promise.resolve(pageWith(actions)) };
  return handleFormAction(request, {}, fakeCtx(), manifestFor(...ids), loaders, id, /** @type {never} */ (tables), loadReactFormDecoder);
}

// ── Item 3: no-JS forms ─────────────────────────────────────────────────────

void test("formActionId: a bound-argument form ($ACTION_REF_) is an action; URL-encoded posts are not (Next ignores them)", async () => {
  for (const next of Object.keys(REAL_FORMS)) {
    const forms = REAL_FORMS[next];
    assert.ok(forms);
    assert.equal(await formActionId(formReq(formOf(forms.bound))), ID, next);
    assert.equal(await formActionId(formReq(formOf(forms.stateful))), ID, next);
    assert.equal(await formActionId(formReq(formOf(forms.plain))), ID, next);
  }
  const urlencoded = formReq(`%24ACTION_ID_${ID}=&x=1`, { contentType: "application/x-www-form-urlencoded" });
  assert.equal(await formActionId(urlencoded), null);
});

void test("no-JS form: bound args reach the action, which runs once, and the page renders 200 (Next 16.0.10 and 16.4.6 fields)", async () => {
  for (const next of Object.keys(REAL_FORMS)) {
    const forms = REAL_FORMS[next];
    assert.ok(forms);
    /** @type {unknown[][]} */
    const calls = [];
    const { renders, tables } = renderingTables();
    const fd = formOf(forms.bound);
    fd.append("title", "hello");
    const res = await postForm(formReq(fd), {
      [ID]: async (...args) => {
        calls.push(args);
        (await cookies()).set("saved", "1");
        return { ok: true };
      },
    }, tables);
    assert.ok(res);
    assert.equal(res.status, 200, next);
    assert.equal(await res.text(), "<html>page</html>");
    assert.match(res.headers.get("set-cookie") ?? "", /^saved=1/);
    assert.equal(calls.length, 1);
    const [obj, x, form] = calls[0] ?? [];
    assert.deepEqual(obj, { id: 42 });
    assert.equal(x, "x");
    assert.ok(form instanceof FormData);
    assert.deepEqual([...form.entries()], [["title", "hello"]]);
    assert.equal(renders.length, 1);
    assert.equal(renders[0]?.formState, null);
  }
});

void test("no-JS form: the page renders as a GET that sees the cookies the action set and deleted", async () => {
  const { renders, tables } = renderingTables();
  const request = formReq(formOf(FIELDS.plain), { headers: { cookie: "keep=1; gone=2; old=a" } });
  const res = await postForm(request, {
    [ID]: async () => {
      const jar = await cookies();
      jar.set("old", "b");
      jar.set("fresh", "c=d");
      jar.delete("gone");
      jar.set("aged", "x", { maxAge: 0 });
    },
  }, tables);
  assert.equal(res.status, 200);
  const rendered = renders[0]?.request;
  assert.ok(rendered);
  assert.equal(rendered.method, "GET");
  assert.equal(rendered.headers.get("content-type"), null);
  assert.equal(rendered.headers.get("cookie"), "keep=1; old=b; fresh=c%3Dd", "as the browser would send them back");

  const plain = renderingTables();
  await postForm(formReq(formOf(FIELDS.plain), { headers: { cookie: "keep=1" } }), { [ID]: () => null }, plain.tables);
  assert.equal(plain.renders[0]?.request.headers.get("cookie"), "keep=1", "untouched without Set-Cookie");
});

void test("no-JS form without React's decoder: bound JSON arguments are still applied (no formState)", async () => {
  /** @type {unknown[][]} */
  const calls = [];
  const { renders, tables } = renderingTables();
  const loaders = { [ACTION_MODULE]: () => Promise.resolve(pageWith({ [ID]: (...args) => calls.push(args) })) };
  const fd = formOf(FIELDS.stateful);
  fd.append("title", "hi");
  const res = await handleFormAction(formReq(fd), {}, fakeCtx(), manifestFor(ID), loaders, ID, /** @type {never} */ (tables), () => Promise.resolve(null));
  assert.equal(res.status, 200);
  const [a, b, c, form] = calls[0] ?? [];
  assert.deepEqual([a, b, c], [{ id: 42 }, "x", { count: 0 }]);
  assert.ok(form instanceof FormData);
  assert.deepEqual([...form.entries()], [["title", "hi"]]);
  assert.equal(renders[0]?.formState, null);

  const plainCalls = calls.length;
  await handleFormAction(formReq(formOf(FIELDS.plain)), {}, fakeCtx(), manifestFor(ID), loaders, ID, /** @type {never} */ (tables), () => Promise.resolve(null));
  assert.equal(calls.length, plainCalls + 1);
});

void test("no-JS form: a decodeAction that finds no action leaves the request to routing (null)", async () => {
  const { tables } = renderingTables();
  const loaders = { [ACTION_MODULE]: () => Promise.resolve(pageWith({ [ID]: () => null })) };
  const none = () => Promise.resolve({ decodeAction: () => null, decodeFormState: () => null });
  const res = await handleFormActionOrNull(formReq(formOf(FIELDS.plain)), {}, fakeCtx(), manifestFor(ID), loaders, ID, /** @type {never} */ (tables), none);
  assert.equal(res, null);
});

void test("no-JS form: useActionState's result goes to the page render as React's formState", async () => {
  for (const next of Object.keys(REAL_FORMS)) {
    const forms = REAL_FORMS[next];
    assert.ok(forms);
    const { renders, tables } = renderingTables();
    /** @type {unknown[][]} */
    const calls = [];
    const res = await postForm(formReq(formOf(forms.stateful)), {
      [ID]: (...args) => {
        calls.push(args);
        return { count: 1 };
      },
    }, tables);
    assert.equal(res.status, 200);
    assert.deepEqual(calls[0]?.slice(0, 3), [{ id: 42 }, "x", { count: 0 }]);
    assert.deepEqual(renders[0]?.formState, [{ count: 1 }, "k931820483", ID, 2]);
  }
});

void test("no-JS form: redirect() is a 303 with the raw target as Location; notFound() renders the not-found page as a 404", async () => {
  const { tables } = renderingTables({ manifest: { basePath: "/docs" } });
  const actions = {
    [ID]: () => {
      throw Object.assign(new Error("NEXT_REDIRECT"), { digest: "NEXT_REDIRECT;push;/thanks;307;" });
    },
  };
  const go = await postForm(formReq(formOf(FIELDS.plain), { path: "/docs/signup" }), actions, tables);
  assert.equal(go.status, 303);
  assert.equal(go.headers.get("location"), "/thanks");

  for (const digest of ["NEXT_HTTP_ERROR_FALLBACK;404", "NEXT_HTTP_ERROR_FALLBACK;403"]) {
    const missing = await postForm(formReq(formOf(FIELDS.bound)), {
      [ID]: () => {
        throw Object.assign(new Error(digest), { digest });
      },
    }, tables);
    assert.equal(missing.status, 404, digest);
    assert.equal(await missing.text(), "<html>not found</html>");
  }
});

void test("no-JS form: unknown or malformed action ids, and more than two $ACTION_REF_ fields, are a 400 the action never sees", async () => {
  let ran = 0;
  const actions = {
    [ID]: () => {
      ran++;
    },
  };
  const { tables } = renderingTables();
  const loaders = { [ACTION_MODULE]: () => Promise.resolve(pageWith(actions)) };
  /** @param {FormData} fd @param {string} id */
  const post = (fd, id) => handleFormAction(formReq(fd), {}, fakeCtx(), manifestFor(ID, "short"), loaders, id, /** @type {never} */ (tables), loadReactFormDecoder);

  const short = await post(formOf([["$ACTION_ID_short", ""]]), "short");
  assert.equal(short.status, 400);
  assert.equal(short.headers.get("x-nextjs-action-not-found"), "1");

  const three = formOf(FIELDS.bound);
  for (const n of ["2", "3"]) {
    three.append(`$ACTION_REF_${n}`, "");
    three.append(`$ACTION_${n}:0`, `{"id":"${ID}","bound":null}`);
  }
  assert.equal((await post(three, ID)).status, 400);

  const mixed = formOf(FIELDS.plain);
  mixed.append(`$ACTION_ID_${"7f" + "1".repeat(40)}`, "");
  assert.equal((await post(mixed, ID)).status, 400, "every action id in the form must be known");
  assert.equal(ran, 0);
});

// ── Item 4: serverActions.bodySizeLimit ─────────────────────────────────────

/**
 * @param {number} bytes
 * @param {Record<string, unknown>} [manifest]
 */
async function fetchActionOfSize(bytes, manifest = {}) {
  let ran = 0;
  const mod = pageWith({
    [ID]: () => {
      ran++;
      return null;
    },
  });
  const request = new Request(ORIGIN + "/", {
    method: "POST",
    headers: { "next-action": ID, origin: ORIGIN, "content-type": "text/plain" },
    body: JSON.stringify(["x".repeat(bytes)]),
  });
  const res = await handleServerAction(request, {}, fakeCtx(), manifestFor(ID), { [ACTION_MODULE]: () => Promise.resolve(mod) }, { manifest },
    () => Promise.resolve(null), () => Promise.resolve(null));
  return { res, ran };
}

void test("serverActions.bodySizeLimit: Next's 1 MB default, the configured limit, and the isolate ceiling", async () => {
  const over = await fetchActionOfSize(1.5 * 1024 * 1024);
  assert.equal(over.res.status, 413);
  assert.match(await over.res.text(), /Body exceeded 1 MB limit/);
  assert.equal(over.ran, 0);

  const configured = await fetchActionOfSize(3 * 1024 * 1024, { serverActions: { bodySizeLimit: 5 * 1024 * 1024 } });
  assert.equal(configured.res.status, 200);
  assert.equal(configured.ran, 1);

  // A configured limit above the ceiling is capped: a declared length past it
  // is refused before a byte is read.
  const huge = new Request(ORIGIN + "/", {
    method: "POST",
    headers: { "next-action": ID, origin: ORIGIN, "content-type": "text/plain", "content-length": String(MAX_ACTION_BODY_CEILING + 1) },
    body: "[]",
  });
  const res = await handleServerAction(huge, {}, fakeCtx(), manifestFor(ID), { [ACTION_MODULE]: () => Promise.resolve(pageWith({ [ID]: () => null })) },
    { manifest: { serverActions: { bodySizeLimit: 10 * MAX_ACTION_BODY_CEILING } } }, () => Promise.resolve(null), () => Promise.resolve(null));
  assert.equal(res.status, 413);
});

void test("serverActions.bodySizeLimit applies to no-JS forms too", async () => {
  const fd = formOf(FIELDS.plain);
  fd.append("blob", "y".repeat(1.5 * 1024 * 1024));
  const loaders = { [ACTION_MODULE]: () => Promise.resolve(pageWith({ [ID]: () => null })) };
  const { tables } = renderingTables();
  const res = await handleFormAction(formReq(fd), {}, fakeCtx(), manifestFor(ID), loaders, ID, /** @type {never} */ (tables), loadReactFormDecoder);
  assert.equal(res.status, 413);
});

/**
 * Dispatch tables with a no-JS form page at /signup whose action is ID, and
 * a route handler at /api/upload that answers with the bytes it read.
 *
 * @param {(...args: never[]) => unknown} action
 * @param {Record<string, unknown>} [manifest]
 * @returns {import("./dispatcher.mjs").DispatchTables}
 */
function dispatchTables(action, manifest = {}) {
  return /** @type {never} */ ({
    manifest: { routes: { ssg: {}, isr: {} }, isr: {}, ...manifest },
    staticTable: {
      "/signup": { kind: "page", load: () => Promise.resolve({ default: () => "<p>form</p>" }) },
      "/api/upload": {
        kind: "api",
        load: () => Promise.resolve({ POST: async (/** @type {Request} */ r) => new Response(`got ${String((await r.arrayBuffer()).byteLength)}`) }),
      },
    },
    dynamicTable: [],
    actionManifest: manifestFor(ID),
    actionLoaders: { [ACTION_MODULE]: () => Promise.resolve(pageWith({ [ID]: action })) },
  });
}

// Reviewer repros (round 8, G): classifying by the body's bytes was wrong
// both ways. A <button formAction> puts its $ACTION_ fields after the inputs
// before it, so a big file first hid them past the cap: the page rendered 200
// and the upload was dropped (Next: 413). A route handler's upload whose file
// content contains name="$ACTION_ID_… (a saved HTML page) was refused 413.
// And a multipart page POST naming no action rendered 200, where Next answers
// 400 "Invalid Server Actions request." with x-nextjs-action-not-found.
void test("dispatch: a no-JS form is classified by its route, not its bytes (bug: field after a file → 200, saved HTML upload → 413)", async () => {
  let ran = 0;
  const t = dispatchTables(() => {
    ran++;
  });
  for (const fields of [FIELDS.plain, FIELDS.bound]) {
    const late = new FormData();
    late.append("avatar", new File([new Uint8Array(1.5 * 1024 * 1024)], "a.png"));
    for (const [k, v] of fields) late.append(String(k), String(v));
    const res = await dispatch(formReq(late), {}, fakeCtx(), t);
    assert.equal(res.status, 413);
    assert.match(await res.text(), /^Body exceeded 1 MB limit/);
  }
  // Over the limit with no action field at all: still Next's 413 for a page.
  const bare = new FormData();
  bare.append("avatar", new File([new Uint8Array(1.5 * 1024 * 1024)], "a.png"));
  assert.equal((await dispatch(formReq(bare), {}, fakeCtx(), t)).status, 413);
  assert.equal(ran, 0);

  // A route handler gets its upload whatever the file holds.
  const saved = new FormData();
  saved.append("file", new File([`<input type="hidden" name="$ACTION_ID_${ID}"/>` + "x".repeat(1.5 * 1024 * 1024)], "page.html"));
  const routed = await dispatch(formReq(saved, { path: "/api/upload" }), {}, fakeCtx(), t);
  assert.equal(routed.status, 200);
  assert.match(await routed.text(), /^got \d{7}$/);

  // A multipart page POST naming no action is Next's 400; a URL-encoded one
  // renders the page.
  const plain = new FormData();
  plain.append("email", "a@b.c");
  const noAction = await dispatch(formReq(plain), {}, fakeCtx(), t);
  assert.equal(noAction.status, 400);
  assert.equal(noAction.headers.get("x-nextjs-action-not-found"), "1");
  assert.equal(await noAction.text(), "Invalid Server Actions request.");
  const encoded = await dispatch(formReq("email=a%40b.c", { contentType: "application/x-www-form-urlencoded" }), {}, fakeCtx(), t);
  assert.equal(encoded.status, 200);
  assert.equal(ran, 0);

  // CSRF comes first, as in Next.
  const foreign = await dispatch(formReq(formOf(FIELDS.plain), { origin: "https://evil.test" }), {}, fakeCtx(), t);
  assert.equal(foreign.status, 403);
});

void test("dispatch: only an App Router page is a form action target; assets, public files, Pages Router pages and route handlers are not", async () => {
  let ran = 0;
  const base = dispatchTables(() => {
    ran++;
  });
  const t = /** @type {import("./dispatcher.mjs").DispatchTables} */ ({
    ...base,
    manifest: { ...base.manifest, publicFiles: ["form.txt"] },
    staticTable: {
      ...base.staticTable,
      "/legacy": { kind: "page", usesRSC: false, load: () => Promise.resolve({ default: () => "<p>pages router</p>" }) },
    },
    dynamicTable: [
      { route: "/team/[id]", paramNames: ["id"], kind: "page", load: () => Promise.resolve({ default: () => "<p>team</p>" }) },
      { route: "/files/[id]", paramNames: ["id"], kind: "api", load: () => Promise.resolve({ POST: () => new Response("file route") }) },
    ],
  });
  const post = (/** @type {string} */ path) => dispatch(formReq(formOf([["email", "a@b.c"]]), { path }), {}, fakeCtx(), t);
  // A dynamic App Router page: Next's 400 for a form naming no action.
  const team = await post("/team/7");
  assert.equal(team.status, 400);
  assert.equal(team.headers.get("x-nextjs-action-not-found"), "1");
  // Everything else is routed with its body unread.
  assert.equal((await post("/_next/static/chunks/a.js")).status, 404);
  assert.equal((await post("/form.txt")).status, 405);
  assert.equal(await (await post("/legacy")).text(), "<p>pages router</p>");
  assert.equal(await (await post("/files/9")).text(), "file route");
  assert.equal((await post("/nothing/here")).status, 404);
  assert.equal(ran, 0);
});

void test("dispatch: a no-JS form over bodySizeLimit is Next's 413 and the action never runs; a route handler's upload is not an action", async () => {
  let ran = 0;
  const t = dispatchTables(() => {
    ran++;
  });
  // Streamed (no Content-Length), as a browser's FormData body can be.
  const streamed = formOf(FIELDS.plain);
  streamed.append("avatar", new File([new Uint8Array(1.5 * 1024 * 1024)], "a.png"));
  const res = await dispatch(formReq(streamed), {}, fakeCtx(), t);
  assert.equal(res.status, 413);
  assert.match(await res.text(), /^Body exceeded 1 MB limit/);
  assert.equal(ran, 0);

  // A declared Content-Length, and a bound-argument form.
  const bound = formOf(FIELDS.bound);
  bound.append("avatar", new File([new Uint8Array(1.5 * 1024 * 1024)], "a.png"));
  const encoded = new Request(ORIGIN, { method: "POST", body: bound });
  const contentType = encoded.headers.get("content-type") ?? "";
  const bytes = await encoded.arrayBuffer();
  const declared = formReq(bytes, { contentType, headers: { "content-length": String(bytes.byteLength) } });
  assert.equal((await dispatch(declared, {}, fakeCtx(), t)).status, 413);
  assert.equal(ran, 0);

  // The configured limit is the one applied.
  const raised = dispatchTables(() => {
    ran++;
  }, { serverActions: { bodySizeLimit: 4 * 1024 * 1024 } });
  const allowed = formOf(FIELDS.plain);
  allowed.append("avatar", new File([new Uint8Array(1.5 * 1024 * 1024)], "a.png"));
  const ok = await dispatch(formReq(allowed), {}, fakeCtx(), raised);
  assert.ok(ok.status < 400, String(ok.status));
  assert.equal(ran, 1);

  // A cross-origin one is refused for its origin first, as in Next.
  const foreign = formOf(FIELDS.plain);
  foreign.append("avatar", new File([new Uint8Array(1.5 * 1024 * 1024)], "a.png"));
  assert.equal((await dispatch(formReq(foreign, { origin: "https://evil.test" }), {}, fakeCtx(), t)).status, 403);

  // A multipart upload with no action field goes to its route, whatever its size.
  const upload = new FormData();
  upload.append("file", new File([new Uint8Array(3 * 1024 * 1024)], "big.bin"));
  const routed = await dispatch(formReq(upload, { path: "/api/upload" }), {}, fakeCtx(), t);
  assert.equal(routed.status, 200);
  assert.match(await routed.text(), /^got \d{7}$/);
});

void test("dispatch: a no-JS form with three $ACTION_REF_ fields or a malformed descriptor is Next's 400, not a page render", async () => {
  let ran = 0;
  const t = dispatchTables(() => {
    ran++;
  });
  const three = formOf(FIELDS.bound);
  for (const n of ["2", "3"]) {
    three.append(`$ACTION_REF_${n}`, "");
    three.append(`$ACTION_${n}:0`, `{"id":"${ID}","bound":null}`);
  }
  const malformed = formOf([["$ACTION_REF_1", ""], ["$ACTION_1:0", `{"bound":null,"id":"${ID}"}`]]);
  for (const fd of [three, malformed]) {
    const res = await dispatch(formReq(fd), {}, fakeCtx(), t);
    assert.equal(res.status, 400);
    assert.equal(res.headers.get("x-nextjs-action-not-found"), "1");
    assert.equal(await res.text(), "Invalid Server Actions request.");
  }
  assert.equal(ran, 0);
});

/**
 * Count calls to FormData.prototype methods while `fn` runs.
 *
 * @param {() => Promise<unknown>} fn
 * @returns {Promise<{ get: number, getAll: number, result: unknown }>}
 */
async function countFormLookups(fn) {
  const get = mock.method(FormData.prototype, "get");
  const getAll = mock.method(FormData.prototype, "getAll");
  try {
    const result = await fn();
    return { get: get.mock.callCount(), getAll: getAll.mock.callCount(), result };
  } finally {
    get.mock.restore();
    getAll.mock.restore();
  }
}

/**
 * A multipart body of `n` `$ACTION_REF_<i>` fields, each with a descriptor.
 *
 * @param {number} n
 */
function manyRefs(n) {
  const fd = new FormData();
  for (let i = 0; i < n; i++) {
    fd.append(`$ACTION_REF_${String(i)}`, "");
    fd.append(`$ACTION_${String(i)}:0`, `{"id":"${ID}","bound":null}`);
  }
  return fd;
}

void test("formActionId makes one pass over the fields: $ACTION_REF_ fields cost no descriptor lookup each (GHSA-m99w shape, pre-CSRF)", async () => {
  // Every multipart POST to any path reaches formActionId unauthenticated.
  // A descriptor lookup (FormData getAll, itself a scan) per $ACTION_REF_
  // field made a 1 MB body of them quadratic: about a second of CPU.
  const many = await countFormLookups(() => formActionId(formReq(manyRefs(2000))));
  assert.ok(many.getAll + many.get <= 1, `lookups: get ${String(many.get)}, getAll ${String(many.getAll)}`);
  assert.equal(many.result, UNNAMED_FORM_ACTION, "a third $ACTION_REF_ names no action");

  // The last action field still names the action, with one lookup.
  const fd = new FormData();
  for (let i = 0; i < 2000; i++) fd.append(`f${String(i)}`, "x");
  for (const [k, v] of FIELDS.bound) fd.append(String(k), String(v));
  const one = await countFormLookups(() => formActionId(formReq(fd)));
  assert.equal(one.result, ID);
  assert.ok(one.getAll + one.get <= 1, `lookups: get ${String(one.get)}, getAll ${String(one.getAll)}`);

  // And the time grows linearly with the body: 4x the fields, well under
  // 6x the time (it was 16x). The best of several runs damps the noise.
  /** @param {number} n */
  const best = async (n) => {
    const encoded = new Request(ORIGIN, { method: "POST", body: manyRefs(n) });
    const contentType = encoded.headers.get("content-type") ?? "";
    const body = await encoded.arrayBuffer();
    let min = Infinity;
    for (let run = 0; run < 5; run++) {
      const r = formReq(body, { contentType });
      const t0 = performance.now();
      await formActionId(r);
      min = Math.min(min, performance.now() - t0);
    }
    return min;
  };
  await best(1000);
  const small = await best(4000);
  const large = await best(16000);
  assert.ok(large < 6 * small + 5, `4000 fields: ${small.toFixed(1)} ms, 16000: ${large.toFixed(1)} ms`);
});

// ── Item 5: serverActions.allowedOrigins and Next's host comparison ─────────

/**
 * @param {Record<string, string | null>} headers  null drops the header
 * @param {string[]} [allowedOrigins]
 */
async function csrfStatus(headers, allowedOrigins) {
  /** @type {Record<string, string>} */
  const h = { "next-action": ID, "content-type": "text/plain" };
  for (const [k, v] of Object.entries(headers)) if (v !== null) h[k] = v;
  const request = new Request("https://app.example.workers.dev/p", { method: "POST", headers: h, body: "[]" });
  const manifest = allowedOrigins ? { serverActions: { allowedOrigins } } : {};
  const res = await handleServerAction(request, {}, fakeCtx(), manifestFor(ID), { [ACTION_MODULE]: () => Promise.resolve(pageWith({ [ID]: () => null })) },
    { manifest }, () => Promise.resolve(null), () => Promise.resolve(null));
  return res.status;
}

void test("allowedOrigins: a proxy origin passes only when configured, with Next's wildcard rules", async () => {
  assert.equal(await csrfStatus({ origin: "https://www.example.com" }), 403);
  assert.equal(await csrfStatus({ origin: "https://www.example.com" }, ["www.example.com"]), 200);
  assert.equal(await csrfStatus({ origin: "https://www.example.com" }, ["*.example.com"]), 200);
  assert.equal(await csrfStatus({ origin: "https://a.b.example.com" }, ["*.example.com"]), 403);
  assert.equal(await csrfStatus({ origin: "https://a.b.example.com" }, ["**.example.com"]), 200);
  assert.equal(await csrfStatus({ origin: "https://evil.com" }, ["*.example.com"]), 403);
});

void test("CSRF: Next compares the origin host with x-forwarded-host, else host; a missing Origin passes as in Next; Origin: null does not", async () => {
  assert.equal(await csrfStatus({ origin: "https://app.example.workers.dev" }), 200);
  assert.equal(await csrfStatus({ origin: "https://www.example.com", "x-forwarded-host": "www.example.com, proxy.internal" }), 200);
  assert.equal(await csrfStatus({ origin: "http://app.example.workers.dev" }), 200, "Next compares hosts, not schemes");
  assert.equal(await csrfStatus({ origin: null }), 200);
  assert.equal(await csrfStatus({ origin: "null" }), 403);
  assert.equal(await csrfStatus({ origin: "not a url" }), 403);
});

void test("isCsrfOriginAllowed matches Next's csrf-protection.js", () => {
  /** @type {[string, string[], boolean][]} */
  const cases = [
    ["www.example.com", ["www.example.com"], true],
    ["WWW.Example.com", ["www.example.COM"], true],
    ["a.example.com", ["*.example.com"], true],
    ["example.com", ["*.example.com"], false],
    ["a.b.example.com", ["*.example.com"], false],
    ["a.b.example.com", ["**.example.com"], true],
    ["example.com", ["*"], false],
    ["example.com", ["**"], false],
    ["a.example.com", ["a..com"], false],
    ["a.example.com", ["", "**.x.com"], false],
    ["a.example.com", [], false],
  ];
  for (const [origin, allowed, want] of cases) {
    assert.equal(isCsrfOriginAllowed(origin, allowed), want, `${origin} vs ${JSON.stringify(allowed)}`);
  }
});

// ── Item 6: SERVER_ACTION_ARGS_LIMIT ────────────────────────────────────────

void test("an argument list over Next's SERVER_ACTION_ARGS_LIMIT (1000) is refused before the action runs", async () => {
  assert.equal(SERVER_ACTION_ARGS_LIMIT, 1000);
  for (const [count, want] of [[1000, 200], [1001, 500], [200_000, 500]]) {
    let ran = 0;
    const mod = pageWith({
      [ID]: () => {
        ran++;
        return null;
      },
    });
    const request = new Request(ORIGIN + "/", {
      method: "POST",
      headers: { "next-action": ID, origin: ORIGIN, "content-type": "text/plain" },
      body: "[" + Array(count).fill("0").join(",") + "]",
    });
    const res = await handleServerAction(request, {}, fakeCtx(), manifestFor(ID), { [ACTION_MODULE]: () => Promise.resolve(mod) }, { manifest: {} },
      () => Promise.resolve(null), () => Promise.resolve(null));
    assert.equal(res.status, want, String(count));
    assert.equal(ran, want === 200 ? 1 : 0, String(count));
  }
});

// ── Edges ───────────────────────────────────────────────────────────────────

void test("actionBodyLimit: only a positive byte count counts; the ceiling caps it", () => {
  for (const bodySizeLimit of [undefined, 0, -1, Number.NaN, Infinity, "5mb"]) {
    assert.equal(actionBodyLimit(/** @type {never} */ ({ serverActions: { bodySizeLimit } })), DEFAULT_BODY_SIZE_LIMIT, String(bodySizeLimit));
  }
  assert.equal(actionBodyLimit(null), DEFAULT_BODY_SIZE_LIMIT);
  assert.equal(actionBodyLimit({}), DEFAULT_BODY_SIZE_LIMIT);
  assert.equal(actionBodyLimit({ serverActions: { bodySizeLimit: 2048.7 } }), 2048);
  assert.equal(actionBodyLimit({ serverActions: { bodySizeLimit: 1e15 } }), MAX_ACTION_BODY_CEILING);
});

void test("BodyTooLargeError carries Next's message, the limit written as bytes.format writes it", () => {
  /** @type {[number, string][]} */
  const cases = [[DEFAULT_BODY_SIZE_LIMIT, "1 MB"], [500, "500 B"], [1536, "1.5 KB"], [2 * 1024 ** 3, "2 GB"]];
  for (const [limit, text] of cases) {
    const err = new BodyTooLargeError(limit + 1, limit);
    assert.equal(err.status, 413);
    assert.ok(err.message.startsWith(`Body exceeded ${text} limit`), err.message);
    assert.match(err.message, /next-config-js\/serverActions#bodysizelimit/);
  }
  assert.match(new BodyTooLargeError(5).message, /^Body exceeded 1 MB limit/);
});

void test("formDecoderOf: a server build with decodeAction and decodeFormState, else null", async () => {
  assert.equal(formDecoderOf(null), null);
  assert.equal(formDecoderOf({ decodeAction: () => null }), null);
  /** @type {unknown[][]} */
  const seen = [];
  const decoder = formDecoderOf({
    decodeAction: (/** @type {unknown[]} */ ...a) => seen.push(["action", ...a]),
    decodeFormState: (/** @type {unknown[]} */ ...a) => seen.push(["state", ...a]),
  });
  assert.ok(decoder);
  const fd = new FormData();
  await decoder.decodeAction(fd, { m: 1 });
  await decoder.decodeFormState("r", fd, { m: 1 });
  assert.deepEqual(seen, [["action", fd, { m: 1 }], ["state", "r", fd, { m: 1 }]]);
});

void test("no-JS form: malformed $ACTION_REF_ descriptors name no action (formActionId UNNAMED_FORM_ACTION, handleFormAction 400, as Next)", async () => {
  const { tables } = renderingTables();
  const loaders = { [ACTION_MODULE]: () => Promise.resolve(pageWith({ [ID]: () => null })) };
  /** @type {[string, string[][]][]} */
  const forms = [
    ["no descriptor", [["$ACTION_REF_1", ""]]],
    ["two descriptors", [["$ACTION_REF_1", ""], ["$ACTION_1:0", `{"id":"${ID}","bound":null}`], ["$ACTION_1:0", `{"id":"${ID}","bound":null}`]]],
    ["not an id descriptor", [["$ACTION_REF_1", ""], ["$ACTION_1:0", `{"bound":null,"id":"${ID}"}`]]],
    ["unterminated id", [["$ACTION_REF_1", ""], ["$ACTION_1:0", `{"id":"${ID}`]]],
    ["no action field", [["title", "x"]]],
  ];
  for (const [name, fields] of forms) {
    assert.equal(await formActionId(formReq(formOf(fields))), name === "no action field" ? null : UNNAMED_FORM_ACTION, name);
    const res = await handleFormAction(formReq(formOf(fields)), {}, fakeCtx(), manifestFor(ID), loaders, ID, /** @type {never} */ (tables), loadReactFormDecoder);
    assert.equal(res.status, 400, name);
  }
  const fileDescriptor = new FormData();
  fileDescriptor.append("$ACTION_REF_1", "");
  fileDescriptor.append("$ACTION_1:0", new Blob([`{"id":"${ID}"}`]), "d.json");
  assert.equal(await formActionId(formReq(fileDescriptor)), UNNAMED_FORM_ACTION, "a file is not a descriptor");
  const res = await handleFormAction(formReq(formOf(FIELDS.plain)), {}, fakeCtx(), null, loaders, ID, /** @type {never} */ (tables), loadReactFormDecoder);
  assert.equal(res.status, 400, "no action manifest: no action id is known");
});

void test("no-JS form: CSRF is checked before the body is read; a known id whose module is missing is refused", async () => {
  // An oversized body from a foreign origin is refused for its origin (403),
  // not its size (413): the body is never read.
  const big = formOf(FIELDS.plain);
  big.append("blob", "y".repeat(2 * 1024 * 1024));
  const refused = await handleFormAction(formReq(big, { origin: "https://evil.test" }), {}, fakeCtx(), manifestFor(ID), {}, ID);
  assert.equal(refused.status, 403);
  const allowed = formReq(formOf(FIELDS.plain), { origin: "https://shop.example.net" });
  const viaConfig = await handleFormAction(allowed, {}, fakeCtx(), manifestFor(ID), { [ACTION_MODULE]: () => Promise.resolve(pageWith({ [ID]: () => null })) }, ID,
    /** @type {never} */ ({ ...renderingTables().tables, manifest: { serverActions: { allowedOrigins: ["*.example.net"] } } }), loadReactFormDecoder);
  assert.equal(viaConfig.status, 200);

  const missingModule = await handleFormAction(formReq(formOf(FIELDS.plain)), {}, fakeCtx(), manifestFor(ID), {}, ID, /** @type {never} */ (renderingTables().tables), loadReactFormDecoder);
  assert.ok(missingModule.status >= 400, String(missingModule.status));
});

void test("no-JS form without React's decoder: a bound-args field that is a file or not JSON-array is not applied", async () => {
  /** @type {unknown[][]} */
  const calls = [];
  const loaders = { [ACTION_MODULE]: () => Promise.resolve(pageWith({ [ID]: (...args) => calls.push(args) })) };
  const { tables } = renderingTables();
  const noDecoder = () => Promise.resolve(null);
  const asFile = new FormData();
  asFile.append("$ACTION_REF_1", "");
  asFile.append("$ACTION_1:0", `{"id":"${ID}","bound":"$@1"}`);
  asFile.append("$ACTION_1:1", new Blob(["[1]"]), "b.json");
  const notArray = formOf([["$ACTION_REF_1", ""], ["$ACTION_1:0", `{"id":"${ID}","bound":"$@1"}`], ["$ACTION_1:1", '{"a":1}']]);
  const noBound = formOf([["$ACTION_REF_1", ""], ["$ACTION_1:0", `{"id":"${ID}","bound":null}`]]);
  for (const fd of [asFile, notArray, noBound]) {
    const res = await handleFormAction(formReq(fd), {}, fakeCtx(), manifestFor(ID), loaders, ID, /** @type {never} */ (tables), noDecoder);
    assert.equal(res.status, 200);
    assert.equal(calls.at(-1)?.length, 1, "only the form's own FormData");
  }
  const tooMany = formOf([["$ACTION_REF_1", ""], ["$ACTION_1:0", `{"id":"${ID}","bound":"$@1"}`], ["$ACTION_1:1", JSON.stringify(Array(1000).fill(0))]]);
  const res = await handleFormAction(formReq(tooMany), {}, fakeCtx(), manifestFor(ID), loaders, ID, /** @type {never} */ (tables), noDecoder);
  assert.equal(res.status, 500, "1000 bound args plus the form is over SERVER_ACTION_ARGS_LIMIT");
});

void test("CSRF: without x-forwarded-host or Host, the request URL's host is compared", async () => {
  assert.equal(await csrfStatus({ origin: "https://app.example.workers.dev" }), 200);
  /** @type {Record<string, string>} */
  const h = { "next-action": ID, "content-type": "text/plain", origin: "https://app.example.workers.dev", host: "other.test" };
  const request = new Request("https://app.example.workers.dev/p", { method: "POST", headers: h, body: "[]" });
  const res = await handleServerAction(request, {}, fakeCtx(), manifestFor(ID), { [ACTION_MODULE]: () => Promise.resolve(pageWith({ [ID]: () => null })) }, { manifest: {} },
    () => Promise.resolve(null), () => Promise.resolve(null));
  assert.equal(res.status, 403, "an explicit Host header is what Next compares");
});
