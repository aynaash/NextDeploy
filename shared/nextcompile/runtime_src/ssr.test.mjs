// @ts-check
// Tests for the SSR layer (Flight → HTML). Run with: node --test ssr.test.mjs
//
// The pure/compositional surface (manifest derivation, URL building, Flight
// framing, stream composition) is tested directly; renderToHtml is driven with
// fake React builds through its loadDeps parameter, and the real loader is
// checked against the source tree, where the vendored builds are absent.
import { test } from "node:test";
import assert from "node:assert/strict";

import {
  buildSSRManifest,
  bootstrapScriptURLs,
  htmlEscapeJsonString,
  flightChunkScript,
  flightBinaryChunkScript,
  composeHtmlWithFlight,
  createFlightInliner,
  stylesheetLinkTags,
  createHeadInjector,
  escapeAttr,
  nonceAttribute,
  quietCancel,
  renderToHtml,
  loadSSRDeps,
  ssrLoadFailure,
  FLIGHT_INIT,
  flightInitScript,
} from "./ssr.mjs";

/**
 * @typedef {import("./ssr.mjs").SSRDeps} SSRDeps
 * @typedef {import("./vendor/react-dom/server.edge.mjs").RenderToReadableStreamOptions} DomOptions
 * @typedef {import("./vendor/react-server-dom-webpack/client.edge.mjs").CreateFromReadableStreamOptions} ClientOptions
 */

const LS = String.fromCharCode(0x2028);
const PS = String.fromCharCode(0x2029);

// --- helpers ----------------------------------------------------------------

const enc = new TextEncoder();
const dec = new TextDecoder();

/**
 * @param {...(string | Uint8Array)} chunks
 * @returns {ReadableStream<Uint8Array>}
 */
function streamOf(...chunks) {
  return new ReadableStream({
    start(c) {
      for (const ch of chunks) c.enqueue(typeof ch === "string" ? enc.encode(ch) : ch);
      c.close();
    },
  });
}

/**
 * @param {unknown} err
 * @returns {ReadableStream<Uint8Array>}
 */
function failingStream(err) {
  return new ReadableStream({
    start(c) {
      c.error(err);
    },
  });
}

/**
 * A source that never ends on its own and records whether it was cancelled.
 *
 * @returns {{ stream: ReadableStream<Uint8Array>, cancelled: () => boolean }}
 */
function endlessSource() {
  let cancelled = false;
  /** @type {ReadableStream<Uint8Array>} */
  const stream = new ReadableStream({
    pull() {
      // Produces nothing until cancelled.
    },
    cancel() {
      cancelled = true;
    },
  });
  return { stream, cancelled: () => cancelled };
}

/**
 * @param {ReadableStream<Uint8Array>} stream
 * @returns {Promise<string>}
 */
async function readAll(stream) {
  const reader = stream.getReader();
  let out = "";
  for (;;) {
    const step = await reader.read();
    if (step.done) break;
    out += dec.decode(step.value, { stream: true });
  }
  return out + dec.decode();
}

/**
 * @param {Uint8Array[]} chunks
 * @returns {string}
 */
function decodeAll(chunks) {
  const d = new TextDecoder();
  return chunks.map((c) => d.decode(c, { stream: true })).join("") + d.decode();
}

/**
 * @param {unknown} v
 * @returns {v is () => unknown}
 */
function isThunk(v) {
  return typeof v === "function";
}

/**
 * @param {string} html
 * @returns {Promise<import("./vendor/react-dom/server.edge.mjs").ReactDOMServerReadableStream>}
 */
function domStream(html) {
  return Promise.resolve(Object.assign(streamOf(html), { allReady: Promise.resolve() }));
}

/**
 * Fake SSR builds. The client decodes row 0 of a toy Flight stream; the DOM
 * renderer prints the element (resolving a React.use() root when given React).
 *
 * @param {{
 *   withReact?: boolean,
 *   readFlight?: boolean,
 *   failRender?: boolean,
 *   clientOptions?: ClientOptions[],
 *   domOptions?: DomOptions[],
 * }} [opts]
 * @returns {SSRDeps}
 */
function fakeDeps({ withReact = false, readFlight = true, failRender = false, clientOptions = [], domOptions = [] } = {}) {
  /** @type {SSRDeps["React"]} */
  const React = withReact
    ? {
        // The fake "suspends" by handing the thenable back; the fake DOM awaits it.
        use: (usable) => /** @type {never} */ (usable),
        createElement: (type) => ({ type, props: {}, key: null }),
      }
    : null;
  return {
    client: {
      createFromReadableStream: (stream, options) => {
        clientOptions.push(options);
        if (!readFlight) return new Promise(() => undefined);
        return readAll(stream).then((text) => {
          /** @type {unknown} */
          const value = JSON.parse(/^0:(.*)$/m.exec(text)?.[1] ?? "null");
          return value;
        });
      },
    },
    dom: {
      renderToReadableStream: async (element, options = {}) => {
        domOptions.push(options);
        if (failRender) throw new Error("shell failed");
        /** @type {unknown} */
        let value = element;
        const type = typeof element === "object" && element !== null && "type" in element ? element.type : undefined;
        if (React && isThunk(type)) {
          value = await type();
        }
        return domStream(`<!DOCTYPE html><html><head></head><body>${JSON.stringify(value)}</body></html>`);
      },
    },
    React,
  };
}

