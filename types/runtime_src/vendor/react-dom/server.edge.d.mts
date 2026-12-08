// Typed surface of runtime_src/vendor/react-dom/server.edge.mjs (Fizz, the
// streaming HTML renderer), vendored by VendorRSC in shared/nextcompile/vendor.go.
//
// Only what runtime_src uses is declared (ssr.mjs: renderToReadableStream).
// Checked against react-dom@19.2.0 cjs/react-dom-server.edge.production.js:
// renderToReadableStream(children, options) returns a Promise that resolves
// with the stream once the shell is ready (the stream carries `allReady`) and
// rejects when the shell fails. Every option is read as
// `options ? options.x : void 0`, so an explicit undefined equals "absent".

export interface ReactDOMServerReadableStream extends ReadableStream<Uint8Array> {
  allReady: Promise<void>;
}

export interface RenderToReadableStreamOptions {
  bootstrapScripts?: string[] | undefined;
  bootstrapScriptContent?: string | undefined;
  bootstrapModules?: string[] | undefined;
  identifierPrefix?: string | undefined;
  nonce?: string | { script?: string; style?: string } | undefined;
  signal?: AbortSignal | undefined;
  progressiveChunkSize?: number | undefined;
  /**
   * The ReactFormState decodeFormState returned after a progressive-enhancement
   * form action: useActionState hydrates with it (react-dom >= 19).
   */
  formState?: unknown;
  /** May return a digest string sent to the client instead of the message. */
  onError?: ((error: unknown, errorInfo: unknown) => string | void) | undefined;
}

export function renderToReadableStream(
  children: unknown,
  options?: RenderToReadableStreamOptions,
): Promise<ReactDOMServerReadableStream>;
