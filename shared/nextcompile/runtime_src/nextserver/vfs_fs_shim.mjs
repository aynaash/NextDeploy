// @ts-check
// In-memory Virtual Filesystem shim for `fs` / `node:fs` in Cloudflare Workers.
//
// Next.js's NextNodeServer synchronously reads `.next/*.json` manifests,
// BUILD_ID, and package.json at startup and request time. The build-time VFS
// emitter packs those files into globalThis.__nextdeployVFS, and this shim
// serves them from memory with proper ENOENT semantics for missing paths.

import { Buffer as NodeBuffer } from "node:buffer";
import { Readable } from "node:stream";

// eslint-disable-next-line @typescript-eslint/no-unsafe-assignment -- @cloudflare/workers-types declares a global `var Buffer: any` that shadows @types/node's typed Buffer value (so this import is `any`); BufferConstructor is @types/node's own type for it.
const Buffer = /** @type {BufferConstructor} */ (NodeBuffer);

/**
 * The build-time Virtual Filesystem emitted by EmitVirtualFS (vfs.mjs):
 * file contents keyed by POSIX relative path, and the child names of every
 * directory ("" is the root).
 *
 * @typedef {{ files: Record<string, string>, dirs: Record<string, string[]> }} VirtualFS
 */

/** @typedef {string | URL | Uint8Array} VFSPath */

/**
 * @typedef {BufferEncoding | { encoding?: BufferEncoding | null | undefined, flag?: string | undefined } | null | undefined} ReadFileOptions
 */

/**
 * @typedef {BufferEncoding | { encoding?: BufferEncoding | null | undefined, withFileTypes?: boolean | undefined } | null | undefined} ReaddirOptions
 */

/** @typedef {{ throwIfNoEntry?: boolean | undefined, bigint?: boolean | undefined }} StatOptions */

/**
 * @typedef {object} VFSStats
 * @property {() => boolean} isFile
 * @property {() => boolean} isDirectory
 * @property {() => boolean} isSymbolicLink
 * @property {() => boolean} isFIFO
 * @property {() => boolean} isSocket
 * @property {() => boolean} isCharacterDevice
 * @property {() => boolean} isBlockDevice
 * @property {number} size
 * @property {Date} mtime
 * @property {Date} atime
 * @property {Date} ctime
 * @property {Date} birthtime
 * @property {number} mtimeMs
 * @property {number} atimeMs
 * @property {number} ctimeMs
 * @property {number} birthtimeMs
 * @property {number} mode
 * @property {number} ino  0: the VFS has no inodes. Present because the
 *   `etag` module behind Next's serveStatic (send) only takes an object as
 *   fs.Stats when it has a numeric ino.
 * @property {number} dev
 * @property {number} nlink
 * @property {number} uid
 * @property {number} gid
 * @property {number} rdev
 * @property {number} blksize
 * @property {number} blocks
 */

/**
 * @typedef {object} VFSDirent
 * @property {string} name
 * @property {() => boolean} isFile
 * @property {() => boolean} isDirectory
 * @property {() => boolean} isSymbolicLink
 * @property {() => boolean} isFIFO
 * @property {() => boolean} isSocket
 * @property {() => boolean} isCharacterDevice
 * @property {() => boolean} isBlockDevice
 */

/**
 * Node-style completion callback.
 *
 * @template T
 * @typedef {(err: unknown, result?: T) => void} NodeCallback
 */

/** @type {typeof globalThis & { __nextdeployVFS?: VirtualFS | undefined }} */
const g = globalThis;

/** @returns {VirtualFS} */
function getVFS() {
  return g.__nextdeployVFS ?? { files: {}, dirs: {} };
}

/**
 * Where the bytes of a remote VFS file live (the nextserver driver backs
 * public/ files with R2). Keys are VFS keys ("public/robots.txt").
 *
 * @typedef {object} RemoteFileSource
 * @property {(key: string) => Promise<{ size: number, mtime?: Date | undefined } | null>} stat
 *   the file's size and modification time, or null when it is gone
 * @property {(key: string, range: { start: number, end: number } | null) => Promise<RemoteBody | null>} open
 *   the file's bytes, or the inclusive byte range of them; null when gone
 */

/** @typedef {ReadableStream<Uint8Array> | Uint8Array | ArrayBuffer | string} RemoteBody */

