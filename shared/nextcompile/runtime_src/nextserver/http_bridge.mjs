// @ts-check
// Web Fetch <-> Node HTTP streaming bridge for running NextNodeServer inside
// Cloudflare Workers (workerd with nodejs_compat).
//
// Converts an incoming Fetch `Request` into a Node `IncomingMessage`-compatible
// Readable stream and pipes Node `ServerResponse` writes directly into a Web
// `ReadableStream` `Response` as soon as headers are flushed — giving true
// zero-buffering progressive streaming for App Router Suspense & loading.tsx.

import { Buffer as NodeBuffer } from "node:buffer";
import { Readable } from "node:stream";
import { EventEmitter } from "node:events";

// eslint-disable-next-line @typescript-eslint/no-unsafe-assignment -- @cloudflare/workers-types declares a global `var Buffer: any` that shadows @types/node's typed Buffer value (so this import is `any`); BufferConstructor is @types/node's own type for it.
const Buffer = /** @type {BufferConstructor} */ (NodeBuffer);
// Typed for the runtime modules that build Buffers (raw_body.mjs).
export { Buffer };

const NULL_BODY_STATUSES = new Set([101, 204, 205, 304]);
// Bytes waiting for the consumer before write() reports backpressure
// (Node's default writableHighWaterMark).
const WRITE_HIGH_WATER_MARK = 16 * 1024;

/**
 * The socket fields Next.js reads from `req.socket` / `req.connection`.
 *
 * @typedef {object} SocketLike
 * @property {boolean} encrypted
 * @property {string} remoteAddress
 * @property {number} remotePort
 * @property {boolean} destroyed
 * @property {() => void} setTimeout
 * @property {() => void} setNoDelay
 * @property {() => void} setKeepAlive
 */

/**
 * A Node `IncomingMessage` look-alike: a byte Readable of the request body
 * plus the request line, headers and socket fields Next.js reads.
 *
 * @typedef {Readable & {
 *   method: string,
 *   url: string,
 *   headers: Record<string, string | string[]>,
 *   rawHeaders: string[],
 *   httpVersion: string,
 *   httpVersionMajor: number,
 *   httpVersionMinor: number,
 *   complete: boolean,
 *   socket: SocketLike,
 *   connection: SocketLike,
 * }} IncomingMessageLike
 */

/** @typedef {string | number | readonly (string | number)[]} HeaderValue */

/** @typedef {Record<string, HeaderValue | undefined> | readonly (string | number)[]} OutgoingHeaders */

/**
 * A Node `ServerResponse` look-alike whose body streams into a Web Response.
 *
 * @typedef {EventEmitter & {
 *   statusCode: number,
 *   statusMessage: string,
 *   readonly headersSent: boolean,
 *   readonly writableEnded: boolean,
 *   readonly writableFinished: boolean,
 *   readonly finished: boolean,
 *   readonly destroyed: boolean,
 *   setHeader: (name: string, value: HeaderValue) => StreamingServerResponse,
 *   appendHeader: (name: string, value: HeaderValue) => StreamingServerResponse,
 *   getHeader: (name: string) => HeaderValue | undefined,
 *   getHeaderNames: () => string[],
 *   getHeaders: () => Record<string, HeaderValue>,
 *   hasHeader: (name: string) => boolean,
 *   removeHeader: (name: string) => void,
 *   writeHead: (code: number, reasonOrHeaders?: string | OutgoingHeaders, maybeHeaders?: OutgoingHeaders) => StreamingServerResponse,
 *   flushHeaders: () => void,
 *   write: (chunk: unknown, encodingOrCb?: BufferEncoding | (() => void), maybeCb?: () => void) => boolean,
 *   end: (chunkOrCb?: unknown, encodingOrCb?: BufferEncoding | (() => void), maybeCb?: () => void) => StreamingServerResponse,
 *   cork: () => void,
 *   uncork: () => void,
 *   destroy: (err?: unknown) => StreamingServerResponse,
 * }} StreamingServerResponse
 */

