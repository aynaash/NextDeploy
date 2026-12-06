// @ts-check
// Tests for rsc.mjs. Run with: node --test rsc.test.mjs
//
// renderRSC is driven end to end with fake React builds injected through its
// `deps` parameter (the real ones exist only inside a compiled bundle). The
// fakes speak a toy Flight format: row 0 carries the JSON of the composed tree.
import { test } from "node:test";
import assert from "node:assert/strict";

import {
  renderRSC,
  resolveComponent,
  describeMissingComponent,
  nextControlFlowResponse,
  wrapFlightInHtmlShell,
} from "./rsc.mjs";
import { draftMode } from "./context.mjs";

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
  const res = nextControlFlowResponse(Object.assign(new Error("x"), { digest: "NEXT_HTTP_ERROR_FALLBACK;404" }), "https://a.example/");
  assert.equal(res?.status, 404);
});

void test("nextControlFlowResponse maps redirect() to a Location response", () => {
  const res = nextControlFlowResponse(
    Object.assign(new Error("x"), { digest: "NEXT_REDIRECT;replace;/login;308;" }),
    "https://a.example/account",
  );
  assert.equal(res?.status, 308);
  assert.equal(res.headers.get("location"), "https://a.example/login");
});

void test("nextControlFlowResponse reads the message when there is no digest", () => {
  const res = nextControlFlowResponse(new Error("NEXT_REDIRECT;push;https://b.example/x"), "https://a.example/");
  assert.equal(res?.status, 307, "missing status defaults to 307");
  assert.equal(res.headers.get("location"), "https://b.example/x");
});

// Bug: the status went straight to Response.redirect, which throws a
// RangeError for anything but 301/302/303/307/308, so the redirect became a 500.
void test("nextControlFlowResponse falls back to 307 for a status Response.redirect rejects", () => {
  for (const status of ["200", "404", "999", "abc"]) {
    const res = nextControlFlowResponse(new Error(`NEXT_REDIRECT;push;/x;${status};`), "https://a.example/");
    assert.equal(res?.status, 307, status);
  }
});

void test("nextControlFlowResponse: an empty target redirects to /", () => {
  const res = nextControlFlowResponse(new Error("NEXT_REDIRECT;push;;303;"), "https://a.example/deep/page");
  assert.equal(res?.status, 303);
  assert.equal(res.headers.get("location"), "https://a.example/");
});

void test("nextControlFlowResponse ignores ordinary errors and non-errors", () => {
  assert.equal(nextControlFlowResponse(new Error("boom"), "https://a.example/"), null);
  assert.equal(nextControlFlowResponse("boom", "https://a.example/"), null);
  assert.equal(nextControlFlowResponse({ digest: 42 }, "https://a.example/"), null);
  assert.equal(nextControlFlowResponse(null, "https://a.example/"), null);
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
      (await draftMode()).enable();
      return { page: "draft" };
    },
  };
  const res = await render(entryFor({ ppr: true }, pageModule), { loadFlightServer: fakeFlightServer(), loadSSRDeps: fakeSSR() });
  assert.equal(res.status, 200);
  assert.match(res.headers.get("set-cookie") ?? "", /__prerender_bypass=1/);
  assert.equal(res.headers.get("x-nextcompile-ppr"), "dynamic-streaming-fallback");
  await res.text();
});

void test("renderRSC maps notFound() and redirect() thrown while composing", async () => {
  const deps = { loadFlightServer: fakeFlightServer(), loadSSRDeps: fakeSSR() };
  const notFound = await render(entryFor({}, { default: () => throwDigest("NEXT_HTTP_ERROR_FALLBACK;404") }), deps);
  assert.equal(notFound.status, 404);
  const redirect = await render(entryFor({}, { default: () => throwDigest("NEXT_REDIRECT;replace;/login;307;") }), deps);
  assert.equal(redirect.status, 307);
  assert.equal(redirect.headers.get("location"), "https://app.example.com/login");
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

void test("renderRSC keeps rendering when metadata resolution fails", async () => {
  const pageModule = {
    default: () => ({ page: "ok" }),
    generateMetadata: () => Promise.reject(new Error("cms down")),
  };
  const res = await render(entryFor({}, pageModule), { loadFlightServer: fakeFlightServer(), loadSSRDeps: fakeSSR() });
  assert.equal(res.status, 200);
  assert.ok((await res.text()).includes('{"page":"ok"}'));
});
