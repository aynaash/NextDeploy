// @ts-check
// React Server Components rendering.
//
// Bridge from a compiled Next App Router page to a streaming HTML Response.
// Delegates Flight encoding to the vendored react-server-dom-webpack bundle
// (see runtime/vendor/README.md for the vendoring contract).
//
// Pipeline:
//   1. Flag PPR routes for dynamic streaming SSR fallback (M3) instead of 501.
//   2. Load the page module, its layout chain, and its client manifest
//      in parallel.
//   3. Compose layouts root → leaf → page.
//   4. Pass composed tree + clientModules to renderToReadableStream.
//   5. Hand the Flight stream to ssr.mjs, which renders it to real HTML and
//      inlines the same payload as self.__next_f so the browser can hydrate.
//   6. Emit the response with context-propagated headers/cookies.
//
// Scope intentionally narrow:
//   - Layouts are assumed to be plain React components taking { children }.
//     Suspense boundaries and loading.js interleave come with proper
//     streaming protocol work.
//   - Client manifest is passed verbatim as Flight's bundlerConfig.
//     `clientModules` is the shape Next emits; renderToReadableStream
//     consumes it directly.
//   - When the vendored SSR builds are absent (a bundle compiled before SSR
//     vendoring landed), step 5 degrades to the original Flight-only shell:
//     a blank but non-erroring page, same as the previous behaviour.

import { runWithContext, createRequestContext } from "./context.mjs";
import { serverError, nextHttpErrorStatus, parseNextRedirect } from "./errors.mjs";
import { syncCompatPromise, searchParamsRecord } from "./route_match.mjs";
import {
  renderToHtml,
  buildSSRManifest,
  bootstrapScriptURLs,
  stylesheetLinkTags,
  ssrLoadFailure,
  loadSSRDeps,
  escapeAttr,
  nonceAttribute,
  createFlightInliner,
  quietCancel,
  FLIGHT_INIT,
} from "./ssr.mjs";
import { resolveMetadata, renderMetadataTags } from "./metadata.mjs";
import { registerRouteClientManifest, clientManifestRecord, appRouteKey } from "./action_manifests.mjs";

/**
 * @typedef {import("./vendor/react-server-dom-webpack/server.edge.mjs").ClientManifest} ClientManifest
 * @typedef {Pick<typeof import("./vendor/react-server-dom-webpack/server.edge.mjs"), "renderToReadableStream">} FlightServer
 * @typedef {{ server: FlightServer, error?: undefined } | { server?: undefined, error: unknown }} FlightServerLoad
 * @typedef {import("./ssr.mjs").SSRDeps} SSRDeps
 * @typedef {Record<string, unknown>} Env  Worker env bindings (opaque here).
 * @typedef {{ waitUntil(promise: Promise<unknown>): void }} WaitUntilCtx
 * @typedef {() => Promise<unknown>} ModuleLoader
 * @typedef {{
 *   ppr?: boolean,
 *   compiled?: string,
 *   load: ModuleLoader,
 *   loadClientManifest?: ModuleLoader | null,
 *   loadLayouts?: ModuleLoader[],
 *   bootstrap?: string[],
 *   css?: string[],
 *   route?: string,
 * }} RSCEntry  A dispatch-table entry, as dispatch.go renderEntryFields emits it.
 *   route is a dynamic entry's pattern ("/blog/[slug]"); static entries have none.
 * @typedef {{ params?: import("./route_match.mjs").RouteParams | null | undefined }} RouteCtx
 * @typedef {{ assetPrefix?: unknown, basePath?: unknown, rootMainFiles?: unknown }} RuntimeManifest
 *   The runtime manifest fields used here. JSON, so each is checked before use.
 * @typedef {(props: Record<string, unknown>) => unknown} Component
 * @typedef {{
 *   responseHeaders: Headers,
 *   setCookies: string[],
 *   nonce?: string | undefined,
 *   abortSignal?: AbortSignal | undefined,
 * }} RSCRequestContext  The parts of context.mjs's RequestContext used here.
 * @typedef {{
 *   loadFlightServer?: () => Promise<FlightServerLoad>,
 *   loadSSRDeps?: () => Promise<SSRDeps | null>,
 *   formState?: unknown,
 * }} RenderDeps  Where the vendored React builds come from; tests inject fakes.
 *   formState: React's formState after a no-JS form action (see
 *   renderWithFormState); null or absent for any other render.
 */

/**
 * The formState each page render after a no-JS form action carries, by its
 * request: the dispatcher's action entry renders the page through the usual
 * routing, which hands renderRSC that same Request.
 * @type {WeakMap<Request, unknown>}
 */
const actionFormState = new WeakMap();

/**
 * Mark request as the page render after a no-JS form action, so renderRSC
 * renders with React's formState (useActionState's result), as Next does.
 *
 * @param {Request} request
 * @param {unknown} formState
 * @returns {Request} request
 */
export function renderWithFormState(request, formState) {
  if (formState !== null && formState !== undefined) actionFormState.set(request, formState);
  return request;
}

/**
 * @param {unknown} v
 * @returns {v is Record<string, unknown>}
 */
function isRecord(v) {
  return (typeof v === "object" || typeof v === "function") && v !== null;
}