/**
 * @param {unknown} err
 * @returns {string}
 */
function errorText(err) {
  if (err instanceof Error) return err.stack ?? String(err);
  return String(err);
}

/**
 * Build a Node IncomingMessage-compatible Readable from a Fetch Request.
 *
 * @param {Request} request
 * @returns {IncomingMessageLike}
 */
export function requestToIncomingMessage(request) {
  const url = new URL(request.url);
  const pathWithQuery = url.pathname + url.search;

  /** @type {Record<string, string | string[]>} */
  const headers = {};
  /** @type {string[]} */
  const rawHeaders = [];
  for (const [k, v] of request.headers.entries()) {
    const lower = k.toLowerCase();
    rawHeaders.push(k, v);
    const prev = headers[lower];
    if (lower === "set-cookie") {
      headers[lower] = Array.isArray(prev) ? [...prev, v] : [v];
    } else if (prev !== undefined) {
      headers[lower] = `${String(prev)}, ${v}`;
    } else {
      headers[lower] = v;
    }
  }
  if (!headers["host"]) {
    headers["host"] = url.host;
    rawHeaders.push("host", url.host);
  }

  const body = request.method === "GET" || request.method === "HEAD" ? null : request.body;
  /** @type {ReadableStreamDefaultReader<Uint8Array> | null} */
  let reader = null;
  let bodyDone = body === null;

  /**
   * The next body chunk as a Buffer, or null at the end of the body.
   *
   * @returns {Promise<Buffer | null>}
   */
  async function nextChunk() {
    if (bodyDone || body === null) return null;
    reader ??= /** @type {ReadableStreamDefaultReader<Uint8Array>} */ (body.getReader());
    const { done, value } = await reader.read();
    if (done) {
      bodyDone = true;
      return null;
    }
    return Buffer.from(value.buffer, value.byteOffset, value.byteLength);
  }

  const stream = new Readable({
    read() {
      nextChunk().then(
        (chunk) => {
          this.push(chunk);
        },
        (/** @type {unknown} */ err) => {
          this.destroy(err instanceof Error ? err : new Error(String(err)));
        },
      );
    },
  });

  /** @type {SocketLike} */
  const socket = {
    encrypted: url.protocol === "https:",
    remoteAddress: request.headers.get("cf-connecting-ip") ?? "127.0.0.1",
    remotePort: 443,
    destroyed: false,
    setTimeout() {
      // Workers own the connection; socket timeouts do not apply.
    },
    setNoDelay() {
      // Workers own the connection.
    },
    setKeepAlive() {
      // Workers own the connection.
    },
  };
  const req = Object.assign(stream, {
    method: request.method,
    url: pathWithQuery,
    headers,
    rawHeaders,
    httpVersion: "1.1",
    httpVersionMajor: 1,
    httpVersionMinor: 1,
    complete: bodyDone,
    socket,
    connection: socket,
  });
  req.on("end", () => {
    req.complete = true;
  });

  return req;
}

/**
 * Create a Node ServerResponse-compatible writable object paired with a
 * Promise<Response> that resolves as soon as headers are flushed (so
 * streaming bodies begin transmitting immediately).
 *
 * Backpressure follows Node: written chunks wait in a local queue that the
 * Web stream pulls from; `write()` returns false once WRITE_HIGH_WATER_MARK
 * bytes are waiting, and `drain` is emitted when the consumer has pulled
 * them all. Chunks are only handed to the stream inside pull(), because
 * workerd (unlike Node) does not call pull() again after chunks are enqueued
 * from outside it, so a pull()-only drain signal never fired there.
 *
 * @param {string} [method]
 * @returns {{ res: StreamingServerResponse, responsePromise: Promise<Response> }}
 */
