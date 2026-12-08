// @ts-check
// SSR layer — Flight stream → streaming HTML the browser can paint AND hydrate.
//
// This is layer 2 of Next's three-layer App Router pipeline:
//
//   1. RSC        React tree → Flight stream            rsc.mjs + server.edge
//   2. SSR        Flight     → HTML + inline Flight     ← THIS FILE
//   3. Hydration  HTML + self.__next_f + client chunks → live React   (browser)
//
// Layer 3 is deliberately NOT ours. Next already compiled its client runtime
// (react-dom/client, the App Router hydrator, react-server-dom-webpack/client.
// browser) into .next/static/chunks/*, and DeployStatic uploads those to R2.
// Our only job is to emit the two things that runtime expects:
//
//   a) the same ordered <script src> bootstrap list Next would have emitted
//      (from ModuleRef.BootstrapChunks — see scanner.go:bootstrapChunksForRoute)
//   b) the Flight payload framed as self.__next_f pushes
//
// Then Next's own hydrator takes over. The cost is a version coupling to Next's
// HTML contract, accepted deliberately: reimplementing the chunk graph and
// client-reference resolution would be far more code and would break on every
// Next minor.
//
// SCOPE (M1): the Flight stream is fully resolved before HTML rendering starts,
// so the response is not progressively streamed. That is a milestone boundary,
// not an oversight — see renderToHtml's note on the `use()` pattern that
// unlocks Suspense/loading.js streaming (M3).

/**
 * @typedef {typeof import("./vendor/react-server-dom-webpack/client.edge.mjs")} FlightClientModule
 * @typedef {typeof import("./vendor/react-dom/server.edge.mjs")} DomServerModule
 * @typedef {import("./vendor/react-server-dom-webpack/client.edge.mjs").ServerConsumerManifest} ServerConsumerManifest
 * @typedef {import("./vendor/react-server-dom-webpack/client.edge.mjs").ModuleMap} ModuleMap
 * @typedef {import("./vendor/react-server-dom-webpack/client.edge.mjs").ModuleLoading} ModuleLoading
 * @typedef {Pick<FlightClientModule, "createFromReadableStream">} FlightClient
 * @typedef {Pick<DomServerModule, "renderToReadableStream">} DomServer
 * @typedef {Pick<typeof import("./vendor/react/index.mjs"), "use" | "createElement">} ReactLike
 *   The two members of the standard-condition React that M3 streaming needs.
 * @typedef {{ client: FlightClient, dom: DomServer, React: ReactLike | null }} SSRDeps
 * @typedef {(err: unknown) => void} SSRErrorHandler
 * @typedef {{
 *   scripts?: string[] | undefined,
 *   headMarkup?: string | undefined,
 *   ssrManifest?: ServerConsumerManifest | undefined,
 *   nonce?: string | undefined,
 *   onError?: SSRErrorHandler | undefined,
 *   formState?: unknown,
 * }} SSRBootstrap
 *   scripts: ordered bootstrap script URLs; headMarkup: spliced in right after
 *   <head> (metadata, stylesheet links); ssrManifest: from buildSSRManifest;
 *   formState: React's decodeFormState result after a no-JS form action
 *   (useActionState), null or absent otherwise.
 * @typedef {SSRBootstrap & { flightInit?: string | undefined }} StreamingBootstrap
 * @typedef {{ nonce?: string | undefined, abortSignal?: AbortSignal | undefined }} SSRRequestContext
 *   The parts of the request context SSR reads. Both are optional: context.mjs
 *   does not set them today.
 * @typedef {{ assetPrefix?: string | undefined, basePath?: string | undefined }} AssetOpts
 */

/**
 * @param {unknown} v
 * @returns {v is Record<string, unknown>}
 */
function isRecord(v) {
  return (typeof v === "object" || typeof v === "function") && v !== null;
}

/**
 * @param {unknown} v
 * @returns {v is FlightClient}
 */
function isFlightClient(v) {
  return isRecord(v) && typeof v["createFromReadableStream"] === "function";
}

/**
 * @param {unknown} v
 * @returns {v is DomServer}
 */