/**
 * @param {unknown} v
 * @returns {v is Component}
 */
function isComponent(v) {
  return typeof v === "function";
}

/**
 * @param {unknown} v
 * @returns {v is FlightServer}
 */
function isFlightServer(v) {
  return isRecord(v) && typeof v["renderToReadableStream"] === "function";
}

/**
 * @param {unknown} v
 * @returns {v is () => unknown}
 */
function isLoader(v) {
  return typeof v === "function";
}

/**
 * The first truthy value, like `a || b || c` over unknown module shapes.
 *
 * @param {...unknown} values
 * @returns {unknown}
 */
function firstTruthy(...values) {
  return values.find(Boolean);
}

/**
 * @param {unknown} err
 * @returns {string}
 */
function errorText(err) {
  return err instanceof Error ? err.stack ?? err.message : String(err);
}

// Per-isolate cache of the vendored Flight server (or of the failure to load
// it). Module objects only, never request data.
/** @type {FlightServerLoad | null} */
let vendored = null;

/**
 * Import the vendored Flight server on first use (never at module scope:
 * workerd forbids I/O there) and cache the outcome either way.
 *
 * @returns {Promise<FlightServerLoad>}
 */
async function loadVendored() {
  if (vendored) return vendored;
  try {
    /** @type {unknown} */
    const mod = await import("./vendor/react-server-dom-webpack/server.edge.mjs");
    vendored = isFlightServer(mod)
      ? { server: mod }
      : { error: new TypeError("vendored react-server-dom-webpack/server.edge exports no renderToReadableStream") };
  } catch (err) {
    vendored = { error: err };
  }
  return vendored;
}

/**
 * Render a Server Component page module to a streaming Response.
 *
 * @param {RSCEntry} entry  dispatch-table entry with load, loadLayouts, loadClientManifest, ppr
 * @param {Request} request
 * @param {Env} env
 * @param {WaitUntilCtx | null | undefined} ctx
 * @param {RouteCtx} routeCtx
 * @param {RuntimeManifest | null} [manifest]  runtime manifest; supplies
 *   assetPrefix/basePath so hydration script URLs match where the client
 *   chunks were actually uploaded.
 * @param {RenderDeps} [deps]
 * @returns {Promise<Response>}
 */