export function createStreamingServerResponse(method = "GET") {
  const emitter = new EventEmitter();
  const encoder = new TextEncoder();

  let statusCode = 200;
  let statusMessage = "";
  let headersSent = false;
  let writableEnded = false;
  let writableFinished = false;
  let destroyed = false;
  /** @type {ReadableStreamDefaultController<Uint8Array> | null} */
  let streamController = null;
  // No more chunks are accepted (ended, destroyed, cancelled or null body).
  let streamClosed = false;
  // The Web stream has been closed or errored.
  let streamFinished = false;
  let needDrain = false;
  /** @type {Uint8Array[]} */
  const pending = [];
  let pendingBytes = 0;
  /** @type {(() => void) | null} */
  let wakePull = null;
  /** @type {Map<string, { name: string, value: HeaderValue }>} */
  const headerMap = new Map(); // lowerName -> { name, value }

  /** @type {(r: Response) => void} */
  let resolveResponse = () => undefined;
  /** @type {Promise<Response>} */
  const responsePromise = new Promise((resolve) => {
    resolveResponse = resolve;
  });

  /** @type {ReadableStream<Uint8Array>} */
  const bodyStream = new ReadableStream({
    /** @param {ReadableStreamDefaultController<Uint8Array>} controller */
    start(controller) {
      streamController = controller;
    },
    /** @param {ReadableStreamDefaultController<Uint8Array>} controller */
    async pull(controller) {
      if (pending.length === 0 && !streamClosed) {
        // Wait for the next write, end or destroy.
        await new Promise((resolve) => {
          wakePull = () => {
            resolve(undefined);
          };
        });
        wakePull = null;
      }
      if (streamFinished) return;
      for (const chunk of pending.splice(0)) {
        controller.enqueue(chunk);
      }
      pendingBytes = 0;
      if (streamClosed) {
        finishStream();
        return;
      }
      if (needDrain) {
        // The consumer has taken everything that was waiting.
        needDrain = false;
        emitter.emit("drain");
      }
    },
    cancel() {
      streamClosed = true;
      streamFinished = true;
      destroyed = true;
      pending.length = 0;
      pendingBytes = 0;
      wakePull?.();
      emitter.emit("close");
    },
  });

  function internalServerError() {
    return new Response("Internal Server Error", {
      status: 500,
      headers: { "content-type": "text/plain; charset=utf-8" },
    });
  }

  function toWebHeaders() {
    const out = new Headers();
    for (const { name, value } of headerMap.values()) {
      if (Array.isArray(value)) {
        for (const item of /** @type {readonly (string | number)[]} */ (value)) {
          out.append(name, String(item));
        }
      } else {
        out.set(name, String(value));
      }
    }
    return out;
  }

  function commitHeaders() {
    if (headersSent) return;
    headersSent = true;
    const isNullBody = method === "HEAD" || NULL_BODY_STATUSES.has(statusCode);
    /** @type {Response} */
    let response;
    try {
      /** @type {ResponseInit} */
      const init = { status: statusCode, headers: toWebHeaders() };
      if (statusMessage) init.statusText = statusMessage;
      response = new Response(isNullBody ? null : bodyStream, init);
    } catch (err) {
      // An invalid header name/value or status from app code. Without this
      // the response promise never settled and the request hung.
      console.error("[nextcompile http_bridge invalid response head]", errorText(err));
      closeStream();
      resolveResponse(internalServerError());
      return;
    }
    if (isNullBody) closeStream();
    resolveResponse(response);
  }

  /**
   * @param {unknown} chunk
   * @param {BufferEncoding | undefined} encoding
   * @returns {Uint8Array | null}
   */
  function toUint8Array(chunk, encoding) {
    if (chunk == null) return null;
    if (chunk instanceof Uint8Array) {
      return new Uint8Array(chunk.buffer, chunk.byteOffset, chunk.byteLength);
    }
    if (typeof chunk === "string") {
      if (encoding && encoding !== "utf8" && encoding !== "utf-8") {
        const b = Buffer.from(chunk, encoding);
        return new Uint8Array(b.buffer, b.byteOffset, b.byteLength);
      }
      return encoder.encode(chunk);
    }
    if (typeof chunk === "number" || typeof chunk === "boolean" || typeof chunk === "bigint") {
      return encoder.encode(String(chunk));
    }
    return encoder.encode(Object.prototype.toString.call(chunk));
  }

  /**
   * @param {unknown} chunk
   * @param {BufferEncoding | undefined} encoding
   */
  function enqueueChunk(chunk, encoding) {
    if (streamClosed || method === "HEAD" || NULL_BODY_STATUSES.has(statusCode)) return;
    const bytes = toUint8Array(chunk, encoding);
    if (bytes && bytes.byteLength > 0) {
      pending.push(bytes);
      pendingBytes += bytes.byteLength;
      wakePull?.();
    }
  }

  function finishStream() {
    if (streamFinished) return;
    streamFinished = true;
    try {
      streamController?.close();
    } catch {
      // Already closed/errored
    }
  }

  /** No more chunks: the stream closes once the waiting ones are pulled. */
  function closeStream() {
    if (streamClosed) return;
    streamClosed = true;
    if (pending.length === 0) {
      finishStream();
    }
    wakePull?.();
  }

  /**
   * @param {unknown} cb
   * @returns {cb is () => void}
   */
  function isCallback(cb) {
    return typeof cb === "function";
  }

  /** @type {StreamingServerResponse} */
  const res = /** @type {StreamingServerResponse} */ (
    Object.defineProperties(
      emitter,
      Object.getOwnPropertyDescriptors({
        get statusCode() {
          return statusCode;
        },
        /** @param {unknown} code */
        set statusCode(code) {
          statusCode = Number(code) || 200;
        },
        get statusMessage() {
          return statusMessage;
        },
        /** @param {unknown} msg */
        set statusMessage(msg) {
          statusMessage = typeof msg === "string" ? msg : "";
        },
        get headersSent() {
          return headersSent;
        },
        get writableEnded() {
          return writableEnded;
        },
        get writableFinished() {
          return writableFinished;
        },
        get finished() {
          return writableFinished;
        },
        get destroyed() {
          return destroyed;
        },

        /**
         * @param {string} name
         * @param {HeaderValue} value
         */
        setHeader(name, value) {
          const lower = name.toLowerCase();
          if (lower === "set-cookie") {
            const arr = Array.isArray(value)
              ? /** @type {readonly (string | number)[]} */ (value).map(String)
              : [String(value)];
            headerMap.set(lower, { name, value: arr });
          } else {
            headerMap.set(lower, { name, value });
          }
          return res;
        },
        /**
         * @param {string} name
         * @param {HeaderValue} value
         */
        appendHeader(name, value) {
          const lower = name.toLowerCase();
          const existing = headerMap.get(lower);
          if (!existing) {
            headerMap.set(lower, { name, value });
          } else {
            const prev = Array.isArray(existing.value)
              ? /** @type {readonly (string | number)[]} */ (existing.value)
              : [/** @type {string | number} */ (existing.value)];
            const next = Array.isArray(value)
              ? /** @type {readonly (string | number)[]} */ (value)
              : [/** @type {string | number} */ (value)];
            existing.value = [...prev, ...next];
          }
          return res;
        },
        /** @param {string} name */
        getHeader(name) {
          return headerMap.get(name.toLowerCase())?.value;
        },
        getHeaderNames() {
          return Array.from(headerMap.keys());
        },
        getHeaders() {
          // Node returns a null-prototype object.
          const obj = Object.fromEntries(Array.from(headerMap, ([k, { value }]) => [k, value]));
          Object.setPrototypeOf(obj, null);
          return obj;
        },
        /** @param {string} name */
        hasHeader(name) {
          return headerMap.has(name.toLowerCase());
        },
        /** @param {string} name */
        removeHeader(name) {
          headerMap.delete(name.toLowerCase());
        },

        /**
         * @param {number | string} code
         * @param {string | OutgoingHeaders} [reasonOrHeaders]
         * @param {OutgoingHeaders} [maybeHeaders]
         */
        writeHead(code, reasonOrHeaders, maybeHeaders) {
          statusCode = Number(code) || 200;
          let hdrs = maybeHeaders;
          if (typeof reasonOrHeaders === "string") {
            statusMessage = reasonOrHeaders;
          } else if (reasonOrHeaders && typeof reasonOrHeaders === "object") {
            hdrs = reasonOrHeaders;
          }
          if (hdrs) {
            if (isFlatHeaderList(hdrs)) {
              for (let i = 0; i + 1 < hdrs.length; i += 2) {
                res.appendHeader(String(hdrs[i]), /** @type {string | number} */ (hdrs[i + 1]));
              }
            } else {
              for (const [k, v] of Object.entries(hdrs)) {
                if (v !== undefined) res.setHeader(k, v);
              }
            }
          }
          commitHeaders();
          return res;
        },

        flushHeaders() {
          commitHeaders();
        },

        /**
         * @param {unknown} chunk
         * @param {BufferEncoding | (() => void)} [encodingOrCb]
         * @param {() => void} [maybeCb]
         */
        write(chunk, encodingOrCb, maybeCb) {
          const encoding = typeof encodingOrCb === "string" ? encodingOrCb : undefined;
          const cb = isCallback(encodingOrCb) ? encodingOrCb : maybeCb;
          if (!headersSent) commitHeaders();
          enqueueChunk(chunk, encoding);
          if (cb) queueMicrotask(cb);
          if (streamClosed) return true;
          const ok = pendingBytes < WRITE_HIGH_WATER_MARK;
          if (!ok) needDrain = true;
          return ok;
        },

        /**
         * @param {unknown} [chunkOrCb]
         * @param {BufferEncoding | (() => void)} [encodingOrCb]
         * @param {() => void} [maybeCb]
         */
        end(chunkOrCb, encodingOrCb, maybeCb) {
          if (writableEnded) return res;
          let chunk = chunkOrCb;
          /** @type {BufferEncoding | undefined} */
          let encoding = typeof encodingOrCb === "string" ? encodingOrCb : undefined;
          let cb = maybeCb;
          if (isCallback(chunkOrCb)) {
            cb = chunkOrCb;
            chunk = undefined;
            encoding = undefined;
          } else if (isCallback(encodingOrCb)) {
            cb = encodingOrCb;
            encoding = undefined;
          }

          if (!headersSent) commitHeaders();
          if (chunk !== undefined) {
            enqueueChunk(chunk, encoding);
          }
          writableEnded = true;
          writableFinished = true;
          closeStream();
          emitter.emit("finish");
          emitter.emit("close");
          if (cb) queueMicrotask(cb);
          return res;
        },

        cork() {
          // Chunks are enqueued as written; there is nothing to batch.
        },
        uncork() {
          // See cork().
        },
        /** @param {unknown} [err] */
        destroy(err) {
          destroyed = true;
          if (!streamFinished) {
            streamClosed = true;
            streamFinished = true;
            pending.length = 0;
            pendingBytes = 0;
            wakePull?.();
            try {
              if (err) {
                streamController?.error(err);
              } else {
                streamController?.close();
              }
            } catch {
              // Already closed/errored
            }
          }
          if (!headersSent) {
            headersSent = true;
            if (err) {
              console.error("[nextcompile http_bridge destroy]", errorText(err));
            }
            resolveResponse(internalServerError());
          }
          emitter.emit("close");
          return res;
        },
      }),
    )
  );

  return { res, responsePromise };
}

