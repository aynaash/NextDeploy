// @ts-check
// Tests for rsc.mjs. Run with: node --test rsc.test.mjs
//
// renderRSC is driven end to end with fake React builds injected through its
// `deps` parameter (the real ones exist only inside a compiled bundle). The
// fakes speak a toy Flight format: row 0 carries the JSON of the composed tree.
import { test, mock } from "node:test";
import assert from "node:assert/strict";

import {
  renderRSC,
  resolveComponent,
  describeMissingComponent,
  nextControlFlowResponse,
  wrapFlightInHtmlShell,
  bufferUntil,
  renderWithFormState,
} from "./rsc.mjs";
import { cookies, headers } from "./context.mjs";
import { buildRouteTrie, matchTrie } from "./route_trie.mjs";

/**
 * @typedef {import("./rsc.mjs").RSCEntry} RSCEntry
 * @typedef {import("./rsc.mjs").RenderDeps} RenderDeps
 * @typedef {import("./ssr.mjs").SSRDeps} SSRDeps
 * @typedef {import("./vendor/react-dom/server.edge.mjs").RenderToReadableStreamOptions} DomOptions
 */

// --- helpers ----------------------------------------------------------------

/**
 * @param {...(string | Uint8Array)} chunks
 * @returns {ReadableStream<Uint8Array>}
 */
function streamOf(...chunks) {
  const enc = new TextEncoder();
  return new ReadableStream({
    start(c) {
      for (const ch of chunks) c.enqueue(typeof ch === "string" ? enc.encode(ch) : ch);
      c.close();
    },
  });
}

/**
 * @param {ReadableStream<Uint8Array> | null} stream
 * @returns {Promise<string>}
 */
async function readAll(stream) {
  assert.ok(stream);
  return new Response(stream).text();
}

/**
 * Fake react-server-dom-webpack/server.edge: row 0 is the tree's JSON.
 *
 * @param {{ onRender?: (model: unknown, config: unknown) => void }} [opts]
 * @returns {NonNullable<RenderDeps["loadFlightServer"]>}
 */
function fakeFlightServer({ onRender } = {}) {
  return () =>
    Promise.resolve({
      server: {
        renderToReadableStream: (/** @type {unknown} */ model, /** @type {unknown} */ config) => {
          onRender?.(model, config);
          return streamOf(`0:${JSON.stringify(model)}\n`);
        },
      },
    });
}

/**
 * Fake SSR builds (M1 shape, no standard React): the client decodes row 0 and
 * the DOM renderer prints the decoded tree inside a document.
 *
 * @param {{ domOptions?: DomOptions[], failRender?: boolean }} [opts]
 * @returns {() => Promise<SSRDeps>}
 */
function fakeSSR({ domOptions = [], failRender = false } = {}) {
  /** @type {SSRDeps} */
  const deps = {
    client: {
      createFromReadableStream: async (stream) => {
        const text = await readAll(stream);
        const row = /^0:(.*)$/m.exec(text)?.[1] ?? "null";
        /** @type {unknown} */
        const value = JSON.parse(row);
        return value;
      },
    },
    dom: {
      renderToReadableStream: (element, options = {}) => {
        domOptions.push(options);
        if (failRender) return Promise.reject(new Error("shell failed"));
        const scripts = (options.bootstrapScripts ?? []).map((s) => `<script src="${s}" async></script>`).join("");
        return Promise.resolve(
          Object.assign(
            streamOf(`<!DOCTYPE html><html><head></head><body>${JSON.stringify(element)}${scripts}</body></html>`),
            { allReady: Promise.resolve() },
          ),
        );
      },
    },
    React: null,
  };
  return () => Promise.resolve(deps);
}

/**
 * @param {Partial<RSCEntry>} [over]
 * @param {Record<string, unknown>} [pageModule]
 * @returns {RSCEntry}
 */
function entryFor(over = {}, pageModule = { default: () => ({ page: "hello" }) }) {
  return {
    compiled: "server/app/page.js",
    load: () => Promise.resolve(pageModule),
    loadClientManifest: null,
    loadLayouts: [],
    bootstrap: ["static/chunks/main-app.js"],
    css: ["static/css/app.css"],
    ...over,
  };
}

const REQ = () => new Request("https://app.example.com/blog/post?q=1");

/**
 * @param {RSCEntry} entry
 * @param {RenderDeps} deps
 * @param {{ params?: Record<string, string>, manifest?: import("./rsc.mjs").RuntimeManifest }} [opts]
 * @returns {Promise<Response>}
 */
function render(entry, deps, { params = { slug: "post" }, manifest = {} } = {}) {
  return renderRSC(entry, REQ(), {}, { waitUntil() { /* fake ctx */ } }, { params }, manifest, deps);
}

/**
 * Throw something shaped like Next's control-flow errors.
 *
 * @param {string} digest
 * @returns {never}
 */
function throwDigest(digest) {
  throw Object.assign(new Error(digest), { digest });
}

// --- resolveComponent / describeMissingComponent -----------------------------

void test("resolveComponent finds the component on default/Page/Component", async () => {
  const fn = () => null;
  assert.equal(await resolveComponent({ default: fn }), fn);
  assert.equal(await resolveComponent({ Page: fn }), fn);
  assert.equal(await resolveComponent({ Component: fn }), fn);
  assert.equal(await resolveComponent({ default: fn, Page: () => 1 }), fn, "default wins");
  assert.equal(await resolveComponent(fn), fn, "a bare function is the component");
});

void test("resolveComponent extracts component from routeModule userland and tree", async () => {
  const fn = () => null;
  assert.equal(await resolveComponent({ routeModule: { userland: { default: fn } } }), fn);
  assert.equal(await resolveComponent({ routeModule: { definition: { userland: fn } } }), fn);
  assert.equal(await resolveComponent({ userland: { Page: fn } }), fn);
  assert.equal(await resolveComponent({ tree: ["", {}, { page: [() => ({ default: fn })] }] }), fn);
  assert.equal(
    await resolveComponent({ tree: ["", { children: ["dashboard", {}, { page: [() => fn] }] }] }),
    fn,
  );
  assert.equal(
    await resolveComponent({ routeModule: { userland: { loaderTree: ["", {}, { page: () => Promise.resolve({ Page: fn }) }] } } }),
    fn,
  );
});