export async function renderRSC(entry, request, env, ctx, routeCtx, manifest, deps = {}) {
  // Next's client navigates by fetching the page as Flight in its router
  // format (RSC: 1). This engine's Flight payload is the plain React tree,
  // not that format, so it answers with an empty 204: Next's client treats
  // any non-Flight answer as "do an MPA navigation", and an empty one costs
  // no render. See isRSCNavigation.
  if (isRSCNavigation(request)) return rscNavigationFallback();

  const isPPRFallback = Boolean(entry.ppr);
  const loadFlightServer = deps.loadFlightServer ?? loadVendored;
  const basePath = typeof manifest?.basePath === "string" ? manifest.basePath : undefined;

  let url = new URL(request.url);
  const rawParams = encodedParams(routeCtx.params ?? {});
  const reqCtx = createRequestContext(request, env, url, rawParams, ctx);

  return await runWithContext(reqCtx, async () => {
    const flight = await loadFlightServer();
    if (!flight.server) {
      return vendorMissingResponse(flight.error);
    }

    // Load module + layouts + client manifest in parallel.
    const loadLayouts = Array.isArray(entry.loadLayouts) ? entry.loadLayouts : [];
    /** @type {unknown[]} */
    const [pageModule, clientManifest, ...layoutModules] = await Promise.all([
      entry.load(),
      entry.loadClientManifest ? entry.loadClientManifest() : Promise.resolve(null),
      ...loadLayouts.map((fn) => fn()),
    ]);

    // A closure-bound inline action on this page encrypts its captured values
    // during this render; Next's encryption reads the client manifest from its
    // manifests singleton. Keyed by route pattern: a dynamic entry carries it,
    // a static route's pattern is its own path.
    const routePattern = typeof entry.route === "string" ? entry.route : appRouteKey(url.pathname, basePath);
    registerRouteClientManifest(routePattern, clientManifestRecord(clientManifest));

    const PageComponent = await resolveComponent(pageModule);
    if (!PageComponent || !isRecord(pageModule)) {
      return new Response(describeMissingComponent(pageModule, entry), {
        status: 500,
        headers: { "content-type": "text/plain; charset=utf-8" },
      });
    }

    // `export const dynamic = "force-static"`: Next renders the page as
    // static, with searchParams {} and empty headers() / cookies(), so
    // nothing of one visitor's request can end up in HTML others are served.
    // The render's context gets a bare GET of the path instead.
    if ((await segmentDynamic(pageModule, layoutModules)) === "force-static") {
      url = new URL(url.pathname, url.origin);
      reqCtx.request = new Request(url, { method: "GET" });
      reqCtx.url = url;
    }

    // Next 15 passes params/searchParams as Promises; older pages read them
    // synchronously. A Promise that also carries the values serves both, minus
    // the names React's thenable protocol reads (see syncCompatPromise).
    const params = syncCompatPromise(rawParams);
    const searchParams = syncCompatPromise(searchParamsRecord(url.searchParams));

    // Build the rendering tree — layouts wrap the page, root-first.
    const treeProps = { params, searchParams };
    /** @type {unknown} */
    let tree;
    try {
      /** @type {Component[]} */
      let layouts = [];
      if (layoutModules.length > 0) {
        for (const m of layoutModules) {
          const comp = await resolveComponent(m);
          if (comp) layouts.push(comp);
        }
      } else {
        const routeModule = pageModule["routeModule"];
        const routeUserland = isRecord(routeModule) ? routeModule["userland"] : undefined;
        const rootTree = firstTruthy(pageModule["tree"], isRecord(routeUserland) ? routeUserland["loaderTree"] : undefined);
        if (rootTree) {
          layouts = await extractLayoutsFromTree(rootTree);
        }
      }
      tree = await buildLayoutTree(layouts, PageComponent, treeProps);
    } catch (err) {
      const special = nextControlFlowResponse(err, { basePath, reqCtx });
      if (special) return special;
      return serverError(err, "nextcompile layout composition");
    }

    // Pull the bundlerConfig out of the client manifest. Next emits it as
    // `.default.clientModules` for bundler consumption; some minors use
    // top-level `.clientModules`. Try both.
    // Next's own build output; React reads it per client reference, so only
    // the container shape is checked here.
    const bundlerConfig = /** @type {ClientManifest} */ (clientModulesOf(clientManifest));

    // notFound()/redirect()/forbidden() thrown by a nested component reach
    // Flight's onError, not this function. The first one is kept: if it
    // arrived before the HTML shell is ready, the status can still change.
    /** @type {{ error: unknown } | null} */
    let controlFlow = null;
    /** @param {unknown} error */
    const onError = (error) => {
      if (controlFlow === null && nextControlFlowResponse(error) !== null) controlFlow = { error };
      // Next sends a control-flow error's digest to the client as is.
      const digest = isRecord(error) ? error["digest"] : undefined;
      return typeof digest === "string" ? digest : undefined;
    };

    /** @type {ReadableStream<Uint8Array>} */
    let flightStream;
    try {
      flightStream = flight.server.renderToReadableStream(tree, bundlerConfig, { onError });
    } catch (err) {
      return serverError(err, "nextcompile RSC render");
    }

    // Resolve `metadata` / `generateMetadata` across the same chain we just
    // rendered. Next does this inside app-render, which we bypass — without it
    // the page ships with no <title> or Open Graph tags whatsoever.
    let metaMarkup = "";
    try {
      const pageUserland = userlandOf(pageModule) ?? pageModule;
      const chain = [...layoutModules, pageUserland];
      metaMarkup = renderMetadataTags(await resolveMetadata(chain, treeProps));
    } catch (err) {
      // notFound() / redirect() in generateMetadata decide the response, as
      // in Next; the Flight render already started is dropped.
      const special = nextControlFlowResponse(err, { basePath, reqCtx });
      if (special) {
        flightStream.cancel(err).catch(() => undefined);
        return special;
      }
      console.error("[nextcompile metadata]", errorText(err));
    }

    // Layer 2 — SSR. Renders the Flight stream to HTML and inlines the same
    // payload as self.__next_f so Next's own client runtime can hydrate it.
    const htmlStream = await renderHtmlOrShell(
      flightStream,
      entry,
      clientManifest,
      manifest,
      reqCtx,
      metaMarkup,
      deps.loadSSRDeps ?? loadSSRDeps,
      () => controlFlow !== null,
      deps.formState ?? actionFormState.get(request) ?? null,
    );

    // The shell is ready: a control-flow throw seen by now decides the status,
    // as in Next. One that arrives later (inside a Suspense boundary, after
    // the shell streamed) cannot change a status already sent.
    const shellControlFlow = /** @type {{ error: unknown } | null} */ (controlFlow);
    if (shellControlFlow) {
      const special = nextControlFlowResponse(shellControlFlow.error, { basePath, reqCtx });
      if (special) {
        quietCancel(htmlStream);
        return special;
      }
    }

    const respHeaders = new Headers(reqCtx.responseHeaders);
    respHeaders.set("content-type", "text/html; charset=utf-8");
    appendVary(respHeaders, RSC_VARY);
    if (!respHeaders.has("cache-control")) {
      respHeaders.set("cache-control", "private, no-cache, no-store, must-revalidate");
    }
    for (const cookie of reqCtx.setCookies) {
      respHeaders.append("set-cookie", cookie);
    }
    if (isPPRFallback) {
      respHeaders.set("x-nextcompile-ppr", "dynamic-streaming-fallback");
    }

    return new Response(htmlStream, { status: 200, headers: respHeaders });
  });
}

// The request headers a page response depends on, as Next sets them: a
// cache must not hand the HTML to a router fetch or the reverse.
const RSC_VARY = "RSC, Next-Router-State-Tree, Next-Router-Prefetch, Next-Router-Segment-Prefetch";

/**
 * Add values to a Vary header without dropping what is there.
 *
 * @param {Headers} headers
 * @param {string} values
 */
function appendVary(headers, values) {
  const existing = headers.get("vary");
  headers.set("vary", existing ? `${existing}, ${values}` : values);
}