// --- buildSSRManifest -------------------------------------------------------

// The regression this pins: a webpack build (what we force for Cloudflare)
// emits edgeSSRModuleMapping as {} and fills ssrModuleMapping. Preferring
// "edge" because it sounds more edge-appropriate yields an empty moduleMap,
// and every "use client" boundary fails to resolve at render time.
void test("buildSSRManifest skips an EMPTY edgeSSRModuleMapping for the populated one", () => {
  const got = buildSSRManifest({
    edgeSSRModuleMapping: {},
    ssrModuleMapping: { 492: { "*": { id: "6166", chunks: [] } } },
    serverModuleMap: { action1: { id: "9001" } },
    moduleLoading: { prefix: "/_next/", crossOrigin: null },
  });
  assert.deepEqual(got.moduleMap, { 492: { "*": { id: "6166", chunks: [] } } });
  assert.deepEqual(got.serverModuleMap, { action1: { id: "9001" } });
  assert.deepEqual(got.moduleLoading, { prefix: "/_next/", crossOrigin: null });
});

void test("buildSSRManifest prefers edge mapping when it is actually populated", () => {
  const got = buildSSRManifest({
    edgeSSRModuleMapping: { 1: { "*": { id: "edge" } } },
    ssrModuleMapping: { 2: { "*": { id: "node" } } },
  });
  assert.deepEqual(got.moduleMap, { 1: { "*": { id: "edge" } } });
  assert.equal(got.serverModuleMap, null);
});

void test("buildSSRManifest unwraps a JSON module's .default", () => {
  const got = buildSSRManifest({ default: { ssrModuleMapping: { 7: {} }, moduleLoading: null } });
  assert.deepEqual(got.moduleMap, { 7: {} });
  assert.equal(got.serverModuleMap, null);
});

void test("buildSSRManifest tolerates null/empty/malformed manifests", () => {
  for (const input of [null, undefined, {}, { default: null }, "manifest", { serverModuleMap: "x", moduleLoading: 3 }]) {
    const got = buildSSRManifest(input);
    assert.deepEqual(got.moduleMap, {}, "malformed manifest input");
    assert.equal(got.serverModuleMap, null);
    assert.equal(got.moduleLoading, null);
  }
});

// --- bootstrapScriptURLs ----------------------------------------------------

void test("bootstrapScriptURLs maps dist-relative chunks onto /_next/ URLs in order", () => {
  const got = bootstrapScriptURLs([
    "static/chunks/webpack-5adebf9f62dc3001.js",
    "static/chunks/main-app-da1490cb1b408188.js",
    "static/chunks/app/page-e1e2856be569970d.js",
  ]);
  assert.deepEqual(got, [
    "/_next/static/chunks/webpack-5adebf9f62dc3001.js",
    "/_next/static/chunks/main-app-da1490cb1b408188.js",
    "/_next/static/chunks/app/page-e1e2856be569970d.js",
  ]);
});

void test("bootstrapScriptURLs honours assetPrefix and strips its trailing slash", () => {
  const got = bootstrapScriptURLs(["static/chunks/a.js"], { assetPrefix: "https://cdn.example.com/" });
  assert.deepEqual(got, ["https://cdn.example.com/_next/static/chunks/a.js"]);
});

void test("bootstrapScriptURLs falls back to basePath, and assetPrefix wins over it", () => {
  assert.deepEqual(bootstrapScriptURLs(["static/a.js"], { basePath: "/docs" }), ["/docs/_next/static/a.js"]);
  assert.deepEqual(
    bootstrapScriptURLs(["static/a.js"], { basePath: "/docs", assetPrefix: "https://cdn.io" }),
    ["https://cdn.io/_next/static/a.js"],
  );
});

void test("bootstrapScriptURLs never emits a doubled slash", () => {
  assert.deepEqual(bootstrapScriptURLs(["/static/chunks/a.js"], { assetPrefix: "/p/" }), ["/p/_next/static/chunks/a.js"]);
});

void test("bootstrapScriptURLs returns [] for empty/absent input and skips non-strings", () => {
  assert.deepEqual(bootstrapScriptURLs([]), []);
  assert.deepEqual(bootstrapScriptURLs(undefined), []);
  assert.deepEqual(bootstrapScriptURLs(null), []);
  assert.deepEqual(bootstrapScriptURLs(["", 7, null, "a.js"]), ["/_next/a.js"]);
});

// --- Flight framing ---------------------------------------------------------