void test("resolveComponent skips tree loaders that throw or yield no component", async () => {
  const fn = () => null;
  const tree = [
    "",
    {
      a: ["a", {}, { page: [() => { throw new Error("chunk missing"); }] }],
      b: ["b", {}, { page: [() => ({ notAComponent: 1 })] }],
      c: ["c", {}, { page: [() => fn] }],
    },
  ];
  assert.equal(await resolveComponent({ tree }), fn);
});

void test("resolveComponent is undefined for modules with none of them", async () => {
  assert.equal(await resolveComponent({}), undefined);
  assert.equal(await resolveComponent(null), undefined);
  assert.equal(await resolveComponent(undefined), undefined);
  assert.equal(await resolveComponent("page"), undefined);
  assert.equal(await resolveComponent({ tree: "not a tree" }), undefined);
});

// The highest-probability first failure of the whole RSC path: a production
// `next build` emitting Next's internal route module rather than a component.
// The message has to name that specifically or it reads as a config error.
void test("describeMissingComponent identifies Next's internal route module", () => {
  const out = describeMissingComponent(
    { routeModule: {}, tree: [], workAsyncStorage: {} },
    { compiled: "server/app/page.js" },
  );
  assert.ok(out.includes("INTERNAL route module"), out);
  assert.ok(out.includes("routeModule"), out);
  assert.ok(out.includes("tree"), out);
  assert.ok(out.includes("server/app/page.js"), out);
  assert.ok(out.includes("CLOUDFLARE_PARITY.md"), "should point at the parity doc");
});

void test("describeMissingComponent falls back to a generic explanation", () => {
  const out = describeMissingComponent({ somethingElse: 1 }, { compiled: "server/app/x/page.js" });
  assert.ok(out.includes("Expected a component on `default`"), out);
  assert.ok(out.includes("somethingElse"), out);
  assert.ok(!out.includes("INTERNAL route module"), out);
});

void test("describeMissingComponent survives a null module and a missing entry", () => {
  const out = describeMissingComponent(null, undefined);
  assert.ok(out.includes("(none)"), out);
  assert.ok(out.includes("(unknown)"), out);
});

// --- nextControlFlowResponse --------------------------------------------------

void test("nextControlFlowResponse maps notFound() to a 404 page", () => {
  const res = nextControlFlowResponse(Object.assign(new Error("x"), { digest: "NEXT_HTTP_ERROR_FALLBACK;404" }));
  assert.equal(res?.status, 404);
});

void test("nextControlFlowResponse maps redirect() to a Location response", () => {
  const res = nextControlFlowResponse(
    Object.assign(new Error("x"), { digest: "NEXT_REDIRECT;replace;/login;308;" }),
  );
  assert.equal(res?.status, 308);
  // Round 8 (J): relative, as Next sends it, never resolved against the
  // request's origin.
  assert.equal(res.headers.get("location"), "/login");
});

void test("nextControlFlowResponse reads the message when there is no digest", () => {
  const res = nextControlFlowResponse(new Error("NEXT_REDIRECT;push;https://b.example/x"));
  assert.equal(res?.status, 307, "missing status defaults to 307");
  assert.equal(res.headers.get("location"), "https://b.example/x");
});

// Bug: the status went straight to Response.redirect, which throws a
// RangeError for anything but 301/302/303/307/308, so the redirect became a 500.
void test("nextControlFlowResponse falls back to 307 for a status Response.redirect rejects", () => {
  for (const status of ["200", "404", "999", "abc"]) {
    const res = nextControlFlowResponse(new Error(`NEXT_REDIRECT;push;/x;${status};`));
    assert.equal(res?.status, 307, status);
  }
});

void test("nextControlFlowResponse: an empty target redirects to /", () => {
  const res = nextControlFlowResponse(new Error("NEXT_REDIRECT;push;;303;"));
  assert.equal(res?.status, 303);
  assert.equal(res.headers.get("location"), "/");
});

void test("nextControlFlowResponse ignores ordinary errors and non-errors", () => {
  assert.equal(nextControlFlowResponse(new Error("boom")), null);
  assert.equal(nextControlFlowResponse("boom"), null);
  assert.equal(nextControlFlowResponse({ digest: 42 }), null);
  assert.equal(nextControlFlowResponse(null), null);
});

// --- wrapFlightInHtmlShell -----------------------------------------------------

void test("wrapFlightInHtmlShell frames flight chunks after the init marker, scripts last", async () => {
  const out = await readAll(
    wrapFlightInHtmlShell(streamOf("1:a\n", "2:b\n"), { responseHeaders: new Headers(), setCookies: [] }, "<title>t</title>", ["/_next/a.js"]),
  );
  assert.ok(out.startsWith("<!DOCTYPE html>"), out);
  assert.ok(out.includes("<head><meta charset=\"utf-8\">"), out);
  assert.ok(out.includes("<title>t</title></head>"), out);
  const init = out.indexOf("push([0])");
  assert.ok(init > 0 && init < out.indexOf('"1:a\\n"') && out.indexOf('"1:a\\n"') < out.indexOf('"2:b\\n"'), out);
  assert.ok(out.endsWith('<script src="/_next/a.js" async></script></body></html>'), out);
});

// assetPrefix is user config and lands in the script URL; React escapes its
// own bootstrap attributes, so the fallback shell must too.
void test("wrapFlightInHtmlShell escapes script URLs and the nonce attribute", async () => {
  const out = await readAll(
    wrapFlightInHtmlShell(
      streamOf("1:x\n"),
      { responseHeaders: new Headers(), setCookies: [], nonce: 'n"><script>alert(1)</script>' },
      "",
      ['"><script>alert(2)</script>'],
    ),
  );
  assert.ok(!out.includes("<script>alert"), out);
  assert.ok(out.includes("&quot;&gt;&lt;script&gt;alert(2)"), out);
});

void test("wrapFlightInHtmlShell errors when the flight stream errors", async () => {
  /** @type {ReadableStream<Uint8Array>} */
  const failing = new ReadableStream({
    start(c) {
      c.error(new TypeError("flight broke"));
    },
  });
  await assert.rejects(
    () => readAll(wrapFlightInHtmlShell(failing, { responseHeaders: new Headers(), setCookies: [] }, "", [])),
    TypeError,
  );
});

