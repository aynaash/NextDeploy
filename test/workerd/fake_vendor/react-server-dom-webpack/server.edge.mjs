// @ts-check
// Fake of the build-time vendored react-server-dom-webpack/server.edge build,
// loaded into the workerd harness as runtime_src/vendor/... (never shipped).
// It encodes a value as one JSON line, enough for the runtime's plumbing.

/**
 * @param {unknown} value
 * @returns {ReadableStream<Uint8Array>}
 */
export function renderToReadableStream(value) {
  const bytes = new TextEncoder().encode(`0:${JSON.stringify(value)}\n`);
  return new ReadableStream({
    start(c) {
      c.enqueue(bytes);
      c.close();
    },
  });
}

/**
 * @param {unknown} body
 * @returns {Promise<unknown>}
 */
export async function decodeReply(body) {
  return typeof body === "string" ? JSON.parse(body) : body;
}

/** @returns {Promise<null>} */
export async function decodeAction() {
  return null;
}

/** @returns {Promise<null>} */
export async function decodeFormState() {
  return null;
}
