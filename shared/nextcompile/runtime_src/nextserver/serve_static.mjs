// @ts-check
// serveStatic for Next's router-server on Workers.
//
// router-server answers a public/ file in its filesystem phase with
// next/dist/server/serve-static.js, which pipes Next's compiled `send` into
// the response. The Worker bundle cannot load send (its depd dependency calls
// new Function at load time), so the adapter replaces serve-static.js with a
// shim whose serveStatic calls globalThis.__nextdeployServeStatic, installed
// by the driver: this module. It answers the way send does for one file
// (Next 16.0-16.5 call it with { root, etag }): the same headers, HEAD,
// conditional GET (304 / 412), a single byte range (206 / 416), dotfiles
// ignored, a path outside the root refused, and errors carrying the
// statusCode router-server maps to its own error pages. The bytes come from
// the VFS, which reads public/ files from R2 (mountPublicFiles).

import fs from "./vfs_fs_shim.mjs";

/** @typedef {import("./http_bridge.mjs").IncomingMessageLike} IncomingMessageLike */
/** @typedef {import("./http_bridge.mjs").StreamingServerResponse} StreamingServerResponse */
/** @typedef {import("./vfs_fs_shim.mjs").VFSStats} VFSStats */
/** @typedef {{ root?: string | undefined, etag?: boolean | undefined }} ServeStaticOptions */
/** @typedef {(extWithoutDot: string) => string | null} ContentTypeLookup */
/** @typedef {Error & { statusCode?: number, code?: string }} StatusError */

/**
 * @param {number} statusCode
 * @param {string} message
 * @returns {StatusError}
 */
function statusError(statusCode, message) {
  /** @type {StatusError} */
  const err = new Error(message);
  err.statusCode = statusCode;
  return err;
}

/**
 * The file's path under root, as send builds it, or a statusError: 400 for a
 * malformed or NUL-carrying path, 403 for one that climbs out of the root,
 * 404 for a dotfile (send's default ignores a path whose last segment starts
 * with a dot).
 *
 * @param {string} urlPath
 * @param {string} root
 * @returns {string | StatusError}
 */
export function resolveStaticPath(urlPath, root) {
  /** @type {string} */
  let decoded;
  try {
    decoded = decodeURIComponent(urlPath);
  } catch {
    return statusError(400, "Bad Request");
  }
  if (decoded.includes("\0")) return statusError(400, "Bad Request");
  const segments = decoded.split(/[\\/]+/);
  if (segments.includes("..")) return statusError(403, "Forbidden");
  const parts = segments.filter((s) => s !== "" && s !== ".");
  const last = parts.at(-1);
  if (last?.startsWith(".")) return statusError(404, "Not Found");
  const base = root.replace(/\/+$/, "");
  return `${base}/${parts.join("/")}`;
}

/**
 * fs.stat as a promise: the stats, or null when the file does not exist.
 *
 * @param {string} path
 * @returns {Promise<VFSStats | null>}
 */
function statFile(path) {
  return new Promise((resolve, reject) => {
    fs.stat(path, (err, st) => {
      if (!err) {
        resolve(st ?? null);
        return;
      }
      const code = /** @type {{ code?: unknown }} */ (err).code;
      if (code === "ENOENT" || code === "ENOTDIR" || code === "ENAMETOOLONG") resolve(null);
      else reject(err instanceof Error ? err : Object.assign(new Error(`stat ${path} failed`), { code, cause: err }));
    });
  });
}

/**
 * The first value of a request header, or "".
 *
 * @param {IncomingMessageLike} req
 * @param {string} name lower-case
 * @returns {string}
 */
function header(req, name) {
  const v = req.headers[name];
  if (Array.isArray(v)) return v[0] ?? "";
  return v ?? "";
}

/**
 * @param {string} value an If-None-Match / If-Match list
 * @param {string} etag
 * @returns {boolean}
 */
