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

import { runWithContext, createRequestContext } from "./context.mjs";
import { serverError } from "./errors.mjs";

// Maximum request body size for action POSTs (2 MB). Large-body actions
// are rare and exist mostly for file uploads, which should be routed
// through a dedicated API route instead. This cap prevents malicious
// clients from exhausting the Worker's memory budget with a huge form.
const MAX_BODY_BYTES = 2 * 1024 * 1024;
// BodyTooLargeError signals an oversized — or unbounded — action body so the
// caller can map it to HTTP 413 instead of a generic 400. A missing
// Content-Length is treated the same as "too large": multipart bodies are
// buffered whole, so an unknown length can't be admitted safely.
export class BodyTooLargeError extends Error {
  constructor(len) {
    super(
      Number.isFinite(len)
        ? `action body ${len} bytes exceeds ${MAX_BODY_BYTES}`
        : `action body has no Content-Length (required for multipart, cap ${MAX_BODY_BYTES})`,
    );
    this.name = "BodyTooLargeError";
    this.status = 413;
  }
}
/**
 * Returns true when this request looks like a Server Action invocation.
 * Cheap — just a header + method check.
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
 * @param {Record<string,any>} env
 * @param {{ waitUntil: (p: Promise<any>) => void }} ctx
 * @param {{ actions: Record<string, { module, export, runtime }> }} actionManifest
 * @param {Record<string, () => Promise<any>>} moduleLoaders
 *   Map of compiled module path → lazy loader. Built Go-side and passed
 *   alongside the manifest; lets us dynamic-import by the exact module ID
 *   that server-reference-manifest recorded.
 */