void test("wrapFlightInHtmlShell cancels the flight stream when the client goes away", async () => {
  /** @type {unknown} */
  let cancelled;
  /** @type {ReadableStream<Uint8Array>} */
  const flight = new ReadableStream({
    pull() {
      // Never produces: the consumer gives up first.
    },
    cancel(reason) {
      cancelled = reason;
    },
  });
  const shell = wrapFlightInHtmlShell(flight, { responseHeaders: new Headers(), setCookies: [] }, "", []);
  const reader = shell.getReader();
  await reader.read(); // the shell prefix
  await reader.cancel("client disconnected");
  assert.equal(cancelled, "client disconnected");
});

// --- renderRSC -----------------------------------------------------------------

void test("renderRSC answers 501 when the vendored Flight server is missing", async () => {
  // The source tree has no runtime_src/vendor build: the real loader fails.
  const res = await renderRSC(entryFor(), REQ(), {}, null, {}, null);
  assert.equal(res.status, 501);
  assert.equal(res.headers.get("cache-control"), "no-store");
});

void test("renderRSC answers 501 when the Flight server loads without renderToReadableStream", async () => {
  const res = await render(entryFor(), { loadFlightServer: () => Promise.resolve({ error: new TypeError("no export") }) });
  assert.equal(res.status, 501);
  assert.match(await res.text(), /no export/);
});

void test("renderRSC answers 500 with a diagnosis when the page has no component", async () => {
  const res = await render(entryFor({}, { routeModule: {}, handler: {} }), { loadFlightServer: fakeFlightServer() });
  assert.equal(res.status, 500);
  assert.match(await res.text(), /INTERNAL route module/);
});

void test("renderRSC renders layouts around the page and serves hydratable HTML", async () => {
  /** @type {unknown[]} */
  const seenProps = [];
  const page = (/** @type {Record<string, unknown>} */ props) => {
    seenProps.push(props);
    return { page: "hello" };
  };
  const rootLayout = (/** @type {Record<string, unknown>} */ p) => ({ root: p["children"] });
  const leafLayout = (/** @type {Record<string, unknown>} */ p) => Promise.resolve({ leaf: p["children"] });
  const entry = entryFor(
    {
      loadLayouts: [
        () => Promise.resolve({ default: rootLayout, metadata: { title: "Site" } }),
        () => Promise.resolve({ default: leafLayout }),
      ],
    },
    { default: page, metadata: { title: "Post" } },
  );
  const res = await render(entry, { loadFlightServer: fakeFlightServer(), loadSSRDeps: fakeSSR() });

  assert.equal(res.status, 200);
  assert.equal(res.headers.get("content-type"), "text/html; charset=utf-8");
  assert.equal(res.headers.get("cache-control"), "private, no-cache, no-store, must-revalidate");
  assert.equal(res.headers.get("x-nextcompile-ppr"), null);
  const html = await res.text();

  assert.ok(html.startsWith("<!DOCTYPE html>"), html);
  assert.ok(html.includes(JSON.stringify({ root: { leaf: { page: "hello" } } })), `root layout must be outermost:\n${html}`);
  // Metadata from the chain, then the stylesheet, right after <head>.
  assert.match(html, /<head><title>Post<\/title>.*<link rel="stylesheet" href="\/_next\/static\/css\/app.css">/);
  assert.ok(html.includes("self.__next_f"), "flight payload is inlined for hydration");
  assert.ok(!html.includes("\u0000"), "no NUL bytes may trail the document");

  // params / searchParams work both awaited (Next 15) and read directly.
  const props = /** @type {{ params: Promise<unknown> & Record<string, unknown>, searchParams: Promise<unknown> & Record<string, unknown> }} */ (seenProps[0]);
  assert.equal(props.params["slug"], "post");
  assert.deepEqual(await props.params, { slug: "post" });
  assert.equal(props.searchParams["q"], "1");
  assert.deepEqual(await props.searchParams, { q: "1" });
});

void test("renderRSC: query keys cannot hijack the searchParams promise; repeats become arrays", async () => {
  /** @type {Record<string, unknown>[]} */
  const seen = [];
  const page = (/** @type {Record<string, unknown>} */ props) => {
    seen.push(props);
    return { page: "ok" };
  };
  const req = new Request("https://app.example.com/blog/post?status=rejected&reason=boom&value=pwn&then=1&q=a&q=b");
  const res = await renderRSC(entryFor({}, { default: page }), req, {}, null, { params: { slug: "post", then: "x" } }, {}, {
    loadFlightServer: fakeFlightServer(),
    loadSSRDeps: fakeSSR(),
  });
  assert.equal(res.status, 200);
  const props = /** @type {{ params: Promise<unknown> & Record<string, unknown>, searchParams: Promise<unknown> & Record<string, unknown> }} */ (seen[0]);
  // React's use() reads .status/.value/.reason and calls .then: none may come from the URL.
  for (const k of ["status", "reason", "value"]) assert.equal(Object.hasOwn(props.searchParams, k), false, k);
  assert.equal(typeof props.searchParams.then, "function");
  assert.equal(typeof props.params.then, "function");
  assert.deepEqual(props.searchParams["q"], ["a", "b"]);
  assert.deepEqual(await props.searchParams, { status: "rejected", reason: "boom", value: "pwn", then: "1", q: ["a", "b"] });
  assert.deepEqual(await props.params, { slug: "post", then: "x" });
});