/**
 * True for Next's client-router fetches of a page: a navigation or prefetch,
 * which always carries the header RSC: 1. The _rsc parameter alone does not
 * count, as in Next (base-server decides by the header): it is only a
 * cache-busting key, and a shared or bookmarked URL that kept it is a document
 * request. Only GET and HEAD: Server Action POSTs are routed before pages.
 *
 * @param {Request} request
 * @returns {boolean}
 */
export function isRSCNavigation(request) {
  if (request.method !== "GET" && request.method !== "HEAD") return false;
  return request.headers.get("rsc") === "1";
}

/**
 * The answer to an RSC navigation: empty, uncacheable, varying on the router
 * headers. Next 16.0 to 16.4 (fetchServerResponse) turn a response that is
 * not text/x-component, or has no body, into an MPA navigation to the same
 * URL with _rsc stripped, so the user gets the page by one full load.
 *
 * @returns {Response}
 */
function rscNavigationFallback() {
  const headers = new Headers({ "cache-control": "private, no-cache, no-store, must-revalidate" });
  appendVary(headers, RSC_VARY);
  return new Response(null, { status: 204, headers });
}

/**
 * Map Next's control-flow throws (notFound(), forbidden(), unauthorized(),
 * redirect()) to the response they mean. Next identifies them by the error's
 * `digest` ("NEXT_HTTP_ERROR_FALLBACK;404", "NEXT_REDIRECT;<type>;<url>;<status>;").
 *
 * The cookies and headers the render set (reqCtx) still apply, as in Next. A
 * redirect's Location is the target as Next's app-render sends it: a path
 * ("/login") gets the basePath (addPathPrefix) and stays relative, an
 * absolute URL is left alone. Never resolved against the request's origin:
 * a regenerated page's redirect is stored and served to every visitor, and
 * the origin one visitor reached the Worker by (a workers.dev host) is not
 * everyone's.
 *
 * @param {unknown} err
 * @param {{ basePath?: string | undefined, reqCtx?: Pick<RSCRequestContext, "responseHeaders" | "setCookies"> }} [opts]
 * @returns {Response | null} null when err is an ordinary error
 */
export function nextControlFlowResponse(err, { basePath, reqCtx } = {}) {
  /** @type {Response} */
  let res;
  const status = nextHttpErrorStatus(err);
  if (status !== null) {
    const title = status === 404 ? "404 Not Found" : status === 403 ? "403 Forbidden" : "401 Unauthorized";
    res = new Response(`<!DOCTYPE html><html><head><title>${title}</title></head><body><h1>${title}</h1></body></html>`, {
      status,
      headers: { "content-type": "text/html; charset=utf-8", "cache-control": "private, no-cache, no-store, must-revalidate" },
    });
  } else {
    const redirect = parseNextRedirect(err);
    if (!redirect) return null;
    const target = redirect.url || "/";
    const location = basePath && target.startsWith("/") ? basePath + target : target;
    // parseNextRedirect maps any status a redirect may not have to 307,
    // which used to turn a redirect() with an odd status into a 500.
    res = new Response(null, { status: redirect.status, headers: { location: headerValue(location) } });
  }
  if (reqCtx) {
    for (const [k, v] of reqCtx.responseHeaders) {
      if (k !== "content-type" && k !== "location") res.headers.set(k, v);
    }
    for (const cookie of reqCtx.setCookies) res.headers.append("set-cookie", cookie);
  }
  return res;
}

/**
 * An App Router page's params as Next hands them to the page, its layouts and
 * generateMetadata: each value, and each catch-all element, percent-encoded
 * with encodeURIComponent (get-dynamic-param.js getParamValue). The route
 * matcher decodes segments ("/g/caf%C3%A9" is "café"); Next's page sees
 * "caf%C3%A9", "/docs/%25" is ["%25"] and "/x+y" is "x%2By". Route handlers
 * and Pages Router pages get the decoded values, as in Next.
 * @param {Record<string, string | string[]>} params
 * @returns {Record<string, string | string[]>}
 */
function encodedParams(params) {
  /** @type {Record<string, string | string[]>} */
  const out = {};
  for (const [name, value] of Object.entries(params)) {
    out[name] = typeof value === "string" ? encodeURIComponent(value) : value.map((v) => encodeURIComponent(v));
  }
  return out;
}

/**
 * A redirect target as a header value: printable ASCII as is (Next sends
 * the target unchanged), any other byte percent-encoded so the header can be
 * set at all.
 * @param {string} s
 * @returns {string}
 */
function headerValue(s) {
  if (/^[\x20-\x7e]*$/.test(s)) return s;
  let out = "";
  for (const b of new TextEncoder().encode(s)) {
    out += b >= 0x20 && b <= 0x7e && b !== 0x25 ? String.fromCharCode(b) : `%${b.toString(16).toUpperCase().padStart(2, "0")}`;
  }
  return out;
}

/**
 * @param {Record<string, unknown>} mod
 * @returns {Record<string, unknown> | undefined}
 */
function userlandOf(mod) {
  const routeModule = mod["routeModule"];
  const fromRouteModule = isRecord(routeModule) ? routeModule["userland"] : undefined;
  if (isRecord(fromRouteModule)) return fromRouteModule;
  const own = mod["userland"];
  return isRecord(own) ? own : undefined;
}

