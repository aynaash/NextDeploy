// @ts-check
// Server Actions POST dispatcher.
//
// Next's client posts to the action's originating page URL with:
//   - Header:  Next-Action: <actionId>
//   - Body:    FormData | application/x-www-form-urlencoded | application/json
//   - Origin:  same-origin (Next's CSRF model — no token, just origin match)
//
// This module:
//   1. Verifies Origin == Host (Next's CSRF protection)
//   2. Looks up the action by ID in action_manifest.json (generated Go-side)
//   3. Dynamic-imports the compiled module containing the action's export
//   4. Parses the body into the arguments array the action expects
//   5. Invokes the export inside the ALS request context
//   6. Returns the action result, preferring Response passthrough
//
// Action results are returned as Flight when the compiled module or vendored
// react-server-dom-webpack encoder is available; otherwise plain data falls
// back to JSON. Flight action replies do not yet guarantee a page re-render.
//
// Everything about the request is untrusted: the Next-Action header, the
// Content-Type, the body size and the form field names. Each is validated
// here, at the layer that acts on it.

import { runWithContext, createRequestContext } from "./context.mjs";
import { serverError } from "./errors.mjs";

/**
 * @typedef {Record<string, unknown>} Env  Worker env bindings (opaque here).
 * @typedef {{ waitUntil(promise: Promise<unknown>): void }} WaitUntilCtx
 *   The part of the Worker's ExecutionContext used here.
 * @typedef {{ module: string, export: string, runtime?: string }} ActionEntry
 *   One action_manifest.json entry: the compiled page module that can load the
 *   action, and the webpack moduleId of the action worker module.
 * @typedef {{ actions?: Record<string, ActionEntry> }} ActionManifest
 * @typedef {Record<string, () => Promise<unknown>>} ModuleLoaders
 *   Compiled module path → lazy loader, emitted Go-side (dispatch.go).
 * @typedef {import("./vendor/react-server-dom-webpack/server.edge.mjs").ClientManifest} ClientManifest
 * @typedef {(model: unknown, webpackMap: ClientManifest) => unknown} FlightEncoder
 *   renderToReadableStream from react-server-dom-webpack. Typed loosely on
 *   the return side because it comes from a compiled module we can't vouch
 *   for; encodeFlightReply checks the result is a stream.
 * @typedef {{
 *   loadClientManifest?: (() => Promise<unknown>) | null,
 * }} StaticRouteEntry
 * @typedef {{
 *   staticTable?: Record<string, StaticRouteEntry>,
 *   manifest?: { routes?: { isr?: Record<string, unknown> } },
 *   warmISRPath?: (path: string, origin: string, env: Env, ctx: WaitUntilCtx, tables: ActionTables) => Promise<unknown>,
 * }} ActionTables
 * @typedef {{
 *   responseHeaders: Headers,
 *   setCookies: string[],
 *   revalidatedPaths?: string[],
 *   revalidatedTags?: string[],
 * }} ActionRequestContext  The parts of context.mjs's RequestContext used here.
 * @typedef {(...args: unknown[]) => unknown} ActionFn
 * @typedef {string | File} FormValue  One FormData entry value.
 */

// Maximum request body size for action POSTs (2 MB). Large-body actions
// are rare and exist mostly for file uploads, which should be routed
// through a dedicated API route instead. This cap prevents malicious
// clients from exhausting the Worker's memory budget with a huge form.
const MAX_BODY_BYTES = 2 * 1024 * 1024;

// BodyTooLargeError signals an action body over MAX_BODY_BYTES, either by its
// declared Content-Length or by the bytes actually streamed, so the caller can
// map it to HTTP 413 instead of a generic 400. A missing Content-Length is not
// an error: the streaming cap in readBoundedBody still bounds the read.
export class BodyTooLargeError extends Error {
  /** @param {number} len bytes declared or read so far */
  constructor(len) {
    super(`action body ${String(len)} bytes exceeds ${String(MAX_BODY_BYTES)}`);
    this.name = "BodyTooLargeError";
    /** @type {413} */
    this.status = 413;
  }
}

/**
 * Returns true when this request looks like a Server Action invocation.
 * Cheap — just a header + method check.
 *
 * @param {Request} request
 * @returns {boolean}
 */
export function isServerAction(request) {
  if (request.method !== "POST") return false;
  return Boolean(request.headers.get("next-action"));
}