export async function handleServerAction(request, env, ctx, actionManifest, moduleLoaders, tables = undefined) {
  const actionId = request.headers.get("next-action");
  if (!actionId) {
    return plainError(400, "Missing Next-Action header");
  }

  // CSRF check — match Next's model.
  if (!originMatchesHost(request)) {
    return plainError(403, "Origin does not match Host; Server Actions only accept same-origin POSTs");
  }

  const entry = actionManifest?.actions?.[actionId];
  if (!entry) {
    return plainError(404, `action ${actionId} not found in action_manifest`);
  }

  const loader = moduleLoaders?.[entry.module];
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
  if (typeof fn !== "function") {
    return plainError(500,
      `action ${actionId}: could not resolve from module ${entry.module} (moduleId ${entry.export}).\n` +
      "The compiled build may not expose __next_app__.require, or the action worker changed shape — verify the Next build output.");
  }

  let args;
  try {
    args = await parseArgs(request);
  } catch (err) {
    if (err instanceof BodyTooLargeError) {
      return plainError(413, err.message);
    }
    return plainError(400, "Failed to parse action body: " + (err?.message || String(err)));
  }

  const url = new URL(request.url);
  const reqCtx = createRequestContext(request, env, url, {}, ctx);

  return runWithContext(reqCtx, async () => {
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

    let clientModules = {};
    const routeEntry = tables?.staticTable?.[url.pathname];
    if (typeof routeEntry?.loadClientManifest === "function") {
      try {
        const cm = await routeEntry.loadClientManifest();
        clientModules = cm?.default?.clientModules || cm?.clientModules || {};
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
    const flight = encodeFlightReply(mod, result, clientModules);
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

function queueISRWarmups(reqCtx, request, env, ctx, tables) {
  if (!reqCtx.revalidatedPaths?.length || typeof tables?.warmISRPath !== "function") return;
  if (typeof ctx?.waitUntil !== "function") return;
  const origin = new URL(request.url).origin;
  for (const path of new Set(reqCtx.revalidatedPaths)) {
    if (tables.manifest?.routes?.isr?.[path]) {
      ctx.waitUntil(tables.warmISRPath(path, origin, env, ctx, tables).catch(() => {}));
    }
  }
}

// ── Action resolution + response encoding ────────────────────────────────────

// pageExports unwraps CJS/ESM interop: the compiled page module is CommonJS, so
// a dynamic import() lands its real exports under `.default`, while a require()
// returns them directly. Return whichever object actually carries the Next
// runtime surface (__next_app__ / renderToReadableStream).
function pageExports(mod) {
  if (!mod) return mod;
  if (mod.__next_app__ || mod.renderToReadableStream) return mod;
  const d = mod.default;
  if (d && (d.__next_app__ || d.renderToReadableStream)) return d;
  return mod;
}

// resolveActionFn resolves a server action function from the loaded page module.
// Next registers actions in a webpack worker module (keyed by its numeric
// moduleId) that exports them keyed by actionId; the page module exposes the
// webpack require as `__next_app__.require`. So: require(moduleId)[actionId].
// Returns undefined when the shape isn't what we expect (caller 500s clearly).
export function resolveActionFn(mod, moduleId, actionId) {
  const req = pageExports(mod)?.__next_app__?.require;
  if (typeof req !== "function") return undefined;
  let actionModule;
  try {
    actionModule = req(moduleId);
  } catch {
    return undefined;
  }
  const fn = actionModule?.[actionId];
  return typeof fn === "function" ? fn : undefined;
}

let vendoredFlightEncoder = null;
import("./vendor/react-server-dom-webpack/server.edge.mjs")
  .then((v) => {
    if (typeof v?.renderToReadableStream === "function") {
      vendoredFlightEncoder = v.renderToReadableStream;
    }
  })
  .catch(() => {});

// encodeFlightReply encodes an action's return value as a Flight (RSC) stream
// via the module's react-server-dom-webpack renderToReadableStream — the
// `text/x-component` format Next's client decodes. Returns the stream, or null
// when the encoder is unavailable / throws (caller falls back to JSON). An empty
// client manifest is sufficient for plain-data results (the common case).
export function encodeFlightReply(mod, result, clientModules = {}) {
  const render = pageExports(mod)?.renderToReadableStream || vendoredFlightEncoder;
  if (typeof render !== "function") return null;
  try {
    return render(result === undefined ? null : result, clientModules);
  } catch {
    return null;
  }
}

// ── Body parsing ─────────────────────────────────────────────────────────────

// Exported so the body-size cap can be tested directly — it is the DoS guard
// on the action path, and exercising it through handleServerAction would mean
// standing up a whole manifest + module loader.
export async function parseArgs(request) {
  const contentType = (request.headers.get("content-type") || "").toLowerCase();

  if (contentType.startsWith("multipart/form-data") || contentType.startsWith("application/x-www-form-urlencoded")) {
    // request.formData() buffers the WHOLE body with no cap — a large upload
    // would exhaust the isolate, the exact DoS MAX_BODY_BYTES exists to stop.
    // So read the body ourselves through the bounded reader first, then hand
    // the already-capped bytes to the form parser.
    const bytes = await readBoundedBody(request);
    const form = await new Response(bytes, {
      headers: { "content-type": request.headers.get("content-type") },
    }).formData();
    const args = formDataToArgs(form);
    return Array.isArray(args) ? args : [args];
  }

  if (contentType.startsWith("application/json")) {
    const text = await readBoundedText(request);
    const parsed = JSON.parse(text);
    // Next encodes JSON-action bodies as an array of args.
    return Array.isArray(parsed) ? parsed : [parsed];
  }

  if (contentType.startsWith("text/plain") || contentType === "") {
    const text = await readBoundedText(request);
    if (!text) return [];
    try {
      const parsed = JSON.parse(text);
      return Array.isArray(parsed) ? parsed : [parsed];
    } catch {
      // Decode Flight-encoded stream arguments if present (e.g. 0:[arg1, arg2])
      const flightMatch = /^0:(.*)$/m.exec(text);
      if (flightMatch) {
        try {
          const parsed = JSON.parse(flightMatch[1]);
          return Array.isArray(parsed) ? parsed : [parsed];
        } catch {}
      }
      return [text];
    }
  }

  throw new Error(`unsupported content-type for Server Action: ${contentType}`);
}

// readBoundedBody streams the request body and aborts as soon as it exceeds
// MAX_BODY_BYTES.
//
// The cap has to be enforced DURING the read, not after. Awaiting
// request.arrayBuffer() and then checking .byteLength has already allocated
// whatever the client sent — the isolate is out of memory before the check
// runs, which is precisely the DoS the cap exists to prevent.
//
// Content-Length, when present, is a free fast-path rejection: refuse an
// oversized upload before reading a single byte. When it is absent (a chunked
// upload, or a FormData body the runtime chose to stream) we do NOT reject —
// that would break legitimate traffic — we just rely on the streaming cap.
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
  const chunks = [];
  let total = 0;
  try {
    for (;;) {
      const { done, value } = await reader.read();
      if (done) break;
      total += value.byteLength;
      if (total > MAX_BODY_BYTES) {
        await reader.cancel().catch(() => {});
        throw new BodyTooLargeError(total);
      }
      chunks.push(value);
    }
  } finally {
    reader.releaseLock?.();
  }

  const out = new Uint8Array(total);
  let offset = 0;
  for (const chunk of chunks) {
    out.set(chunk, offset);
    offset += chunk.byteLength;
  }
  return out;
}

async function readBoundedText(request) {
  return new TextDecoder().decode(await readBoundedBody(request));
}

function formDataToArgs(form) {
  // Check for Next.js bound arguments in form data ($ACTION_ARG_0, $ACTION_ARG_1, ...)
  const boundArgs = [];
  let hasBoundArgs = false;
  for (const [k, v] of form.entries()) {
    const m = /^\$ACTION_ARG_(\d+)$/.exec(k);
    if (m) {
      hasBoundArgs = true;
      try {
        boundArgs[Number(m[1])] = JSON.parse(String(v));
      } catch {
        boundArgs[Number(m[1])] = v;
      }
    }
  }

  // Collapse form data into a plain object. Next's form-action wiring
  // posts a FormData instance; handlers almost always receive it as a
  // single FormData argument. But code that imports action helpers
  // from Next's dev tools may send `1_$ACTION_ID_<id>` markers — we
  // strip those and surface only user fields.
  const out = {};
  for (const [k, v] of form.entries()) {
    if (k.startsWith("$ACTION_") || k.startsWith("1_$ACTION_")) continue;
    // Repeated keys become arrays (matches URLSearchParams semantics).
    if (out[k] === undefined) {
      out[k] = v;
    } else if (Array.isArray(out[k])) {
      out[k].push(v);
    } else {
      out[k] = [out[k], v];
    }
  }

  if (hasBoundArgs) {
    return [...boundArgs, out];
  }
  return out;
}

// ── CSRF ────────────────────────────────────────────────────────────────────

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

function plainError(status, message) {
  return new Response(message, {
    status,
    headers: { "content-type": "text/plain; charset=utf-8", "cache-control": "no-store" },
  });
}

function mergeContextHeaders(response, reqCtx) {
  if (reqCtx.setCookies.length === 0 && [...reqCtx.responseHeaders.keys()].length === 0) {
    return response;
  }
  const merged = new Headers(response.headers);
  for (const [k, v] of reqCtx.responseHeaders) merged.set(k, v);
  for (const cookie of reqCtx.setCookies) merged.append("set-cookie", cookie);
  return new Response(response.body, {
    status: response.status,
    statusText: response.statusText,
    headers: merged,
  });
}

function applyContextHeaders(headers, reqCtx) {
  for (const [k, v] of reqCtx.responseHeaders) headers.set(k, v);
  for (const cookie of reqCtx.setCookies) headers.append("set-cookie", cookie);
}

function applyRevalidationHeaders(headers, reqCtx) {
  applyContextHeaders(headers, reqCtx);
  if (reqCtx.revalidatedPaths?.length > 0 || reqCtx.revalidatedTags?.length > 0) {
    headers.set("x-nextjs-revalidate", "1");
    if (reqCtx.revalidatedPaths.length > 0) {
      headers.set("x-nextcompile-revalidated-paths", reqCtx.revalidatedPaths.join(","));
    }
    if (!headers.has("cache-control")) {
      headers.set("cache-control", "no-store, must-revalidate");
    }
  }
}
