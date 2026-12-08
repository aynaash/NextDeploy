// @ts-check
// Server Actions POST dispatcher.
//
// Next's client posts to the action's originating page URL with:
//   - Header:  Next-Action: <actionId>
//   - Body:    FormData | application/x-www-form-urlencoded | application/json
//   - Origin:  same-origin (Next's CSRF model — no token, just origin match)
//
// This module:
//   1. Verifies the Origin host == x-forwarded-host / Host, or is in
//      serverActions.allowedOrigins (Next's CSRF protection)
//   2. Looks up the action by ID in action_manifest.json (generated Go-side)
//   3. Dynamic-imports the compiled module containing the action's export
//   4. Parses the body into the arguments array the action expects
//   5. Invokes the export inside the ALS request context
//   6. Returns the action result, preferring Response passthrough
//
// The reply follows the contract of Next's client (server-action-reducer),
// which changed at Next 16.1 (manifest.nextVersion picks the shape):
//   - a Flight (text/x-component) stream whose root is { a: result, f, n? }:
//     the client resolves the action with `a`. `f` is always present (Next
//     16.0's normalizeFlightData throws on undefined; "" means "no tree").
//   - Next >= 16.1: x-action-revalidated is a number; 1 after a
//     revalidatePath/Tag or cookie change makes the client do a soft
//     RefreshAll, so no reload URL is sent.
//   - Next < 16.1: x-action-revalidated is [[], tagOrPathRevalidated,
//     cookieChanged], and after a change `f` is the page URL as a string,
//     which makes the client reload it (this engine has no new tree to send).
//   - Unknown version: the array header, plus the reload URL in both `f`
//     (Next < 16.4) and `n` (Next 16.4 reads only `n`).
//   - redirect(): a 200 with x-action-redirect: <url>;<push|replace>;
//   - an unknown id: 404 with x-nextjs-action-not-found: 1.
// Without a vendored encoder the reply is hand-encoded as one Flight row.
//
// Arguments are decoded with the vendored decodeReply, as Next does; without
// it, a fallback decoder handles the common encodeReply shapes.
//
// No-JS forms (progressive enhancement) are multipart POSTs with no
// Next-Action header, naming the action in a `$ACTION_ID_<id>` field, or, for
// bound arguments (.bind(), useActionState, closures), a `$ACTION_REF_<n>`
// field whose `$ACTION_<n>:0` descriptor holds the id. The dispatcher hands
// every multipart POST whose route is an App Router page to handleFormAction
// (never a route handler's or an unmatched path's: their body is not read),
// which does what Next's action-handler does: the CSRF check, the body limit
// (413), every action
// id in the form must be known (and at most two $ACTION_REF_ fields), React's
// decodeAction rebuilds the call, the action runs, decodeFormState gives
// useActionState its result, and the page renders (200) with that formState.
// redirect() is a 303 to the raw target; notFound() and the other HTTP
// fallbacks render the not-found page (404).
//
// next.config serverActions.bodySizeLimit (manifest.serverActions, default
// 1 MB as in Next, capped at MAX_ACTION_BODY_CEILING for the isolate) bounds
// every action body, and serverActions.allowedOrigins widens the CSRF check
// with Next's wildcard rules. As in Next, at most SERVER_ACTION_ARGS_LIMIT
// arguments reach an action.
//
// Everything about the request is untrusted: the Next-Action header, the
// Content-Type, the body size and the form field names. Each is validated
// here, at the layer that acts on it.

import { runWithContext, createRequestContext } from "./context.mjs";
import { serverError, nextHttpErrorStatus, httpErrorResponse, parseNextRedirect } from "./errors.mjs";
import {
  primeActionManifests,
  registerRouteClientManifest,
  clientManifestRecord,
  appRouteKey,
  moduleRequireId,
  serverModuleMapFor,
} from "./action_manifests.mjs";

/**
 * @typedef {Record<string, unknown>} Env  Worker env bindings (opaque here).
 * @typedef {{ waitUntil(promise: Promise<unknown>): void }} WaitUntilCtx
 *   The part of the Worker's ExecutionContext used here.
 * @typedef {import("./action_manifests.mjs").ActionEntry} ActionEntry
 * @typedef {import("./action_manifests.mjs").ActionManifest} ActionManifest
 *   encryptionKey is Next's server-reference-manifest key for closure-bound
 *   inline actions (Go: ActionManifest.EncryptionKey).
 * @typedef {{ chunks: Uint8Array[], total: number, over: boolean }} BodyChunks
 *   A request body read up to a limit (readBodyUpTo).
 * @typedef {Record<string, () => Promise<unknown>>} ModuleLoaders
 *   Compiled module path → lazy loader, emitted Go-side (dispatch.go).
 * @typedef {import("./vendor/react-server-dom-webpack/server.edge.mjs").ClientManifest} ClientManifest
 * @typedef {(model: unknown, webpackMap: ClientManifest, options?: { temporaryReferences?: unknown }) => unknown} FlightEncoder
 *   renderToReadableStream from react-server-dom-webpack. Typed loosely on
 *   the return side because it comes from a compiled module we can't vouch
 *   for; encodeFlightReply checks the result is a stream.
 * @typedef {(body: string | FormData, serverManifest: Record<string, unknown>, options?: { temporaryReferences?: unknown }) => unknown} ReplyDecoder
 *   decodeReply from react-server-dom-webpack/server.edge: turns what the
 *   client's encodeReply sent into the argument array (returns a thenable).
 * @typedef {{
 *   loadClientManifest?: (() => Promise<unknown>) | null,
 *   route?: string,
 * }} StaticRouteEntry
 *   route: a dynamic entry's pattern ("/blog/[slug]"); static entries are
 *   keyed by theirs.
 * @typedef {{ bodySizeLimit?: number, allowedOrigins?: string[] }} ServerActionsConfig
 *   next.config serverActions, as manifest.json carries it (Go: Manifest
 *   .ServerActions): the body limit in bytes, and the allowed origin hosts.
 * @typedef {{
 *   staticTable?: Record<string, StaticRouteEntry>,
 *   routeEntryFor?: (pathname: string) => StaticRouteEntry | undefined,
 *   manifest?: { routes?: { isr?: Record<string, unknown> }, basePath?: string, nextVersion?: string, serverActions?: ServerActionsConfig },
 *   originalUrl?: string,
 *   warmISRPath?: (path: string, origin: string, env: Env, ctx: WaitUntilCtx, tables: ActionTables) => Promise<unknown>,
 *   renderActionPage?: (request: Request, formState: unknown) => Promise<Response | null>,
 *   renderNotFound?: (request: Request) => Promise<Response | null>,
 * }} ActionTables
 *   routeEntryFor finds a dynamic route by its app path (no basePath, no
 *   trailing slash). originalUrl is the request URL before middleware
 *   rewrote it: the page the browser is on, where a reload or 303 goes.
 *   renderActionPage renders the page a no-JS form posted to, with React's
 *   formState; renderNotFound the app's not-found page. Either may answer
 *   null (no such page), and is absent outside the dispatcher.
 * @typedef {{
 *   decodeAction: (body: FormData, serverManifest: Record<string, unknown>) => Promise<unknown> | unknown,
 *   decodeFormState: (result: unknown, body: FormData, serverManifest: Record<string, unknown>) => Promise<unknown> | unknown,
 * }} FormDecoder  React's decodeAction / decodeFormState (server.edge).
 * @typedef {{
 *   responseHeaders: Headers,
 *   setCookies: string[],
 *   revalidatedPaths?: string[],
 *   revalidatedTags?: string[],
 * }} ActionRequestContext  The parts of context.mjs's RequestContext used here.
 * @typedef {(...args: unknown[]) => unknown} ActionFn
 * @typedef {string | File} FormValue  One FormData entry value.
 */

// Next's serverActions.bodySizeLimit default: 1 MB.
export const DEFAULT_BODY_SIZE_LIMIT = 1024 * 1024;

// The most any configured bodySizeLimit buys on a Worker. The body is held
// in memory (and a form body twice, bytes and parsed form) in an isolate with
// 128 MB for everything, so a larger configured limit is capped here.
export const MAX_ACTION_BODY_CEILING = 32 * 1024 * 1024;

// Next's SERVER_ACTION_ARGS_LIMIT (action-handler.js): a longer argument list
// is refused before action.apply, which would otherwise overflow the stack.
export const SERVER_ACTION_ARGS_LIMIT = 1000;

// The length of every Next server reference id (server-reference-info.js
// SERVER_REFERENCE_ID_LENGTH; ACTION_ID_EXPECTED_LENGTH in Next 16.0).
const SERVER_REFERENCE_ID_LENGTH = 42;

/**
 * The action body limit for this app: manifest.serverActions.bodySizeLimit
 * (bytes, parsed Go-side from next.config like Next's bytes.parse), else
 * Next's 1 MB, never above MAX_ACTION_BODY_CEILING.
 *
 * @param {{ serverActions?: ServerActionsConfig } | null | undefined} manifest
 * @returns {number}
 */
