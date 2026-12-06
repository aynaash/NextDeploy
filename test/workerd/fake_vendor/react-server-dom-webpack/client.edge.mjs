// @ts-check
// Fake of the vendored react-server-dom-webpack/client.edge build (harness
// only). "Decodes" a Flight stream into its text, which the fake react-dom
// renders as the page body.

/**
 * @param {ReadableStream<Uint8Array>} stream
 * @returns {Promise<string>}
 */
export async function createFromReadableStream(stream) {
  return await new Response(stream).text();
}