// Reviewer repro (round 8, L): App Router pages got the decoded params; Next
// hands them percent-encoded (get-dynamic-param.js getParamValue,
// encodeURIComponent per value and per catch-all element). Live next start:
// /g/caf%C3%A9 -> "caf%C3%A9", /..%2F..%2Fadmin -> "..%2F..%2Fadmin",
// /docs/%25 -> ["%25"], /x+y -> "x%2By".
void test("renderRSC hands a page its params percent-encoded, as Next does (bug: decoded)", async () => {
  const root = buildRouteTrie([
    { route: "/[slug]", pattern: "/[slug]", paramNames: ["slug"] },
    { route: "/docs/[...path]", pattern: "/docs/[...path]", paramNames: ["path"] },
  ]);
  /** @type {[string, Record<string, unknown>][]} */
  const cases = [
    ["/caf%C3%A9", { slug: "caf%C3%A9" }],
    ["/..%2F..%2Fadmin", { slug: "..%2F..%2Fadmin" }],
    ["/x+y", { slug: "x%2By" }],
    ["/docs/%25", { path: ["%25"] }],
    ["/docs/a%2Fb/c", { path: ["a%2Fb", "c"] }],
  ];
  for (const [path, want] of cases) {
    /** @type {Record<string, unknown>[]} */
    const seen = [];
    const page = (/** @type {Record<string, unknown>} */ props) => {
      seen.push(props);
      return { page: "ok" };
    };
    const params = matchTrie(path, root)?.params ?? {};
    const res = await renderRSC(entryFor({}, { default: page }), new Request("https://app.example.com" + path), {}, null, { params }, {}, {
      loadFlightServer: fakeFlightServer(),
      loadSSRDeps: fakeSSR(),
    });
    assert.equal(res.status, 200, path);
    await res.text();
    const props = /** @type {{ params: Promise<unknown> }} */ (seen[0]);
    assert.deepEqual(await props.params, want, path);
  }
});

void test("renderRSC passes the client manifest to Flight and bootstrap scripts to React", async () => {
  /** @type {unknown} */
  let flightConfig;
  /** @type {DomOptions[]} */
  const domOptions = [];
  const clientModules = { "app/button.js#": { id: "7", chunks: ["7", "static/chunks/7.js"], name: "" } };
  const entry = entryFor({
    bootstrap: [],
    loadClientManifest: () => Promise.resolve({ default: { clientModules, ssrModuleMapping: { 7: {} } } }),
  });
  const res = await render(
    entry,
    { loadFlightServer: fakeFlightServer({ onRender: (_m, c) => { flightConfig = c; } }), loadSSRDeps: fakeSSR({ domOptions }) },
    { manifest: { assetPrefix: "https://cdn.example.com/", rootMainFiles: ["static/chunks/main.js", 42] } },
  );
  assert.equal(res.status, 200);
  await res.text();
  assert.deepEqual(flightConfig, clientModules);
  // No entry.bootstrap: rootMainFiles first, then the client manifest's .js
  // chunks, all under assetPrefix. Non-strings are skipped.
  assert.deepEqual(domOptions[0]?.bootstrapScripts, [
    "https://cdn.example.com/_next/static/chunks/main.js",
    "https://cdn.example.com/_next/static/chunks/7.js",
  ]);
});

void test("renderRSC takes layouts from the loader tree when none are listed", async () => {
  const layout = (/** @type {Record<string, unknown>} */ p) => ({ treeLayout: p["children"] });
  const pageModule = {
    default: () => ({ page: 1 }),
    tree: ["", {}, { layout: [() => Promise.resolve({ default: layout })], page: [() => ({ default: () => ({ page: 1 }) })] }],
  };
  const res = await render(entryFor({}, pageModule), { loadFlightServer: fakeFlightServer(), loadSSRDeps: fakeSSR() });
  assert.ok((await res.text()).includes(JSON.stringify({ treeLayout: { page: 1 } })));
});

void test("renderRSC carries cookies and response headers set during render, and flags PPR", async () => {
  const pageModule = {
    default: async () => {
      (await cookies()).set("theme", "dark");
      return { page: "themed" };
    },
  };
  const res = await render(entryFor({ ppr: true }, pageModule), { loadFlightServer: fakeFlightServer(), loadSSRDeps: fakeSSR() });
  assert.equal(res.status, 200);
  assert.match(res.headers.get("set-cookie") ?? "", /^theme=dark/);
  assert.equal(res.headers.get("x-nextcompile-ppr"), "dynamic-streaming-fallback");
  await res.text();
});

void test("renderRSC maps notFound() and redirect() thrown while composing", async () => {
  const deps = { loadFlightServer: fakeFlightServer(), loadSSRDeps: fakeSSR() };
  const notFound = await render(entryFor({}, { default: () => throwDigest("NEXT_HTTP_ERROR_FALLBACK;404") }), deps);
  assert.equal(notFound.status, 404);
  const redirect = await render(entryFor({}, { default: () => throwDigest("NEXT_REDIRECT;replace;/login;307;") }), deps);
  assert.equal(redirect.status, 307);
  // Round 8 (J): Next's app-render sends the target as given, relative.
  assert.equal(redirect.headers.get("location"), "/login");
});

void test("renderRSC answers a generic 500 when composition or Flight encoding throws", async () => {
  const composeFails = await render(entryFor({}, { default: () => { throw new Error("db down"); } }), {
    loadFlightServer: fakeFlightServer(),
  });
  assert.equal(composeFails.status, 500);
  assert.ok(!(await composeFails.text()).includes("db down"));

  const encodeFails = await render(entryFor(), {
    loadFlightServer: () =>
      Promise.resolve({
        server: {
          renderToReadableStream: () => {
            throw new TypeError("cannot serialize");
          },
        },
      }),
  });
  assert.equal(encodeFails.status, 500);
});

void test("renderRSC serves the Flight shell when the SSR builds are unavailable", async () => {
  const res = await render(entryFor(), { loadFlightServer: fakeFlightServer(), loadSSRDeps: () => Promise.resolve(null) });
  assert.equal(res.status, 200);
  const html = await res.text();
  assert.ok(html.includes('<div id="__next"></div>'), html);
  assert.ok(html.includes('push([1,"0:{\\"page\\":\\"hello\\"}\\n"])'), html);
  assert.ok(html.includes('<script src="/_next/static/chunks/main-app.js" async></script>'), html);
});

// A failed SSR render must still serve the shell, with the full payload, and
// must not hang on the tee branch the failed render abandoned.
void test("renderRSC falls back to the Flight shell when SSR rendering fails", async () => {
  const res = await render(entryFor(), { loadFlightServer: fakeFlightServer(), loadSSRDeps: fakeSSR({ failRender: true }) });
  assert.equal(res.status, 200);
  const html = await res.text();
  assert.ok(html.includes('<div id="__next"></div>'), html);
  assert.ok(html.includes('\\"page\\":\\"hello\\"'), html);
});