/**
 * The route segment config `dynamic` that applies to a page: each segment
 * that exports one overrides the segments above it (Next's
 * create-component-tree), so the last one, root layout → page, wins. The
 * segments are the dispatch entry's layout modules or, for a compiled
 * page.js, the loader tree's layouts and page; then the page module itself.
 *
 * @param {Record<string, unknown>} pageModule
 * @param {readonly unknown[]} layoutModules
 * @returns {Promise<string | undefined>}
 */
async function segmentDynamic(pageModule, layoutModules) {
  const routeModule = pageModule["routeModule"];
  const routeUserland = isRecord(routeModule) ? routeModule["userland"] : undefined;
  const tree = firstTruthy(pageModule["tree"], isRecord(routeUserland) ? routeUserland["loaderTree"] : undefined);
  const segments = [...layoutModules, ...(tree ? await treeSegmentModules(tree) : []), pageModule, userlandOf(pageModule)];
  /** @type {string | undefined} */
  let dynamic;
  for (const mod of segments) {
    const value = isRecord(mod) ? mod["dynamic"] : undefined;
    if (typeof value === "string") dynamic = value;
  }
  return dynamic;
}

/**
 * The modules along a loader tree's path to its page, root → leaf: each
 * node's layout, then the page (the same page extractComponentFromTree
 * renders). Empty when the tree has no page.
 *
 * @param {unknown} tree
 * @returns {Promise<unknown[]>}
 */
async function treeSegmentModules(tree) {
  const node = treeNode(tree);
  if (!node) return [];
  const layout = await loadTreeModule(node.components?.["layout"]);
  const own = layout === undefined ? [] : [layout];
  const page = node.components?.["page"];
  if (page) {
    const mod = await loadTreeModule(page);
    if (mod !== undefined) return [...own, mod];
  }
  for (const sub of node.parallel) {
    const below = await treeSegmentModules(sub);
    if (below.length > 0) return [...own, ...below];
  }
  return [];
}

/**
 * The module a loader-tree slot's loader yields; undefined for an empty
 * slot or a loader that throws.
 *
 * @param {unknown} entry a tree component slot: a loader or [loader, path]
 * @returns {Promise<unknown>}
 */
async function loadTreeModule(entry) {
  const loader = Array.isArray(entry) ? /** @type {unknown[]} */ (entry)[0] : entry;
  if (!isLoader(loader)) return undefined;
  try {
    return await loader();
  } catch {
    return undefined;
  }
}

/**
 * The `clientModules` map of an imported client manifest JSON module (nested
 * under `.default` for import(), top level for require()), or {}.
 *
 * @param {unknown} cm
 * @returns {Record<string, unknown>}
 */
function clientModulesOf(cm) {
  if (!isRecord(cm)) return {};
  const d = cm["default"];
  const fromDefault = isRecord(d) ? d["clientModules"] : undefined;
  const found = isRecord(fromDefault) ? fromDefault : cm["clientModules"];
  return isRecord(found) ? found : {};
}

/**
 * Pick the React component out of a compiled Next page module. Next
 * commonly puts it on default; some legacy emits use `Page`. Production
 * route modules put it on routeModule.userland.default or inside tree.
 *
 * @param {unknown} mod
 * @returns {Promise<Component | undefined>}
 */
export async function resolveComponent(mod) {
  if (isComponent(mod)) return mod;
  if (!isRecord(mod)) return undefined;
  const direct = componentOn(mod);
  if (direct) return direct;

  // Next's internal route module userland export.
  const routeModule = mod["routeModule"];
  const definition = isRecord(routeModule) ? routeModule["definition"] : undefined;
  const userland = firstTruthy(
    isRecord(routeModule) ? routeModule["userland"] : undefined,
    isRecord(definition) ? definition["userland"] : undefined,
    mod["userland"],
  );
  if (isComponent(userland)) return userland;
  if (isRecord(userland)) {
    const fromUserland = componentOn(userland);
    if (fromUserland) return fromUserland;
  }

  // Next's recursive App Router tree layout representation.
  const routeUserland = isRecord(routeModule) ? routeModule["userland"] : undefined;
  const tree = firstTruthy(mod["tree"], isRecord(routeUserland) ? routeUserland["loaderTree"] : undefined);
  if (tree) {
    return extractComponentFromTree(tree);
  }

  return undefined;
}

/**
 * @param {Record<string, unknown>} obj
 * @returns {Component | undefined}
 */
function componentOn(obj) {
  for (const key of ["default", "Page", "Component"]) {
    const v = obj[key];
    if (isComponent(v)) return v;
  }
  return undefined;
}

/**
 * Call a loader-tree loader and pick the component out of what it yields.
 *
 * @param {unknown} entry a tree component slot: a loader or [loader, path]
 * @param {readonly string[]} keys export names to try on a module result
 * @returns {Promise<Component | undefined>}
 */
async function loadTreeComponent(entry, keys) {
  const loader = Array.isArray(entry) ? /** @type {unknown[]} */ (entry)[0] : entry;
  if (!isLoader(loader)) return undefined;
  try {
    /** @type {unknown} */
    const res = await loader();
    if (isComponent(res)) return res;
    if (isRecord(res)) {
      for (const key of keys) {
        const v = res[key];
        if (isComponent(v)) return v;
      }
    }
  } catch {
    // A loader that throws contributes nothing; the caller keeps looking.
  }
  return undefined;
}