/**
 * Remote files per VFS object: a file listed in the VFS (so directory
 * listings, existsSync and Next's public-folder scan see it) whose bytes the
 * async fs API reads from a RemoteFileSource. The sync API cannot wait for
 * them: readFileSync / statSync of one throws (remoteSyncError) rather than
 * answer an empty file.
 *
 * @type {WeakMap<VirtualFS, Map<string, RemoteFileSource>>}
 */
const remoteFilesByVFS = new WeakMap();

/** Sizes learned from remote stats, so a read stream never asks past the end. @type {WeakMap<VirtualFS, Map<string, number>>} */
const remoteSizesByVFS = new WeakMap();

/**
 * List `names` under directory `dir` of the installed VFS as remote files
 * read through `source`. A name the VFS already holds as a real file is left
 * alone. The VFS object is replaced (never mutated), so a build's emitted
 * VFS stays as it was.
 *
 * @param {string} dir  VFS directory, e.g. "public"
 * @param {Iterable<string>} names  paths below dir, "/"-separated
 * @param {RemoteFileSource} source
 * @returns {VirtualFS} the VFS now installed
 */
export function mountRemoteFiles(dir, names, source) {
  const base = getVFS();
  /** @type {VirtualFS} */
  const vfs = { files: { ...base.files }, dirs: {} };
  for (const [key, entries] of Object.entries(base.dirs)) vfs.dirs[key] = [...entries];
  const remote = new Map(remoteFilesByVFS.get(base) ?? []);
  for (const name of names) {
    const key = [dir, ...name.split("/")].filter((seg) => seg !== "").join("/");
    if (hasOwn(vfs.files, key) && !remote.has(key)) continue;
    vfs.files[key] = "";
    remote.set(key, source);
    addToParents(vfs, key);
  }
  remoteFilesByVFS.set(vfs, remote);
  remoteSizesByVFS.set(vfs, new Map());
  g.__nextdeployVFS = vfs;
  return vfs;
}

/**
 * Add each directory on the way to `key` to its parent's listing.
 *
 * @param {VirtualFS} vfs
 * @param {string} key
 */
function addToParents(vfs, key) {
  let child = key;
  while (child !== "") {
    const cut = child.lastIndexOf("/");
    const parent = cut === -1 ? "" : child.slice(0, cut);
    const name = cut === -1 ? child : child.slice(cut + 1);
    const entries = hasOwn(vfs.dirs, parent) ? vfs.dirs[parent] : undefined;
    const list = entries ?? [];
    if (!list.includes(name)) list.push(name);
    vfs.dirs[parent] = list;
    // An existing directory is already listed by its own parent.
    if (entries !== undefined) break;
    child = parent;
  }
}

/**
 * The source of a remote VFS file, or undefined for any other path.
 *
 * @param {unknown} p
 * @returns {{ key: string, source: RemoteFileSource, vfs: VirtualFS } | undefined}
 */
function remoteFile(p) {
  const vfs = getVFS();
  const remote = remoteFilesByVFS.get(vfs);
  if (!remote) return undefined;
  const key = normalizeVFSPath(p);
  const source = remote.get(key);
  return source ? { key, source, vfs } : undefined;
}

/**
 * Stat a remote file through its source.
 *
 * @param {unknown} p
 * @param {{ key: string, source: RemoteFileSource, vfs: VirtualFS }} file
 * @returns {Promise<VFSStats>}
 */
async function statRemote(p, file) {
  const info = await file.source.stat(file.key);
  if (!info) throw makeENOENT("stat", p);
  remoteSizesByVFS.get(file.vfs)?.set(file.key, info.size);
  return makeStat(false, info.size, info.mtime);
}

/**
 * Every byte of a remote body.
 *
 * @param {RemoteBody} body
 * @returns {Promise<Buffer>}
 */
async function remoteBytes(body) {
  if (typeof body === "string") return Buffer.from(body, "utf8");
  if (body instanceof ArrayBuffer) return Buffer.from(body);
  if (body instanceof Uint8Array) return Buffer.from(body.buffer, body.byteOffset, body.byteLength);
  /** @type {Buffer[]} */
  const parts = [];
  const reader = body.getReader();
  for (;;) {
    const { done, value } = await reader.read();
    if (done) break;
    parts.push(Buffer.from(value.buffer, value.byteOffset, value.byteLength));
  }
  return Buffer.concat(parts);
}