void test("renderRSC answers notFound() and redirect() thrown from generateMetadata", async () => {
  const deps = { loadFlightServer: fakeFlightServer(), loadSSRDeps: fakeSSR() };
  const notFound = await render(
    entryFor({}, { default: () => ({ page: "ok" }), generateMetadata: () => throwDigest("NEXT_HTTP_ERROR_FALLBACK;404") }),
    deps,
  );
  assert.equal(notFound.status, 404);
  const redirect = await render(
    entryFor({}, { default: () => ({ page: "ok" }), generateMetadata: () => throwDigest("NEXT_REDIRECT;replace;/moved;308;") }),
    deps,
  );
  assert.equal(redirect.status, 308);
  assert.equal(redirect.headers.get("location"), "/moved");
});

void test("renderRSC keeps rendering when merging metadata throws", async () => {
  const errors = mock.method(console, "error", () => undefined);
  const pageModule = {
    default: () => ({ page: "ok" }),
    metadata: {
      get title() {
        throw new TypeError("bad getter");
      },
    },
  };
  const res = await render(entryFor({}, pageModule), { loadFlightServer: fakeFlightServer(), loadSSRDeps: fakeSSR() });
  assert.equal(res.status, 200);
  assert.ok((await res.text()).includes('{"page":"ok"}'));
  assert.ok(errors.mock.calls.some((c) => c.arguments[0] === "[nextcompile metadata]"), "logged by renderRSC, not swallowed earlier");
  errors.mock.restore();
});

void test("renderRSC keeps rendering when metadata resolution fails", async () => {
  const pageModule = {
    default: () => ({ page: "ok" }),
    generateMetadata: () => Promise.reject(new Error("cms down")),
  };
  const res = await render(entryFor({}, pageModule), { loadFlightServer: fakeFlightServer(), loadSSRDeps: fakeSSR() });
  assert.equal(res.status, 200);
  assert.ok((await res.text()).includes('{"page":"ok"}'));
});

// --- round 2: control flow keeps context, honours basePath, 403/401 --------

void test("nextControlFlowResponse prefixes the basePath on app-relative redirect targets only", () => {
  const opts = { basePath: "/docs" };
  const rel = nextControlFlowResponse(new Error("NEXT_REDIRECT;push;/login?next=%2F;307;"), opts);
  assert.equal(rel?.headers.get("location"), "/docs/login?next=%2F");
  const abs = nextControlFlowResponse(new Error("NEXT_REDIRECT;push;https://b.example/y;307;"), opts);
  assert.equal(abs?.headers.get("location"), "https://b.example/y");
  const root = nextControlFlowResponse(new Error("NEXT_REDIRECT;push;;307;"), opts);
  assert.equal(root?.headers.get("location"), "/docs/");
});

void test("nextControlFlowResponse maps forbidden() and unauthorized() to 403 and 401", () => {
  assert.equal(nextControlFlowResponse(new Error("NEXT_HTTP_ERROR_FALLBACK;403"))?.status, 403);
  assert.equal(nextControlFlowResponse(new Error("NEXT_HTTP_ERROR_FALLBACK;401"))?.status, 401);
});

void test("nextControlFlowResponse carries the cookies and headers the render set", () => {
  const reqCtx = { responseHeaders: new Headers({ "x-trace": "t1" }), setCookies: ["session=; Max-Age=0"] };
  for (const err of [new Error("NEXT_HTTP_ERROR_FALLBACK;404"), new Error("NEXT_REDIRECT;push;/login;307;")]) {
    const res = nextControlFlowResponse(err, { reqCtx });
    assert.ok(res);
    assert.equal(res.headers.get("x-trace"), "t1");
    assert.equal(res.headers.get("set-cookie"), "session=; Max-Age=0");
  }
});

void test("renderRSC: a redirect() while composing keeps the cookies set and the basePath", async () => {
  const deps = { loadFlightServer: fakeFlightServer(), loadSSRDeps: fakeSSR() };
  const pageModule = {
    default: async () => {
      (await cookies()).set("flash", "bye");
      return throwDigest("NEXT_REDIRECT;replace;/login;307;");
    },
  };
  const res = await render(entryFor({}, pageModule), deps, { manifest: { basePath: "/docs" } });
  assert.equal(res.status, 307);
  assert.equal(res.headers.get("location"), "/docs/login");
  assert.match(res.headers.get("set-cookie") ?? "", /^flash=bye/);
});

/**
 * A Flight server whose render reports `err` to onError, as React does when
 * a nested server component throws, while still producing a stream.
 *
 * @param {unknown} err
 * @param {unknown[]} [digests]  what onError returned
 * @returns {NonNullable<RenderDeps["loadFlightServer"]>}
 */
function failingNestedFlightServer(err, digests = []) {
  return () =>
    Promise.resolve({
      server: {
        /**
         * @param {unknown} model
         * @param {unknown} _config
         * @param {import("./vendor/react-server-dom-webpack/server.edge.mjs").RenderToReadableStreamOptions} [options]
         */
        renderToReadableStream: (model, _config, options) => {
          digests.push(options?.onError?.(err));
          return streamOf(`0:${JSON.stringify(model)}\n`);
        },
      },
    });
}

void test("renderRSC: notFound()/redirect() thrown by a nested component before the shell sets the status", async () => {
  /** @type {unknown[]} */
  const digests = [];
  const nf = await render(entryFor(), { loadFlightServer: failingNestedFlightServer(Object.assign(new Error("x"), { digest: "NEXT_HTTP_ERROR_FALLBACK;404" }), digests), loadSSRDeps: fakeSSR() });
  assert.equal(nf.status, 404);
  assert.equal(digests[0], "NEXT_HTTP_ERROR_FALLBACK;404", "the digest goes to the client, as Next sends it");
  const rd = await render(entryFor(), { loadFlightServer: failingNestedFlightServer(Object.assign(new Error("x"), { digest: "NEXT_REDIRECT;push;/in;307;" })), loadSSRDeps: fakeSSR() });
  assert.equal(rd.status, 307);
  assert.equal(rd.headers.get("location"), "/in");
  // An ordinary error stays inside the stream (an error boundary handles it).
  const plain = await render(entryFor(), { loadFlightServer: failingNestedFlightServer(new Error("boom")), loadSSRDeps: fakeSSR() });
  assert.equal(plain.status, 200);
  await plain.text();
});