/**
 * Children of a loader-tree node: `[segment, parallelRoutes, components]`.
 *
 * @param {unknown} node
 * @returns {{ components: Record<string, unknown> | undefined, parallel: unknown[] } | undefined}
 */
function treeNode(node) {
  if (!Array.isArray(node)) return undefined;
  /** @type {unknown[]} */
  const parts = node;
  const components = parts[2];
  const parallel = parts[1];
  return {
    components: isRecord(components) ? components : undefined,
    parallel: isRecord(parallel) ? Object.values(parallel) : [],
  };
}

/**
 * @param {unknown} tree
 * @returns {Promise<Component | undefined>}
 */
async function extractComponentFromTree(tree) {
  const node = treeNode(tree);
  if (!node) return undefined;
  const page = node.components?.["page"];
  if (page) {
    const found = await loadTreeComponent(page, ["default", "Page"]);
    if (found) return found;
  }
  for (const sub of node.parallel) {
    const found = await extractComponentFromTree(sub);
    if (found) return found;
  }
  return undefined;
}

/**
 * Collect layout components from a loader tree, root → leaf.
 *
 * @param {unknown} t
 * @returns {Promise<Component[]>}
 */
async function extractLayoutsFromTree(t) {
  /** @type {Component[]} */
  const layouts = [];
  /** @param {unknown} n */
  async function walk(n) {
    const node = treeNode(n);
    if (!node) return;
    const layout = node.components?.["layout"];
    if (layout) {
      const comp = await loadTreeComponent(layout, ["default"]);
      if (comp) layouts.push(comp);
    }
    for (const sub of node.parallel) {
      await walk(sub);
    }
  }
  await walk(t);
  return layouts;
}

/**
 * Explain a module that carried no renderable component.
 *
 * This is the single most likely first failure of the whole RSC path, so the
 * message earns its length. `resolveComponent` expects a plain component on
 * `default`; a production `next build` may instead emit Next's internal route
 * module (`routeModule` / `tree` / `pages`), which this renderer does not know
 * how to drive. Detecting that shape specifically turns a generic 500 into an
 * actionable one, rather than leaving someone to guess from a key list.
 *
 * @param {unknown} mod
 * @param {{ compiled?: string | undefined } | null | undefined} entry
 * @returns {string}
 */
export function describeMissingComponent(mod, entry) {
  const keys = isRecord(mod) ? Object.keys(mod) : [];
  const nextInternals = ["routeModule", "tree", "pages", "workAsyncStorage", "handler"].filter(
    (k) => keys.includes(k),
  );

  let body =
    "nextcompile: page module exported no renderable component.\n\n" +
    `Route:    ${entry?.compiled ?? "(unknown)"}\n` +
    `Exports:  ${keys.length ? keys.join(", ") : "(none)"}\n\n`;

  if (nextInternals.length > 0) {
    body +=
      "This module is Next's INTERNAL route module (found: " +
      nextInternals.join(", ") +
      "), not a\n" +
      "plain component. nextcompile's renderer composes layouts itself and needs a\n" +
      "component on `default`; it cannot drive Next's route module yet.\n\n" +
      "This is a known architectural gap, not a misconfiguration — see\n" +
      "CLOUDFLARE_PARITY.md.\n";
  } else {
    body +=
      "Expected a component on `default` (or `Page` / `Component`).\n" +
      "If this page renders in `next dev`, the compiled output shape differs from\n" +
      "what this renderer assumes — report the export list above.\n";
  }
  return body;
}

/**
 * Compose layouts around the page. Layouts are applied root → leaf so that
 * the root layout is outermost in the final tree.
 *
 * Each compiled layout exports a component that takes { children }. We
 * invoke them as functions (not JSX) because this runtime doesn't depend
 * on JSX syntax at module top level.
 *
 * @param {readonly Component[]} layouts root → leaf
 * @param {Component} PageComponent
 * @param {Record<string, unknown>} props
 * @returns {Promise<unknown>}
 */
async function buildLayoutTree(layouts, PageComponent, props) {
  /** @type {unknown} */
  let node = await PageComponent(props);
  // Apply layouts innermost first — because our layouts array is
  // root → leaf, we iterate in reverse so the root wraps everything.
  for (let i = layouts.length - 1; i >= 0; i--) {
    const LayoutComponent = layouts[i];
    if (!LayoutComponent) continue;
    node = await LayoutComponent({ ...props, children: node });
  }
  return node;
}

/**
 * The ordered client chunks to bootstrap when the entry carries none: the
 * manifest's rootMainFiles, then every .js chunk the client manifest lists.
 *
 * @param {RuntimeManifest | null | undefined} manifest
 * @param {unknown} clientManifest
 * @returns {string[]}
 */