function isDomServer(v) {
  return isRecord(v) && typeof v["renderToReadableStream"] === "function";
}

/**
 * @param {unknown} v
 * @returns {v is ReactLike}
 */
function isReactLike(v) {
  return isRecord(v) && typeof v["use"] === "function" && typeof v["createElement"] === "function";
}

// --- vendored dependency loading -------------------------------------------

// Per-isolate cache of the vendored builds (or of the failure to load them).
// Holds module objects only, never request data, so sharing it across
// requests and users is safe.
/** @type {SSRDeps | null} */
let ssrDeps = null;
/** @type {unknown} */
let ssrLoadError = null;

/**
 * Lazily import the vendored builds SSR needs, caching both the success
 * and the failure. Mirrors rsc.mjs's loadVendored: a missing vendor bundle is
 * a degradation, never a throw, so an older bundle that predates SSR
 * vendoring still serves the Flight-only shell instead of 500ing. Runs on the
 * first request, never at module scope (workerd forbids I/O there).
 *
 * @returns {Promise<SSRDeps | null>} null when unavailable.
 */
export async function loadSSRDeps() {
  if (ssrDeps) return ssrDeps;
  if (ssrLoadError) return null;
  try {
    /** @type {[unknown, unknown, unknown]} */
    const [client, dom, reactMod] = await Promise.all([
      import("./vendor/react-server-dom-webpack/client.edge.mjs"),
      import("./vendor/react-dom/server.edge.mjs"),
      import("./vendor/react/index.mjs").catch(() => null),
    ]);
    if (!isFlightClient(client)) {
      throw new TypeError(
        "vendored react-server-dom-webpack/client.edge exports no createFromReadableStream",
      );
    }
    if (!isDomServer(dom)) {
      throw new TypeError(
        "vendored react-dom/server.edge exports no renderToReadableStream",
      );
    }
    // The CJS facade exposes React on `default` as well as by name.
    const reactDefault = isRecord(reactMod) ? reactMod["default"] : undefined;
    const React = isReactLike(reactDefault) ? reactDefault : isReactLike(reactMod) ? reactMod : null;
    ssrDeps = { client, dom, React };
    return ssrDeps;
  } catch (err) {
    ssrLoadError = err;
    return null;
  }
}

/**
 * The error that made loadSSRDeps give up, for diagnostics.
 *
 * @returns {unknown}
 */
export function ssrLoadFailure() {
  return ssrLoadError;
}

// --- manifest plumbing ------------------------------------------------------

/**
 * Derive the ssrManifest that client.edge needs from Next's
 * page_client-reference-manifest. Distinct from the `clientModules`
 * bundlerConfig that server.edge consumes: that one maps source paths →
 * client references for ENCODING, this one maps client reference IDs →
 * loadable modules for DECODING on the server.
 *
 * Both halves live in the same manifest file (verified against a real
 * Next 15.0.3 build — see testdata/fixtures/next15-appdir).
 *
 * @param {unknown} clientManifest the imported JSON module (or its .default)
 * @returns {ServerConsumerManifest}
 */
export function buildSSRManifest(clientManifest) {
  const d = isRecord(clientManifest) ? clientManifest["default"] : undefined;
  const m = isRecord(d) ? d : isRecord(clientManifest) ? clientManifest : {};
  const serverModuleMap = m["serverModuleMap"];
  const moduleLoading = m["moduleLoading"];
  // The containers come from Next's own build output and React reads them per
  // client reference; only the container shape is checked here.
  return {
    // edgeSSRModuleMapping is populated ONLY for the edge runtime; a webpack
    // build (which is what we force for Cloudflare — see ensureNextBuild)
    // emits it as {} and puts everything in ssrModuleMapping. Preferring
    // "edge" unconditionally therefore hands React an empty moduleMap, which
    // resolves every "use client" boundary to nothing and throws mid-render.
    // Pick the first NON-EMPTY mapping instead of the first defined one.
    moduleMap: /** @type {ModuleMap} */ (firstNonEmpty(m["edgeSSRModuleMapping"], m["ssrModuleMapping"]) ?? {}),
    serverModuleMap: isRecord(serverModuleMap) ? serverModuleMap : null,
    moduleLoading: isRecord(moduleLoading) ? /** @type {ModuleLoading} */ (/** @type {unknown} */ (moduleLoading)) : null,
  };
}