/**
 * Read a whole remote file.
 *
 * @param {unknown} p
 * @param {{ key: string, source: RemoteFileSource }} file
 * @returns {Promise<Buffer>}
 */
async function readRemote(p, file) {
  const body = await file.source.open(file.key, null);
  if (body === null) throw makeENOENT("open", p);
  return await remoteBytes(body);
}

/**
 * A byte stream of a remote file, opened on the first read and pulled one
 * chunk per read(), so a large file is never held in memory whole.
 *
 * @param {unknown} p
 * @param {{ key: string, source: RemoteFileSource, vfs: VirtualFS }} file
 * @param {ReadStreamOptions} opts
 * @returns {Readable}
 */
function remoteReadStream(p, file, opts) {
  const encoding = opts.encoding ?? undefined;
  /** @type {ReadableStreamDefaultReader<Uint8Array> | null} */
  let reader = null;
  const stream = new Readable({
    ...(encoding ? { encoding } : {}),
    read() {
      void pull();
    },
    destroy(err, cb) {
      void reader?.cancel().catch(() => undefined);
      cb(err);
    },
  });
  // A call, not a property read: the stream can be destroyed across awaits.
  const isDestroyed = () => stream.destroyed;
  /** The first read: the byte range wanted (null = all), or "empty". */
  const plan = async () => {
    if (typeof opts.start !== "number" && typeof opts.end !== "number") return null;
    const start = opts.start ?? 0;
    const size = remoteSizesByVFS.get(file.vfs)?.get(file.key) ?? (await statRemote(p, file)).size;
    const end = Math.min(opts.end ?? size - 1, size - 1);
    return end < start ? "empty" : { start, end };
  };
  const pull = async () => {
    try {
      if (reader === null) {
        const range = await plan();
        // Destroyed while the size was looked up: open nothing.
        if (isDestroyed()) return;
        if (range === "empty") {
          stream.push(null);
          return;
        }
        const body = await file.source.open(file.key, range);
        if (isDestroyed()) {
          // Destroyed while the open was in flight: release the body
          // unread (destroy() had no reader to cancel yet).
          if (body instanceof ReadableStream) await body.cancel().catch(() => undefined);
          return;
        }
        if (body === null) throw makeENOENT("open", p);
        if (!(body instanceof ReadableStream)) {
          stream.push(await remoteBytes(body));
          stream.push(null);
          return;
        }
        reader = body.getReader();
      }
      const { done, value } = await reader.read();
      if (done) stream.push(null);
      else stream.push(Buffer.from(value.buffer, value.byteOffset, value.byteLength));
    } catch (err) {
      stream.destroy(err instanceof Error ? err : new Error(String(err)));
    }
  };
  return stream;
}

/**
 * Report a promise's outcome to a Node-style callback.
 *
 * @template T
 * @param {NodeCallback<T>} cb
 * @param {Promise<T>} promise
 */
function settleAsync(cb, promise) {
  promise.then(
    (out) => {
      cb(null, out);
    },
    (/** @type {unknown} */ err) => {
      cb(err);
    },
  );
}

/**
 * @param {object} obj
 * @param {string} key
 */
function hasOwn(obj, key) {
  return Object.prototype.hasOwnProperty.call(obj, key);
}

/**
 * @param {VirtualFS} vfs
 * @param {string} key
 */
function inVFS(vfs, key) {
  return hasOwn(vfs.files, key) || hasOwn(vfs.dirs, key);
}

/**
 * A file: URL's pathname is percent-encoded; Node's fs decodes it
 * (fileURLToPath), so `new URL("file:///a%20b")` names the file "a b".
 *
 * @param {URL} url
 */
function decodeURLPath(url) {
  try {
    return decodeURIComponent(url.pathname);
  } catch {
    return url.pathname;
  }
}

/**
 * Normalize an incoming Node fs path (string | URL | Buffer) into a clean
 * POSIX relative path matching keys emitted by EmitVirtualFS (e.g.
 * ".next/routes-manifest.json", "package.json").
 *
 * @param {unknown} rawPath
 * @returns {string}
 */