/**
 * Handle a Server Action POST. Called by the dispatcher when isServerAction
 * returns true. Returns a Response.
 *
 * @param {Request} request
 * @param {Env} env
 * @param {WaitUntilCtx | null | undefined} ctx  the Worker's ExecutionContext
 * @param {ActionManifest | null | undefined} actionManifest
 * @param {ModuleLoaders | null | undefined} moduleLoaders
 *   Map of compiled module path → lazy loader. Built Go-side and passed
 *   alongside the manifest; lets us dynamic-import by the exact module ID
 *   that server-reference-manifest recorded.
 * @param {ActionTables} [tables]
 * @param {() => Promise<FlightEncoder | null>} [loadFallbackEncoder]
 *   Where to find a Flight encoder when the page module has none. Defaults to
 *   the vendored react-server-dom-webpack build; tests inject a fake.
 * @returns {Promise<Response>}
 */
export async function handleServerAction(
  request,
  env,
  ctx,
  actionManifest,
  moduleLoaders,
  tables,
  loadFallbackEncoder = loadVendoredFlightEncoder,
) {
  const actionId = request.headers.get("next-action");
  if (!actionId) {
    return plainError(400, "Missing Next-Action header");
  }

  // CSRF check — match Next's model.
  if (!originMatchesHost(request)) {
    return plainError(403, "Origin does not match Host; Server Actions only accept same-origin POSTs");
  }

  // Own properties only: the manifest is a plain JSON object, so an id like
  // "constructor" or "__proto__" would otherwise resolve to Object.prototype
  // members and turn a 404 into a confusing 500.
  const actions = actionManifest?.actions;
  const entry = actions && Object.hasOwn(actions, actionId) ? actions[actionId] : undefined;
  if (!entry) {
    return plainError(404, `action ${actionId} not found in action_manifest`);
  }

  const loader = moduleLoaders && Object.hasOwn(moduleLoaders, entry.module) ? moduleLoaders[entry.module] : undefined;
  if (typeof loader !== "function") {
    return plainError(500,
      `action ${actionId} references module ${entry.module} but no loader is wired.\n` +
      "This usually means the build skipped compiling the module — verify the Next build output.");
  }

  const mod = await loader();
  // Resolve the action function the way Next itself does. Server actions are
  // NOT named exports of the page module — the page module exposes
  // `__next_app__.require` (the webpack require), and the compiled action worker
  // module (keyed by its webpack moduleId, carried in entry.export) exports the
  // actions keyed by their actionId. So: require(moduleId)[actionId]. Verified
  // against real Next 14.2 + 15.1 builds.
  const fn = resolveActionFn(mod, entry.export, actionId);
  if (!fn) {
    return plainError(500,
      `action ${actionId}: could not resolve from module ${entry.module} (moduleId ${entry.export}).\n` +
      "The compiled build may not expose __next_app__.require, or the action worker changed shape — verify the Next build output.");
  }

  /** @type {unknown[]} */
  let args;
  try {
    args = await parseArgs(request);
  } catch (err) {
    if (err instanceof BodyTooLargeError) {
      return plainError(413, err.message);
    }
    return plainError(400, "Failed to parse action body: " + errorMessage(err));
  }

  const url = new URL(request.url);
  /** @type {ActionRequestContext} */
  const reqCtx = createRequestContext(request, env, url, {}, ctx);
  const fallbackEncoder = await loadFallbackEncoder();

  return runWithContext(reqCtx, async () => {
    /** @type {unknown} */
    let result;
    try {
      result = await fn(...args);
    } catch (err) {
      return serverError(err, "nextcompile server action");
    }

    // Response passthrough — handlers may return redirect()/NextResponse
    // which already serialize correctly.
    if (result instanceof Response) {
      queueISRWarmups(reqCtx, request, env, ctx, tables);
      return mergeContextHeaders(result, reqCtx);
    }

    /** @type {ClientManifest} */
    let clientModules = {};
    const staticTable = tables?.staticTable;
    const routeEntry = staticTable && Object.hasOwn(staticTable, url.pathname) ? staticTable[url.pathname] : undefined;
    const loadClientManifest = routeEntry?.loadClientManifest;
    if (typeof loadClientManifest === "function") {
      try {
        clientModules = clientModulesOf(await loadClientManifest());
      } catch {
        // Fall back to empty clientModules
      }
    }

    queueISRWarmups(reqCtx, request, env, ctx, tables);

    // Encode the return value as a Flight (RSC) reply the Next client decodes
    // as the action result — the module's own react-server-dom-webpack
    // renderToReadableStream produces the `text/x-component` stream Next
    // expects. Falls back to JSON if the module doesn't expose the encoder or
    // the result shape can't be encoded.
    const flight = encodeFlightReply(mod, result, clientModules, fallbackEncoder);
    if (flight) {
      const headers = new Headers({ "content-type": "text/x-component" });
      applyRevalidationHeaders(headers, reqCtx);
      return new Response(flight, { status: 200, headers });
    }

    const body = result === undefined || result === null ? null : JSON.stringify(result);
    const headers = new Headers({
      "content-type": "application/json",
      "x-nextcompile-action-response": "json",
    });
    applyRevalidationHeaders(headers, reqCtx);
    return new Response(body, { status: 200, headers });
  });
}