void test("htmlEscapeJsonString neutralizes script-terminating and line-separator chars", () => {
  assert.equal(htmlEscapeJsonString("<"), "\\u003c");
  assert.equal(htmlEscapeJsonString(">"), "\\u003e");
  assert.equal(htmlEscapeJsonString("&"), "\\u0026");
  assert.equal(htmlEscapeJsonString(LS), "\\u2028");
  assert.equal(htmlEscapeJsonString(PS), "\\u2029");
  assert.equal(htmlEscapeJsonString("plain"), "plain");
});

// The XSS case: RSC payload data containing a literal </script> must not be
// able to close the inlining <script> element.
void test("flightChunkScript cannot be broken out of with </script>", () => {
  const out = flightChunkScript('4:["</script><img src=x onerror=alert(1)>"]');
  assert.ok(!out.slice(0, -"</script>".length).includes("</script>"), `leaked: ${out}`);
  assert.ok(out.includes("\\u003c/script\\u003e"), `not escaped: ${out}`);
  assert.ok(out.endsWith("</script>"));
});

void test("flightChunkScript emits the self-initializing push form", () => {
  // Every chunk re-initializes because our scripts interleave with React's
  // stream and can precede bootstrapScriptContent.
  const out = flightChunkScript("1:hello");
  assert.ok(out.startsWith("<script>(self.__next_f=self.__next_f||[]).push([1,"), out);
  assert.ok(out.includes('"1:hello"'), out);
});

void test("flightChunkScript threads a CSP nonce onto the tag, escaped", () => {
  assert.ok(flightChunkScript("x", "abc123").startsWith('<script nonce="abc123">'));
  const hostile = flightChunkScript("x", '"><img src=x onerror=alert(1)>');
  assert.ok(hostile.startsWith('<script nonce="&quot;&gt;&lt;img'), hostile);
});

void test("FLIGHT_INIT is the [0] bootstrap marker and is self-initializing", () => {
  assert.equal(FLIGHT_INIT, "(self.__next_f=self.__next_f||[]).push([0])");
});

void test("escapeAttr and nonceAttribute escape attribute breakouts", () => {
  assert.equal(escapeAttr(`a&"<>b`), "a&amp;&quot;&lt;&gt;b");
  assert.equal(nonceAttribute(undefined), "");
  assert.equal(nonceAttribute(""), "");
  assert.equal(nonceAttribute("r4nd"), ' nonce="r4nd"');
});

void test("quietCancel swallows rejections and synchronous throws", async () => {
  const { stream, cancelled } = endlessSource();
  quietCancel(stream, "bye");
  await Promise.resolve();
  assert.ok(cancelled());
  quietCancel({ cancel: () => Promise.reject(new Error("locked")) });
  quietCancel({
    cancel: () => {
      throw new TypeError("not cancellable");
    },
  });
});

// --- composeHtmlWithFlight --------------------------------------------------

void test("composeHtmlWithFlight emits HTML first, then the flight payload", async () => {
  const html = streamOf("<!DOCTYPE html><html><body>", "<div>hi</div></body></html>");
  const out = await readAll(composeHtmlWithFlight(html, streamOf('0:["hello"]\n')));
  assert.ok(out.startsWith("<!DOCTYPE html>"), `must not precede the doctype:\n${out}`);
  assert.ok(out.includes("<div>hi</div>"), out);
  // No flight script may appear before the document has opened — a <script>
  // ahead of <!DOCTYPE html> puts the browser into quirks mode.
  assert.ok(out.indexOf("self.__next_f") > out.indexOf("<!DOCTYPE html>"), out);
});

void test("composeHtmlWithFlight never injects a flight script inside a tag Fizz split across chunks", async () => {
  // Fizz flushes in 2 KB views, so one task's output can end mid-tag; it
  // reaches a tag boundary only when its task ends. Here the flight row is
  // ready before the HTML, the tag is split across two chunks of one task,
  // and a real macrotask gap follows: the script must land in that gap,
  // after the closed tag, not between its halves and not only at the end.
  /** @type {ReadableStream<Uint8Array>} */
  const html = new ReadableStream({
    async start(c) {
      c.enqueue(enc.encode('<!DOCTYPE html><html><body><div class="a'));
      for (let i = 0; i < 20; i++) await Promise.resolve(); // same task
      c.enqueue(enc.encode('">hi</div>'));
      await new Promise((r) => setTimeout(r, 10)); // the task ends: a real gap
      c.enqueue(enc.encode("<p>after</p></body></html>"));
      c.close();
    },
  });
  const out = await readAll(composeHtmlWithFlight(html, streamOf("1:x\n")));
  assert.ok(out.includes('<div class="a">hi</div>'), `script landed inside a tag:\n${out}`);
  const script = out.indexOf("self.__next_f");
  assert.ok(script > out.indexOf("</div>"), out);
  assert.ok(script < out.indexOf("<p>after</p>"), `script waited for the end instead of the gap:\n${out}`);
});