export function normalizeVFSPath(rawPath) {
  if (rawPath == null) return "";
  let s;
  if (rawPath instanceof URL) {
    s = decodeURLPath(rawPath);
  } else if (typeof rawPath === "string") {
    s = rawPath;
  } else if (rawPath instanceof Uint8Array) {
    s = Buffer.from(rawPath.buffer, rawPath.byteOffset, rawPath.byteLength).toString("utf8");
  } else if (typeof rawPath === "number" || typeof rawPath === "boolean" || typeof rawPath === "bigint") {
    s = String(rawPath);
  } else {
    // Not a path type Node accepts: it names no VFS entry.
    s = Object.prototype.toString.call(rawPath);
  }
  s = s.replace(/\\/g, "/");

  // Resolve `.` and `..` segments cleanly.
  /** @type {string[]} */
  const parts = [];
  for (const seg of s.split("/")) {
    if (!seg || seg === ".") continue;
    if (seg === "..") {
      if (parts.length > 0) parts.pop();
    } else {
      parts.push(seg);
    }
  }
  const joined = parts.join("/");
  if (!joined) return "";

  // Direct hit first.
  const vfs = getVFS();
  if (inVFS(vfs, joined)) {
    return joined;
  }

  // Strip an arbitrary leading mount prefix (e.g. "var/task/.next/..." →
  // ".next/..."). Only at a path-segment boundary: "app/my.next/x" is not
  // ".next/x".
  const nextIdx = joined.indexOf("/.next/");
  if (nextIdx >= 0) {
    const sub = joined.slice(nextIdx + 1);
    if (inVFS(vfs, sub)) {
      return sub;
    }
  }
  if (joined === ".next" || joined.endsWith("/.next")) {
    if (hasOwn(vfs.dirs, ".next")) return ".next";
  }
  // "<mount>/package.json" is the app's package.json, but a dependency's
  // "node_modules/<pkg>/package.json" is not.
  if (
    joined.endsWith("/package.json") &&
    !`/${joined}`.includes("/node_modules/") &&
    hasOwn(vfs.files, "package.json")
  ) {
    return "package.json";
  }

  return joined;
}

/**
 * @param {string} op
 * @param {unknown} p
 * @returns {NodeJS.ErrnoException}
 */
function makeENOENT(op, p) {
  const shown = p instanceof URL ? p.href : String(p);
  /** @type {NodeJS.ErrnoException} */
  const err = new Error(`ENOENT: no such file or directory, ${op} '${shown}'`);
  err.code = "ENOENT";
  err.errno = -2;
  err.syscall = op;
  err.path = shown;
  return err;
}

/**
 * The error a sync read or stat of a remote file throws: its bytes and size
 * are on R2, which only the async API can wait for. EIO, not ENOENT: the
 * file exists (existsSync, readdir), so `throwIfNoEntry: false` must not
 * turn it into "missing".
 *
 * @param {string} op
 * @param {unknown} p
 * @param {string} key  the VFS key, e.g. "public/data.json"
 * @returns {NodeJS.ErrnoException}
 */
function remoteSyncError(op, p, key) {
  const shown = p instanceof URL ? p.href : String(p);
  /** @type {NodeJS.ErrnoException} */
  const err = new Error(`EIO: ${key} is stored on R2; read it with fs.promises.readFile / fetch, ${op} '${shown}'`);
  err.code = "EIO";
  err.errno = -5;
  err.syscall = op;
  err.path = shown;
  return err;
}

/**
 * @param {boolean} isDir
 * @param {number} size
 * @param {Date} [mtime]  modification time (the epoch for build-time files)
 * @returns {VFSStats}
 */
function makeStat(isDir, size, mtime) {
  const epoch = new Date(0);
  const modified = mtime ?? epoch;
  return {
    isFile: () => !isDir,
    isDirectory: () => isDir,
    isSymbolicLink: () => false,
    isFIFO: () => false,
    isSocket: () => false,
    isCharacterDevice: () => false,
    isBlockDevice: () => false,
    size,
    mtime: modified,
    atime: epoch,
    ctime: modified,
    birthtime: epoch,
    mtimeMs: modified.getTime(),
    atimeMs: 0,
    ctimeMs: modified.getTime(),
    birthtimeMs: 0,
    mode: isDir ? 0o040755 : 0o100644,
    ino: 0,
    dev: 0,
    nlink: 1,
    uid: 0,
    gid: 0,
    rdev: 0,
    blksize: 4096,
    blocks: Math.ceil(size / 512),
  };
}