/**
 * Node's writeHead accepts headers as an object or as a flat
 * `[name, value, name, value]` list.
 *
 * @param {OutgoingHeaders} hdrs
 * @returns {hdrs is readonly (string | number)[]}
 */
function isFlatHeaderList(hdrs) {
  return Array.isArray(hdrs);
}

/**
 * A Node-style request handler, such as NextNodeServer's `getRequestHandler()`.
 *
 * @typedef {(req: IncomingMessageLike, res: StreamingServerResponse) => void | Promise<void>} NodeRequestHandler
 */

/** @typedef {{ waitUntil?: ((p: Promise<unknown>) => void) | undefined }} WaitUntilContext */

/**
 * @typedef {object} InvokeOptions
 * @property {boolean | undefined} [publicInitURL] Next's initURL (and so a
 *   route handler's request.url) carries the request's own origin instead of
 *   the hostname and port Next was started with (bindPublicInitURL).
 */

/**
 * Execute a Node-style `(req, res) => Promise<void>` handler (such as
 * NextNodeServer's `getRequestHandler()`) against a Fetch Request and return
 * a streaming Web Response.
 *
 * @param {NodeRequestHandler} handler
 * @param {Request} request
 * @param {WaitUntilContext | null | undefined} ctx
 * @param {InvokeOptions} [options]
 * @returns {Promise<Response>}
 */