void test("composeHtmlWithFlight inlines a non-UTF-8 flight row as base64, the way Next does", async () => {
  // A Flight binary row (a typed array the action or page returned) is not
  // valid UTF-8. Decoding it as text would replace bytes with U+FFFD; Next
  // pushes such a chunk as [3, base64] and its client decodes it with atob.
  const bytes = new Uint8Array([0x31, 0x3a, 0xff, 0x00, 0xc3, 0x28, 0x0a]);
  const out = await readAll(
    composeHtmlWithFlight(streamOf("<!DOCTYPE html><html><body></body></html>"), streamOf("0:\"a\"\n", bytes, "2:\"é\"\n")),
  );
  const b64 = btoa(String.fromCodePoint(...bytes));
  assert.ok(out.includes(`push([3,"${b64}"])`), out);
  assert.ok(!out.includes("\uFFFD") && !out.includes("\\ufffd"), out);
  // Text rows around it still go out as [1, text], in order.
  assert.ok(out.indexOf('push([1,"0:\\"a\\"\\n"])') < out.indexOf("push([3,"), out);
  assert.ok(out.indexOf("push([3,") < out.indexOf('push([1,"2:\\"é\\"\\n"])'), out);
});

/**
 * The bytes Next's client rebuilds from the __next_f pushes in `scripts`:
 * [1, text] re-encoded as UTF-8, [3, base64] decoded with atob.
 *
 * @param {string[]} scripts
 * @returns {number[]}
 */
function rebuiltFlightBytes(scripts) {
  /** @type {number[]} */
  const out = [];
  for (const s of scripts) {
    const m = /push\((\[.*\])\)<\/script>$/s.exec(s);
    assert.ok(m?.[1], s);
    /** @type {unknown} */
    const push = JSON.parse(m[1]);
    assert.ok(Array.isArray(push));
    /** @type {unknown[]} */
    const entry = push;
    const kind = entry[0];
    const payload = entry[1];
    assert.ok(typeof payload === "string");
    if (kind === 1) out.push(...enc.encode(payload));
    else out.push(...Array.from(atob(payload), (c) => c.charCodeAt(0)));
  }
  return out;
}

void test("createFlightInliner keeps a byte-order mark that starts a later chunk (bug: stripped at every chunk)", () => {
  // A 6-byte text row whose content begins with U+FEFF, split so the BOM
  // opens the second chunk. The client rebuilds the row byte for byte, so
  // dropping those 3 bytes corrupts every row after it.
  const head = enc.encode("1:T6,");
  const body = new Uint8Array([0xef, 0xbb, 0xbf, 0x61, 0x62, 0x63, 0x0a]);
  const inliner = createFlightInliner();
  const scripts = [...inliner.push(head), ...inliner.push(body), ...inliner.flush()];
  assert.deepEqual(rebuiltFlightBytes(scripts), [...head, ...body]);

  // The same holds for the very first chunk and for a binary row whose bytes
  // happen to start with EF BB BF.
  const first = createFlightInliner();
  const bom = new Uint8Array([0xef, 0xbb, 0xbf, 0x30, 0x3a, 0x0a]);
  assert.deepEqual(rebuiltFlightBytes([...first.push(bom), ...first.flush()]), [...bom]);
  const bin = createFlightInliner();
  const binary = new Uint8Array([0xef, 0xbb, 0xbf, 0xff, 0x00]);
  assert.deepEqual(rebuiltFlightBytes([...bin.push(binary), ...bin.flush()]), [...binary]);
});

void test("flightBinaryChunkScript frames bytes as Next's [3, base64] push", () => {
  assert.equal(flightBinaryChunkScript(new Uint8Array([0xff, 0x00])), '<script>(self.__next_f=self.__next_f||[]).push([3,"/wA="])</script>');
  assert.ok(flightBinaryChunkScript(new Uint8Array([1]), "n1").startsWith('<script nonce="n1">'));
});

void test("composeHtmlWithFlight streams flight rows while the HTML stream is idle", async () => {
  /** @type {(v?: unknown) => void} */
  let release = () => undefined;
  const gate = new Promise((r) => {
    release = r;
  });
  let pulls = 0;
  /** @type {ReadableStream<Uint8Array>} */
  const html = new ReadableStream({
    async pull(c) {
      pulls += 1;
      if (pulls === 1) {
        c.enqueue(enc.encode("<!DOCTYPE html><html><body>"));
        return;
      }
      await gate; // a Suspense boundary still pending
      c.enqueue(enc.encode("</body></html>"));
      c.close();
    },
  });
  const reader = composeHtmlWithFlight(html, streamOf("1:x\n")).getReader();
  let seen = "";
  while (!seen.includes("self.__next_f")) {
    const step = await reader.read();
    assert.equal(step.done, false);
    seen += dec.decode(step.value);
  }
  release();
  for (;;) {
    const step = await reader.read();
    if (step.done) break;
    seen += dec.decode(step.value);
  }
  assert.ok(seen.endsWith("</body></html>"), seen);
});