/**
 * @param {ReadFileOptions} options
 * @returns {BufferEncoding | null | undefined}
 */
function encodingOf(options) {
  return typeof options === "string" ? options : options?.encoding;
}

/**
 * VFS files are UTF-8 text. Like Node, no encoding returns the bytes and an
 * encoding returns the bytes decoded with it (so "base64" is base64, not the
 * raw text).
 *
 * @param {string} str
 * @param {ReadFileOptions} options
 * @returns {string | Buffer}
 */
function encodeContent(str, options) {
  const enc = encodingOf(options);
  if (!enc) return Buffer.from(str, "utf8");
  const lower = enc.toLowerCase();
  if (lower === "utf8" || lower === "utf-8") return str;
  return Buffer.from(str, "utf8").toString(enc);
}

/**
 * Bytes read from a remote file, encoded like readFile: no encoding returns
 * the bytes, an encoding returns them decoded with it.
 *
 * @param {Buffer} bytes
 * @param {ReadFileOptions} options
 * @returns {string | Buffer}
 */
function encodeBytes(bytes, options) {
  const enc = encodingOf(options);
  return enc ? bytes.toString(enc) : bytes;
}

/**
 * @param {unknown} p
 * @returns {boolean}
 */
export function existsSync(p) {
  const key = normalizeVFSPath(p);
  if (key === "") return true;
  return inVFS(getVFS(), key);
}

/**
 * @param {VFSPath} p
 * @param {ReadFileOptions} [options]
 * @returns {string | Buffer}
 */
export function readFileSync(p, options) {
  return encodeContent(readContent(p), options);
}

/**
 * @param {VFSPath} p
 * @returns {string} the file's text
 */
function readContent(p) {
  const remote = remoteFile(p);
  if (remote) throw remoteSyncError("open", p, remote.key);
  const key = normalizeVFSPath(p);
  const vfs = getVFS();
  const content = hasOwn(vfs.files, key) ? vfs.files[key] : undefined;
  if (content === undefined) {
    throw makeENOENT("open", p);
  }
  return content;
}

/**
 * @param {VFSPath} p
 * @param {StatOptions} [opts]
 * @returns {VFSStats | undefined}
 */
export function statSync(p, opts) {
  const remote = remoteFile(p);
  if (remote) throw remoteSyncError("stat", p, remote.key);
  const key = normalizeVFSPath(p);
  const vfs = getVFS();
  const content = hasOwn(vfs.files, key) ? vfs.files[key] : undefined;
  if (content !== undefined) {
    return makeStat(false, Buffer.byteLength(content, "utf8"));
  }
  if (key === "" || hasOwn(vfs.dirs, key)) {
    return makeStat(true, 0);
  }
  if (opts?.throwIfNoEntry === false) return undefined;
  throw makeENOENT("stat", p);
}

/**
 * @param {VFSPath} p
 * @param {StatOptions} [opts]
 * @returns {VFSStats | undefined}
 */
export function lstatSync(p, opts) {
  return statSync(p, opts);
}

/**
 * @param {VFSPath} p
 * @returns {string}
 */
export function realpathSync(p) {
  const key = normalizeVFSPath(p);
  if (!existsSync(key)) {
    throw makeENOENT("realpath", p);
  }
  return "/" + key;
}
realpathSync.native = realpathSync;

/**
 * @param {VFSPath} p
 * @param {ReaddirOptions} [options]
 * @returns {string[] | VFSDirent[]}
 */
export function readdirSync(p, options) {
  const key = normalizeVFSPath(p);
  const vfs = getVFS();
  const entries = hasOwn(vfs.dirs, key) ? vfs.dirs[key] : undefined;
  if (!Array.isArray(entries)) {
    throw makeENOENT("scandir", p);
  }
  if (options && typeof options === "object" && options.withFileTypes) {
    return entries.map((name) => {
      const childKey = key ? `${key}/${name}` : name;
      const isDir = hasOwn(vfs.dirs, childKey);
      return {
        name,
        isFile: () => !isDir,
        isDirectory: () => isDir,
        isSymbolicLink: () => false,
        isFIFO: () => false,
        isSocket: () => false,
        isCharacterDevice: () => false,
        isBlockDevice: () => false,
      };
    });
  }
  return [...entries];
}