void test("renderRSC: an ordinary error in a nested component is logged and gets Next's hashed digest, never its message", async () => {
  const errors = mock.method(console, "error", () => undefined);
  try {
    /** @type {unknown[]} */
    const digests = [];
    const boom = new Error("db password is hunter2");
    const res = await render(entryFor(), { loadFlightServer: failingNestedFlightServer(boom, digests), loadSSRDeps: fakeSSR() });
    assert.equal(res.status, 200);
    await res.text();
    const digest = digests[0];
    assert.equal(typeof digest, "string");
    assert.match(String(digest), /^\d+$/, "a decimal hash, as Next's string-hash digest");
    assert.ok(!String(digest).includes("hunter2"));
    const logged = errors.mock.calls.map((c) => c.arguments.map(String).join(" "));
    assert.ok(logged.some((l) => l.includes(String(digest)) && l.includes("hunter2")), "the error and its digest reach the Workers log");
    // A control-flow error keeps its digest and is not logged as an error.
    errors.mock.resetCalls();
    /** @type {unknown[]} */
    const cf = [];
    const nf = await render(entryFor(), { loadFlightServer: failingNestedFlightServer(Object.assign(new Error("x"), { digest: "NEXT_HTTP_ERROR_FALLBACK;404" }), cf), loadSSRDeps: fakeSSR() });
    await nf.text();
    assert.equal(cf[0], "NEXT_HTTP_ERROR_FALLBACK;404");
    assert.equal(errors.mock.callCount(), 0);
  } finally {
    errors.mock.restore();
  }
});

// --- no-JS form actions: the page renders with React's formState -----------

void test("renderRSC: a request marked by renderWithFormState renders with that formState; others, and deps.formState, as given", async () => {
  const formState = [{ count: 1 }, "k931820483", "7f" + "0".repeat(38) + "aa", 2];
  /** @param {Request} request @param {RenderDeps} [extra] */
  const optionsFor = async (request, extra = {}) => {
    /** @type {DomOptions[]} */
    const domOptions = [];
    const deps = { loadFlightServer: fakeFlightServer(), loadSSRDeps: fakeSSR({ domOptions }), ...extra };
    const res = await renderRSC(entryFor(), request, {}, { waitUntil() { /* fake ctx */ } }, { params: {} }, {}, deps);
    assert.equal(res.status, 200);
    await res.text();
    return domOptions[0];
  };
  const marked = renderWithFormState(REQ(), formState);
  assert.deepEqual((await optionsFor(marked))?.formState, formState);
  assert.equal((await optionsFor(REQ()))?.formState, undefined);
  assert.equal((await optionsFor(renderWithFormState(REQ(), null)))?.formState, undefined);
  assert.deepEqual((await optionsFor(REQ(), { formState: ["x"] }))?.formState, ["x"]);
});

// --- round 2: legacy RSC navigation ----------------------------------------

void test("renderRSC: an RSC navigation or prefetch gets an empty 204, so Next's client does one MPA load", async () => {
  let rendered = 0;
  const deps = { loadFlightServer: fakeFlightServer({ onRender: () => { rendered++; } }), loadSSRDeps: fakeSSR() };
  const cases = [
    new Request("https://app.example.com/blog/post", { headers: { rsc: "1" } }),
    new Request("https://app.example.com/blog/post", { headers: { rsc: "1", "next-router-prefetch": "1" } }),
    new Request("https://app.example.com/blog/post?_rsc=abc12", { headers: { rsc: "1" } }),
  ];
  for (const request of cases) {
    const res = await renderRSC(entryFor(), request, {}, { waitUntil() { /* fake ctx */ } }, { params: {} }, {}, deps);
    assert.equal(res.status, 204);
    assert.equal(res.body, null);
    assert.match(res.headers.get("vary") ?? "", /\bRSC\b/);
    assert.match(res.headers.get("vary") ?? "", /Next-Router-Prefetch/);
    assert.match(res.headers.get("cache-control") ?? "", /no-store/);
  }
  assert.equal(rendered, 0, "nothing is rendered for a response the client discards");
});

void test("renderRSC: the HTML response varies on the RSC request headers", async () => {
  const res = await render(entryFor(), { loadFlightServer: fakeFlightServer(), loadSSRDeps: fakeSSR() });
  assert.equal(res.status, 200);
  assert.match(res.headers.get("vary") ?? "", /\bRSC\b.*Next-Router-State-Tree/);
  await res.text();
});

void test("wrapFlightInHtmlShell inlines a binary flight chunk as base64", async () => {
  const bytes = new Uint8Array([0x31, 0x3a, 0xff, 0xfe, 0x0a]);
  const out = await readAll(wrapFlightInHtmlShell(streamOf(bytes), { responseHeaders: new Headers(), setCookies: [] }, "", []));
  assert.ok(out.includes(`push([3,"${btoa(String.fromCharCode(...bytes))}"])`), out);
});

void test("renderRSC records the page's client manifest under its route pattern before the page renders", async () => {
  const legacyKey = Symbol.for("next.server.action-manifests");
  const currentKey = Symbol.for("next.server.manifests");
  /** @type {Record<symbol, unknown>} */
  const g = globalThis;
  Reflect.deleteProperty(g, legacyKey);
  Reflect.deleteProperty(g, currentKey);
  const cm = { clientModules: { "a#": { id: "1", chunks: [], name: "" } } };
  /** @type {unknown[]} */
  const seenDuringRender = [];
  // An inline closure-bound action encrypts while the page component runs.
  const pageModule = {
    default: () => {
      const legacy = /** @type {{ clientReferenceManifestsPerPage: Record<string, unknown> } | undefined} */ (g[legacyKey]);
      seenDuringRender.push(legacy?.clientReferenceManifestsPerPage["/blog/[slug]"]);
      return { page: 1 };
    },
  };
  try {
    const dynamic = entryFor({ route: "/blog/[slug]", loadClientManifest: () => Promise.resolve({ default: cm }) }, pageModule);
    const res = await render(dynamic, { loadFlightServer: fakeFlightServer(), loadSSRDeps: fakeSSR() });
    await res.text();
    assert.deepEqual(seenDuringRender, [cm]);
    const current = /** @type {{ clientReferenceManifestsPerRoute: Map<string, unknown> }} */ (g[currentKey]);
    assert.deepEqual([...current.clientReferenceManifestsPerRoute.keys()], ["/blog/[slug]"], "never the request path /blog/post");
  } finally {
    Reflect.deleteProperty(g, legacyKey);
    Reflect.deleteProperty(g, currentKey);
  }
});

