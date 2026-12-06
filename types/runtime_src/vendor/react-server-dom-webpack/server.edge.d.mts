// Typed surface of runtime_src/vendor/react-server-dom-webpack/server.edge.mjs
// (the Flight encoder), vendored by VendorRSC in shared/nextcompile/vendor.go.
//
// Only what runtime_src uses is declared (rsc.mjs, actions.mjs:
// renderToReadableStream). Checked against react-server-dom-webpack@19.2.3
// cjs/react-server-dom-webpack-server.edge.production.js:
// `exports.renderToReadableStream = function (model, webpackMap, options)`
// returns a ReadableStream synchronously; options read are onError,
// onPostpone, identifierPrefix, temporaryReferences and signal.

/** One client reference in Next's client manifest (`clientModules`). */
export interface ClientReferenceMetadata {
  id: string | number;
  chunks: string[];
  name: string;
  async?: boolean;
}

/** The bundler config Flight encodes client references against. */
export type ClientManifest = Record<string, ClientReferenceMetadata>;

export interface RenderToReadableStreamOptions {
  identifierPrefix?: string | undefined;
  signal?: AbortSignal | undefined;
  temporaryReferences?: unknown;
  /** May return a digest string that is sent to the client instead of the message. */
  onError?: ((error: unknown) => string | void) | undefined;
  onPostpone?: ((reason: string) => void) | undefined;
}

export function renderToReadableStream(
  model: unknown,
  webpackMap: ClientManifest,
  options?: RenderToReadableStreamOptions,
): ReadableStream<Uint8Array>;