/**
 * @param {VFSPath} p
 * @returns {void}
 */
export function accessSync(p) {
  if (!existsSync(p)) {
    throw makeENOENT("access", p);
  }
}

export function mkdirSync() {
  // No-op in read-only Worker VFS (Next occasionally calls mkdirSync for cache dirs).
}

export function writeFileSync() {
  // No-op in read-only Worker VFS.
}

export function unlinkSync() {
  // No-op in read-only Worker VFS.
}

export function rmSync() {
  // No-op in read-only Worker VFS.
}

/**
 * @typedef {{ encoding?: BufferEncoding | null | undefined, start?: number | undefined, end?: number | undefined }} ReadStreamOptions
 */

/**
 * A byte stream of a VFS file. Like Node: a missing file emits `error`
 * instead of throwing, `start`/`end` are inclusive byte offsets, and the
 * stream is a byte stream, not an object stream.
 *
 * @param {VFSPath} p
 * @param {BufferEncoding | ReadStreamOptions | null} [options]
 * @returns {Readable}
 */
export function createReadStream(p, options) {
  const opts = typeof options === "string" ? { encoding: options } : (options ?? {});
  const remote = remoteFile(p);
  if (remote) return remoteReadStream(p, remote, opts);
  const encoding = opts.encoding ?? undefined;
  /** @type {Buffer} */
  let data;
  try {
    data = Buffer.from(readContent(p), "utf8");
  } catch (err) {
    const failed = new Readable({
      read() {
        // Nothing to read: the stream errors on the next microtask.
      },
    });
    queueMicrotask(() => {
      failed.destroy(err instanceof Error ? err : new Error(String(err)));
    });
    return failed;
  }
  const start = typeof opts.start === "number" ? opts.start : 0;
  const end = typeof opts.end === "number" ? opts.end + 1 : data.byteLength;
  const chunk = data.subarray(start, end);
  return Readable.from([chunk], encoding ? { objectMode: false, encoding } : { objectMode: false });
}

/**
 * @template T
 * @param {unknown} cb
 * @returns {asserts cb is NodeCallback<T>}
 */
function assertCallback(cb) {
  if (typeof cb !== "function") {
    throw new TypeError('The "cb" argument must be of type function');
  }
}

/**
 * Run a sync VFS call and report its result to a Node-style callback on a
 * later microtask, as Node's async fs API does.
 *
 * @template T
 * @param {NodeCallback<T>} cb
 * @param {() => T} fn
 */
function settle(cb, fn) {
  try {
    const out = fn();
    queueMicrotask(() => {
      cb(null, out);
    });
  } catch (err) {
    queueMicrotask(() => {
      cb(err);
    });
  }
}

/**
 * @param {VFSPath} p
 * @param {ReadFileOptions | NodeCallback<string | Buffer>} optsOrCb
 * @param {NodeCallback<string | Buffer>} [maybeCb]
 */
export function readFile(p, optsOrCb, maybeCb) {
  const cb = typeof optsOrCb === "function" ? optsOrCb : maybeCb;
  const opts = typeof optsOrCb === "function" ? undefined : optsOrCb;
  assertCallback(cb);
  const remote = remoteFile(p);
  if (remote) {
    settleAsync(cb, readRemote(p, remote).then((bytes) => encodeBytes(bytes, opts)));
    return;
  }
  settle(cb, () => readFileSync(p, opts));
}

/**
 * @param {VFSPath} p
 * @param {StatOptions | NodeCallback<VFSStats | undefined>} optsOrCb
 * @param {NodeCallback<VFSStats | undefined>} [maybeCb]
 */
export function stat(p, optsOrCb, maybeCb) {
  const cb = typeof optsOrCb === "function" ? optsOrCb : maybeCb;
  assertCallback(cb);
  const remote = remoteFile(p);
  if (remote) {
    settleAsync(cb, statRemote(p, remote));
    return;
  }
  settle(cb, () => statSync(p));
}

/**
 * @param {VFSPath} p
 * @param {StatOptions | NodeCallback<VFSStats | undefined>} optsOrCb
 * @param {NodeCallback<VFSStats | undefined>} [maybeCb]
 */
