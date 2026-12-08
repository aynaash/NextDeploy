// @ts-check
// getRawBody for Next's Pages Router API runtime on Workers.
//
// pages-api[-turbo].runtime.prod.js (and webpack's api-utils/node/parse-body)
// read every pages/api request body with next/dist/compiled/raw-body. That
// compiled copy bundles http-errors, whose depd dependency calls
// new Function when it loads; workerd refuses ("Code generation from strings
// disallowed for this context"), Next catches the throw as a body error, and
// every pages/api route answered 400 "Invalid body". The adapter replaces
// raw-body/index.js with a shim that calls globalThis.__nextdeployRawBody,
// installed by the driver: this module. It keeps raw-body's API (a promise,
// or a callback; the limit, length and encoding options) and its errors
// (status, statusCode, expose, type), which Next maps to 413 / 400. Encodings
// are the ones Buffer or TextDecoder know; raw-body's iconv-lite fallbacks
// are not bundled, and an unknown one is raw-body's 415 "encoding.unsupported".

import { Buffer } from "./http_bridge.mjs";

/** @typedef {Error & { status: number, statusCode: number, expose: boolean, type: string } & Record<string, unknown>} RawBodyError */
/**
 * @typedef {{
 *   limit?: number | string | null | undefined,
 *   length?: number | string | null | undefined,
 *   encoding?: string | boolean | null | undefined,
 * }} RawBodyOptions
 */
/** @typedef {(err: Error | null, body?: Buffer | string) => void} RawBodyCallback */

/** Byte multipliers of the `bytes` package raw-body parses limits with. */
const UNITS = /** @type {Record<string, number>} */ ({
  b: 1,
  kb: 1024,
  mb: 1024 ** 2,
  gb: 1024 ** 3,
  tb: 1024 ** 4,
  pb: 1024 ** 5,
});

/**
 * A size limit in bytes, as `bytes.parse` reads it ("1mb", "512kb", 100), or
 * null for no limit (also for a string `bytes` cannot parse).
 *
 * @param {number | string | null | undefined} limit
 * @returns {number | null}
 */
export function parseLimit(limit) {
  if (limit === undefined || limit === null) return null;
  if (typeof limit === "number") return Number.isFinite(limit) ? limit : null;
  const m = /^\s*([-+]?(?:\d+(?:\.\d*)?|\.\d+))\s*(b|kb|mb|gb|tb|pb)?\s*$/i.exec(limit);
  if (!m) return null;
  return Math.floor(parseFloat(m[1] ?? "0") * (UNITS[(m[2] ?? "b").toLowerCase()] ?? 1));
}

/**
 * An http-errors shaped error, as raw-body throws.
 *
 * @param {number} status
 * @param {string} message
 * @param {string} type
 * @param {Record<string, unknown>} props
 * @returns {RawBodyError}
 */
function httpError(status, message, type, props) {
  const err = /** @type {RawBodyError} */ (Object.assign(new Error(message), props));
  err.status = status;
  err.statusCode = status;
  err.expose = status < 500;
  err.type = type;
  return err;
}

/**
 * The decoder for an encoding option: null keeps the Buffer, true is utf-8.
 *
 * @param {string | boolean | null | undefined} encoding
 * @returns {((buf: Buffer) => string) | null}
 */
function decoderFor(encoding) {
  if (encoding === undefined || encoding === null || encoding === false) return null;
  const label = encoding === true ? "utf-8" : encoding.toLowerCase();
  if (Buffer.isEncoding(label)) return (buf) => buf.toString(label);
  /** @type {TextDecoder} */
  let decoder;
  try {
    decoder = new TextDecoder(label);
  } catch {
    throw httpError(415, "specified encoding unsupported", "encoding.unsupported", { encoding: label });
  }
  return (buf) => decoder.decode(buf);
}

/**
 * One stream chunk as a Buffer view.
 *
 * @param {unknown} chunk
 * @returns {Buffer}
 */
function toBuffer(chunk) {
  if (typeof chunk === "string") return Buffer.from(chunk, "utf8");
  if (chunk instanceof Uint8Array) return Buffer.from(chunk.buffer, chunk.byteOffset, chunk.byteLength);
  throw new TypeError("raw body chunk is not a string or Uint8Array");
}

/**
 * The parsed `length` option, or null when absent or not a number.
 *
 * @param {number | string | null | undefined} length
 * @returns {number | null}
 */
function expectedLength(length) {
  if (length === undefined || length === null) return null;
  const n = typeof length === "number" ? length : parseInt(length, 10);
  return Number.isNaN(n) ? null : n;
}

/**
 * Read the whole stream, enforcing the limit and expected length.
 *
 * @param {AsyncIterable<unknown>} stream
 * @param {RawBodyOptions} options
 * @returns {Promise<Buffer | string>}
 */
async function readBody(stream, options) {
  const limit = parseLimit(options.limit);
  const length = expectedLength(options.length);
  const decode = decoderFor(options.encoding);
  if (limit !== null && length !== null && length > limit) {
    throw httpError(413, "request entity too large", "entity.too.large", { expected: length, length, limit });
  }
  /** @type {Buffer[]} */
  const chunks = [];
  let received = 0;
  for await (const chunk of stream) {
    const buf = toBuffer(chunk);
    received += buf.length;
    if (limit !== null && received > limit) {
      throw httpError(413, "request entity too large", "entity.too.large", { limit, received });
    }
    chunks.push(buf);
  }
  if (length !== null && received !== length) {
    throw httpError(400, "request size did not match content length", "request.size.invalid", {
      expected: length,
      length,
      received,
    });
  }
  const body = Buffer.concat(chunks);
  return decode ? decode(body) : body;
}

/**
 * raw-body's default export: getRawBody(stream, options?, callback?).
 * options may be the encoding itself (a string or true). Without a callback
 * it returns a promise; with one it returns undefined.
 *
 * @param {AsyncIterable<unknown>} stream
 * @param {RawBodyOptions | string | true | RawBodyCallback | null | undefined} [options]
 * @param {RawBodyCallback} [callback]
 * @returns {Promise<Buffer | string> | undefined}
 */
export function getRawBody(stream, options, callback) {
  let done = callback;
  /** @type {RawBodyOptions} */
  let opts = {};
  if (typeof options === "function") done = options;
  else if (typeof options === "string" || options === true) opts = { encoding: options };
  else if (options) opts = options;
  const result = readBody(stream, opts);
  if (!done) return result;
  const cb = done;
  result.then(
    (body) => {
      cb(null, body);
    },
    // Whatever the read rejected with, as raw-body passes it on.
    (/** @type {unknown} */ err) => {
      cb(/** @type {Error} */ (err));
    },
  );
  return undefined;
}