void test("renderRSC: ?_rsc= without the RSC header is a document request and gets HTML", async () => {
  // Next decides by the RSC header (getRequestMeta isRSCRequest); a shared or
  // bookmarked URL that kept the cache-busting parameter must still render.
  const deps = { loadFlightServer: fakeFlightServer(), loadSSRDeps: fakeSSR() };
  const res = await renderRSC(entryFor(), new Request("https://app.example.com/blog/post?_rsc=abc12"), {}, { waitUntil() { /* fake ctx */ } }, { params: {} }, {}, deps);
  assert.equal(res.status, 200);
  assert.match(res.headers.get("content-type") ?? "", /^text\/html/);
  assert.match(await res.text(), /<!DOCTYPE html>/);
});

/**
 * A Flight server whose page throws `err` after the root row went out, the
 * way an async page outlined into its own task does.
 *
 * @param {unknown} err
 * @returns {NonNullable<RenderDeps["loadFlightServer"]>}
 */
function lateFailingFlightServer(err) {
  return () =>
    Promise.resolve({
      server: {
        /**
         * @param {unknown} _model
         * @param {unknown} _config
         * @param {import("./vendor/react-server-dom-webpack/server.edge.mjs").RenderToReadableStreamOptions} [options]
         */
        renderToReadableStream: (_model, _config, options) => {
          let step = 0;
          const enc = new TextEncoder();
          return new ReadableStream({
            async pull(controller) {
              step++;
              if (step === 1) {
                controller.enqueue(enc.encode('0:"$L1"\n'));
                return;
              }
              await new Promise((r) => setTimeout(r, 5));
              const digest = options?.onError?.(err);
              controller.enqueue(enc.encode(`1:E${JSON.stringify({ digest })}\n`));
              controller.close();
            },
          });
        },
      },
    });
}

void test("renderRSC without SSR: notFound()/redirect() in an async page still decide the status", async () => {
  const noSSR = () => Promise.resolve(null);
  const nf = await render(entryFor(), { loadFlightServer: lateFailingFlightServer(Object.assign(new Error("x"), { digest: "NEXT_HTTP_ERROR_FALLBACK;404" })), loadSSRDeps: noSSR });
  assert.equal(nf.status, 404);
  await nf.text();
  const rd = await render(entryFor(), { loadFlightServer: lateFailingFlightServer(Object.assign(new Error("x"), { digest: "NEXT_REDIRECT;push;/in;307;" })), loadSSRDeps: noSSR });
  assert.equal(rd.status, 307);
  assert.equal(rd.headers.get("location"), "/in");
  // An ordinary late error stays in the payload; the page is still served.
  const plain = await render(entryFor(), { loadFlightServer: lateFailingFlightServer(new Error("boom")), loadSSRDeps: noSSR });
  assert.equal(plain.status, 200);
  assert.match(await plain.text(), /\$L1/);
});