export function lstat(p, optsOrCb, maybeCb) {
  stat(p, optsOrCb, maybeCb);
}

/**
 * @param {VFSPath} p
 * @param {number | NodeCallback<void>} modeOrCb
 * @param {NodeCallback<void>} [maybeCb]
 */
export function access(p, modeOrCb, maybeCb) {
  const cb = typeof modeOrCb === "function" ? modeOrCb : maybeCb;
  assertCallback(cb);
  settle(cb, () => {
    accessSync(p);
  });
}

/**
 * @param {VFSPath} p
 * @param {ReaddirOptions | NodeCallback<string[] | VFSDirent[]>} optsOrCb
 * @param {NodeCallback<string[] | VFSDirent[]>} [maybeCb]
 */
export function readdir(p, optsOrCb, maybeCb) {
  const cb = typeof optsOrCb === "function" ? optsOrCb : maybeCb;
  const opts = typeof optsOrCb === "function" ? undefined : optsOrCb;
  assertCallback(cb);
  settle(cb, () => readdirSync(p, opts));
}

/**
 * @param {VFSPath} p
 * @param {BufferEncoding | { encoding?: BufferEncoding | null | undefined } | null | NodeCallback<string>} optsOrCb
 * @param {NodeCallback<string>} [maybeCb]
 */
export function realpath(p, optsOrCb, maybeCb) {
  const cb = typeof optsOrCb === "function" ? optsOrCb : maybeCb;
  assertCallback(cb);
  settle(cb, () => realpathSync(p));
}

/**
 * fs.ReadStream. The `destroy` module behind Next's serveStatic (send) tests
 * `stream instanceof fs.ReadStream` and throws when it is not a class. VFS
 * read streams are plain Readables, and destroying one needs nothing more.
 */
export const ReadStream = Readable;

export const constants = {
  F_OK: 0,
  R_OK: 4,
  W_OK: 2,
  X_OK: 1,
};

/**
 * Run a sync VFS call as a promise: a throw becomes a rejection.
 *
 * @template T
 * @param {() => T} fn
 * @returns {Promise<T>}
 */
function promised(fn) {
  return new Promise((resolve) => {
    resolve(fn());
  });
}

/**
 * @param {VFSPath} p
 * @param {ReadFileOptions} [options]
 */
function readFilePromise(p, options) {
  const remote = remoteFile(p);
  if (remote) return readRemote(p, remote).then((bytes) => encodeBytes(bytes, options));
  return promised(() => readFileSync(p, options));
}

/**
 * @param {VFSPath} p
 * @param {StatOptions} [opts]
 */
function statPromise(p, opts) {
  const remote = remoteFile(p);
  if (remote) return statRemote(p, remote);
  return promised(() => statSync(p, opts));
}

/**
 * @param {VFSPath} p
 * @param {StatOptions} [opts]
 */
function lstatPromise(p, opts) {
  return statPromise(p, opts);
}

/** @param {VFSPath} p */
function realpathPromise(p) {
  return promised(() => realpathSync(p));
}

/**
 * @param {VFSPath} p
 * @param {ReaddirOptions} [options]
 */
function readdirPromise(p, options) {
  return promised(() => readdirSync(p, options));
}

/** @param {VFSPath} p */
function accessPromise(p) {
  return promised(() => {
    accessSync(p);
  });
}

/** @returns {Promise<void>} */
function noopPromise() {
  // No-op in read-only Worker VFS.
  return Promise.resolve();
}

export const promises = {
  readFile: readFilePromise,
  stat: statPromise,
  lstat: lstatPromise,
  realpath: realpathPromise,
  readdir: readdirPromise,
  access: accessPromise,
  mkdir: noopPromise,
  writeFile: noopPromise,
  unlink: noopPromise,
  rm: noopPromise,
  constants,
};

export default {
  normalizeVFSPath,
  mountRemoteFiles,
  existsSync,
  readFileSync,
  statSync,
  lstatSync,
  realpathSync,
  readdirSync,
  accessSync,
  mkdirSync,
  writeFileSync,
  unlinkSync,
  rmSync,
  createReadStream,
  ReadStream,
  readFile,
  stat,
  lstat,
  access,
  readdir,
  realpath,
  constants,
  promises,
};