function etagListMatches(value, etag) {
  if (value.trim() === "*") return true;
  const bare = (/** @type {string} */ t) => t.trim().replace(/^W\//, "");
  return value.split(",").some((t) => bare(t) === bare(etag));
}

/**
 * @param {string} value an HTTP date
 * @returns {number} ms since the epoch, NaN when unparsable
 */
function httpDate(value) {
  return value ? Date.parse(value) : Number.NaN;
}

/**
 * Whether a conditional GET's precondition fails (send: 412).
 *
 * @param {IncomingMessageLike} req
 * @param {string} etag
 * @param {number} lastModified
 * @returns {boolean}
 */
function preconditionFailed(req, etag, lastModified) {
  const ifMatch = header(req, "if-match");
  if (ifMatch) return !etag || !etagListMatches(ifMatch, etag);
  const unmodifiedSince = httpDate(header(req, "if-unmodified-since"));
  return !Number.isNaN(unmodifiedSince) && Math.floor(lastModified / 1000) > Math.floor(unmodifiedSince / 1000);
}

/**
 * Whether the client's cached copy is fresh (send: 304).
 *
 * @param {IncomingMessageLike} req
 * @param {string} etag
 * @param {number} lastModified
 * @returns {boolean}
 */
function isFresh(req, etag, lastModified) {
  if (/(?:^|,)\s*no-cache\s*(?:,|$)/.test(header(req, "cache-control"))) return false;
  const noneMatch = header(req, "if-none-match");
  if (noneMatch) return Boolean(etag) && etagListMatches(noneMatch, etag);
  const modifiedSince = httpDate(header(req, "if-modified-since"));
  return !Number.isNaN(modifiedSince) && Math.floor(lastModified / 1000) <= Math.floor(modifiedSince / 1000);
}

/**
 * One byte range of a Range header, as send serves it: null to serve the
 * whole file (no header, a multi-range or non-bytes header), "unsatisfiable"
 * for a range outside the file (416).
 *
 * @param {string} value
 * @param {number} size
 * @returns {{ start: number, end: number } | "unsatisfiable" | null}
 */
export function parseByteRange(value, size) {
  const m = /^bytes=\s*(\d*)\s*-\s*(\d*)\s*$/.exec(value);
  if (!m) return null;
  const [, from = "", to = ""] = m;
  if (from === "" && to === "") return null;
  let start;
  let end;
  if (from === "") {
    start = Math.max(0, size - Number(to));
    end = size - 1;
  } else {
    start = Number(from);
    end = to === "" ? size - 1 : Math.min(Number(to), size - 1);
  }
  if (start > end || start >= size) return "unsatisfiable";
  return { start, end };
}

/**
 * Whether an If-Range lets the Range apply.
 *
 * @param {IncomingMessageLike} req
 * @param {string} etag
 * @param {number} lastModified
 * @returns {boolean}
 */
function ifRangeAllows(req, etag, lastModified) {
  const ifRange = header(req, "if-range");
  if (!ifRange) return true;
  if (ifRange.includes('"')) return Boolean(etag) && ifRange.includes(etag.replace(/^W\//, ""));
  const date = httpDate(ifRange);
  return !Number.isNaN(date) && Math.floor(lastModified / 1000) <= Math.floor(date / 1000);
}

/**
 * The Content-Type send gives a file: its mime type, with charset=UTF-8 for
 * text types.
 *
 * @param {string} path
 * @param {ContentTypeLookup} lookup
 * @returns {string | null}
 */
function contentTypeOf(path, lookup) {
  const name = path.slice(path.lastIndexOf("/") + 1);
  const dot = name.lastIndexOf(".");
  const type = lookup(dot >= 0 ? name.slice(dot + 1) : name);
  if (!type) return null;
  return type.startsWith("text/") ? `${type}; charset=UTF-8` : type;
}

/**
 * Set a header unless the router (or middleware) already did.
 *
 * @param {StreamingServerResponse} res
 * @param {string} name
 * @param {string} value
 */
function setDefaultHeader(res, name, value) {
  if (res.getHeader(name) === undefined) res.setHeader(name, value);
}

/**
 * Stream [start, end] of path into res, resolving once the response finishes.
 *
 * @param {StreamingServerResponse} res
 * @param {string} path
 * @param {number} start
 * @param {number} end
 * @returns {Promise<void>}
 */
function pipeFile(res, path, start, end) {
  return new Promise((resolve, reject) => {
    let finished = false;
    const stream = fs.createReadStream(path, { start, end });
    res.on("finish", () => {
      finished = true;
      resolve();
    });
    // "close" without "finish": the client went away and the bridge's body
    // was cancelled (a video player re-ranging does this all the time).
    // pipe() only unpipes on close, leaving the source paused mid-read, so
    // destroy it (which cancels the R2 body) and stop waiting for a finish
    // that will never come: otherwise the Worker is reported as hung.
    res.on("close", () => {
      if (!finished) stream.destroy();
      resolve();
    });
    stream.on("error", (err) => {
      reject(err);
    });
    stream.pipe(/** @type {NodeJS.WritableStream} */ (/** @type {unknown} */ (res)));
  });
}

/**
 * Answer req with the file at urlPath under opts.root, as Next's serveStatic
 * (send) does. Rejects with an error carrying statusCode (400 / 403 / 404 /
 * 412 / 416) for router-server to map, or with code ENOENT for a directory.
 *
 * @param {IncomingMessageLike} req
 * @param {StreamingServerResponse} res
 * @param {string} urlPath
 * @param {ServeStaticOptions | undefined} opts
 * @param {ContentTypeLookup} lookupContentType
 * @returns {Promise<void>}
 */
export async function serveStatic(req, res, urlPath, opts, lookupContentType) {
  const path = resolveStaticPath(urlPath, opts?.root ?? "/");
  if (typeof path !== "string") throw path;
  const st = await statFile(path);
  if (!st) throw statusError(404, "Not Found");
  if (st.isDirectory()) {
    /** @type {StatusError} */
    const err = new Error("No directory access");
    err.code = "ENOENT";
    throw err;
  }
  const lastModified = st.mtime.getTime();
  const etag = opts?.etag === false ? "" : `W/"${st.size.toString(16)}-${lastModified.toString(16)}"`;

  setDefaultHeader(res, "Accept-Ranges", "bytes");
  setDefaultHeader(res, "Cache-Control", "public, max-age=0");
  setDefaultHeader(res, "Last-Modified", st.mtime.toUTCString());
  if (etag) setDefaultHeader(res, "ETag", etag);
  const type = contentTypeOf(path, lookupContentType);
  if (type) setDefaultHeader(res, "Content-Type", type);

  const conditional = ["if-match", "if-unmodified-since", "if-none-match", "if-modified-since"].some((h) => header(req, h) !== "");
  if (conditional) {
    if (preconditionFailed(req, etag, lastModified)) throw statusError(412, "Precondition Failed");
    if (isFresh(req, etag, lastModified)) {
      for (const h of ["Content-Encoding", "Content-Language", "Content-Length", "Content-Range", "Content-Type"]) {
        res.removeHeader(h);
      }
      res.statusCode = 304;
      res.end();
      return;
    }
  }

  let start = 0;
  let end = st.size - 1;
  const rangeHeader = header(req, "range");
  if (rangeHeader && ifRangeAllows(req, etag, lastModified)) {
    const range = parseByteRange(rangeHeader, st.size);
    if (range === "unsatisfiable") {
      res.setHeader("Content-Range", `bytes */${String(st.size)}`);
      throw statusError(416, "Range Not Satisfiable");
    }
    if (range) {
      ({ start, end } = range);
      res.statusCode = 206;
      res.setHeader("Content-Range", `bytes ${String(start)}-${String(end)}/${String(st.size)}`);
    }
  }

  res.setHeader("Content-Length", String(st.size === 0 ? 0 : end - start + 1));
  if (req.method === "HEAD" || st.size === 0) {
    res.end();
    return;
  }
  await pipeFile(res, path, start, end);
}