/**
 * Re-render ISR pages the action revalidated, after the response is sent.
 *
 * @param {ActionRequestContext} reqCtx
 * @param {Request} request
 * @param {Env} env
 * @param {WaitUntilCtx | null | undefined} ctx
 * @param {ActionTables | undefined} tables
 */
function queueISRWarmups(reqCtx, request, env, ctx, tables) {
  const paths = reqCtx.revalidatedPaths ?? [];
  const warm = tables?.warmISRPath;
  if (paths.length === 0 || !tables || typeof warm !== "function") return;
  if (!ctx || typeof ctx.waitUntil !== "function") return;
  const isr = tables.manifest?.routes?.isr ?? {};
  const origin = new URL(request.url).origin;
  for (const path of new Set(paths)) {
    if (Object.hasOwn(isr, path) && isr[path]) {
      ctx.waitUntil(warm(path, origin, env, ctx, tables).catch(() => undefined));
    }
  }
}

// ── Action resolution + response encoding ────────────────────────────────────

/**
 * @param {unknown} v
 * @returns {v is Record<string, unknown>}
 */
function isRecord(v) {
  return (typeof v === "object" || typeof v === "function") && v !== null;
}

/**
 * @param {unknown} v
 * @returns {v is (...args: unknown[]) => unknown}
 */
function isCallable(v) {
  return typeof v === "function";
}

/**
 * pageExports unwraps CJS/ESM interop: the compiled page module is CommonJS, so
 * a dynamic import() lands its real exports under `.default`, while a require()
 * returns them directly. Return whichever object actually carries the Next
 * runtime surface (__next_app__ / renderToReadableStream).
 *
 * @param {unknown} mod
 * @returns {Record<string, unknown> | undefined}
 */
function pageExports(mod) {
  if (!isRecord(mod)) return undefined;
  if (mod["__next_app__"] || mod["renderToReadableStream"]) return mod;
  const d = mod["default"];
  if (isRecord(d) && (d["__next_app__"] || d["renderToReadableStream"])) return d;
  return mod;
}

/**
 * resolveActionFn resolves a server action function from the loaded page module.
 * Next registers actions in a webpack worker module (keyed by its numeric
 * moduleId) that exports them keyed by actionId; the page module exposes the
 * webpack require as `__next_app__.require`. So: require(moduleId)[actionId].
 * Returns undefined when the shape isn't what we expect (caller 500s clearly).
 *
 * @param {unknown} mod the loaded page module
 * @param {string} moduleId webpack moduleId of the action worker module
 * @param {string} actionId
 * @returns {ActionFn | undefined}
 */
export function resolveActionFn(mod, moduleId, actionId) {
  const nextApp = pageExports(mod)?.["__next_app__"];
  const req = isRecord(nextApp) ? nextApp["require"] : undefined;
  if (!isCallable(req)) return undefined;
  /** @type {unknown} */
  let actionModule;
  try {
    actionModule = req(moduleId);
  } catch {
    return undefined;
  }
  const fn = isRecord(actionModule) ? actionModule[actionId] : undefined;
  return isCallable(fn) ? fn : undefined;
}

/** @type {Promise<FlightEncoder | null> | null} */
let vendoredFlightEncoder = null;

/**
 * Load the vendored Flight encoder on first use and cache the outcome (a
 * missing or broken vendor build caches as null). Loaded at request time, not
 * at module scope: the first action request used to race a module-scope
 * import() and could fall back to JSON before it settled.
 *
 * @returns {Promise<FlightEncoder | null>}
 */
