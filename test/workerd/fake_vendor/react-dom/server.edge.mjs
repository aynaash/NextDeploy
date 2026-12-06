// @ts-check
// Fake of the vendored react-dom/server.edge build (harness only). Streams a
// document in several chunks, the head split across them, like Fizz does.

/**
 * @param {unknown} element
 * @param {{ bootstrapScriptContent?: string }} [opts]
 * @returns {Promise<ReadableStream<Uint8Array>>}
 */
export async function renderToReadableStream(element, opts = {}) {
  const enc = new TextEncoder();
  const parts = [
    "<!DOCTYPE html><html><he",
    "ad></head><body>",
    String(element).replace(/</g, "&lt;"),
    opts.bootstrapScriptContent ? `<script>${opts.bootstrapScriptContent}</script>` : "",
    "</body></html>",
  ];
  return new ReadableStream({
    pull(c) {
      const next = parts.shift();
      if (next === undefined) c.close();
      else c.enqueue(enc.encode(next));
    },
  });
}