export async function invokeNodeHandler(handler, request, ctx, options = {}) {
  const req = requestToIncomingMessage(request);
  if (options.publicInitURL) bindPublicInitURL(req, new URL(request.url).origin);
  const { res, responsePromise } = createStreamingServerResponse(request.method);

  const handlerPromise = Promise.resolve()
    .then(() => handler(req, res))
    .then(() => {
      if (!res.writableEnded) {
        res.end();
      }
    })
    .catch((/** @type {unknown} */ err) => {
      console.error("[nextcompile nextserver handler error]", errorText(err));
      if (!res.headersSent) {
        res.statusCode = 500;
        res.setHeader("content-type", "text/plain; charset=utf-8");
        res.end("Internal Server Error");
      } else {
        res.destroy(err);
      }
    });

  // Keep the Worker isolate alive while the streaming response finishes.
  if (typeof ctx?.waitUntil === "function") {
    ctx.waitUntil(handlerPromise);
  }

  return await responsePromise;
}

// Set on the Request constructor installNodeStreamRequestBodies installs, so
// installing twice wraps once.
const NODE_BODY_REQUEST = Symbol.for("nextdeploy.nodeStreamRequestBodies");

/**
 * A Node Readable (Next's IncomingMessage), as opposed to anything the Fetch
 * spec accepts as a body: those have no pipe() / on().
 *
 * @param {unknown} body
 * @returns {body is NodeJS.ReadableStream & AsyncIterable<unknown>}
 */