function loadVendoredFlightEncoder() {
  vendoredFlightEncoder ??= import("./vendor/react-server-dom-webpack/server.edge.mjs").then(
    (/** @type {unknown} */ v) => {
      const render = isRecord(v) ? v["renderToReadableStream"] : undefined;
      return isCallable(render) ? render : null;
    },
    () => null,
  );
  return vendoredFlightEncoder;
}

/**
 * encodeFlightReply encodes an action's return value as a Flight (RSC) stream
 * via the module's react-server-dom-webpack renderToReadableStream — the
 * `text/x-component` format Next's client decodes. Returns the stream, or null
 * when no encoder is available, it throws, or it returns something that is not
 * a stream (caller falls back to JSON). An empty client manifest is sufficient
 * for plain-data results (the common case).
 *
 * @param {unknown} mod the loaded page module
 * @param {unknown} result the action's return value
 * @param {ClientManifest} [clientModules]
 * @param {FlightEncoder | null} [fallbackEncoder] used when the module has none
 * @returns {ReadableStream | null}
 */
export function encodeFlightReply(mod, result, clientModules = {}, fallbackEncoder = null) {
  const own = pageExports(mod)?.["renderToReadableStream"];
  const render = isCallable(own) ? own : fallbackEncoder;
  if (!render) return null;
  try {
    const stream = render(result === undefined ? null : result, clientModules);
    return stream instanceof ReadableStream ? stream : null;
  } catch {
    return null;
  }
}

/**
 * Pull the `clientModules` bundler config out of an imported client manifest
 * JSON module (Next nests it under `.default` for import(), top level for
 * require()). Anything else yields {}.
 *
 * @param {unknown} cm
 * @returns {ClientManifest}
 */
function clientModulesOf(cm) {
  if (!isRecord(cm)) return {};
  const d = cm["default"];
  const fromDefault = isRecord(d) ? d["clientModules"] : undefined;
  const found = isRecord(fromDefault) ? fromDefault : cm["clientModules"];
  // The JSON comes from Next's own build output; React reads it per client
  // reference. Only the container shape is checked here.
  return isRecord(found) ? /** @type {ClientManifest} */ (found) : {};
}

// ── Body parsing ─────────────────────────────────────────────────────────────

/**
 * The lower-cased MIME essence of a Content-Type ("type/subtype", no params).
 *
 * @param {string | null} contentType
 * @returns {string}
 */
function mimeEssence(contentType) {
  return (contentType ?? "").split(";", 1)[0]?.trim().toLowerCase() ?? "";
}

/**
 * Parse an action POST body into the argument list for the action.
 *
 * Exported so the body-size cap can be tested directly — it is the DoS guard
 * on the action path, and exercising it through handleServerAction would mean
 * standing up a whole manifest + module loader.
 *
 * @param {Request} request
 * @returns {Promise<unknown[]>}
 * @throws {BodyTooLargeError} body over MAX_BODY_BYTES
 * @throws {TypeError} unsupported Content-Type, or a body the form parser rejects
 * @throws {SyntaxError} malformed JSON body
 * @throws {RangeError} out-of-range $ACTION_ARG_ index
 */
export async function parseArgs(request) {
  const rawContentType = request.headers.get("content-type");
  const contentType = mimeEssence(rawContentType);

  if (contentType === "multipart/form-data" || contentType === "application/x-www-form-urlencoded") {
    // request.formData() buffers the WHOLE body with no cap — a large upload
    // would exhaust the isolate, the exact DoS MAX_BODY_BYTES exists to stop.
    // So read the body ourselves through the bounded reader first, then hand
    // the already-capped bytes to the form parser.
    const bytes = await readBoundedBody(request);
    const form = await new Response(bytes, {
      headers: { "content-type": rawContentType ?? contentType },
    }).formData();
    return formDataToArgs(form);
  }

  if (contentType === "application/json") {
    const text = await readBoundedText(request);
    /** @type {unknown} */
    const parsed = JSON.parse(text);
    // Next encodes JSON-action bodies as an array of args.
    return asArgs(parsed);
  }

  if (contentType === "text/plain" || contentType === "") {
    const text = await readBoundedText(request);
    if (!text) return [];
    try {
      /** @type {unknown} */
      const parsed = JSON.parse(text);
      return asArgs(parsed);
    } catch {
      // Decode Flight-encoded stream arguments if present (e.g. 0:[arg1, arg2])
      const flightRow = /^0:(.*)$/m.exec(text)?.[1];
      if (flightRow !== undefined) {
        try {
          /** @type {unknown} */
          const parsed = JSON.parse(flightRow);
          return asArgs(parsed);
        } catch {
          // Not JSON either: pass the raw text through below.
        }
      }
      return [text];
    }
  }

  throw new TypeError(`unsupported content-type for Server Action: ${contentType}`);
}