void test("composeHtmlWithFlight emits one script per flight chunk", async () => {
  const out = await readAll(composeHtmlWithFlight(streamOf("<!DOCTYPE html><html></html>"), streamOf("1:a\n", "2:b\n", "3:c\n")));
  assert.equal(out.match(/self\.__next_f=self\.__next_f\|\|\[\]/g)?.length, 3, out);
  for (const frag of ['"1:a\\n"', '"2:b\\n"', '"3:c\\n"']) {
    assert.ok(out.includes(frag), `missing ${frag} in:\n${out}`);
  }
});

// Regression guard on the markHtmlStarted gate: it is resolved in a finally
// block precisely so an empty HTML stream can't deadlock the flight pump.
void test("composeHtmlWithFlight does not hang when the HTML stream is empty", async () => {
  const out = await readAll(composeHtmlWithFlight(streamOf(), streamOf("1:x\n")));
  assert.ok(out.includes('"1:x\\n"'), out);
});

void test("composeHtmlWithFlight completes when there is no flight data", async () => {
  assert.equal(await readAll(composeHtmlWithFlight(streamOf("<html></html>"), streamOf())), "<html></html>");
});

void test("composeHtmlWithFlight reassembles a multi-byte char split across chunks", async () => {
  // "€" is E2 82 AC; splitting it must not yield replacement characters.
  const euro = enc.encode("0:\u20ac\n");
  const out = await readAll(composeHtmlWithFlight(streamOf("<html>"), streamOf(euro.slice(0, 3), euro.slice(3))));
  assert.ok(out.includes("\u20ac"), `lost the multi-byte char:\n${out}`);
  assert.ok(!out.includes("\ufffd"), `replacement char present:\n${out}`);
});

void test("composeHtmlWithFlight surfaces an HTML stream error and cancels the flight source", async () => {
  const flight = endlessSource();
  await assert.rejects(() => readAll(composeHtmlWithFlight(failingStream(new RangeError("render exploded")), flight.stream)), RangeError);
  await Promise.resolve();
  assert.ok(flight.cancelled(), "the flight source must not keep running for an errored response");
});

void test("composeHtmlWithFlight surfaces a flight stream error and cancels the HTML source", async () => {
  /** @type {(() => void) | undefined} */
  let failFlight;
  /** @type {ReadableStream<Uint8Array>} */
  const flight = new ReadableStream({
    start(c) {
      failFlight = () => {
        c.error(new RangeError("flight exploded"));
      };
    },
  });
  let htmlCancelled = false;
  /** @type {ReadableStream<Uint8Array>} */
  const html = new ReadableStream({
    start(c) {
      c.enqueue(enc.encode("<html>"));
      failFlight?.();
    },
    cancel() {
      htmlCancelled = true;
    },
  });
  await assert.rejects(() => readAll(composeHtmlWithFlight(html, flight)), RangeError);
  await Promise.resolve();
  assert.ok(htmlCancelled, "the HTML source must be cancelled once the response errored");
});

// A disconnected client cancels the response; React must stop rendering.
void test("composeHtmlWithFlight cancels both sources when the consumer cancels", async () => {
  const html = endlessSource();
  const flight = endlessSource();
  const out = composeHtmlWithFlight(html.stream, flight.stream);
  await out.cancel("client went away");
  assert.ok(html.cancelled(), "HTML source not cancelled");
  assert.ok(flight.cancelled(), "flight source not cancelled");
});

// --- stylesheets (M2) -------------------------------------------------------

void test("stylesheetLinkTags builds cascade-ordered <link> tags", () => {
  assert.equal(
    stylesheetLinkTags(["static/css/root.css", "static/css/page.css"]),
    '<link rel="stylesheet" href="/_next/static/css/root.css">' +
      '<link rel="stylesheet" href="/_next/static/css/page.css">',
  );
});

void test("stylesheetLinkTags honours assetPrefix and nonce", () => {
  assert.equal(
    stylesheetLinkTags(["static/css/a.css"], { assetPrefix: "https://cdn.io", nonce: "n1" }),
    '<link rel="stylesheet" href="https://cdn.io/_next/static/css/a.css" nonce="n1">',
  );
});

void test("stylesheetLinkTags returns empty string when there is no CSS", () => {
  assert.equal(stylesheetLinkTags([]), "");
  assert.equal(stylesheetLinkTags(undefined), "");
});

// assetPrefix is user-supplied config spliced into a raw HTML attribute.
void test("stylesheetLinkTags escapes an attribute break-out in assetPrefix", () => {
  const out = stylesheetLinkTags(["a.css"], { assetPrefix: '"><script>alert(1)</script>' });
  assert.ok(!out.includes("<script>"), `attribute escaped out: ${out}`);
  assert.ok(out.includes("&quot;"), out);
});

// --- createHeadInjector -----------------------------------------------------