function fallbackBootstrapChunks(manifest, clientManifest) {
  /** @type {string[]} */
  const rawChunks = [];
  const rootMainFiles = manifest?.rootMainFiles;
  if (Array.isArray(rootMainFiles)) {
    for (const f of /** @type {unknown[]} */ (rootMainFiles)) {
      if (typeof f === "string") rawChunks.push(f);
    }
  }
  for (const mod of Object.values(clientModulesOf(clientManifest))) {
    const chunks = isRecord(mod) ? mod["chunks"] : undefined;
    if (!Array.isArray(chunks)) continue;
    for (const c of /** @type {unknown[]} */ (chunks)) {
      if (typeof c === "string" && c.endsWith(".js") && !rawChunks.includes(c)) {
        rawChunks.push(c);
      }
    }
  }
  return rawChunks;
}

/**
 * Render the Flight stream to hydratable HTML, degrading to the Flight-only
 * shell if the SSR layer can't run.
 *
 * The stream is teed up front rather than after a failure: once renderToHtml
 * has started consuming it the stream is locked, so there would be nothing
 * left to build a fallback shell from. Teeing costs one buffered copy and
 * makes the fallback always available; the unused branch is cancelled so it
 * doesn't retain the payload.
 *
 * @param {ReadableStream<Uint8Array>} flightStream
 * @param {RSCEntry} entry
 * @param {unknown} clientManifest
 * @param {RuntimeManifest | null | undefined} manifest
 * @param {RSCRequestContext} reqCtx
 * @param {string} headExtra
 * @param {() => Promise<SSRDeps | null>} loadDeps
 * @param {() => boolean} [controlFlowSeen]  true once notFound()/redirect() reached Flight's onError
 * @param {unknown} [formState]  React's formState after a no-JS form action
 * @returns {Promise<ReadableStream<Uint8Array>>}
 */
async function renderHtmlOrShell(
  flightStream,
  entry,
  clientManifest,
  manifest,
  reqCtx,
  headExtra,
  loadDeps,
  controlFlowSeen = () => false,
  formState = null,
) {
  const [primary, fallback] = flightStream.tee();

  const assetOpts = {
    assetPrefix: typeof manifest?.assetPrefix === "string" ? manifest.assetPrefix : undefined,
    basePath: typeof manifest?.basePath === "string" ? manifest.basePath : undefined,
  };
  let bootstrapChunks = entry.bootstrap ?? [];
  if (bootstrapChunks.length === 0) {
    bootstrapChunks = fallbackBootstrapChunks(manifest, clientManifest);
  }
  const scripts = bootstrapScriptURLs(bootstrapChunks, assetOpts);
  // Metadata before stylesheets: <title>/<meta> are what a crawler or preview
  // bot reads out of a truncated head, so they should never sit behind a
  // stylesheet list.
  const headMarkup = headExtra + stylesheetLinkTags(entry.css, { ...assetOpts, nonce: reqCtx.nonce });

  try {
    const html = await renderToHtml(
      primary,
      {
        scripts,
        headMarkup,
        ssrManifest: buildSSRManifest(clientManifest),
        nonce: reqCtx.nonce,
        formState,
      },
      reqCtx,
      loadDeps,
    );
    if (html) {
      quietCancel(fallback);
      return html;
    }
    // Vendored SSR builds absent — an older bundle. Not an error.
    console.warn(
      "[nextcompile ssr] SSR runtime unavailable, serving Flight shell (page will not hydrate):",
      String(ssrLoadFailure()),
    );
  } catch (err) {
    // A render failure must not 500 the route: a blank-but-served page beats
    // an error page, and the Flight payload is still on the wire for debugging.
    console.error("[nextcompile ssr] render failed, falling back to Flight shell:", errorText(err));
  }

  // renderToHtml either never touched primary (SSR unavailable) or cancelled
  // its own copies of it on failure; this releases the branch in both cases.
  quietCancel(primary);
  // With SSR, the status is decided when React's shell is ready, which waits
  // for every component outside a Suspense boundary. The Flight-only shell has
  // no such point: an async page renders in its own Flight task after the
  // root row went out, so its notFound()/redirect() would land after a 200.
  // Read the payload first (it is held in the page anyway), stopping early if
  // a control-flow throw arrives, so the caller can still answer 404/307.
  return wrapFlightInHtmlShell(await bufferUntil(fallback, controlFlowSeen), reqCtx, headMarkup, scripts);
}

/** bufferUntil holds at most this many bytes before the response starts. */
export const BUFFER_MAX_BYTES = 1024 * 1024;
/** ...and waits at most this long for a control-flow row. */
export const BUFFER_MAX_MS = 3_000;

/**
 * @typedef {{ done: true } | { done: false, value: Uint8Array } | { error: unknown }} BufferedRead
 */

/**
 * Read `stream` until it ends, `stop()` turns true, `maxBytes` are held or
 * `maxMs` pass, and return a stream of what was read followed by the rest.
 * The caps keep a long or slow page (a Suspense boundary that resolves late)
 * from being held whole, in memory and away from the browser: past them the
 * response starts and a late notFound()/redirect() can no longer change its
 * status, as with any streamed page. A read still pending at the deadline is
 * delivered next, in order. A read error ends the buffering; the error then
 * surfaces from the returned stream, where it surfaced before.
 *
 * @param {ReadableStream<Uint8Array>} stream
 * @param {() => boolean} stop
 * @param {{ maxBytes?: number, maxMs?: number }} [limits]
 * @returns {Promise<ReadableStream<Uint8Array>>}
 */
