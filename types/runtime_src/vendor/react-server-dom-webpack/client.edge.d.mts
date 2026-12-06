// Typed surface of runtime_src/vendor/react-server-dom-webpack/client.edge.mjs
// (the Flight decoder used for SSR), vendored by VendorRSC in
// shared/nextcompile/vendor.go.
//
// Only what runtime_src uses is declared (ssr.mjs: createFromReadableStream).
// Checked against react-server-dom-webpack@19.2.3
// cjs/react-server-dom-webpack-client.edge.production.js:
// createFromReadableStream(stream, options) calls createResponseFromOptions,
// which dereferences options.serverConsumerManifest.{moduleMap,
// serverModuleMap, moduleLoading} and reads options.nonce only when it is a
// string, then returns React's root chunk: a thenable, not a real Promise.
// React 18 / canary builds read options.ssrManifest instead, so ssr.mjs
// passes both.

/** Where a client reference's module can be loaded from during SSR. */
export interface ImportMetadata {
  id: string | number;
  chunks: string[];
  name: string;
  async?: boolean;
}

/** Client reference id -> export name -> loadable module. */
export type ModuleMap = Record<string, Record<string, ImportMetadata>>;

export interface ModuleLoading {
  prefix: string;
  crossOrigin?: string | null;
}

export interface ServerConsumerManifest {
  moduleMap: ModuleMap;
  serverModuleMap: Record<string, unknown> | null;
  moduleLoading: ModuleLoading | null;
}

export interface CreateFromReadableStreamOptions {
  serverConsumerManifest: ServerConsumerManifest;
  /** The React 18 / canary name for serverConsumerManifest. */
  ssrManifest?: ServerConsumerManifest;
  nonce?: string | undefined;
  temporaryReferences?: unknown;
}

export function createFromReadableStream(
  stream: ReadableStream<Uint8Array>,
  options: CreateFromReadableStreamOptions,
): PromiseLike<unknown>;