void test("createHeadInjector splices markup directly after <head>", () => {
  const inj = createHeadInjector("<link rel=stylesheet>");
  const out = inj.push(enc.encode("<!DOCTYPE html><html><head><title>x</title></head>"));
  assert.equal(decodeAll(out), "<!DOCTYPE html><html><head><link rel=stylesheet><title>x</title></head>");
});

void test("createHeadInjector handles <head> with attributes and any case, but not <header>", () => {
  const withAttrs = createHeadInjector("XX");
  assert.equal(decodeAll(withAttrs.push(enc.encode('<html><head data-x="1">y'))), '<html><head data-x="1">XXy');

  const upper = createHeadInjector("XX");
  assert.equal(decodeAll(upper.push(enc.encode("<HTML><HEAD\n  lang=en>y"))), "<HTML><HEAD\n  lang=en>XXy");

  // <header> must not be mistaken for <head> — a body-only fragment should
  // fall through to the give-up path instead of injecting mid-element.
  const headerOnly = createHeadInjector("XX", 16);
  const emitted = headerOnly.push(enc.encode("<header>a long body with no head</header>"));
  assert.ok(!decodeAll(emitted).includes("XX"));
});

void test("createHeadInjector buffers across a chunk boundary that splits <head>", () => {
  const inj = createHeadInjector("XX");
  assert.deepEqual(inj.push(enc.encode("<html><he")), []); // withheld
  assert.equal(decodeAll(inj.push(enc.encode("ad><title>t</title>"))), "<html><head>XX<title>t</title>");
});

void test("createHeadInjector waits for the end of a <head ...> tag split across chunks", () => {
  const inj = createHeadInjector("XX");
  assert.deepEqual(inj.push(enc.encode('<html><head data-a="')), []);
  assert.equal(decodeAll(inj.push(enc.encode('1"><title>t</title>'))), '<html><head data-a="1">XX<title>t</title>');
});

// Bug: every push re-decoded the whole buffer through one stateful streaming
// TextDecoder, so a multi-byte character split before <head> was decoded
// twice and corrupted, and a partial character at the end of the matched
// chunk was dropped.
void test("createHeadInjector keeps multi-byte characters intact around the injection", () => {
  const doc = enc.encode('<html data-t="€"><head><title>日本</title>');
  const splitInEuro = doc.indexOf(0x82); // second byte of "€"
  const inj = createHeadInjector("<link>");
  const out = [
    ...inj.push(doc.slice(0, splitInEuro)),
    ...inj.push(doc.slice(splitInEuro, doc.length - 2)), // ends inside "本"
    ...inj.push(doc.slice(doc.length - 2)),
    ...inj.flush(),
  ];
  const text = decodeAll(out);
  assert.equal(text, '<html data-t="€"><head><link><title>日本</title>');
  assert.ok(!text.includes("\ufffd"), text);
});

void test("createHeadInjector gives up past its budget and streams verbatim", () => {
  const inj = createHeadInjector("XX", 8);
  assert.equal(decodeAll(inj.push(enc.encode("no head tag here at all"))), "no head tag here at all");
  // Subsequent chunks pass straight through.
  assert.equal(decodeAll(inj.push(enc.encode("more"))), "more");
});

void test("createHeadInjector with no markup is a pass-through", () => {
  const inj = createHeadInjector("");
  const chunk = enc.encode("<html><head>");
  assert.deepEqual(inj.push(chunk), [chunk]);
});

void test("createHeadInjector flushes a headless document verbatim at the end", () => {
  const inj = createHeadInjector("XX");
  assert.deepEqual(inj.push(enc.encode("<p>frag")), []);
  assert.equal(decodeAll(inj.flush()), "<p>frag");
  assert.deepEqual(inj.flush(), [], "nothing is flushed twice");
});

// Bug: after injecting (or giving up) the buffered byte count was never reset,
// so flush() emitted that many NUL bytes after </html> on every page that had
// stylesheets or metadata.
void test("createHeadInjector emits nothing on flush after it has injected or given up", () => {
  const injected = createHeadInjector("<link>");
  injected.push(enc.encode("<html><head></head>"));
  assert.deepEqual(injected.flush(), []);

  const gaveUp = createHeadInjector("<link>", 4);
  gaveUp.push(enc.encode("<p>no head here</p>"));
  assert.deepEqual(gaveUp.flush(), []);
});

void test("composeHtmlWithFlight injects stylesheets into the head it streams, with no trailing bytes", async () => {
  const html = streamOf("<!DOCTYPE html><html><head>", "</head><body>hi</body></html>");
  const out = await readAll(
    composeHtmlWithFlight(html, streamOf("1:x\n"), { headMarkup: '<link rel="stylesheet" href="/_next/static/css/a.css">' }),
  );
  assert.ok(out.includes('<head><link rel="stylesheet" href="/_next/static/css/a.css">'), out);
  assert.ok(out.indexOf("self.__next_f") > out.indexOf("<!DOCTYPE html>"), out);
  assert.ok(!out.includes("\u0000"), "NUL bytes in the document");
});