/**
 * @param {...unknown} maps
 * @returns {Record<string, unknown> | null}
 */
function firstNonEmpty(...maps) {
  for (const m of maps) {
    if (isRecord(m) && Object.keys(m).length > 0) return m;
  }
  return null;
}

/**
 * Turn dist-relative bootstrap chunk paths into browser-fetchable URLs.
 *
 * BootstrapChunks holds paths relative to distDir, exactly as
 * app-build-manifest.json lists them ("static/chunks/webpack-<hash>.js").
 * The public URL is <assetPrefix|basePath>/_next/<chunk>, which is the same
 * key space serve.mjs reads out of R2.
 *
 * @param {readonly unknown[] | null | undefined} chunks
 * @param {AssetOpts} [opts]
 * @returns {string[]}
 */
export function bootstrapScriptURLs(chunks, opts = {}) {
  if (!Array.isArray(chunks) || chunks.length === 0) return [];
  const { assetPrefix = "", basePath = "" } = opts;
  // assetPrefix wins when both are set — it exists precisely to point assets
  // at a different origin than the app's own path prefix.
  const prefix = (assetPrefix || basePath).replace(/\/+$/, "");
  return chunks
    .filter((c) => typeof c === "string" && c.length > 0)
    .map((c) => `${prefix}/_next/${String(c).replace(/^\/+/, "")}`);
}

/**
 * Build the <link rel="stylesheet"> tags for a route, in cascade order.
 *
 * Necessary because rsc.mjs composes layouts by hand instead of going through
 * Next's app-render, so Next's own stylesheet injection never executes. Without
 * these the page hydrates perfectly and looks completely unstyled.
 *
 * @param {readonly unknown[] | null | undefined} cssChunks dist-relative paths from entryCSSFiles
 * @param {AssetOpts & { nonce?: string | undefined }} [opts]
 * @returns {string} concatenated tags, or "" when there is no CSS
 */
export function stylesheetLinkTags(cssChunks, opts = {}) {
  const urls = bootstrapScriptURLs(cssChunks, opts);
  if (urls.length === 0) return "";
  const nonceAttr = nonceAttribute(opts.nonce);
  return urls
    .map((href) => `<link rel="stylesheet" href="${escapeAttr(href)}"${nonceAttr}>`)
    .join("");
}

/**
 * Attribute-context escaping for values we splice into raw HTML. Chunk names
 * are build-generated, but assetPrefix is user config and reaches this
 * unvalidated.
 *
 * @param {string} s
 * @returns {string}
 */