function isNodeReadable(body) {
  if (typeof body !== "object" || body === null || body instanceof ReadableStream) return false;
  return (
    typeof Reflect.get(body, "pipe") === "function" &&
    typeof Reflect.get(body, "on") === "function" &&
    typeof Reflect.get(body, Symbol.asyncIterator) === "function"
  );
}

/**
 * A Web ReadableStream that pulls the Node Readable's chunks as bytes, one
 * chunk per pull, so backpressure reaches the source.
 *
 * @param {AsyncIterable<unknown>} readable
 * @returns {ReadableStream<Uint8Array>}
 */
export function nodeReadableToWeb(readable) {
  const it = readable[Symbol.asyncIterator]();
  const encoder = new TextEncoder();
  return new ReadableStream({
    /** @param {ReadableStreamDefaultController<Uint8Array>} controller */
    async pull(controller) {
      /** @type {IteratorResult<unknown, unknown>} */
      const step = await it.next();
      if (step.done === true) {
        controller.close();
        return;
      }
      const value = step.value;
      if (typeof value === "string") {
        controller.enqueue(encoder.encode(value));
      } else if (value instanceof Uint8Array) {
        // A plain Uint8Array view: workerd takes Buffer chunks, but a copy-free
        // view of the same bytes is what every runtime accepts.
        controller.enqueue(new Uint8Array(value.buffer, value.byteOffset, value.byteLength));
      } else {
        controller.error(new TypeError("request body chunk is not bytes or a string"));
      }
    },
    /** @param {unknown} reason */
    async cancel(reason) {
      await it.return?.(reason);
    },
  });
}