// The gate lives on emitted bytes, not on read chunks: the injector withholds
// early chunks, so gating on reads would let a flight <script> out first.
void test("composeHtmlWithFlight keeps flight scripts after the doctype while injecting", async () => {
  const html = streamOf("<!DOCT", "YPE html><html><head></head><body>x</body></html>");
  const out = await readAll(composeHtmlWithFlight(html, streamOf("1:a\n"), { headMarkup: "<style>b{}</style>" }));
  assert.ok(out.startsWith("<!DOCTYPE html>"), out);
  assert.ok(out.includes("<style>b{}</style>"), out);
});

// --- renderToHtml with fake builds -------------------------------------------

void test("renderToHtml (M1, no standard React) decodes Flight, renders, and inlines the payload", async () => {
  /** @type {ClientOptions[]} */
  const clientOptions = [];
  /** @type {DomOptions[]} */
  const domOptions = [];
  const deps = fakeDeps({ clientOptions, domOptions });
  const html = await renderToHtml(
    streamOf('0:{"hello":"world"}\n'),
    { scripts: ["/_next/a.js"], headMarkup: "<title>t</title>", nonce: "n1" },
    undefined,
    () => Promise.resolve(deps),
  );
  assert.ok(html);
  const out = await readAll(html);
  assert.ok(out.startsWith("<!DOCTYPE html><html><head><title>t</title></head>"), out);
  assert.ok(out.includes('{"hello":"world"}</body>'), out);
  assert.ok(out.includes('<script nonce="n1">(self.__next_f=self.__next_f||[]).push([1,'), out);
  const opts = domOptions[0];
  assert.ok(opts);
  assert.deepEqual(opts.bootstrapScripts, ["/_next/a.js"]);
  assert.equal(opts.bootstrapScriptContent, FLIGHT_INIT);
  assert.equal(opts.nonce, "n1");
  assert.deepEqual(clientOptions[0]?.serverConsumerManifest, { moduleMap: {}, serverModuleMap: null, moduleLoading: null });
});

void test("renderToHtml (M3) streams through React.use() and forwards the abort signal", async () => {
  /** @type {DomOptions[]} */
  const domOptions = [];
  const controller = new AbortController();
  const html = await renderToHtml(
    streamOf('0:{"streamed":true}\n'),
    { scripts: [] },
    { abortSignal: controller.signal },
    () => Promise.resolve(fakeDeps({ withReact: true, domOptions })),
  );
  assert.ok(html);
  const out = await readAll(html);
  assert.ok(out.includes('{"streamed":true}'), out);
  const opts = domOptions[0];
  assert.ok(opts);
  assert.equal(opts.signal, controller.signal);
  assert.equal(opts.bootstrapScripts, undefined, "an empty script list is omitted");
  assert.equal(typeof opts.onError, "function", "a default onError is always installed");
});

// After a no-JS form action, Next passes useActionState's formState to Fizz
// and pushes [2, formState] right after [0] for the client to hydrate with.
void test("renderToHtml hands React the formState and bootstraps it for hydration (M1 and M3)", async () => {
  const formState = [{ msg: "</script>" }, "k931820483", "7f" + "0".repeat(38) + "aa", 2];
  for (const withReact of [false, true]) {
    /** @type {DomOptions[]} */
    const domOptions = [];
    const html = await renderToHtml(streamOf('0:"x"\n'), { formState }, undefined, () => Promise.resolve(fakeDeps({ withReact, domOptions })));
    assert.ok(html);
    await readAll(html);
    const opts = domOptions[0];
    assert.ok(opts);
    assert.deepEqual(opts.formState, formState);
    assert.equal(opts.bootstrapScriptContent, flightInitScript(formState));
  }
  const init = flightInitScript(formState);
  assert.ok(init.startsWith(FLIGHT_INIT + ";self.__next_f.push([2,"), init);
  assert.ok(!init.includes("</script>"), "the formState is escaped for a <script>");
  assert.deepEqual(JSON.parse(init.slice(init.indexOf("[2,"), -1).replace(/\\u003c/g, "<").replace(/\\u003e/g, ">")), [2, formState]);
  assert.equal(flightInitScript(null), FLIGHT_INIT);
  assert.equal(flightInitScript(undefined), FLIGHT_INIT);
});

void test("renderToHtml leaves formState out when there is none", async () => {
  /** @type {DomOptions[]} */
  const domOptions = [];
  const html = await renderToHtml(streamOf('0:"x"\n'), {}, undefined, () => Promise.resolve(fakeDeps({ withReact: true, domOptions })));
  assert.ok(html);
  await readAll(html);
  assert.equal(Object.hasOwn(domOptions[0] ?? {}, "formState"), false);
});

// A failed shell render used to leave the inline tee branch unread and
// uncancelled, so it buffered the whole Flight payload for nobody.
void test("renderToHtml cancels its copies of the Flight stream when rendering fails", async () => {
  const source = endlessSource();
  await assert.rejects(
    () => renderToHtml(source.stream, {}, undefined, () => Promise.resolve(fakeDeps({ withReact: true, readFlight: false, failRender: true }))),
    Error,
  );
  await Promise.resolve();
  assert.ok(source.cancelled(), "both tee branches cancelled, so the source is released");
});