export function escapeAttr(s) {
  return s
    .replace(/&/g, "&amp;")
    .replace(/"/g, "&quot;")
    .replace(/</g, "&lt;")
    .replace(/>/g, "&gt;");
}

/**
 * ` nonce="…"` (escaped), or "" when there is no nonce.
 *
 * @param {string | undefined} nonce
 * @returns {string}
 */
export function nonceAttribute(nonce) {
  return nonce ? ` nonce="${escapeAttr(nonce)}"` : "";
}

const LT = 0x3c; // <
const GT = 0x3e; // >

/**
 * HTML whitespace: tab, LF, FF, CR, space.
 *
 * @param {number | undefined} b
 * @returns {boolean}
 */
function isHtmlSpace(b) {
  return b === 0x09 || b === 0x0a || b === 0x0c || b === 0x0d || b === 0x20;
}

/**
 * Byte offset just past the first `<head>` / `<head …>` start tag (never
 * `<header>`), or -1 when the buffer holds no complete one yet.
 *
 * Works on bytes, not decoded text: ASCII bytes never occur inside a UTF-8
 * multi-byte sequence, so the match is exact however the stream was chunked,
 * and the bytes around it pass through untouched.
 *
 * @param {Uint8Array} bytes
 * @returns {number}
 */
function headOpenTagEnd(bytes) {
  for (let i = 0; i + 5 < bytes.length; i++) {
    if (
      bytes[i] !== LT ||
      ((bytes[i + 1] ?? 0) | 0x20) !== 0x68 || // h
      ((bytes[i + 2] ?? 0) | 0x20) !== 0x65 || // e
      ((bytes[i + 3] ?? 0) | 0x20) !== 0x61 || // a
      ((bytes[i + 4] ?? 0) | 0x20) !== 0x64 // d
    ) {
      continue;
    }
    const next = bytes[i + 5];
    if (next === GT) return i + 6;
    if (isHtmlSpace(next)) {
      const close = bytes.indexOf(GT, i + 6);
      return close === -1 ? -1 : close + 1;
    }
  }
  return -1;
}

/**
 * @param {readonly Uint8Array[]} parts
 * @returns {Uint8Array}
 */
function concatBytes(parts) {
  let len = 0;
  for (const p of parts) len += p.length;
  const all = new Uint8Array(len);
  let at = 0;
  for (const p of parts) {
    all.set(p, at);
    at += p.length;
  }
  return all;
}

/**
 * Splice markup in immediately after the opening <head> tag of a byte stream.
 *
 * React offers no "bootstrapStyles" hook, and building the tags as React
 * elements would mean importing `react` into this module — pulling a second
 * React resolution into a bundle that already carries the react-server one.
 * Rewriting the byte stream keeps that conflict out of M1/M2 entirely.
 *
 * Buffers only until <head> is found (or the budget is blown), then passes
 * everything through untouched.
 *
 * @param {string} markup
 * @param {number} [budgetBytes]
 * @returns {{ push(chunk: Uint8Array): Uint8Array[], flush(): Uint8Array[] }}
 */
export function createHeadInjector(markup, budgetBytes = 65536) {
  const markupBytes = new TextEncoder().encode(markup);
  let done = !markup;
  /** @type {Uint8Array[]} */
  let buffered = [];
  let bufferedLen = 0;

  // Once the injector is done, nothing may stay counted as buffered: flush()
  // used to see the stale length and emit that many NUL bytes after </html>.
  const release = () => {
    const all = concatBytes(buffered);
    buffered = [];
    bufferedLen = 0;
    return all;
  };

  return {
    /** @returns {Uint8Array[]} zero or more chunks to emit */
    push(chunk) {
      if (done) return [chunk];

      buffered.push(chunk);
      bufferedLen += chunk.length;
      const all = concatBytes(buffered);

      const at = headOpenTagEnd(all);
      if (at !== -1) {
        done = true;
        release();
        return [concatBytes([all.subarray(0, at), markupBytes, all.subarray(at)])];
      }
      if (bufferedLen > budgetBytes) {
        // No <head> in a document this far in — a fragment render, or a shape
        // we don't recognize. Give up and stream verbatim rather than risk
        // corrupting the output.
        done = true;
        return [release()];
      }
      return [];
    },
    /** Flush whatever is still buffered when the source ends. */
    flush() {
      if (bufferedLen === 0) return [];
      return [release()];
    },
  };
}

// --- Flight inlining --------------------------------------------------------

// Escape the characters that could terminate the enclosing <script> element or
// be reinterpreted as JS line terminators. Without this, page data containing
// "</script>" breaks out of the tag — an XSS vector, not just a rendering bug.
// Values match Next's htmlEscapeJsonString so the payload stays byte-compatible.
const ESCAPE_LOOKUP = new Map([
  ["&", "\\u0026"],
  [">", "\\u003e"],
  ["<", "\\u003c"],
  ["\u2028", "\\u2028"],
  ["\u2029", "\\u2029"],
]);
const ESCAPE_REGEX = /[&><\u2028\u2029]/g;

/**
 * @param {string} str a JSON string literal
 * @returns {string} the same literal, safe inside an inline <script>
 */
export function htmlEscapeJsonString(str) {
  return str.replace(ESCAPE_REGEX, (m) => ESCAPE_LOOKUP.get(m) ?? m);
}

// The bootstrap marker Next pushes before any data chunk. Emitted via
// bootstrapScriptContent so React places it with the bootstrap scripts.
export const FLIGHT_INIT = "(self.__next_f=self.__next_f||[]).push([0])";

/**
 * The bootstrap script content: FLIGHT_INIT, then, after a no-JS form action
 * whose useActionState produced a formState, the `[2, formState]` entry Next's
 * client reads to hydrate with it (Next's use-flight-response
 * writeInitialInstructions).
 *
 * @param {unknown} formState
 * @returns {string}
 */
export function flightInitScript(formState) {
  if (formState === null || formState === undefined) return FLIGHT_INIT;
  return `${FLIGHT_INIT};self.__next_f.push(${htmlEscapeJsonString(JSON.stringify([2, formState]))})`;
}

/**
 * React's formState render option, present only when there is one.
 *
 * @param {unknown} formState
 * @returns {{ formState?: unknown }}
 */
function formStateOption(formState) {
  return formState === null || formState === undefined ? {} : { formState };
}

/**
 * Frame one Flight chunk as the <script> tag Next's client runtime consumes.
 *
 * Note the self-initializing `(self.__next_f=self.__next_f||[])` on EVERY
 * chunk, where Next only uses it for the first. Our flight scripts are
 * interleaved into React's HTML stream and can land before React flushes
 * bootstrapScriptContent; a bare `self.__next_f.push(...)` would then throw
 * "Cannot read properties of undefined". The idempotent form costs ~30 bytes
 * a chunk and removes the ordering hazard outright.
 *
 * @param {string} text
 * @param {string} [nonce]
 * @returns {string}
 */
export function flightChunkScript(text, nonce) {
  return `<script${nonceAttribute(nonce)}>(self.__next_f=self.__next_f||[]).push([1,${htmlEscapeJsonString(
    JSON.stringify(text),
  )}])</script>`;
}

/**
 * A decoder that throws on bytes that are not UTF-8, so a binary Flight row
 * is told apart from text (see flightBinaryChunkScript).
 *
 * ignoreBOM keeps EF BB BF as U+FEFF. Each chunk is decoded in a fresh,
 * non-streaming call, so a decoder that strips a leading BOM would drop one
 * at every chunk boundary, and the client rebuilds rows byte for byte.
 *
 * @returns {TextDecoder}
 */
function flightTextDecoder() {
  return new TextDecoder("utf-8", { fatal: true, ignoreBOM: true });
}

/**
 * How many bytes at the end of `bytes` start a UTF-8 character that the next
 * chunk completes (0 to 3). Only the shape is checked; validity is the
 * decoder's job.
 *
 * @param {Uint8Array} bytes
 * @returns {number}
 */
function incompleteUtf8Tail(bytes) {
  // The last three bytes, newest first.
  const tail = [...bytes.subarray(Math.max(0, bytes.length - 3))].reverse();
  for (const [i, b] of tail.entries()) {
    if ((b & 0xc0) === 0x80) continue; // a continuation byte: look further back
    const back = i + 1;
    const need = b >= 0xf0 ? 4 : b >= 0xe0 ? 3 : b >= 0xc0 ? 2 : 1;
    return need > back ? back : 0;
  }
  return 0;
}

/**
 * Frames Flight chunks as __next_f pushes: [1, text] for UTF-8, [3, base64]
 * for anything else (a binary row). A character split across chunks is held
 * until the next chunk completes it, as a streaming decoder would, but the
 * held bytes are kept here, not inside a TextDecoder: when the next chunk is
 * binary they go out with it, in order. A failed decode used to discard the
 * decoder and the lead byte it held, corrupting the payload the client
 * rebuilds byte for byte. Bytes still held at the end go out as binary.
 *
 * @param {string} [nonce]
 * @returns {{ push(chunk: Uint8Array): string[], flush(): string[] }}
 */
export function createFlightInliner(nonce) {
  const decoder = flightTextDecoder();
  /** @type {Uint8Array} */
  let held = new Uint8Array(0);
  return {
    push(chunk) {
      /** @type {Uint8Array} */
      let bytes = chunk;
      if (held.length > 0) {
        bytes = new Uint8Array(held.length + chunk.length);
        bytes.set(held);
        bytes.set(chunk, held.length);
      }
      const keep = incompleteUtf8Tail(bytes);
      const complete = bytes.subarray(0, bytes.length - keep);
      /** @type {string} */
      let text;
      try {
        text = decoder.decode(complete);
      } catch {
        held = new Uint8Array(0);
        return [flightBinaryChunkScript(bytes, nonce)];
      }
      held = bytes.slice(bytes.length - keep);
      return text ? [flightChunkScript(text, nonce)] : [];
    },
    flush() {
      if (held.length === 0) return [];
      const rest = held;
      held = new Uint8Array(0);
      return [flightBinaryChunkScript(rest, nonce)];
    },
  };
}

/**
 * Frame a Flight chunk that is not valid UTF-8 (a binary row: a typed array
 * or ArrayBuffer in the model) as Next's INLINE_FLIGHT_PAYLOAD_BINARY push,
 * [3, base64]. Next's client (app-index.js) decodes it with atob back into
 * the exact bytes; pushing it as text would turn them into U+FFFD.
 *
 * @param {Uint8Array} bytes
 * @param {string} [nonce]
 * @returns {string}
 */
export function flightBinaryChunkScript(bytes, nonce) {
  let binary = "";
  // Chunked, so a large row never exceeds the argument limit of fromCharCode.
  for (let i = 0; i < bytes.length; i += 0x8000) {
    binary += String.fromCharCode(...bytes.subarray(i, i + 0x8000));
  }
  return `<script${nonceAttribute(nonce)}>(self.__next_f=self.__next_f||[]).push([3,${htmlEscapeJsonString(
    JSON.stringify(btoa(binary)),
  )}])</script>`;
}

/**
 * Cancel a stream or reader without waiting for, or failing on, the outcome:
 * used on paths that are already failing or finished, where only releasing
 * upstream work matters.
 *
 * Never awaited on purpose. Cancelling one branch of a tee() settles only
 * once the other branch is cancelled too, so awaiting it while React still
 * reads the other branch would hang the caller.
 *
 * @param {{ cancel(reason?: unknown): Promise<void> }} target
 * @param {unknown} [reason]
 */
export function quietCancel(target, reason) {
  try {
    target.cancel(reason).catch(() => undefined);
  } catch {
    // A non-standard stream that throws synchronously: nothing to release.
  }
}

/**
 * Merge React's HTML stream with the Flight payload, emitting each Flight
 * chunk as a <script> tag once the HTML has begun.
 *
 * The gate matters: injecting a <script> before React's first flush would put
 * it ahead of <!DOCTYPE html>, which throws the document into quirks mode.
 *
 * If either source fails, the output errors and the other source is
 * cancelled. If the consumer cancels the output (the client went away), both
 * sources are cancelled so React stops rendering for nobody.
 *
 * @param {ReadableStream<Uint8Array>} htmlStream
 * @param {ReadableStream<Uint8Array>} flightStream
 * @param {{ nonce?: string | undefined, headMarkup?: string | undefined }} [opts]
 * @returns {ReadableStream<Uint8Array>}
 */
export function composeHtmlWithFlight(htmlStream, flightStream, opts = {}) {
  const { nonce, headMarkup } = opts;
  const headInjector = createHeadInjector(headMarkup ?? "");
  const encoder = new TextEncoder();
  // As Next does: a chunk that is valid UTF-8 is pushed as text, one that is
  // not is a binary row and is pushed as base64 instead of being mangled (see
  // createFlightInliner, which also carries characters split across chunks).
  const inliner = createFlightInliner(nonce);
  const htmlReader = htmlStream.getReader();
  const flightReader = flightStream.getReader();
  let finished = false;

  return new ReadableStream({
    async start(controller) {
      /** @param {Uint8Array} bytes */
      const emit = (bytes) => {
        if (!finished) controller.enqueue(bytes);
      };

      // Fizz writes in fixed-size views, so a chunk can end mid-tag; it only
      // reaches a tag boundary when its task ends. Like Next's
      // createBufferedTransformStream, HTML is held until a macrotask passes
      // and Flight scripts go out only between those flushes, never between
      // two halves of a tag.
      /** @type {Uint8Array[]} */
      let pendingHtml = [];
      /** @type {ReturnType<typeof setTimeout> | null} */
      let flushTimer = null;
      /** @type {string[]} */
      let queuedScripts = [];
      // No <script> may precede the doctype: scripts wait until the head
      // injector has let HTML bytes through (or the HTML stream ended empty).
      let htmlStarted = false;

      const emitScripts = () => {
        if (!htmlStarted || flushTimer !== null) return;
        for (const script of queuedScripts) emit(encoder.encode(script));
        queuedScripts = [];
      };

      /** @param {Uint8Array[]} outs */
      const emitHtml = (outs) => {
        for (const out of outs) {
          emit(out);
          htmlStarted = true;
        }
      };

      const flushHtml = () => {
        if (flushTimer !== null) clearTimeout(flushTimer);
        flushTimer = null;
        const chunks = pendingHtml;
        pendingHtml = [];
        for (const chunk of chunks) emitHtml(headInjector.push(chunk));
        emitScripts();
      };

      const pumpHtml = async () => {
        try {
          for (;;) {
            const step = await htmlReader.read();
            if (step.done) break;
            pendingHtml.push(step.value);
            flushTimer ??= setTimeout(flushHtml, 0);
          }
          flushHtml();
          emitHtml(headInjector.flush());
        } finally {
          // Release the queued scripts even if the HTML stream produced
          // nothing, otherwise an empty render would drop the payload.
          if (flushTimer !== null) clearTimeout(flushTimer);
          flushTimer = null;
          htmlStarted = true;
          emitScripts();
        }
      };

      const pumpFlight = async () => {
        for (;;) {
          const step = await flightReader.read();
          if (step.done) break;
          queuedScripts.push(...inliner.push(step.value));
          emitScripts();
        }
        queuedScripts.push(...inliner.flush());
        emitScripts();
      };

      try {
        await Promise.all([pumpHtml(), pumpFlight()]);
      } catch (err) {
        if (!finished) {
          finished = true;
          controller.error(err);
        }
        quietCancel(htmlReader, err);
        quietCancel(flightReader, err);
        return;
      }
      if (!finished) {
        finished = true;
        controller.close();
      }
    },
    cancel(reason) {
      finished = true;
      quietCancel(htmlReader, reason);
      quietCancel(flightReader, reason);
    },
  });
}

/**
 * Wrap a pending Flight root so Fizz suspends on it instead of awaiting the
 * full Flight stream before rendering starts (M3 progressive streaming).
 *
 * @param {unknown} React the vendored standard-condition React (checked here)
 * @param {PromiseLike<unknown>} rootPromise
 * @returns {unknown} a React element
 * @throws {TypeError} when React lacks use() or createElement()
 */
export function createStreamingRoot(React, rootPromise) {
  if (!isReactLike(React)) {
    throw new TypeError(
      "createStreamingRoot needs a vendored standard-condition React with use() and createElement()",
    );
  }
  const Root = () => React.use(rootPromise);
  return React.createElement(Root);
}

/**
 * @param {SSRBootstrap} bootstrap
 * @returns {ServerConsumerManifest}
 */
function ssrManifestOf(bootstrap) {
  return bootstrap.ssrManifest ?? {
    moduleMap: {},
    serverModuleMap: null,
    moduleLoading: null,
  };
}

/**
 * Progressive streaming SSR pass (M3): passes the pending Flight root promise
 * directly to Fizz via React.use() so <Suspense> fallbacks and loading.js flush
 * as soon as the shell is ready.
 *
 * @param {Pick<SSRDeps, "client" | "dom">} deps
 * @param {unknown} React
 * @param {ReadableStream<Uint8Array>} flightForSSR
 * @param {StreamingBootstrap} bootstrap
 * @param {SSRRequestContext | undefined} reqCtx
 * @returns {Promise<ReadableStream<Uint8Array>>}
 */
export async function renderToHtmlStreaming(deps, React, flightForSSR, bootstrap, reqCtx) {
  const ssrManifest = ssrManifestOf(bootstrap);
  const rootPromise = deps.client.createFromReadableStream(flightForSSR, {
    serverConsumerManifest: ssrManifest,
    ssrManifest,
    nonce: bootstrap.nonce,
  });

  return deps.dom.renderToReadableStream(createStreamingRoot(React, rootPromise), {
    bootstrapScripts: bootstrap.scripts?.length ? bootstrap.scripts : undefined,
    bootstrapScriptContent: bootstrap.flightInit,
    nonce: bootstrap.nonce,
    signal: reqCtx?.abortSignal,
    onError: bootstrap.onError,
    ...formStateOption(bootstrap.formState),
  });
}

// --- the SSR entry point ----------------------------------------------------

/**
 * Render a Flight stream to an HTML stream carrying its own hydration data.
 *
 * @param {ReadableStream<Uint8Array>} flightStream  from server.edge
 * @param {SSRBootstrap} [bootstrap]
 * @param {SSRRequestContext} [reqCtx]  request context; supplies an abort signal if present
 * @param {() => Promise<SSRDeps | null>} [loadDeps]  defaults to the vendored
 *   builds; tests inject fakes.
 * @returns {Promise<ReadableStream<Uint8Array> | null>} null when the vendored
 *   SSR builds are unavailable (the stream is left untouched), so the caller
 *   can degrade to the Flight shell. On a render failure the internal copies
 *   of the stream are cancelled before the error propagates.
 */
export async function renderToHtml(flightStream, bootstrap = {}, reqCtx, loadDeps = loadSSRDeps) {
  const deps = await loadDeps();
  if (!deps) return null;

  /** @type {SSRErrorHandler} */
  const onError =
    bootstrap.onError ??
    ((err) => {
      console.error("[nextcompile ssr]", err instanceof Error ? err.stack ?? err.message : String(err));
    });

  // One Flight stream, two consumers: SSR decodes it into a React tree, and
  // the browser needs the identical bytes to hydrate against. tee() is what
  // lets both read it without re-rendering the RSC pass.
  const [forSSR, forInline] = flightStream.tee();

  const ssrManifest = ssrManifestOf(bootstrap);
  /** @type {ReadableStream<Uint8Array>} */
  let htmlStream;
  try {
    if (deps.React) {
      // M3 progressive streaming: suspend on rootPromise via React.use() so
      // <Suspense> fallbacks and loading.js flush before async RSCs settle.
      htmlStream = await renderToHtmlStreaming(
        deps,
        deps.React,
        forSSR,
        { ...bootstrap, ssrManifest, flightInit: flightInitScript(bootstrap.formState), onError },
        reqCtx,
      );
    } else {
      // Backward-compatible M1 fallback for bundles predating standard-react vendoring.
      const element = await deps.client.createFromReadableStream(forSSR, {
        serverConsumerManifest: ssrManifest,
        ssrManifest,
        nonce: bootstrap.nonce,
      });
      htmlStream = await deps.dom.renderToReadableStream(element, {
        // React emits these as <script src async> in the shell, in array order.
        // Order is load-bearing: polyfills → webpack → framework → main-app →
        // page chunks, exactly as app-build-manifest.json lists them. A wrong
        // order surfaces as ChunkLoadError, not a silent degradation.
        bootstrapScripts: bootstrap.scripts?.length ? bootstrap.scripts : undefined,
        bootstrapScriptContent: flightInitScript(bootstrap.formState),
        nonce: bootstrap.nonce,
        signal: reqCtx?.abortSignal,
        onError,
        ...formStateOption(bootstrap.formState),
      });
    }
  } catch (err) {
    // Nobody will read the inline copy now. Left alone, the tee would keep
    // buffering the whole Flight payload into it for as long as React reads
    // the other branch. (forSSR may be locked by React; cancelling it is
    // best-effort.)
    quietCancel(forInline, err);
    quietCancel(forSSR, err);
    throw err;
  }

  return composeHtmlWithFlight(htmlStream, forInline, {
    nonce: bootstrap.nonce,
    headMarkup: bootstrap.headMarkup,
  });
}