void test("wrapFlightInHtmlShell: a UTF-8 lead byte held across chunks survives a binary chunk", async () => {
  const a = new Uint8Array([0x30, 0x3a, 0x22, 0xc3]);
  const b = new Uint8Array([0xff, 0xfe, 0x0a]);
  const out = await readAll(wrapFlightInHtmlShell(streamOf(a, b), { responseHeaders: new Headers(), setCookies: [] }, "", []));
  /** @type {number[]} */
  const bytes = [];
  for (const m of out.matchAll(/push\(\[([13]),("(?:[^"\\]|\\.)*")\]\)/g)) {
    /** @type {unknown} */
    const parsed = JSON.parse(m[2] ?? '""');
    const value = typeof parsed === "string" ? parsed : "";
    if (m[1] === "1") bytes.push(...new TextEncoder().encode(value));
    else {
      const bin = atob(value);
      for (let i = 0; i < bin.length; i++) bytes.push(bin.charCodeAt(i));
    }
  }
  assert.deepEqual(bytes, [...a, ...b]);
});

void test("bufferUntil: stops when told, then streams the rest; cancel reaches the source", async () => {
  let stop = false;
  let cancelled = /** @type {unknown} */ (null);
  const enc = new TextEncoder();
  let n = 0;
  /** @type {ReadableStream<Uint8Array>} */
  const source = new ReadableStream({
    pull(c) {
      n++;
      if (n === 1) {
        stop = true;
        c.enqueue(enc.encode("a"));
      } else if (n <= 3) c.enqueue(enc.encode(String(n)));
      else c.close();
    },
    cancel(reason) {
      cancelled = reason;
    },
  });
  const out = await bufferUntil(source, () => stop);
  assert.equal(await readAll(out), "a23");

  /** @type {ReadableStream<Uint8Array>} */
  const endless = new ReadableStream({ pull(c) { c.enqueue(enc.encode("x")); }, cancel(r) { cancelled = r; } });
  const second = await bufferUntil(endless, () => true);
  await second.cancel("bye");
  assert.equal(cancelled, "bye");
});

void test("bufferUntil: a source error ends buffering and surfaces from the result", async () => {
  const enc = new TextEncoder();
  let n = 0;
  /** @type {ReadableStream<Uint8Array>} */
  const source = new ReadableStream({
    pull(c) {
      n++;
      if (n === 1) c.enqueue(enc.encode("ok"));
      else c.error(new Error("flight broke"));
    },
  });
  const out = await bufferUntil(source, () => false);
  const reader = out.getReader();
  const first = await reader.read();
  assert.equal(new TextDecoder().decode(first.value), "ok");
  await assert.rejects(() => reader.read(), /flight broke/);
});

/**
 * Settle with "pending" when `p` has not settled within `ms`.
 *
 * @template T
 * @param {Promise<T>} p
 * @param {number} ms
 * @returns {Promise<T | "pending">}
 */
function within(p, ms) {
  /** @type {Promise<"pending">} */
  const late = new Promise((r) => {
    setTimeout(() => {
      r("pending");
    }, ms);
  });
  return Promise.race([p, late]);
}

void test("bufferUntil holds at most maxBytes, then streams the rest (bug: a long page was held whole)", async () => {
  const chunk = new Uint8Array(600 * 1024).fill(0x61);
  let pulls = 0;
  /** @type {ReadableStream<Uint8Array>} */
  const source = new ReadableStream(
    {
      pull(c) {
        pulls++;
        if (pulls <= 5) c.enqueue(chunk);
        else c.close();
      },
    },
    { highWaterMark: 0 },
  );
  const out = await bufferUntil(source, () => false, { maxBytes: 1024 * 1024, maxMs: 60_000 });
  // Two chunks reach the cap; the third is not read before the response starts.
  assert.equal(pulls, 2);
  const all = new Uint8Array(await new Response(out).arrayBuffer());
  assert.equal(all.length, 5 * chunk.length);
});

void test("bufferUntil stops waiting after maxMs and still delivers the chunk it was waiting for", async () => {
  const enc = new TextEncoder();
  /** @type {(v?: unknown) => void} */
  let release = () => undefined;
  const gate = new Promise((r) => {
    release = r;
  });
  let n = 0;
  /** @type {ReadableStream<Uint8Array>} */
  const source = new ReadableStream({
    async pull(c) {
      n++;
      if (n === 1) c.enqueue(enc.encode("shell "));
      else if (n === 2) {
        await gate; // a Suspense boundary that resolves late
        c.enqueue(enc.encode("late "));
      } else c.close();
    },
  });
  const buffered = await within(bufferUntil(source, () => false, { maxBytes: 1024 * 1024, maxMs: 20 }), 2_000);
  assert.notEqual(buffered, "pending", "bufferUntil waited for the slow row instead of starting the response");
  if (buffered === "pending") return;
  release();
  assert.equal(await readAll(buffered), "shell late ");
});

void test("bufferUntil: a read that fails after the deadline surfaces from the result", async () => {
  /** @type {(e: unknown) => void} */
  let fail = () => undefined;
  /** @type {ReadableStream<Uint8Array>} */
  const source = new ReadableStream({
    start(c) {
      fail = (e) => {
        c.error(e);
      };
    },
  });
  const out = await bufferUntil(source, () => false, { maxBytes: 1024, maxMs: 5 });
  fail(new Error("late failure"));
  await assert.rejects(() => readAll(out), /late failure/);
});

// Round 6 #5. A `dynamic = "force-static"` page is rendered as static by
// Next: searchParams is {}, and headers() / cookies() are empty, so one
// visitor's query or cookies can never end up in HTML served to others.
void test("renderRSC: a force-static page sees no searchParams, headers or cookies", async () => {
  /** @type {unknown[]} */
  const seen = [];
  const pageModule = {
    dynamic: "force-static",
    default: async (/** @type {{ searchParams: Promise<Record<string, unknown>> }} */ props) => {
      seen.push(await props.searchParams, [...(await headers()).keys()], (await cookies()).getAll());
      return { page: "static" };
    },
  };
  const request = new Request("https://app.example.com/blog/post?q=1", { headers: { cookie: "session=alice", "x-user": "alice" } });
  const res = await renderRSC(entryFor({}, pageModule), request, {}, { waitUntil() { /* fake ctx */ } }, { params: { slug: "post" } }, {}, {
    loadFlightServer: fakeFlightServer(),
    loadSSRDeps: fakeSSR(),
  });
  assert.equal(res.status, 200);
  await res.text();
  assert.deepEqual(seen, [{}, [], []]);

  // A layout's segment config applies to the pages under it; the page's own wins.
  /** @type {unknown[]} */
  const dynamicSeen = [];
  const dynamicPage = {
    dynamic: "force-dynamic",
    default: async (/** @type {{ searchParams: Promise<Record<string, unknown>> }} */ props) => {
      dynamicSeen.push(await props.searchParams);
      return { page: "dynamic" };
    },
  };
  const layout = () => Promise.resolve({ dynamic: "force-static", default: (/** @type {Record<string, unknown>} */ p) => p["children"] });
  const again = await renderRSC(entryFor({ loadLayouts: [layout] }, dynamicPage), new Request("https://app.example.com/x?q=2"), {}, null, { params: {} }, {}, {
    loadFlightServer: fakeFlightServer(),
    loadSSRDeps: fakeSSR(),
  });
  await again.text();
  assert.deepEqual(dynamicSeen, [{ q: "2" }]);

  /** @type {unknown[]} */
  const inherited = [];
  const plainPage = {
    default: async (/** @type {{ searchParams: Promise<Record<string, unknown>> }} */ props) => {
      inherited.push(await props.searchParams, (await headers()).get("x-user"));
      return { page: "plain" };
    },
  };
  const third = await renderRSC(entryFor({ loadLayouts: [layout] }, plainPage), new Request("https://app.example.com/x?q=3", { headers: { "x-user": "bob" } }), {}, null, { params: {} }, {}, {
    loadFlightServer: fakeFlightServer(),
    loadSSRDeps: fakeSSR(),
  });
  await third.text();
  assert.deepEqual(inherited, [{}, null]);
});

void test("renderRSC: force-static is read from a compiled page.js loader tree too", async () => {
  /** @type {unknown[]} */
  const seen = [];
  const userPage = {
    dynamic: "force-static",
    default: async (/** @type {{ searchParams: Promise<Record<string, unknown>> }} */ props) => {
      seen.push(await props.searchParams, (await cookies()).getAll());
      return { page: "tree" };
    },
  };
  const pageModule = {
    tree: [
      "",
      {
        modal: ["(.)x", {}, {}],
        children: ["blog", {}, { page: [() => Promise.resolve(userPage), "app/blog/page.js"] }],
      },
      {
        layout: [() => Promise.reject(new Error("layout loader failed")), "app/layout.js"],
      },
    ],
  };
  const request = new Request("https://app.example.com/blog?q=1", { headers: { cookie: "session=alice" } });
  const res = await renderRSC(entryFor({}, pageModule), request, {}, null, { params: {} }, {}, {
    loadFlightServer: fakeFlightServer(),
    loadSSRDeps: fakeSSR(),
  });
  await res.text();
  assert.deepEqual(seen, [{}, []]);
});