void test("renderToHtml uses the caller's onError", async () => {
  /** @type {DomOptions[]} */
  const domOptions = [];
  /** @type {unknown[]} */
  const seen = [];
  const html = await renderToHtml(
    streamOf("0:null\n"),
    { onError: (err) => seen.push(err) },
    undefined,
    () => Promise.resolve(fakeDeps({ domOptions })),
  );
  assert.ok(html);
  await readAll(html);
  domOptions[0]?.onError?.(new Error("late"), {});
  assert.equal(seen.length, 1);
});

// --- degradation ------------------------------------------------------------
//
// These run LAST: loadSSRDeps memoizes its failure, so once this file has
// probed for the (absent) vendor directory the negative result is cached.
// The source tree has no runtime_src/vendor/react-dom — vendoring populates it
// only inside a compiled bundle — so this exercises the real "older bundle
// without SSR builds" path rather than a simulated one.

void test("loadSSRDeps returns null instead of throwing when vendor builds are absent", async () => {
  assert.equal(await loadSSRDeps(), null);
  assert.ok(ssrLoadFailure(), "expected the load failure to be recorded for diagnostics");
  assert.equal(await loadSSRDeps(), null, "the failure is cached");
});

void test("renderToHtml returns null so callers can degrade to the Flight shell", async () => {
  const flight = streamOf("1:x\n");
  assert.equal(await renderToHtml(flight, { scripts: [] }), null);
  // The stream must be left untouched — rsc.mjs still needs it for the shell.
  assert.equal(flight.locked, false, "renderToHtml must not lock the stream it bailed on");
});

/**
 * The bytes Next's client rebuilds from the inlined pushes: [1, text] is
 * UTF-8-encoded, [3, base64] is decoded with atob.
 *
 * @param {string} html
 * @returns {number[]}
 */
function inlinedFlightBytes(html) {
  /** @type {number[]} */
  const out = [];
  for (const m of html.matchAll(/push\(\[([13]),("(?:[^"\\]|\\.)*")\]\)/g)) {
    /** @type {unknown} */
    const parsed = JSON.parse(m[2] ?? '""');
    const value = typeof parsed === "string" ? parsed : "";
    if (m[1] === "1") out.push(...new TextEncoder().encode(value));
    else {
      const bin = atob(value);
      for (let i = 0; i < bin.length; i++) out.push(bin.charCodeAt(i));
    }
  }
  return out;
}

void test("composeHtmlWithFlight: a UTF-8 lead byte held across chunks is not dropped when the next chunk is binary", async () => {
  // "0:\"é" split inside é (C3 | A9), then a chunk that is not UTF-8: the
  // held C3 must reach the client in order, not vanish with the decoder.
  const a = new Uint8Array([0x30, 0x3a, 0x22, 0xc3]);
  const b = new Uint8Array([0xff, 0xfe, 0x0a]);
  const c = new TextEncoder().encode('1:"ok"\n');
  const out = await readAll(composeHtmlWithFlight(streamOf("<!DOCTYPE html><html><body></body></html>"), streamOf(a, b, c)));
  assert.deepEqual(inlinedFlightBytes(out), [...a, ...b, ...c]);
});

void test("composeHtmlWithFlight: bytes left dangling at the end still reach the client", async () => {
  const a = new Uint8Array([0x30, 0x3a, 0xe2, 0x82]);
  const out = await readAll(composeHtmlWithFlight(streamOf("<!DOCTYPE html><html><body></body></html>"), streamOf(a)));
  assert.deepEqual(inlinedFlightBytes(out), [...a]);
});

void test("composeHtmlWithFlight: a character split across chunks still goes out as text", async () => {
  const all = new TextEncoder().encode('0:"€é"\n');
  const out = await readAll(composeHtmlWithFlight(streamOf("<!DOCTYPE html><html><body></body></html>"), streamOf(all.subarray(0, 4), all.subarray(4, 6), all.subarray(6))));
  assert.ok(!out.includes("push([3,"), out);
  assert.deepEqual(inlinedFlightBytes(out), [...all]);
});

void test("composeHtmlWithFlight: four-byte characters split or whole stay text", async () => {
  const all = new TextEncoder().encode('0:"😀a😀"\n');
  // Split inside the first emoji (lead + 2 continuation bytes held), and a
  // chunk that ends with a whole emoji (three continuation bytes last).
  const parts = [all.subarray(0, 6), all.subarray(6, 12), all.subarray(12)];
  const out = await readAll(composeHtmlWithFlight(streamOf("<!DOCTYPE html><html><body></body></html>"), streamOf(...parts)));
  assert.ok(!out.includes("push([3,"), out);
  assert.deepEqual(inlinedFlightBytes(out), [...all]);
});
