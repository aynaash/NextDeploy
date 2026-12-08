// Typed surface of runtime_src/vendor/react-server-dom-webpack/server.edge.mjs
// (the Flight encoder), vendored by VendorRSC in shared/nextcompile/vendor.go.
//
// Only what runtime_src uses is declared (rsc.mjs, actions.mjs:
// renderToReadableStream, decodeReply, createTemporaryReferenceSet). Checked against react-server-dom-webpack@19.2.3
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

/**
 * A set React fills while decoding a reply with references the client kept
 * (temporary references), and reads when encoding the answer, so the same
 * values go back by reference. Opaque.
 */
export type TemporaryReferenceSet = object;

export function createTemporaryReferenceSet(): TemporaryReferenceSet;

/**
 * Decode what the client's encodeReply sent (a string, or FormData whose
 * root is field "0") into the server function's arguments. Checked against
 * react-server-dom-webpack@19.2.3:
 * `exports.decodeReply = function (body, webpackMap, options)`; options read
 * are temporaryReferences and arraySizeLimit.
 */
/**
 * Rebuild the call a progressive-enhancement (no-JS) form posts: the action
 * its last `$ACTION_ID_<id>` / `$ACTION_REF_<n>` field names, bound to its
 * bound arguments and the form's own fields. Null when the form names none.
 * Checked against react-server-dom-webpack@19.2.8:
 * `exports.decodeAction = function (body, serverManifest)`.
 */
export function decodeAction<T = unknown>(
  body: FormData,
  serverManifest: Record<string, unknown>,
): Promise<() => T> | null;

/**
 * The ReactFormState useActionState hydrates with after such an action:
 * [result, keyPath, referenceId, boundArgsLength], or null when the form
 * carries no `$ACTION_KEY`.
 * `exports.decodeFormState = function (actionResult, body, serverManifest)`.
 */
export function decodeFormState(
  actionResult: unknown,
  body: FormData,
  serverManifest: Record<string, unknown>,
): Promise<unknown>;

export function decodeReply<T = unknown>(
  body: string | FormData,
  webpackMap: Record<string, unknown>,
  options?: { temporaryReferences?: TemporaryReferenceSet | undefined; arraySizeLimit?: number | undefined },
): Promise<T>;