/**
 * Make `new Request(url, { body: nodeReadable })` work in workerd, issue #180.
 *
 * Next builds a route handler's Request in NextRequestAdapter.fromNodeNextRequest
 * (next/dist/server/web/spec-extension/adapters/next-request.js) as
 * `new NextRequest(url, { body: req, duplex: "half" })`, where `req` is the
 * Node IncomingMessage. Node's undici takes any async iterable as a body.
 * workerd only does from compatibility date 2026-02-19
 * (fetch_iterable_type_support); before that it converts a non-BodyInit body
 * to a string, so every route handler read "[object Object]".
 *
 * The global Request becomes a Proxy whose construct trap turns a Node
 * Readable body into a Web ReadableStream and passes everything else through
 * unchanged. A Proxy, not a subclass: Request.prototype, `instanceof Request`
 * and `class NextRequest extends Request` all stay the native ones. It must be
 * installed before Next's modules load, as NextRequest extends the Request
 * that is global when its module runs.
 *
 * @param {{ Request: typeof Request }} [scope]
 */
export function installNodeStreamRequestBodies(scope = globalThis) {
  const NativeRequest = scope.Request;
  if (typeof NativeRequest !== "function" || Reflect.get(NativeRequest, NODE_BODY_REQUEST) === true) return;
  scope.Request = new Proxy(NativeRequest, {
    construct(target, args, newTarget) {
      /** @type {unknown[]} */
      let argv = args;
      const init = argv[1];
      if (typeof init === "object" && init !== null) {
        /** @type {unknown} */
        const body = Reflect.get(init, "body");
        if (isNodeReadable(body)) {
          argv = [argv[0], { ...init, body: nodeReadableToWeb(body), duplex: "half" }, ...argv.slice(2)];
        }
      }
      /** @type {unknown} */
      const made = Reflect.construct(target, argv, newTarget);
      return /** @type {object} */ (made);
    },
    get(target, key, receiver) {
      if (key === NODE_BODY_REQUEST) return true;
      return /** @type {unknown} */ (Reflect.get(target, key, receiver));
    },
  });
}

// Next keeps per-request state on the Node request under this symbol
// (next/dist/server/request-meta.js NEXT_REQUEST_META).
const NEXT_REQUEST_META = Symbol.for("NextInternalRequestMeta");
// The scheme and authority of an absolute URL.
const URL_ORIGIN_RE = /^[a-z][a-z\d+.-]*:\/\/[^/?#]*/i;

/**
 * Make Next's initURL for this request carry the URL the client asked for
 * (issue #164).
 *
 * Next starts as localhost:443 on Workers, and router-server
 * (resolve-routes.js) and NextNodeServer (attachRequestMeta) record initURL as
 * `<proto>://<hostname>:<port><req.url>`. A route handler's request.url is
 * built from initURL (NextRequestAdapter.fromNodeNextRequest), so it was
 * https://localhost/..., and NextResponse.redirect(new URL("/x", request.url))
 * sent people to localhost. This gives the request a meta record whose
 * initURL setter swaps that origin for `origin`, the Worker request's own
 * (Cloudflare sets it from the Host the client connected to; a client's
 * X-Forwarded-Host is not trusted). The path and query are kept byte for
 * byte. Next reads and writes the record in place (addRequestMeta /
 * getRequestMeta), and a copy of it copies the rewritten value.
 *
 * @param {object} req the Node request Next will handle
 * @param {string} origin e.g. "https://shop.example.com"
 */
export function bindPublicInitURL(req, origin) {
  /** @type {unknown} */
  let initURL;
  /** @type {Record<string, unknown>} */
  const meta = {};
  Object.defineProperty(meta, "initURL", {
    enumerable: true,
    configurable: true,
    get() {
      return initURL;
    },
    /** @param {unknown} value */
    set(value) {
      initURL = typeof value === "string" ? value.replace(URL_ORIGIN_RE, () => origin) : value;
    },
  });
  Reflect.set(req, NEXT_REQUEST_META, meta);
}