/**
 * A JSON-decoded body as an argument list: arrays are the args, anything else
 * is the single arg.
 *
 * @param {unknown} parsed
 * @returns {unknown[]}
 */
function asArgs(parsed) {
  if (!Array.isArray(parsed)) return [parsed];
  /** @type {unknown[]} */
  const args = parsed;
  return args;
}

/**
 * readBoundedBody streams the request body and aborts as soon as it exceeds
 * MAX_BODY_BYTES.
 *
 * The cap has to be enforced DURING the read, not after. Awaiting
 * request.arrayBuffer() and then checking .byteLength has already allocated
 * whatever the client sent — the isolate is out of memory before the check
 * runs, which is precisely the DoS the cap exists to prevent.
 *
 * Content-Length, when present, is a free fast-path rejection: refuse an
 * oversized upload before reading a single byte. When it is absent (a chunked
 * upload, or a FormData body the runtime chose to stream) we do NOT reject —
 * that would break legitimate traffic — we just rely on the streaming cap.
 *
 * @param {Request} request
 * @returns {Promise<Uint8Array>}
 */
async function readBoundedBody(request) {
  const declared = request.headers.get("content-length");
  if (declared !== null && declared !== "") {
    const len = Number(declared);
    if (Number.isFinite(len) && len > MAX_BODY_BYTES) {
      throw new BodyTooLargeError(len);
    }
  }

  if (!request.body) return new Uint8Array(0);

  const reader = request.body.getReader();
  /** @type {Uint8Array[]} */
  const chunks = [];
  let total = 0;
  try {
    for (;;) {
      const step = await reader.read();
      if (step.done) break;
      const value = /** @type {unknown} */ (step.value);
      if (!(value instanceof Uint8Array)) {
        throw new TypeError("request body yielded a non-byte chunk");
      }
      total += value.byteLength;
      if (total > MAX_BODY_BYTES) {
        await reader.cancel().catch(() => undefined);
        throw new BodyTooLargeError(total);
      }
      chunks.push(value);
    }
  } finally {
    reader.releaseLock();
  }

  const out = new Uint8Array(total);
  let offset = 0;
  for (const chunk of chunks) {
    out.set(chunk, offset);
    offset += chunk.byteLength;
  }
  return out;
}

/**
 * @param {Request} request
 * @returns {Promise<string>}
 */
async function readBoundedText(request) {
  return new TextDecoder().decode(await readBoundedBody(request));
}

/**
 * Turn a parsed action form into the action's argument list.
 *
 * `$ACTION_ARG_<n>` fields carry bound arguments (JSON when it parses, the raw
 * value otherwise) and come first, in index order. Every other field, minus
 * Next's `$ACTION_` / `1_$ACTION_` markers, is collapsed into one plain object
 * that is passed last. Repeated keys become arrays (URLSearchParams semantics).
 *
 * Field names are attacker-chosen, so:
 *   - the object is built from own properties only: a field called
 *     "constructor" or "toString" used to merge with the inherited
 *     Object.prototype member, and "__proto__" could swap the object's
 *     prototype;
 *   - a bound-argument index must be below the number of `$ACTION_ARG_`
 *     fields: "$ACTION_ARG_4294967294" used to make a sparse array whose
 *     spread allocated billions of slots and killed the isolate.
 *
 * @param {FormData} form
 * @returns {unknown[]}
 * @throws {RangeError} a bound-argument index out of range
 */
function formDataToArgs(form) {
  /** @type {[number, FormValue][]} */
  const bound = [];
  /** @type {Map<string, FormValue | FormValue[]>} */
  const fields = new Map();

  for (const [k, v] of form.entries()) {
    const m = /^\$ACTION_ARG_(\d+)$/.exec(k);
    if (m) {
      bound.push([Number(m[1]), v]);
      continue;
    }
    // Strip Next's action markers and surface only user fields.
    if (k.startsWith("$ACTION_") || k.startsWith("1_$ACTION_")) continue;
    const prev = fields.get(k);
    if (prev === undefined) {
      fields.set(k, v);
    } else if (Array.isArray(prev)) {
      prev.push(v);
    } else {
      fields.set(k, [prev, v]);
    }
  }

  // Object.fromEntries defines own data properties, so no key can reach the
  // prototype chain.
  /** @type {Record<string, FormValue | FormValue[]>} */
  const out = Object.fromEntries(fields);
  if (bound.length === 0) return [out];

  /** @type {unknown[]} */
  const args = [];
  for (const [index, v] of bound) {
    if (index >= bound.length) {
      throw new RangeError(`$ACTION_ARG_ index ${String(index)} is out of range for ${String(bound.length)} bound arguments`);
    }
    args[index] = parseBoundArg(v);
  }
  args.length = bound.length;
  return [...args, out];
}

