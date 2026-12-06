// @ts-check
// Tests for the M3 streaming path. Run with: node --test ssr_streaming.test.mjs
//
// These assert its CONTRACT: that it suspends rather than awaits, and that it
// refuses to run without the vendored standard-condition React it needs. A
// fake React stands in for the vendored build.
import { test } from "node:test";
import assert from "node:assert/strict";

import { createStreamingRoot, renderToHtmlStreaming } from "./ssr.mjs";

/**
 * @typedef {import("./ssr.mjs").SSRDeps} SSRDeps
 * @typedef {import("./vendor/react-dom/server.edge.mjs").RenderToReadableStreamOptions} DomOptions
 * @typedef {import("./vendor/react-server-dom-webpack/client.edge.mjs").CreateFromReadableStreamOptions} ClientOptions
 */

/** @returns {NonNullable<SSRDeps["React"]>} */
function fakeReact() {
  return {
    // Tags what it was asked to use, so the test can see the element suspends
    // on exactly the pending root.
    use: (usable) => /** @type {never} */ ({ used: usable }),
    createElement: (type) => ({ type, props: {}, key: null }),
  };
}

/** @returns {ReadableStream<Uint8Array>} */
function emptyFlight() {
  return new ReadableStream({
    start(c) {
      c.close();
    },
  });
}

/**
 * @param {string} marker
 * @returns {Promise<import("./vendor/react-dom/server.edge.mjs").ReactDOMServerReadableStream>}
 */
function htmlStream(marker) {
  return Promise.resolve(Object.assign(new Response(marker).body ?? emptyFlight(), { allReady: Promise.resolve() }));
}

/**
 * @param {{
 *   rootPromise?: PromiseLike<unknown>,
 *   onClient?: (options: ClientOptions) => void,
 *   onRender?: (element: unknown, options: DomOptions | undefined) => void,
 * }} [opts]
 * @returns {Pick<SSRDeps, "client" | "dom">}
 */
function fakeDeps({ rootPromise = Promise.resolve("root"), onClient, onRender } = {}) {
  return {
    client: {
      createFromReadableStream: (_stream, options) => {
        onClient?.(options);
        return rootPromise;
      },
    },
    dom: {
      renderToReadableStream: (element, options) => {
        onRender?.(element, options);
        return htmlStream("html-stream");
      },
    },
  };
}

void test("createStreamingRoot builds an element that use()s the pending root", () => {
  const pending = Promise.resolve("root");
  const el = /** @type {{ type: () => unknown }} */ (createStreamingRoot(fakeReact(), pending));
  assert.equal(typeof el.type, "function", "expected a React element wrapping a component");
  assert.deepEqual(el.type(), { used: pending });
});

void test("createStreamingRoot rejects a React without use() — the M3 prerequisite", () => {
  assert.throws(() => createStreamingRoot(null, Promise.resolve()), TypeError);
  assert.throws(() => createStreamingRoot({ createElement: () => null }, Promise.resolve()), TypeError);
  assert.throws(() => createStreamingRoot({ use: () => null }, Promise.resolve()), TypeError);
});

// The whole point of M3: the Flight root must NOT be awaited before Fizz starts,
// or Suspense boundaries have nothing left to stream.
void test("renderToHtmlStreaming does not await the flight root before rendering", async () => {
  /** @type {(v: unknown) => void} */
  let resolveFlight = () => undefined;
  /** @type {Promise<unknown>} */
  const neverYet = new Promise((r) => {
    resolveFlight = r;
  });
  let renderCalled = false;

  const deps = fakeDeps({ rootPromise: neverYet, onRender: () => { renderCalled = true; } });
  const out = await renderToHtmlStreaming(deps, fakeReact(), emptyFlight(), { scripts: [] }, {});
  assert.equal(await new Response(out).text(), "html-stream");
  assert.ok(renderCalled, "renderToReadableStream must run while Flight is still pending");
  resolveFlight("late");
});

void test("renderToHtmlStreaming forwards bootstrap options and omits an empty script list", async () => {
  /** @type {(DomOptions | undefined)[]} */
  const seen = [];
  const deps = fakeDeps({ onRender: (_el, opts) => seen.push(opts) });
  const signal = new AbortController().signal;
  const onError = () => undefined;
  await renderToHtmlStreaming(
    deps,
    fakeReact(),
    emptyFlight(),
    { scripts: ["/a.js"], flightInit: "init()", nonce: "n", onError },
    { abortSignal: signal },
  );
  assert.deepEqual(seen[0], {
    bootstrapScripts: ["/a.js"],
    bootstrapScriptContent: "init()",
    nonce: "n",
    signal,
    onError,
  });

  await renderToHtmlStreaming(deps, fakeReact(), emptyFlight(), { scripts: [] }, undefined);
  const second = seen[1];
  assert.ok(second);
  assert.equal(second.bootstrapScripts, undefined, "empty list must be omitted, not passed");
  assert.equal(second.signal, undefined);
});

void test("renderToHtmlStreaming refuses to run without a usable React", async () => {
  await assert.rejects(() => renderToHtmlStreaming(fakeDeps(), null, emptyFlight(), {}, undefined), TypeError);
});

// React 19's react-server-dom-webpack/client.edge reads
// options.serverConsumerManifest.moduleMap inside createResponseFromOptions
// (while React 18/canary read options.ssrManifest.moduleMap). Omitting
// serverConsumerManifest throws: Cannot read properties of undefined (reading 'moduleMap').
void test("renderToHtmlStreaming passes both serverConsumerManifest and ssrManifest to createFromReadableStream", async () => {
  /** @type {ClientOptions[]} */
  const captured = [];
  const manifest = {
    moduleMap: { 42: { "*": { id: "chunk42", chunks: [], name: "*" } } },
    serverModuleMap: { act1: { id: "act1" } },
    moduleLoading: { prefix: "/_next/" },
  };
  const deps = fakeDeps({ onClient: (options) => captured.push(options) });

  await renderToHtmlStreaming(deps, fakeReact(), emptyFlight(), { scripts: [], ssrManifest: manifest, nonce: "n-1" }, {});
  const first = captured[0];
  assert.ok(first);
  assert.deepEqual(first.serverConsumerManifest, manifest);
  assert.deepEqual(first.ssrManifest, manifest);
  assert.equal(first.nonce, "n-1");

  // Default manifest when caller omits ssrManifest must also carry serverModuleMap.
  await renderToHtmlStreaming(deps, fakeReact(), emptyFlight(), { scripts: [] }, {});
  const second = captured[1];
  assert.ok(second);
  assert.deepEqual(second.serverConsumerManifest, { moduleMap: {}, serverModuleMap: null, moduleLoading: null });
  assert.deepEqual(second.ssrManifest, second.serverConsumerManifest);
});