export async function bufferUntil(stream, stop, { maxBytes = BUFFER_MAX_BYTES, maxMs = BUFFER_MAX_MS } = {}) {
  const reader = stream.getReader();
  /** @param {Promise<ReadableStreamReadResult<Uint8Array>>} read @returns {Promise<BufferedRead>} */
  const settle = (read) =>
    read.then(
      (r) => (r.done ? { done: true } : { done: false, value: r.value }),
      (/** @type {unknown} */ error) => ({ error }),
    );
  /** @type {Uint8Array[]} */
  const held = [];
  let size = 0;
  let done = false;
  /** @type {{ error: unknown } | null} */
  let failure = null;
  /** @type {Promise<BufferedRead> | null} a read the deadline cut off */
  let pending = null;
  /** @type {ReturnType<typeof setTimeout> | undefined} */
  let timer;
  /** @type {Promise<"expired">} */
  const expired = new Promise((resolve) => {
    timer = setTimeout(() => {
      resolve("expired");
    }, maxMs);
  });
  try {
    while (!done && !stop() && size < maxBytes) {
      const read = settle(reader.read());
      const r = await Promise.race([read, expired]);
      if (r === "expired") {
        pending = read;
        break;
      }
      if ("error" in r) {
        failure = r;
        break;
      }
      if (r.done) done = true;
      else {
        held.push(r.value);
        size += r.value.byteLength;
      }
    }
  } finally {
    clearTimeout(timer);
  }
  return new ReadableStream({
    async pull(controller) {
      const next = held.shift();
      if (next) {
        controller.enqueue(next);
        return;
      }
      if (failure) {
        controller.error(failure.error);
        return;
      }
      if (done) {
        controller.close();
        return;
      }
      const r = await (pending ?? settle(reader.read()));
      pending = null;
      if ("error" in r) controller.error(r.error);
      else if (r.done) controller.close();
      else controller.enqueue(r.value);
    },
    cancel(reason) {
      return reader.cancel(reason);
    },
  });
}

/**
 * HTML shell around the Flight stream that enables client-side hydration.
 *
 * Emits:
 *   1. Sets doctype + charset + stylesheets + resolved metadata tags.
 *   2. Emits placeholder <div id="__next"> for hydration targets.
 *   3. Frames Flight chunks into (self.__next_f=self.__next_f||[]).push(...)
 *      scripts so Next's client hydrator receives the component payload.
 *   4. Emits bootstrap <script src="..." async> tags for webpack, main-app,
 *      and page chunks so the browser executes Next.js hydration.
 *
 * A Flight stream error errors the shell; a consumer cancel cancels the
 * Flight stream.
 *
 * @param {ReadableStream<Uint8Array>} flightStream
 * @param {RSCRequestContext} reqCtx
 * @param {string} headMarkup
 * @param {readonly string[]} scripts
 * @returns {ReadableStream<Uint8Array>}
 */
export function wrapFlightInHtmlShell(flightStream, reqCtx, headMarkup, scripts) {
  const encoder = new TextEncoder();
  // As in composeHtmlWithFlight: a chunk that is not UTF-8 is a binary row
  // and goes out as base64 ([3, …]) instead of being mangled.
  const inliner = createFlightInliner(reqCtx.nonce);
  const nonceAttr = nonceAttribute(reqCtx.nonce);
  const reader = flightStream.getReader();

  const shellPrefix = encoder.encode(
    `<!DOCTYPE html><html><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">${headMarkup}</head><body><div id="__next"></div><script${nonceAttr}>${FLIGHT_INIT}</script>`,
  );

  const scriptTags = scripts
    .map((src) => `<script src="${escapeAttr(src)}" async${nonceAttr}></script>`)
    .join("");
  const shellSuffix = encoder.encode(`${scriptTags}</body></html>`);

  return new ReadableStream({
    async start(controller) {
      controller.enqueue(shellPrefix);
      for (;;) {
        const step = await reader.read();
        if (step.done) break;
        for (const script of inliner.push(step.value)) controller.enqueue(encoder.encode(script));
      }
      for (const script of inliner.flush()) controller.enqueue(encoder.encode(script));
      controller.enqueue(shellSuffix);
      controller.close();
    },
    cancel(reason) {
      quietCancel(reader, reason);
    },
  });
}

/**
 * @param {unknown} loadError
 * @returns {Response}
 */
function vendorMissingResponse(loadError) {
  const body =
    "nextcompile: React Server Components runtime not vendored.\n\n" +
    "This deployment contains App Router pages that use Server Components,\n" +
    "but the build did not include the vendored React server bundle at:\n" +
    "  _nextdeploy/runtime/vendor/react-server-dom-webpack/server.edge.mjs\n\n" +
    "Fix: invoke nextcompile's adapter build step with RSC vendoring enabled,\n" +
    "or ship the matching react-server-dom-webpack bundle for the detected\n" +
    "React version. See runtime/vendor/README.md for the exact steps.\n\n" +
    "Load error: " + String(loadError);
  return new Response(body, {
    status: 501,
    headers: {
      "content-type": "text/plain; charset=utf-8",
      "cache-control": "no-store",
    },
  });
}