/**
 * @param {FormValue} v
 * @returns {unknown}
 */
function parseBoundArg(v) {
  if (typeof v !== "string") return v;
  try {
    return /** @type {unknown} */ (JSON.parse(v));
  } catch {
    return v;
  }
}

// ── CSRF ────────────────────────────────────────────────────────────────────

/**
 * @param {Request} request
 * @returns {boolean}
 */
function originMatchesHost(request) {
  const origin = request.headers.get("origin");
  if (!origin) {
    // Next's client always sends Origin on action POSTs. No origin usually
    // means server-to-server traffic, which is an attack vector for actions.
    return false;
  }
  try {
    const originURL = new URL(origin);
    const requestURL = new URL(request.url);
    if (originURL.host !== requestURL.host) return false;
    if (originURL.protocol !== requestURL.protocol) return false;
    return true;
  } catch {
    return false;
  }
}

// ── Helpers ─────────────────────────────────────────────────────────────────

/**
 * @param {unknown} err
 * @returns {string}
 */
function errorMessage(err) {
  return err instanceof Error ? err.message : String(err);
}

/**
 * Percent-encode every byte of `s` outside printable ASCII so it is always a
 * legal header value. revalidatePath() takes app-supplied paths, which can
 * carry request data (`/posts/${slug}`). A CR, LF or NUL in one made
 * Headers.set throw a TypeError in workerd after the action had already run,
 * turning a completed mutation into a 500. (Non-ASCII was accepted raw by
 * workerd and threw in Node; it is now percent-encoded too, so the header is
 * plain ASCII everywhere.) Printable-ASCII paths pass through unchanged.
 *
 * @param {string} s
 * @returns {string}
 */
function headerSafe(s) {
  if (/^[\x20-\x7e]*$/.test(s)) return s;
  let out = "";
  for (const b of new TextEncoder().encode(s)) {
    out += b >= 0x20 && b <= 0x7e && b !== 0x25 ? String.fromCharCode(b) : `%${b.toString(16).toUpperCase().padStart(2, "0")}`;
  }
  return out;
}

/**
 * @param {number} status
 * @param {string} message
 * @returns {Response}
 */
function plainError(status, message) {
  return new Response(message, {
    status,
    headers: { "content-type": "text/plain; charset=utf-8", "cache-control": "no-store" },
  });
}

/**
 * @param {Response} response
 * @param {ActionRequestContext} reqCtx
 * @returns {Response}
 */
function mergeContextHeaders(response, reqCtx) {
  if (reqCtx.setCookies.length === 0 && [...reqCtx.responseHeaders.keys()].length === 0) {
    return response;
  }
  const merged = new Headers(response.headers);
  applyContextHeaders(merged, reqCtx);
  return new Response(response.body, {
    status: response.status,
    statusText: response.statusText,
    headers: merged,
  });
}

/**
 * @param {Headers} headers
 * @param {ActionRequestContext} reqCtx
 */
function applyContextHeaders(headers, reqCtx) {
  for (const [k, v] of reqCtx.responseHeaders) headers.set(k, v);
  for (const cookie of reqCtx.setCookies) headers.append("set-cookie", cookie);
}

/**
 * @param {Headers} headers
 * @param {ActionRequestContext} reqCtx
 */
function applyRevalidationHeaders(headers, reqCtx) {
  applyContextHeaders(headers, reqCtx);
  const paths = reqCtx.revalidatedPaths ?? [];
  const tags = reqCtx.revalidatedTags ?? [];
  if (paths.length > 0 || tags.length > 0) {
    headers.set("x-nextjs-revalidate", "1");
    if (paths.length > 0) {
      headers.set("x-nextcompile-revalidated-paths", paths.map(headerSafe).join(","));
    }
    if (!headers.has("cache-control")) {
      headers.set("cache-control", "no-store, must-revalidate");
    }
  }
}