export function actionBodyLimit(manifest) {
  const configured = manifest?.serverActions?.bodySizeLimit;
  if (typeof configured !== "number" || !Number.isFinite(configured) || configured <= 0) return DEFAULT_BODY_SIZE_LIMIT;
  return Math.min(Math.floor(configured), MAX_ACTION_BODY_CEILING);
}

/**
 * A byte count as Next's bytes.format writes it ("1 MB", "512 KB").
 *
 * @param {number} n
 * @returns {string}
 */
function formatBytes(n) {
  for (const [unit, size] of /** @type {[string, number][]} */ ([["GB", 1024 ** 3], ["MB", 1024 ** 2], ["KB", 1024]])) {
    if (n >= size) return `${String(Math.round((n / size) * 100) / 100)} ${unit}`;
  }
  return `${String(n)} B`;
}

// BodyTooLargeError signals an action body over the limit, either by its
// declared Content-Length or by the bytes actually streamed, so the caller can
// map it to HTTP 413 instead of a generic 400. A missing Content-Length is not
// an error: the streaming cap in readBoundedBody still bounds the read.
export class BodyTooLargeError extends Error {
  /**
   * @param {number} len bytes declared or read so far
   * @param {number} [limit] the limit it went over
   */
  constructor(len, limit = DEFAULT_BODY_SIZE_LIMIT) {
    // Next's message (action-handler.js).
    super(
      `Body exceeded ${formatBytes(limit)} limit (${String(len)} bytes).\n` +
        "To configure the body size limit for Server Actions, see: " +
        "https://nextjs.org/docs/app/api-reference/next-config-js/serverActions#bodysizelimit",
    );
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
 * @param {() => Promise<ReplyDecoder | null>} [loadReplyDecoder]
 *   Where to find decodeReply. Defaults to the vendored build; null means the
 *   fallback decoder.
 * @param {() => Promise<unknown>} [loadTemporaryReferences]
 *   Makes the per-request temporary reference set (React's
 *   createTemporaryReferenceSet) shared by decodeReply and the encoder, so a
 *   value the client passed in by reference goes back as that reference.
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
  loadReplyDecoder = loadVendoredReplyDecoder,
  loadTemporaryReferences = loadVendoredTemporaryReferenceSet,
) {
  const actionId = request.headers.get("next-action");
  if (!actionId) {
    return plainError(400, "Missing Next-Action header");
  }

  const found = await findAction(request, actionId, actionManifest, moduleLoaders, tables);
  if (found instanceof Response) return found;
  const { mod, fn } = found;

  const decodeReply = await loadReplyDecoder();
  const temporaryReferences = decodeReply ? await loadTemporaryReferences() : undefined;
  // A server reference argument ("$h") resolves through the server module map
  // and the bundler's require, as Next sets both up before decoding.
  installModuleLoading(mod);
  /** @type {unknown[]} */
  let args;
  try {
    args = await parseArgs(request, decodeReply, temporaryReferences, serverModuleMapFor(actionManifest), actionBodyLimit(tables?.manifest));
  } catch (err) {
    if (err instanceof BodyTooLargeError) {
      return plainError(413, err.message);
    }
    return plainError(400, "Failed to parse action body: " + errorMessage(err));
  }

  const url = new URL(request.url);
  const pageURL = originalURL(url, tables);
  const reqCtx = createRequestContext(request, env, url, {}, ctx);
  const fallbackEncoder = await loadFallbackEncoder();
  const route = await routeClientManifest(tables, url.pathname);
  installActionManifests(actionManifest, route);
  const protocol = actionReplyProtocol(tables?.manifest?.nextVersion);

  return runWithContext(reqCtx, async () => {
    /** @type {unknown} */
    let result;
    try {
      checkArgsLimit(args);
      result = await fn(...args);
    } catch (err) {
      const redirect = parseNextRedirect(err);
      if (redirect) {
        queueISRWarmups(reqCtx, request, env, ctx, tables);
        // A 3xx would make the client's fetch follow it; Next answers 200 and
        // names the target in x-action-redirect for the router to navigate.
        const headers = new Headers({
          "content-type": "text/plain",
          "x-action-redirect": `${headerSafe(redirect.url)};${redirect.type}`,
        });
        applyRevalidationHeaders(headers, reqCtx, protocol);
        return new Response(null, { status: 200, headers });
      }
      const httpStatus = nextHttpErrorStatus(err);
      if (httpStatus !== null) {
        // As Next's action-handler: the status of the error, and a Flight
        // reply whose result is a promise rejected with it. The client's
        // action call then throws an error carrying the digest, which the
        // page's not-found / forbidden / unauthorized boundary catches. A
        // text/plain reply would only surface as a generic error. The
        // cookies the action set before throwing still apply.
        const digest = controlFlowDigest(err);
        // React reads the digest off the rejection reason; a thrown string
        // (older code paths) gets an Error that carries it.
        const reason = err instanceof Error ? err : Object.assign(new Error(digest), { digest });
        const rejected = Promise.reject(reason);
        // Handled now, so the encoder's later await is not an unhandled rejection.
        rejected.catch(() => undefined);
        const model = actionReplyModel(rejected, revalidation(reqCtx).any, protocol, pageURL.pathname + pageURL.search);
        const flight =
          encodeFlightReply(mod, model, route.clientModules, fallbackEncoder, temporaryReferences) ??
          handEncodedRejectedFlight(model, digest);
        const headers = new Headers({ "content-type": "text/x-component" });
        applyRevalidationHeaders(headers, reqCtx, protocol);
        return new Response(flight, { status: httpStatus, headers });
      }
      return serverError(err, "nextcompile server action");
    }

    // Response passthrough — handlers may return redirect()/NextResponse
    // which already serialize correctly.
    if (result instanceof Response) {
      queueISRWarmups(reqCtx, request, env, ctx, tables);
      return mergeContextHeaders(result, reqCtx);
    }

    queueISRWarmups(reqCtx, request, env, ctx, tables);

    const model = actionReplyModel(result, revalidation(reqCtx).any, protocol, pageURL.pathname + pageURL.search);
    const flight =
      encodeFlightReply(mod, model, route.clientModules, fallbackEncoder, temporaryReferences) ?? handEncodedFlight(model);
    const headers = new Headers({ "content-type": "text/x-component" });
    applyRevalidationHeaders(headers, reqCtx, protocol);
    return new Response(flight, { status: 200, headers });
  });
}

/**
 * Next's executeActionAndPrepareForRender check: throws, so the caller answers
 * as for an action that threw (a 500), when args is over
 * SERVER_ACTION_ARGS_LIMIT.
 *
 * @param {unknown[]} args
 */
function checkArgsLimit(args) {
  if (args.length > SERVER_ACTION_ARGS_LIMIT) {
    throw new RangeError(
      `Server Action arguments list is too long (${String(args.length)}). Maximum allowed is ${String(SERVER_ACTION_ARGS_LIMIT)}.`,
    );
  }
}

/**
 * Which reply shape the deployed Next client reads (see the header comment):
 * "kind" for Next >= 16.1, "legacy" below it, "unknown" when the version is
 * missing, unparseable, or a 16.1 prerelease (the change landed in a canary).
 *
 * manifest.nextVersion is the installed version, or a package.json range
 * when no installed copy was found. A range picks a shape only when every
 * version it allows reads that shape ("^16.1.0", "~16.0.10", "^15.3.0");
 * one spanning the 16.1 change ("^16.0.10", ">=15.5.0") is "unknown".
 *
 * @param {string | undefined} version  manifest.nextVersion
 * @returns {"kind" | "legacy" | "unknown"}
 */
export function actionReplyProtocol(version) {
  const verdict = nextVersionAtLeast(version, 16, 1);
  return verdict === "yes" ? "kind" : verdict === "no" ? "legacy" : "unknown";
}

/**
 * Whether every Next version manifest.nextVersion allows is at least
 * major.minor.0: "yes", "no", or "unknown" when it is missing,
 * unparseable, a range spanning that release, or a prerelease of it (the
 * change lands in a canary first). See actionReplyProtocol for the range
 * rules.
 *
 * @param {string | undefined} version  manifest.nextVersion
 * @param {number} atMajor
 * @param {number} atMinor
 * @returns {"yes" | "no" | "unknown"}
 */
export function nextVersionAtLeast(version, atMajor, atMinor) {
  const m = /^(\^|~|>=?|=)?\s*v?(\d+)\.(\d+)\.(\d+)(-[0-9A-Za-z.-]+)?(\s+\S.*)?$/.exec((version ?? "").trim());
  if (!m) return "unknown";
  const op = m[1] ?? "";
  const major = Number(m[2]);
  const minor = Number(m[3]);
  /** @type {"yes" | "no" | "unknown"} */
  let lowest = major > atMajor || (major === atMajor && minor >= atMinor) ? "yes" : "no";
  if (major === atMajor && minor === atMinor && Number(m[4]) === 0 && m[5]) lowest = "unknown";
  switch (op) {
    case "":
    case "=":
    case "~":
      // One version, or patches of one minor: the lowest decides. Anything
      // after it ("|| 16.1.0", "<17") may allow more, so it is unknown.
      return m[6] ? "unknown" : lowest;
    case "^":
      // Minor and patch bumps within the major.
      if (major < atMajor) return major === 0 || m[6] ? "unknown" : "no";
      return lowest === "yes" && !m[6] ? "yes" : "unknown";
    default:
      // ">=" / ">": every later version too.
      return lowest === "yes" ? "yes" : "unknown";
  }
}

/**
 * Next's answer to a possible Server Action (a POST with Next-Action, or a
 * multipart POST) to an App Router page of an app with no Server Actions at
 * all: action-handler's hasServerActions check, before the CSRF check and
 * without reading the body, with x-nextjs-action-not-found: 1 so the client
 * throws a clear error.
 *   - Next < 16.4: 404 "Server action not found."
 *   - Next >= 16.4 (#98123): 409 "Server Action unavailable.", or 400
 *     "Invalid Server Action request." for a Next-Action id that cannot be a
 *     server reference (not 42 characters). Also when the version is
 *     unknown: the current Next.
 *
 * @param {Request} request
 * @param {string | undefined} nextVersion  manifest.nextVersion
 * @returns {Response}
 */
export function noServerActionsResponse(request, nextVersion) {
  /** @type {[number, string]} */
  let answer = [404, "Server action not found."];
  if (nextVersionAtLeast(nextVersion, 16, 4) !== "no") {
    const actionId = request.headers.get("next-action");
    answer = actionId !== null && actionId.length !== SERVER_REFERENCE_ID_LENGTH ? [400, "Invalid Server Action request."] : [409, "Server Action unavailable."];
  }
  const res = plainError(answer[0], answer[1]);
  res.headers.set("x-nextjs-action-not-found", "1");
  return res;
}

/**
 * The root of the action reply: `a` is the result, `f` is always present, and
 * after a change the reload URL goes where this client version reads it.
 *
 * @param {unknown} result
 * @param {boolean} changed  revalidated data or set cookies
 * @param {"kind" | "legacy" | "unknown"} protocol
 * @param {string} reload  path + search of the page the browser is on
 * @returns {{ a: unknown, f: string, n?: string }}
 */
function actionReplyModel(result, changed, protocol, reload) {
  /** @type {{ a: unknown, f: string, n?: string }} */
  const model = { a: result, f: "" };
  if (!changed || protocol === "kind") return model;
  model.f = reload;
  if (protocol === "unknown") model.n = reload;
  return model;
}

/**
 * The URL the browser is on: the request before middleware rewrote it.
 *
 * @param {URL} url  the (possibly rewritten) request URL
 * @param {ActionTables | undefined} tables
 * @returns {URL}
 */
function originalURL(url, tables) {
  const original = tables?.originalUrl;
  if (!original) return url;
  try {
    return new URL(original);
  } catch {
    return url;
  }
}

/**
 * @typedef {{ route: string | null, manifest: Record<string, unknown> | undefined, clientModules: ClientManifest }} RouteClientManifest
 *   route is the matched route pattern ("/blog/[slug]"), null when no route
 *   matched the request path.
 */

/**
 * Load the client reference manifest of the page the action posted to: a
 * static route, else a dynamic one. A missing or failing manifest means
 * empty clientModules (plain-data results need none).
 *
 * @param {ActionTables | undefined} tables
 * @param {string} pathname  the request path, with basePath
 * @returns {Promise<RouteClientManifest>}
 */
async function routeClientManifest(tables, pathname) {
  const page = appRouteKey(pathname, tables?.manifest?.basePath);
  const staticTable = tables?.staticTable;
  /** @type {string | null} */
  let route;
  /** @type {StaticRouteEntry | undefined} */
  let entry;
  if (staticTable && Object.hasOwn(staticTable, page)) {
    entry = staticTable[page];
    route = page;
  } else {
    entry = tables?.routeEntryFor?.(page);
    // A dynamic entry carries its pattern; the request path never names a map key.
    route = typeof entry?.route === "string" ? entry.route : null;
  }
  const load = entry?.loadClientManifest;
  if (typeof load !== "function") return { route, manifest: undefined, clientModules: {} };
  try {
    const manifest = clientManifestRecord(await load());
    return { route, manifest, clientModules: clientModulesOf(manifest) };
  } catch {
    return { route, manifest: undefined, clientModules: {} };
  }
}

/**
 * Install Next's manifests singletons (see action_manifests.mjs) for the
 * action about to run: the key and server module map, and the client
 * manifest of the route it posted to.
 *
 * @param {ActionManifest | null | undefined} actionManifest
 * @param {RouteClientManifest} route
 */
function installActionManifests(actionManifest, route) {
  primeActionManifests(actionManifest);
  registerRouteClientManifest(route.route, route.manifest);
}

/**
 * The CSRF check, manifest lookup and module resolution every action shares.
 * Returns the error Response to send, or the loaded page module and action.
 *
 * @param {Request} request
 * @param {string} actionId
 * @param {ActionManifest | null | undefined} actionManifest
 * @param {ModuleLoaders | null | undefined} moduleLoaders
 * @param {ActionTables | undefined} tables  for serverActions.allowedOrigins
 * @returns {Promise<Response | { mod: unknown, fn: ActionFn }>}
 */
async function findAction(request, actionId, actionManifest, moduleLoaders, tables) {
  // CSRF check — match Next's model.
  if (!csrfAllowed(request, tables?.manifest?.serverActions?.allowedOrigins)) {
    return plainError(403, "Origin does not match Host; Server Actions only accept same-origin POSTs");
  }

  // Own properties only: the manifest is a plain JSON object, so an id like
  // "constructor" or "__proto__" would otherwise resolve to Object.prototype
  // members and turn a 404 into a confusing 500.
  const actions = actionManifest?.actions ?? {};
  const entry = Object.hasOwn(actions, actionId) ? actions[actionId] : undefined;
  if (!entry) {
    const res = plainError(404, `action ${actionId} not found in action_manifest`);
    // Next's client turns this header into a clear "action not found" error.
    res.headers.set("x-nextjs-action-not-found", "1");
    return res;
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
  const fn = await resolveActionFn(mod, moduleRequireId(entry), actionId);
  if (!fn) {
    return plainError(500,
      `action ${actionId}: could not resolve from module ${entry.module} (moduleId ${entry.export}).\n` +
      "The compiled build may not expose __next_app__.require, or the action worker changed shape — verify the Next build output.");
  }
  return { mod, fn };
}

/**
 * What formActionId returns for a form that carries Server Action fields but
 * names no action this engine may run: a body over the action body limit, more
 * than two $ACTION_REF_ fields (Next's GHSA-m99w cap), or a last action field
 * whose descriptor is missing or malformed. handleFormAction answers it as
 * Next's action-handler does, after its CSRF check: 413 "Body exceeded …" or
 * 400 "Invalid Server Actions request." with x-nextjs-action-not-found.
 */
export const UNNAMED_FORM_ACTION = "";

/**
 * The id of the action a no-JS form POST targets: the last `$ACTION_ID_<id>`
 * or `$ACTION_REF_<n>` field (whose `$ACTION_<n>:0` descriptor names the id)
 * React renders into a form whose action is a Server Action, as React's
 * decodeAction reads it. UNNAMED_FORM_ACTION for an action form that cannot
 * run (see there). Null for any other request: a fetch action (it has a
 * Next-Action header), a multipart POST with no action field, a body the
 * form parser rejects or one over the limit (nothing in it can be read), and,
 * as in Next, a URL-encoded POST (React always posts these forms as
 * multipart). Reads a clone, so the body stays readable.
 *
 * The dispatcher does not call this: whether a POST is an action is decided
 * by its route (an App Router page), never by the body's bytes, and
 * handleFormAction reads the body once and names the action from the parsed
 * form (lastFormActionId). The scan is one pass over the fields: at most one
 * descriptor lookup, and it stops at the third $ACTION_REF_. Looking up each
 * $ACTION_REF_ field's descriptor (an O(n) getAll) made a 1 MB body of them
 * cost a second of CPU.
 *
 * @param {Request} request
 * @param {number} [limit]  the action body limit (actionBodyLimit)
 * @returns {Promise<string | null>}
 */
export async function formActionId(request, limit = DEFAULT_BODY_SIZE_LIMIT) {
  if (request.method !== "POST" || request.headers.has("next-action")) return null;
  const rawContentType = request.headers.get("content-type");
  if (mimeEssence(rawContentType) !== "multipart/form-data") return null;
  /** @type {FormData} */
  let form;
  try {
    const body = await readBodyUpTo(request.clone(), limit);
    if (body.over) return null;
    form = await new Response(chunkStream(body.chunks), { headers: { "content-type": rawContentType ?? "" } }).formData();
  } catch {
    // A broken stream or an unparseable body: not an action we can run; the
    // page decides.
    return null;
  }
  return lastFormActionId(form);
}

/**
 * The id the last action field of a parsed no-JS form names, in one pass
 * over its keys (see formActionId).
 *
 * @param {FormData} form
 * @returns {string | null}
 */
function lastFormActionId(form) {
  /** @type {string | null} */
  let last = null;
  let refs = 0;
  for (const key of form.keys()) {
    if (!key.startsWith($ACTION_)) continue;
    if (key.startsWith($ACTION_REF_)) {
      if (++refs > 2) return UNNAMED_FORM_ACTION;
      last = key;
    } else if (key.startsWith($ACTION_ID_)) {
      last = key;
    }
  }
  if (last === null) return null;
  return formFieldActionId(form, last) ?? UNNAMED_FORM_ACTION;
}

const $ACTION_ = "$ACTION_";
const $ACTION_ID_ = "$ACTION_ID_";
const $ACTION_REF_ = "$ACTION_REF_";
const ACTION_DESCRIPTOR_ID_PREFIX = '{"id":"';

/**
 * The action id one form field names: `$ACTION_ID_<id>`, or the id in the
 * descriptor of `$ACTION_REF_<n>` (Next's isInvalidStringActionDescriptor
 * reads it the same way). Null for other fields, or a descriptor that is
 * missing, repeated or not '{"id":"<id>",…}'.
 *
 * @param {FormData} form
 * @param {string} key
 * @returns {string | null}
 */
function formFieldActionId(form, key) {
  if (key.startsWith($ACTION_ID_)) return key.slice($ACTION_ID_.length);
  if (!key.startsWith($ACTION_REF_)) return null;
  const descriptors = form.getAll($ACTION_ + key.slice($ACTION_REF_.length) + ":0");
  const descriptor = descriptors.length === 1 ? descriptors[0] : undefined;
  if (typeof descriptor !== "string" || !descriptor.startsWith(ACTION_DESCRIPTOR_ID_PREFIX)) return null;
  const end = descriptor.indexOf('"', ACTION_DESCRIPTOR_ID_PREFIX.length);
  return end === -1 ? null : descriptor.slice(ACTION_DESCRIPTOR_ID_PREFIX.length, end);
}

/**
 * Next's areAllActionIdsValid (16.4.6; 16.0.10 lacks only the $ACTION_REF_
 * cap, its GHSA-m99w DoS fix): every action field names a 42-character id
 * this build has, there is at least one, and at most two $ACTION_REF_
 * fields (one from <form action>, one from a submit button's formAction).
 *
 * @param {FormData} form
 * @param {ActionManifest | null | undefined} actionManifest
 * @returns {boolean}
 */
function areAllActionIdsValid(form, actionManifest) {
  const actions = actionManifest?.actions ?? {};
  let refs = 0;
  let any = false;
  for (const key of form.keys()) {
    if (!key.startsWith($ACTION_)) continue;
    const isRef = key.startsWith($ACTION_REF_);
    if (!isRef && !key.startsWith($ACTION_ID_)) continue;
    if (isRef && ++refs > 2) return false;
    const id = formFieldActionId(form, key);
    if (id?.length !== SERVER_REFERENCE_ID_LENGTH || !Object.hasOwn(actions, id)) return false;
    any = true;
  }
  return any;
}

/**
 * The reply to an action this build does not know (Next's
 * handleUnrecognizedAction): text/plain, with the header Next's client reads.
 *
 * @param {number} status
 * @returns {Response}
 */
function unrecognizedAction(status) {
  const res = plainError(status, "Invalid Server Actions request.");
  res.headers.set("x-nextjs-action-not-found", "1");
  return res;
}

/**
 * Answer a multipart POST to an App Router page the way Next's
 * action-handler does for a no-JS form, and the page rendered after the
 * action (see the header comment): the CSRF check (403), the body read once
 * under the limit (413), then every action field must name an action of this
 * build, so a form with none, or one that names an unknown or malformed one,
 * is Next's 400 "Invalid Server Actions request." with
 * x-nextjs-action-not-found. Null when React's decodeAction finds no action
 * in the form after all: Next then renders the page as for any POST, so the
 * caller falls through to routing.
 *
 * Without a vendored React decoder (an older bundle), the call is rebuilt
 * here for plain JSON bound arguments, and no formState is produced. Without
 * a page renderer (renderActionPage), the answer is a 303 back to the page.
 *
 * @param {Request} request
 * @param {Env} env
 * @param {WaitUntilCtx | null | undefined} ctx
 * @param {ActionManifest | null | undefined} actionManifest
 * @param {ModuleLoaders | null | undefined} moduleLoaders
 * @param {string | null} actionId  the action to run; null: the one the
 *   form's last action field names (lastFormActionId)
 * @param {ActionTables} [tables]
 * @param {() => Promise<FormDecoder | null>} [loadFormDecoder]  defaults to
 *   the vendored react-server-dom-webpack build; tests inject React's.
 * @returns {Promise<Response | null>}
 */
export async function handleFormAction(
  request,
  env,
  ctx,
  actionManifest,
  moduleLoaders,
  actionId,
  tables,
  loadFormDecoder = loadVendoredFormDecoder,
) {
  // As in Next: the CSRF check, then the body, then every action id in it,
  // before any action module is loaded.
  if (!csrfAllowed(request, tables?.manifest?.serverActions?.allowedOrigins)) {
    return plainError(403, "Origin does not match Host; Server Actions only accept same-origin POSTs");
  }
  /** @type {FormData} */
  let form;
  try {
    form = await readBoundedForm(request, actionBodyLimit(tables?.manifest));
  } catch (err) {
    if (err instanceof BodyTooLargeError) return plainError(413, err.message);
    return plainError(400, "Failed to parse action form: " + errorMessage(err));
  }
  if (!areAllActionIdsValid(form, actionManifest)) return unrecognizedAction(400);

  const found = await findAction(request, actionId ?? lastFormActionId(form) ?? UNNAMED_FORM_ACTION, actionManifest, moduleLoaders, tables);
  if (found instanceof Response) return found;

  const serverModuleMap = serverModuleMapFor(actionManifest);
  // decodeAction requires the action's module through the page's bundler
  // require, and a closure's encrypted bound args decrypt through Next's
  // manifests singleton, as on the fetch path.
  installModuleLoading(found.mod);
  const url = new URL(request.url);
  const pageURL = originalURL(url, tables);
  const reqCtx = createRequestContext(request, env, url, {}, ctx);
  installActionManifests(actionManifest, await routeClientManifest(tables, url.pathname));
  const decoder = await loadFormDecoder();

  return runWithContext(reqCtx, async () => {
    /** @type {unknown} */
    let formState = null;
    try {
      const action = decoder ? await decoder.decodeAction(form, serverModuleMap) : fallbackFormAction(form, found.fn);
      if (!isCallable(action)) return null;
      const result = await action();
      if (result instanceof Response) {
        queueISRWarmups(reqCtx, request, env, ctx, tables);
        return mergeContextHeaders(result, reqCtx);
      }
      if (decoder) formState = (await decoder.decodeFormState(result, form, serverModuleMap)) ?? null;
    } catch (err) {
      return formActionFailure(err, request, reqCtx, tables);
    }
    queueISRWarmups(reqCtx, request, env, ctx, tables);
    const page = await tables?.renderActionPage?.(renderRequest(request, reqCtx), formState);
    if (page) return mergeContextHeaders(page, reqCtx);
    // No page to render here: back to the page the browser is on.
    const headers = new Headers({ location: pageURL.href, "cache-control": "no-store" });
    applyContextHeaders(headers, reqCtx);
    return new Response(null, { status: 303, headers });
  });
}

/**
 * The answer when a no-JS form's action throws, as Next's action-handler
 * gives it: redirect() is a 303 whose Location is the raw target; notFound(),
 * forbidden() and unauthorized() render the not-found page with a 404 (Next
 * renders the not-found tree for all three); anything else is a 500. The
 * cookies the action set apply to each.
 *
 * @param {unknown} err
 * @param {Request} request
 * @param {ActionRequestContext} reqCtx
 * @param {ActionTables | undefined} tables
 * @returns {Promise<Response>}
 */
async function formActionFailure(err, request, reqCtx, tables) {
  const redirect = parseNextRedirect(err);
  if (redirect) {
    const headers = new Headers({ location: headerSafe(redirect.url || "/"), "cache-control": "no-store" });
    applyContextHeaders(headers, reqCtx);
    return new Response(null, { status: 303, headers });
  }
  if (nextHttpErrorStatus(err) !== null) {
    const page = (await tables?.renderNotFound?.(renderRequest(request, reqCtx))) ?? httpErrorResponse(404);
    const headers = new Headers(page.headers);
    applyContextHeaders(headers, reqCtx);
    return new Response(page.body, { status: 404, headers });
  }
  return serverError(err, "nextcompile form action");
}

/**
 * The request the page renders for after a no-JS action: a GET for the same
 * URL (the POST body is spent), whose Cookie header carries the cookies the
 * action set or deleted, as Next's synchronizeMutableCookies shows them to
 * the render.
 *
 * @param {Request} request
 * @param {ActionRequestContext} reqCtx
 * @returns {Request}
 */
function renderRequest(request, reqCtx) {
  const headers = new Headers(request.headers);
  for (const name of ["content-type", "content-length"]) headers.delete(name);
  if (reqCtx.setCookies.length > 0) {
    /** @type {Map<string, string>} */
    const jar = new Map();
    for (const pair of (request.headers.get("cookie") ?? "").split(";")) {
      const eq = pair.indexOf("=");
      if (eq > 0) jar.set(pair.slice(0, eq).trim(), pair.slice(eq + 1).trim());
    }
    for (const cookie of reqCtx.setCookies) {
      const [pair = "", ...attrs] = cookie.split(";");
      const eq = pair.indexOf("=");
      if (eq <= 0) continue;
      const name = pair.slice(0, eq).trim();
      if (attrs.some(expiresCookie)) jar.delete(name);
      else jar.set(name, pair.slice(eq + 1).trim());
    }
    headers.set("cookie", [...jar].map(([k, v]) => `${k}=${v}`).join("; "));
  }
  return new Request(request.url, { method: "GET", headers });
}

/**
 * A form field parsed as JSON; null when it is absent or a file.
 *
 * @param {FormData} form
 * @param {string} key
 * @returns {unknown}
 */
function formJSON(form, key) {
  const value = form.get(key);
  return typeof value === "string" ? /** @type {unknown} */ (JSON.parse(value)) : null;
}

/**
 * Whether one Set-Cookie attribute drops the cookie: Max-Age <= 0, or an
 * Expires in the past (how Next's cookies().delete() writes it), as
 * context.mjs reads them.
 *
 * @param {string} attr
 * @returns {boolean}
 */
function expiresCookie(attr) {
  const [key = "", ...rest] = attr.split("=");
  const value = rest.join("=").trim();
  switch (key.trim().toLowerCase()) {
    case "max-age":
      return Number(value) <= 0;
    case "expires":
      return Date.parse(value) <= Date.now();
    default:
      return false;
  }
}

/**
 * Rebuild a no-JS form's call without React (no vendored decoder): the last
 * action field's bound arguments, when its descriptor points at a plain JSON
 * array, then the form's own fields.
 *
 * @param {FormData} form
 * @param {ActionFn} fn  the action formActionId named (the last field's)
 * @returns {() => unknown}
 */
function fallbackFormAction(form, fn) {
  /** @type {string | null} */
  let last = null;
  for (const key of form.keys()) if (key.startsWith($ACTION_ID_) || key.startsWith($ACTION_REF_)) last = key;
  /** @type {unknown[]} */
  let bound = [];
  if (last?.startsWith($ACTION_REF_)) {
    const prefix = $ACTION_ + last.slice($ACTION_REF_.length) + ":";
    const descriptor = formJSON(form, prefix + "0");
    const ref = isRecord(descriptor) ? descriptor["bound"] : null;
    if (typeof ref === "string" && /^\$@\d+$/.test(ref)) {
      const parsed = formJSON(form, prefix + ref.slice(2));
      if (Array.isArray(parsed)) bound = parsed;
    }
  }
  const fields = new FormData();
  for (const [k, v] of form) {
    if (!k.startsWith($ACTION_)) fields.append(k, v);
  }
  checkArgsLimit([...bound, fields]);
  return () => fn(...bound, fields);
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
 * An ESM or async action module makes require() return a promise; Next awaits
 * it, and so does this.
 *
 * @param {unknown} mod the loaded page module
 * @param {string | number} moduleId moduleId of the action worker module (see moduleRequireId)
 * @param {string} actionId
 * @returns {Promise<ActionFn | undefined>}
 */
export async function resolveActionFn(mod, moduleId, actionId) {
  const nextApp = pageExports(mod)?.["__next_app__"];
  const req = isRecord(nextApp) ? nextApp["require"] : undefined;
  if (!isCallable(req)) return undefined;
  /** @type {unknown} */
  let actionModule;
  try {
    actionModule = await req(moduleId);
  } catch {
    return undefined;
  }
  const fn = isRecord(actionModule) ? actionModule[actionId] : undefined;
  return isCallable(fn) ? fn : undefined;
}

/** @type {WeakSet<object>} the __webpack_require__ globals this module installed */
const installedWebpackRequires = new WeakSet();

/**
 * Point React's module loading at the page's bundler require, as Next's
 * app-render does before every render (installGlobalModuleLoadingHandlers):
 * decodeReply resolves a server reference argument by requiring its module,
 * through globalThis.__next_require__ in Next's compiled React and through a
 * bare __webpack_require__ in the npm build. Both are process-wide, so, as in
 * Next, the page that ran last sets them; one build's moduleIds are the same
 * in every page. A __webpack_require__ something else defined is left alone.
 *
 * @param {unknown} mod the loaded page module
 */
export function installModuleLoading(mod) {
  const nextApp = pageExports(mod)?.["__next_app__"];
  const req = isRecord(nextApp) ? nextApp["require"] : undefined;
  if (!isCallable(req)) return;
  /** @type {Record<string, unknown>} */
  const g = globalThis;
  g["__next_require__"] = req;
  const current = g["__webpack_require__"];
  if (current === undefined || (isCallable(current) && installedWebpackRequires.has(current))) {
    g["__webpack_require__"] = req;
    installedWebpackRequires.add(req);
  }
}

/** @type {Promise<Record<string, unknown> | null> | null} */
let vendoredFlightServer = null;

/**
 * Load the vendored react-server-dom-webpack/server.edge build on first use
 * and cache the outcome (a missing or broken vendor build caches as null).
 * Loaded at request time, not at module scope: the first action request used
 * to race a module-scope import() and could fall back before it settled.
 *
 * @returns {Promise<Record<string, unknown> | null>}
 */
function loadVendoredFlightServer() {
  vendoredFlightServer ??= import("./vendor/react-server-dom-webpack/server.edge.mjs").then(
    (/** @type {unknown} */ v) => (isRecord(v) ? v : null),
    () => null,
  );
  return vendoredFlightServer;
}

/** @returns {Promise<FlightEncoder | null>} the vendored renderToReadableStream */
async function loadVendoredFlightEncoder() {
  const render = (await loadVendoredFlightServer())?.["renderToReadableStream"];
  return isCallable(render) ? render : null;
}

/** @returns {Promise<unknown>} a vendored createTemporaryReferenceSet(), or undefined */
async function loadVendoredTemporaryReferenceSet() {
  const create = (await loadVendoredFlightServer())?.["createTemporaryReferenceSet"];
  return isCallable(create) ? create() : undefined;
}

/** @returns {Promise<FormDecoder | null>} the vendored decodeAction / decodeFormState */
async function loadVendoredFormDecoder() {
  return formDecoderOf(await loadVendoredFlightServer());
}

/**
 * The form decoder a react-server-dom server build provides, or null when it
 * lacks decodeAction / decodeFormState (then handleFormAction rebuilds plain
 * calls itself).
 *
 * @param {Record<string, unknown> | null | undefined} server
 * @returns {FormDecoder | null}
 */
export function formDecoderOf(server) {
  const decodeAction = server?.["decodeAction"];
  const decodeFormState = server?.["decodeFormState"];
  if (!isCallable(decodeAction) || !isCallable(decodeFormState)) return null;
  return {
    decodeAction: (body, map) => decodeAction(body, map),
    decodeFormState: (result, body, map) => decodeFormState(result, body, map),
  };
}

/** @returns {Promise<ReplyDecoder | null>} the vendored decodeReply */
async function loadVendoredReplyDecoder() {
  const decode = (await loadVendoredFlightServer())?.["decodeReply"];
  return isCallable(decode) ? decode : null;
}

/**
 * Encode a reply model as one Flight row without React: Flight's model is
 * JSON, except that a string starting with "$" is escaped as "$$…", undefined
 * is "$undefined" and a bigint is "$n<digits>". Dates go out as their ISO
 * string (React would send "$D…"). Used only when no encoder is available;
 * Next's client rejects any action reply that is not text/x-component.
 *
 * @param {unknown} model
 * @returns {string}
 * @throws {TypeError} a value JSON cannot encode (a cycle)
 */
export function handEncodedFlight(model) {
  const json = JSON.stringify(model, (_key, /** @type {unknown} */ value) => {
    // Returned as is: JSON.stringify does not pass a replacer's result
    // through the replacer again, so "$@1" is not escaped.
    if (value === REJECTED_ROW_1) return "$@1";
    if (value === undefined) return "$undefined";
    if (typeof value === "bigint") return `$n${value.toString()}`;
    if (typeof value === "string" && value.startsWith("$")) return `$${value}`;
    return value;
  });
  return `0:${json}\n`;
}

/**
 * The digest of a Next control-flow error (notFound(), redirect() …), or
 * undefined for anything else.
 *
 * @param {unknown} err
 * @returns {string | undefined}
 */
function controlFlowDigestOrUndefined(err) {
  if (nextHttpErrorStatus(err) === null && !parseNextRedirect(err)) return undefined;
  return controlFlowDigest(err);
}

/**
 * The digest a control-flow error carries (its message in older builds).
 *
 * @param {unknown} err
 * @returns {string}
 */
function controlFlowDigest(err) {
  const digest = isRecord(err) ? err["digest"] : undefined;
  if (typeof digest === "string" && digest !== "") return digest;
  return err instanceof Error ? err.message : String(err);
}

// Stands for "a promise in row 1" in a hand-encoded reply model.
const REJECTED_ROW_1 = Symbol("rejected promise, row 1");

/**
 * handEncodedFlight for a reply whose `a` is a rejected promise: `a` points
 * at row 1 ("$@1"), and row 1 is the error row React writes for a rejection
 * in production, E{"digest":…}. Byte for byte what React's encoder writes.
 *
 * @param {{ a: unknown, f: string, n?: string }} model
 * @param {string} digest
 * @returns {string}
 */
function handEncodedRejectedFlight(model, digest) {
  return `${handEncodedFlight({ ...model, a: REJECTED_ROW_1 })}1:E${JSON.stringify({ digest })}\n`;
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
 * @param {unknown} [temporaryReferences] the set decodeReply filled
 * @returns {ReadableStream | null}
 */
export function encodeFlightReply(mod, result, clientModules = {}, fallbackEncoder = null, temporaryReferences) {
  const own = pageExports(mod)?.["renderToReadableStream"];
  const render = isCallable(own) ? own : fallbackEncoder;
  if (!render) return null;
  try {
    // onError's return value is the digest React sends for a rejected
    // promise or thrown error: Next's control-flow digests must reach the
    // client as is (production React sends nothing else).
    /** @type {{ onError: (err: unknown) => string | undefined, temporaryReferences?: unknown }} */
    const options = { onError: controlFlowDigestOrUndefined };
    if (temporaryReferences !== undefined) options.temporaryReferences = temporaryReferences;
    const stream = render(result === undefined ? null : result, clientModules, options);
    return stream instanceof ReadableStream ? stream : null;
  } catch {
    return null;
  }
}

/**
 * The `clientModules` bundler config of a client manifest record (see
 * clientManifestRecord, which unwraps the JSON module). Anything else
 * yields {}.
 *
 * @param {Record<string, unknown> | undefined} cm
 * @returns {ClientManifest}
 */
function clientModulesOf(cm) {
  const found = cm?.["clientModules"];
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
 * Next decodes a fetch action's body with React's decodeReply: a FormData
 * (multipart) or a string (text/plain) written by the client's encodeReply.
 * When `decodeReply` is given it does the same. Without it, fallbackReply
 * decodes the common encodeReply shapes; a form with no root field "0" (an
 * older or hand-written client) keeps the plain-object + $ACTION_ARG_ parse.
 *
 * Exported so the body-size cap can be tested directly — it is the DoS guard
 * on the action path, and exercising it through handleServerAction would mean
 * standing up a whole manifest + module loader.
 *
 * @param {Request} request
 * @param {ReplyDecoder | null} [decodeReply]  the vendored decodeReply, when present
 * @param {unknown} [temporaryReferences]  React's temporary reference set
 * @param {Record<string, unknown>} [serverModuleMap]  actionId → module, for
 *   server references passed as arguments (serverModuleMapFor). Null-prototype
 *   so React's `map[id]` never reaches Object.prototype.
 * @param {number} [limit]  the body limit in bytes (actionBodyLimit)
 * @returns {Promise<unknown[]>}
 * @throws {BodyTooLargeError} body over the limit
 * @throws {TypeError} unsupported Content-Type, or a body the form parser rejects
 * @throws {SyntaxError} malformed JSON body
 * @throws {RangeError} out-of-range $ACTION_ARG_ index, or a reply nested too deep
 */
export async function parseArgs(
  request,
  decodeReply = null,
  temporaryReferences,
  serverModuleMap = serverModuleMapFor(null),
  limit = DEFAULT_BODY_SIZE_LIMIT,
) {
  const contentType = mimeEssence(request.headers.get("content-type"));

  if (contentType === "multipart/form-data" || contentType === "application/x-www-form-urlencoded") {
    const form = await readBoundedForm(request, limit);
    // encodeReply always writes the root as field "0"; a form without it is an
    // older or hand-written client's plain form.
    if (!form.has("0")) return formDataToArgs(form);
    if (decodeReply) {
      const fields = await matchDecoderFieldPrefix(form, decodeReply);
      return asArgs(await decodeReply(fields, serverModuleMap, { temporaryReferences }));
    }
    return asArgs(fallbackReply(form.get("0"), form));
  }

  if (contentType === "application/json") {
    const text = await readBoundedText(request, limit);
    /** @type {unknown} */
    const parsed = JSON.parse(text);
    // Next encodes JSON-action bodies as an array of args.
    return asArgs(parsed);
  }

  if (contentType === "text/plain" || contentType === "") {
    const text = await readBoundedText(request, limit);
    if (!text) return [];
    if (decodeReply) return asArgs(await decodeReply(text, serverModuleMap, { temporaryReferences }));
    try {
      return asArgs(fallbackReply(text, null));
    } catch (err) {
      if (err instanceof RangeError) throw err;
      // Decode Flight-encoded stream arguments if present (e.g. 0:[arg1, arg2])
      const flightRow = /^0:(.*)$/m.exec(text)?.[1];
      if (flightRow !== undefined) {
        try {
          return asArgs(fallbackReply(flightRow, null));
        } catch {
          // Not JSON either: pass the raw text through below.
        }
      }
      return [text];
    }
  }

  throw new TypeError(`unsupported content-type for Server Action: ${contentType}`);
}

// ── FormData argument prefixes ──────────────────────────────────────────────
//
// encodeReply writes a FormData argument (outlined part <id>, referenced as
// "$K<hex id>") as one field per entry. React builds disagree on the field
// name: older ones (Next <= 16.0.11, 15.5 < 15.5.28) write "<id>_<name>",
// newer ones "_<id>_<name>", and each decodeReply reads only its own form. A
// client and decoder from different builds (Next's bundled client vs the
// react-server-dom-webpack the Worker vendored) decode the argument as an
// EMPTY FormData, with no error. The decoder's form is probed once and the
// client's fields are renamed to it. Stream arguments ("<id>" vs "S<id>"
// fields) cannot be renamed this way: their old names are indistinguishable
// from outlined parts.

/** @typedef {"old" | "new"} FieldPrefixStyle */

const OLD_PREFIX = /^(\d+)_/;
const NEW_PREFIX = /^_(\d+)_/;

/** @type {WeakMap<ReplyDecoder, Promise<FieldPrefixStyle | null>>} */
const decoderPrefixStyles = new WeakMap();

/**
 * Which field names `decodeReply` reads a FormData argument from, probed once
 * per decoder: "$K1" with an entry under each spelling. Null when it reads
 * neither (or fails): the body is then passed through untouched.
 *
 * @param {ReplyDecoder} decodeReply
 * @returns {Promise<FieldPrefixStyle | null>}
 */
function decoderPrefixStyle(decodeReply) {
  let style = decoderPrefixStyles.get(decodeReply);
  if (!style) {
    style = probeDecoderPrefix(decodeReply);
    decoderPrefixStyles.set(decodeReply, style);
  }
  return style;
}

/**
 * @param {ReplyDecoder} decodeReply
 * @returns {Promise<FieldPrefixStyle | null>}
 */
async function probeDecoderPrefix(decodeReply) {
  const probe = new FormData();
  probe.append("0", '"$K1"');
  probe.append("1_p", "old");
  probe.append("_1_p", "new");
  try {
    const decoded = await decodeReply(probe, {}, {});
    const got = decoded instanceof FormData ? decoded.get("p") : null;
    return got === "old" || got === "new" ? got : null;
  } catch {
    return null;
  }
}

/**
 * The prefix style the client wrote, from its field names, or null when the
 * body has no FormData argument.
 *
 * @param {FormData} form
 * @returns {FieldPrefixStyle | null}
 */
function clientPrefixStyle(form) {
  for (const key of form.keys()) {
    if (NEW_PREFIX.test(key)) return "new";
    if (OLD_PREFIX.test(key)) return "old";
  }
  return null;
}

/**
 * `form` with its FormData-argument fields renamed to the spelling
 * `decodeReply` reads (see the section comment); `form` itself when they
 * already match or either side is unknown.
 *
 * @param {FormData} form
 * @param {ReplyDecoder} decodeReply
 * @returns {Promise<FormData>}
 */
async function matchDecoderFieldPrefix(form, decodeReply) {
  const client = clientPrefixStyle(form);
  if (client === null) return form;
  const decoder = await decoderPrefixStyle(decodeReply);
  if (decoder === null || decoder === client) return form;
  const from = client === "old" ? OLD_PREFIX : NEW_PREFIX;
  const renamed = new FormData();
  for (const [key, value] of form) {
    const m = from.exec(key);
    const name = m ? (decoder === "new" ? `_${m[1] ?? ""}_` : `${m[1] ?? ""}_`) + key.slice(m[0].length) : key;
    renamed.append(name, value);
  }
  return renamed;
}

/**
 * Read a form body under the limit. request.formData() buffers the WHOLE
 * body with no cap — a large upload would exhaust the isolate, the exact DoS
 * the body limit exists to stop — so the body streams to the form parser
 * through a counter that fails the read once it passes the limit
 * (BodyTooLargeError). The bytes are read once and never joined into a
 * second copy: at the 32 MiB ceiling the parser's own buffer and the parsed
 * form are all that is held.
 *
 * @param {Request} request
 * @param {number} limit  bytes
 * @returns {Promise<FormData>}
 */
async function readBoundedForm(request, limit) {
  const headers = { "content-type": request.headers.get("content-type") ?? "" };
  checkDeclaredLength(request, limit);
  if (!request.body) return await new Response("", { headers }).formData();
  let total = 0;
  const counted = request.body.pipeThrough(
    new TransformStream({
      /**
       * @param {unknown} chunk
       * @param {TransformStreamDefaultController<Uint8Array>} controller
       */
      transform(chunk, controller) {
        if (!(chunk instanceof Uint8Array)) throw new TypeError("request body yielded a non-byte chunk");
        total += chunk.byteLength;
        if (total > limit) throw new BodyTooLargeError(total, limit);
        controller.enqueue(chunk);
      },
    }),
  );
  try {
    return await new Response(counted, { headers }).formData();
  } catch (err) {
    // The parser reports the stream's failure in its own words.
    if (total > limit) throw new BodyTooLargeError(total, limit);
    throw err;
  }
}

/**
 * A stream of already-read chunks, letting go of each as it is handed on,
 * so a parser reading it never needs them joined into one copy.
 *
 * @param {Uint8Array[]} chunks
 * @returns {ReadableStream<Uint8Array>}
 */
function chunkStream(chunks) {
  let next = 0;
  return new ReadableStream({
    pull(controller) {
      const chunk = chunks[next];
      if (chunk === undefined) {
        controller.close();
        return;
      }
      chunks[next++] = EMPTY_CHUNK;
      controller.enqueue(chunk);
    },
  });
}

const EMPTY_CHUNK = new Uint8Array(0);

// How deep fallbackReply follows outlined-part references ("$1" inside part
// 1…). A real reply nests a few levels.
const MAX_REPLY_DEPTH = 32;

// Total decoding work one reply may cost: JSON values revived plus FormData,
// Map and Set entries built. React's decodeReply caps a reply at the same
// 1e6 (arraySizeLimit). Each part is parsed once, so only references that
// copy (a FormData, Map or Set referenced many times) can approach it.
const MAX_REPLY_WORK = 1_000_000;

/** Marks an outlined part being decoded, to refuse a part that contains itself. */
/** Stands in for "$undefined" while a part parses: see fallbackReply's parseText. */
const UNDEFINED_SLOT = Symbol("undefined slot");

const PART_IN_PROGRESS = Symbol("part in progress");

/**
 * Decode an encodeReply payload without React. Handles what clients send for
 * ordinary arguments: JSON with "$"-prefixed escapes for "$" strings ($$),
 * undefined, Date ($D), bigint ($n), NaN/±Infinity/-0, FormData ($K<id>, its
 * fields prefixed "<id>_" by React in Next <= 16.3 and "_<id>_" in Next
 * 16.4), and, in a multipart body, outlined parts ($<id>), Map ($Q<id>), Set
 * ($W<id>) and Blob/File ($B<id>). Other references stay strings. React
 * writes part ids in hex and field prefixes in decimal.
 *
 * Every part is parsed at most once per request and shared, as React does,
 * and the total work is capped at MAX_REPLY_WORK: a body of parts that each
 * reference the next several times used to be re-parsed exponentially.
 *
 * @param {File | string | null} root  the root part (form field "0", or the text body)
 * @param {FormData | null} form  the multipart body; null for a text body
 * @returns {unknown}
 * @throws {SyntaxError} a part that is not JSON
 * @throws {RangeError} parts nested deeper than MAX_REPLY_DEPTH, a part that
 *   contains itself, or a reply over MAX_REPLY_WORK
 */
function fallbackReply(root, form) {
  let work = 0;
  /** @param {number} n */
  const spend = (n) => {
    work += n;
    if (work > MAX_REPLY_WORK) throw new RangeError("server action reply is too large to decode");
  };
  /** @type {Map<number, { value: unknown } | typeof PART_IN_PROGRESS>} */
  const parts = new Map();
  /** @type {Map<string, [string, FormValue][]> | null} */
  let fieldIndex = null;
  /** @type {Map<string, FormValue> | null} */
  let firstValues = null;

  /**
   * form.get(name), from an index of the form built on first use: FormData's
   * get scans every field, and a reply can name a part or Blob per value, so
   * looking each up in the form made a 1 MB body quadratic.
   *
   * @param {FormData} body
   * @param {string} name
   * @returns {FormValue | null}
   */
  const field = (body, name) => {
    if (!firstValues) {
      firstValues = new Map();
      for (const [key, value] of body) {
        spend(1);
        if (!firstValues.has(key)) firstValues.set(key, value);
      }
    }
    return firstValues.get(name) ?? null;
  };

  /**
   * @param {File | string | null} text
   * @param {number} depth
   * @returns {unknown}
   */
  const parseText = (text, depth) => {
    if (depth > MAX_REPLY_DEPTH) throw new RangeError("server action reply nests too deeply");
    if (typeof text !== "string") throw new SyntaxError("server action reply part is not text");
    /** @type {unknown} */
    const parsed = JSON.parse(text, (_key, /** @type {unknown} */ value) => {
      spend(1);
      if (typeof value === "string") return value === "$undefined" ? UNDEFINED_SLOT : revive(value, depth);
      if (Array.isArray(value)) {
        // React keeps an undefined element: fn(a, undefined, c) still has
        // three arguments. A reviver returning undefined would leave a hole.
        for (let i = 0; i < value.length; i++) if (value[i] === UNDEFINED_SLOT) value[i] = undefined;
      } else if (typeof value === "object" && value !== null) {
        // ...and drops an undefined property, as JSON.parse would.
        /** @type {Record<string, unknown>} */
        const record = /** @type {Record<string, unknown>} */ (value);
        for (const k of Object.keys(record)) if (record[k] === UNDEFINED_SLOT) Reflect.deleteProperty(record, k);
      }
      return value;
    });
    return parsed === UNDEFINED_SLOT ? undefined : parsed;
  };

  /**
   * @param {number} id
   * @param {number} depth  of the part referencing it
   * @returns {unknown}
   */
  const part = (id, depth) => {
    const seen = parts.get(id);
    if (seen === PART_IN_PROGRESS) throw new RangeError("server action reply part contains itself");
    if (seen) return seen.value;
    parts.set(id, PART_IN_PROGRESS);
    const value = parseText(form ? field(form, String(id)) : null, depth + 1);
    parts.set(id, { value });
    return value;
  };

  /**
   * The fields of FormData reference id, from an index of the whole form
   * built on first use: one pass, then each $K is a lookup.
   *
   * @param {FormData} body
   * @param {number} id
   * @returns {[string, FormValue][]}
   */
  const formFields = (body, id) => {
    if (!fieldIndex) {
      fieldIndex = new Map();
      for (const [key, value] of body) {
        spend(1);
        const prefix = /^_?\d+_/.exec(key)?.[0];
        if (prefix === undefined) continue;
        // "_1_" (Next 16.4) indexes as "_1", "1_" (Next <= 16.3) as "1".
        const ref = prefix.slice(0, -1);
        let list = fieldIndex.get(ref);
        if (!list) fieldIndex.set(ref, (list = []));
        list.push([key.slice(prefix.length), value]);
      }
    }
    return fieldIndex.get(`_${String(id)}`) ?? fieldIndex.get(String(id)) ?? [];
  };

  /**
   * @param {string} value
   * @param {number} depth
   * @returns {unknown}
   */
  const revive = (value, depth) => {
    if (!value.startsWith("$")) return value;
    switch (value) {
      case "$NaN":
        return NaN;
      case "$Infinity":
        return Infinity;
      case "$-Infinity":
        return -Infinity;
      case "$-0":
        return -0;
      default:
        break;
    }
    const tag = value[1] ?? "";
    const rest = value.slice(2);
    if (tag === "$") return value.slice(1);
    if (tag === "D") return new Date(rest);
    if (tag === "n" && /^-?\d+$/.test(rest)) return BigInt(rest);
    if (!form) return value;
    const id = /^[0-9a-f]+$/.test(rest) ? Number.parseInt(rest, 16) : NaN;
    if (tag === "K" && Number.isSafeInteger(id)) {
      const fields = formFields(form, id);
      spend(fields.length);
      const out = new FormData();
      for (const [k, v] of fields) out.append(k, v);
      return out;
    }
    if (tag === "B" && Number.isSafeInteger(id)) return field(form, String(id));
    if ((tag === "Q" || tag === "W") && Number.isSafeInteger(id)) {
      const entries = part(id, depth);
      if (!Array.isArray(entries)) return value;
      spend(entries.length);
      return tag === "Q" ? new Map(/** @type {[unknown, unknown][]} */ (entries)) : new Set(entries);
    }
    const outlined = /^[0-9a-f]+$/.test(value.slice(1)) ? Number.parseInt(value.slice(1), 16) : NaN;
    if (Number.isSafeInteger(outlined)) return part(outlined, depth);
    return value;
  };

  return parseText(root, 0);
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
 * limit.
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
 * @param {number} limit  bytes
 * @returns {Promise<Uint8Array>}
 */
async function readBoundedBody(request, limit) {
  checkDeclaredLength(request, limit);
  const body = await readBodyUpTo(request, limit);
  if (body.over) throw new BodyTooLargeError(body.total, limit);
  return joinChunks(body);
}

/**
 * Refuse a body whose declared Content-Length is over the limit before a
 * byte is read (see readBoundedBody).
 *
 * @param {Request} request
 * @param {number} limit  bytes
 */
function checkDeclaredLength(request, limit) {
  const declared = request.headers.get("content-length");
  if (declared === null || declared === "") return;
  const len = Number(declared);
  if (Number.isFinite(len) && len > limit) throw new BodyTooLargeError(len, limit);
}

/**
 * Stream the request body until it ends or passes limit, whichever comes
 * first. `over` says which; then `chunks` hold what was read (limit and at
 * most one chunk more) and the rest of the stream is cancelled.
 *
 * @param {Request} request
 * @param {number} limit  bytes
 * @returns {Promise<BodyChunks>}
 */
async function readBodyUpTo(request, limit) {
  /** @type {Uint8Array[]} */
  const chunks = [];
  if (!request.body) return { chunks, total: 0, over: false };

  const reader = request.body.getReader();
  let total = 0;
  let over = false;
  try {
    for (;;) {
      const step = await reader.read();
      if (step.done) break;
      const value = /** @type {unknown} */ (step.value);
      if (!(value instanceof Uint8Array)) {
        throw new TypeError("request body yielded a non-byte chunk");
      }
      total += value.byteLength;
      chunks.push(value);
      if (total > limit) {
        // Not awaited: on a clone() (one tee branch, as formActionId reads)
        // cancel settles only once the other branch is cancelled or read,
        // so awaiting it hung the request forever.
        void reader.cancel().catch(() => undefined);
        over = true;
        break;
      }
    }
  } finally {
    reader.releaseLock();
  }
  return { chunks, total, over };
}

/**
 * @param {BodyChunks} body
 * @returns {Uint8Array}
 */
function joinChunks({ chunks, total }) {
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
 * @param {number} limit  bytes
 * @returns {Promise<string>}
 */
async function readBoundedText(request, limit) {
  return new TextDecoder().decode(await readBoundedBody(request, limit));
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
 * Next's CSRF check (action-handler.js): the Origin's host must equal the
 * request's host, read as Next does (the first x-forwarded-host, else Host,
 * else the URL's), or be allowed by serverActions.allowedOrigins. Schemes are
 * not compared. An Origin that does not parse, or "null" (an opaque origin),
 * fails. A request with no Origin passes, as in Next: browsers send Origin on
 * every POST, so a request without one is a non-browser client, which carries
 * no victim's cookies; the CSRF a check could stop needs a browser. Refusing
 * it would only break the old browsers and privacy proxies that strip it.
 *
 * @param {Request} request
 * @param {unknown} allowedOrigins  manifest.serverActions.allowedOrigins
 * @returns {boolean}
 */
function csrfAllowed(request, allowedOrigins) {
  const origin = request.headers.get("origin");
  if (origin === null) return true;
  /** @type {string} */
  let originHost;
  if (origin === "null") {
    originHost = "null";
  } else {
    try {
      originHost = new URL(origin).host;
    } catch {
      return false;
    }
  }
  if (originHost === requestHost(request)) return true;
  const allowed = Array.isArray(allowedOrigins) ? allowedOrigins.filter((o) => typeof o === "string") : [];
  return isCsrfOriginAllowed(originHost, allowed);
}

/**
 * The host Next compares the Origin with (parseHostHeader): the first
 * x-forwarded-host value, else Host, else the request URL's host.
 *
 * @param {Request} request
 * @returns {string}
 */
function requestHost(request) {
  const forwarded = request.headers.get("x-forwarded-host")?.split(",")[0]?.trim();
  if (forwarded) return forwarded;
  const host = request.headers.get("host");
  if (host) return host;
  return new URL(request.url).host;
}

/**
 * ASCII lower-casing, as Next's csrf-protection.js does for DNS names.
 *
 * @param {string} s
 * @returns {string}
 */
function asciiLower(s) {
  return s.replace(/[A-Z]/g, (c) => c.toLowerCase());
}

/**
 * Next's matchWildcardDomain: "*" matches one non-empty label, "**" (last
 * pattern label only) one or more; a bare "*" or "**" matches nothing.
 *
 * @param {string} domain
 * @param {string} pattern
 * @returns {boolean}
 */
function matchWildcardDomain(domain, pattern) {
  const domainParts = asciiLower(domain).split(".");
  const patternParts = asciiLower(pattern).split(".");
  if (domainParts.length < patternParts.length) return false;
  if (patternParts.length === 1 && (patternParts[0] === "*" || patternParts[0] === "**")) return false;
  while (patternParts.length > 0) {
    const patternPart = patternParts.pop();
    const domainPart = domainParts.pop();
    switch (patternPart) {
      case "":
        return false;
      case "*":
        if (!domainPart) return false;
        continue;
      case "**":
        if (patternParts.length > 0) return false;
        return domainPart !== undefined;
      default:
        if (domainPart !== patternPart) return false;
    }
  }
  return domainParts.length === 0;
}

/**
 * Next's isCsrfOriginAllowed (server/app-render/csrf-protection.js): the
 * origin host equals an allowed origin, case-insensitively, or matches it as
 * a wildcard domain.
 *
 * @param {string} originDomain
 * @param {string[]} [allowedOrigins]
 * @returns {boolean}
 */
export function isCsrfOriginAllowed(originDomain, allowedOrigins = []) {
  const origin = asciiLower(originDomain);
  return allowedOrigins.some((allowed) => {
    if (!allowed) return false;
    return asciiLower(allowed) === origin || matchWildcardDomain(originDomain, allowed);
  });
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
  // Exactly "text/plain": Next's client shows the body of a >= 400 reply only
  // when contentType === 'text/plain' (server-action-reducer); with a charset
  // parameter the user sees "An unexpected response was received from the
  // server." instead. fetch's .text() decodes UTF-8 either way.
  return new Response(message, {
    status,
    headers: { "content-type": "text/plain", "cache-control": "no-store" },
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
 * What an action changed that the client must refetch for.
 * @param {ActionRequestContext} reqCtx
 * @returns {{ data: boolean, cookies: boolean, any: boolean }}
 */
function revalidation(reqCtx) {
  const data = (reqCtx.revalidatedPaths ?? []).length > 0 || (reqCtx.revalidatedTags ?? []).length > 0;
  const cookies = reqCtx.setCookies.length > 0;
  return { data, cookies, any: data || cookies };
}

/**
 * @param {Headers} headers
 * @param {ActionRequestContext} reqCtx
 * @param {"kind" | "legacy" | "unknown"} protocol  see actionReplyProtocol
 */
function applyRevalidationHeaders(headers, reqCtx, protocol) {
  applyContextHeaders(headers, reqCtx);
  const paths = reqCtx.revalidatedPaths ?? [];
  const tags = reqCtx.revalidatedTags ?? [];
  const changed = revalidation(reqCtx);
  if (changed.any) {
    // What Next's client reads: [paths, tag or path revalidated, cookies changed].
    // Next itself sends no paths (revalidatePath is a tag underneath).
    // Next >= 16.1: ActionDidRevalidateStaticAndDynamic (1), a soft refresh.
    // Older clients read [paths, tagOrPathRevalidated, cookieChanged].
    headers.set(
      "x-action-revalidated",
      protocol === "kind" ? "1" : JSON.stringify([[], changed.data ? 1 : 0, changed.cookies ? 1 : 0]),
    );
  }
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
