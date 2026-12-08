// @ts-check
// Behaviour tests for the VFS-backed fs / fs/promises shims.
// Run with: node --test shared/nextcompile/runtime_src/nextserver/vfs_fs_shim.test.mjs

import { test, beforeEach } from "node:test";
import assert from "node:assert/strict";

import fsShim, {
  normalizeVFSPath,
  existsSync,
  readFileSync,
  statSync,
  lstatSync,
  realpathSync,
  readdirSync,
  accessSync,
  createReadStream,
  readFile,
  stat,
  access,
  readdir,
  realpath,
  promises,
} from "./vfs_fs_shim.mjs";
import * as fsPromisesEntry from "./vfs_fs_promises_shim.mjs";

/** @typedef {import("./vfs_fs_shim.mjs").VirtualFS} VirtualFS */

/** @type {typeof globalThis & { __nextdeployVFS?: VirtualFS | undefined }} */
const g = globalThis;

beforeEach(() => {
  g.__nextdeployVFS = {
    files: {
      "package.json": '{"name":"demo"}',
      ".next/BUILD_ID": "build-1",
      ".next/routes-manifest.json": '{"version":3}',
      ".next/server/app/[slug] page.meta": "meta",
      "data.txt": "héllo",
    },
    dirs: {
      "": ["package.json", ".next", "data.txt"],
      ".next": ["BUILD_ID", "routes-manifest.json", "server"],
      ".next/server": ["app"],
      ".next/server/app": ["[slug] page.meta"],
    },
  };
});

/**
 * @param {import("node:stream").Readable} stream
 * @returns {Promise<string>}
 */
async function collect(stream) {
  let out = "";
  for await (const raw of stream) {
    /** @type {unknown} */
    const chunk = raw;
    if (typeof chunk === "string") out += chunk;
    else if (chunk instanceof Uint8Array) out += new TextDecoder().decode(chunk);
  }
  return out;
}

/**
 * Call a Node-style callback API and return its result as a promise.
 *
 * @param {(cb: (err: unknown, result?: unknown) => void) => void} fn
 * @returns {Promise<unknown>}
 */
function viaCallback(fn) {
  return new Promise((resolve, reject) => {
    fn((err, result) => {
      if (err) reject(err instanceof Error ? err : new Error("callback failed with a non-Error"));
      else resolve(result);
    });
  });
}

/**
 * @param {unknown} err
 * @returns {boolean}
 */
function isENOENT(err) {
  return err instanceof Error && "code" in err && err.code === "ENOENT";
}

void test("normalizeVFSPath maps relative, absolute, mounted, URL and byte paths to VFS keys", () => {
  assert.equal(normalizeVFSPath("/.next/BUILD_ID"), ".next/BUILD_ID");
  assert.equal(normalizeVFSPath("./.next/../.next/BUILD_ID"), ".next/BUILD_ID");
  assert.equal(normalizeVFSPath("a\\b\\c.json"), "a/b/c.json");
  assert.equal(normalizeVFSPath("/var/task/.next/routes-manifest.json"), ".next/routes-manifest.json");
  assert.equal(normalizeVFSPath(new TextEncoder().encode("/package.json")), "package.json");
  assert.equal(normalizeVFSPath(null), "");
  assert.equal(normalizeVFSPath(42), "42");
  assert.equal(normalizeVFSPath("/var/task/.next"), ".next");
  assert.equal(normalizeVFSPath("/var/task/package.json"), "package.json");
});

void test("file: URLs are percent-decoded like Node's fileURLToPath (bug: encoded names missed)", () => {
  const url = new URL("file:///.next/server/app/[slug] page.meta");
  assert.ok(url.pathname.includes("%20"));
  assert.equal(readFileSync(url, "utf8"), "meta");
});

void test("the .next mount prefix is only stripped at a path-segment boundary (bug: 'my.next/' matched)", () => {
  assert.equal(normalizeVFSPath("/app/my.next/BUILD_ID"), "app/my.next/BUILD_ID");
  assert.equal(existsSync("/app/my.next/BUILD_ID"), false);
});

void test("a dependency's package.json is not the app's (bug: node_modules/x/package.json aliased)", () => {
  assert.equal(existsSync("/node_modules/react/package.json"), false);
  assert.throws(() => readFileSync("/var/task/node_modules/react/package.json", "utf8"), isENOENT);
  assert.equal(readFileSync("/var/task/package.json", "utf8"), '{"name":"demo"}');
});

void test("readFileSync returns bytes without an encoding and decodes with one (bug: base64 returned raw text)", () => {
  const bytes = readFileSync("data.txt");
  assert.ok(bytes instanceof Uint8Array);
  assert.equal(new TextDecoder().decode(bytes), "héllo");
  assert.equal(readFileSync("data.txt", "utf8"), "héllo");
  assert.equal(readFileSync("data.txt", { encoding: "utf-8" }), "héllo");
  assert.equal(readFileSync("data.txt", "base64"), "aMOpbGxv");
  assert.equal(readFileSync("data.txt", { encoding: "hex" }), "68c3a96c6c6f");
  assert.ok(readFileSync("data.txt", { encoding: null }) instanceof Uint8Array);
});

void test("missing paths throw ENOENT errors with Node's fields", () => {
  assert.equal(existsSync(".next/missing.json"), false);
  assert.throws(
    () => readFileSync(".next/missing.json", "utf8"),
    (err) => isENOENT(err) && err instanceof Error && "syscall" in err && err.syscall === "open",
  );
  assert.throws(() => statSync("nope"), isENOENT);
  assert.equal(statSync("nope", { throwIfNoEntry: false }), undefined);
  assert.throws(() => realpathSync("nope"), isENOENT);
  assert.throws(() => {
    accessSync("nope");
  }, isENOENT);
  assert.throws(() => readdirSync("nope"), isENOENT);
});

void test("prototype keys are not directories (bug: readdirSync('constructor') crashed)", () => {
  assert.throws(() => readdirSync("constructor"), isENOENT);
  assert.throws(() => readdirSync("__proto__"), isENOENT);
  assert.throws(() => readFileSync("toString"), isENOENT);
});

void test("stat reports files, directories and UTF-8 byte sizes", () => {
  const file = statSync("data.txt");
  assert.ok(file);
  assert.equal(file.isFile(), true);
  assert.equal(file.isDirectory(), false);
  assert.equal(file.size, 6);
  const dir = lstatSync("/.next");
  assert.ok(dir);
  assert.equal(dir.isDirectory(), true);
  const root = statSync("/");
  assert.ok(root);
  assert.equal(root.isDirectory(), true);
});

void test("readdirSync lists names, copies them, and supports withFileTypes", () => {
  const names = readdirSync(".next");
  assert.deepEqual(names, ["BUILD_ID", "routes-manifest.json", "server"]);
  const dirents = readdirSync(".next", { withFileTypes: true });
  const kinds = dirents.map((d) => (typeof d === "string" ? d : `${d.name}:${d.isDirectory() ? "dir" : "file"}`));
  assert.deepEqual(kinds, ["BUILD_ID:file", "routes-manifest.json:file", "server:dir"]);
  const vfs = g.__nextdeployVFS;
  assert.ok(vfs);
  assert.deepEqual(vfs.dirs[".next"], ["BUILD_ID", "routes-manifest.json", "server"]);
});

void test("realpathSync returns an absolute VFS path and has .native", () => {
  assert.equal(realpathSync("/var/task/.next/BUILD_ID"), "/.next/BUILD_ID");
  assert.equal(realpathSync.native, realpathSync);
});

void test("write-side calls are no-ops on the read-only VFS", async () => {
  fsShim.mkdirSync();
  fsShim.writeFileSync();
  fsShim.unlinkSync();
  fsShim.rmSync();
  await promises.mkdir();
  await promises.writeFile();
  await promises.unlink();
  await promises.rm();
  assert.equal(existsSync("data.txt"), true);
});

void test("callback API delivers results and ENOENT errors asynchronously", async () => {
  assert.equal(await viaCallback((cb) => { readFile("data.txt", "utf8", cb); }), "héllo");
  const st = await viaCallback((cb) => { stat("data.txt", cb); });
  assert.ok(st && typeof st === "object" && "size" in st);
  assert.equal(st.size, 6);
  assert.equal(await viaCallback((cb) => { realpath("data.txt", cb); }), "/data.txt");
  assert.deepEqual(await viaCallback((cb) => { readdir(".next/server", cb); }), ["app"]);
  await viaCallback((cb) => { access("data.txt", 0, cb); });
  await assert.rejects(viaCallback((cb) => { readFile("missing", cb); }), isENOENT);
  await assert.rejects(viaCallback((cb) => { fsShim.lstat("missing", cb); }), isENOENT);

  let sync = true;
  const later = viaCallback((cb) => { readFile("data.txt", cb); }).then(() => sync);
  sync = false;
  assert.equal(await later, false);
});

void test("callback API without a callback throws TypeError (bug: crashed later in a microtask)", () => {
  assert.throws(() => {
    readFile("data.txt", "utf8");
  }, TypeError);
  assert.throws(() => {
    stat("data.txt", {});
  }, TypeError);
});

void test("promises API resolves values and rejects with ENOENT", async () => {
  assert.equal(await promises.readFile("/.next/routes-manifest.json", "utf8"), '{"version":3}');
  assert.equal((await promises.stat("data.txt"))?.size, 6);
  assert.equal((await promises.lstat(".next"))?.isDirectory(), true);
  assert.equal(await promises.realpath("data.txt"), "/data.txt");
  assert.deepEqual(await promises.readdir(".next/server"), ["app"]);
  await promises.access("data.txt");
  await assert.rejects(promises.readFile("missing"), isENOENT);
  await assert.rejects(promises.access("missing"), isENOENT);
});

void test("fs/promises entry re-exports the same promise functions", () => {
  assert.equal(fsPromisesEntry.default, promises);
  assert.equal(fsPromisesEntry.readFile, promises.readFile);
  assert.equal(fsPromisesEntry.rm, promises.rm);
  assert.equal(fsPromisesEntry.constants.R_OK, 4);
});

void test("createReadStream streams bytes, honours start/end and encoding", async () => {
  const whole = createReadStream("data.txt");
  assert.equal(whole.readableObjectMode, false);
  assert.equal(await collect(whole), "héllo");
  assert.equal(await collect(createReadStream("/.next/BUILD_ID", { start: 6, end: 6 })), "1");
  assert.equal(await collect(createReadStream("/.next/BUILD_ID", "utf8")), "build-1");
});

void test("createReadStream reports a missing file as an error event (bug: threw synchronously)", async () => {
  const stream = createReadStream("missing.txt");
  /** @type {unknown} */
  const err = await new Promise((resolve) => {
    stream.on("error", resolve);
  });
  assert.ok(isENOENT(err));
});

void test("an empty VFS global falls back to an empty filesystem", () => {
  g.__nextdeployVFS = undefined;
  assert.equal(existsSync("package.json"), false);
  assert.equal(existsSync("/"), true);
});

// --- remote files (public/ bytes on R2) --------------------------------------

/**
 * A RemoteFileSource over fixed objects, recording every open.
 *
 * @param {Record<string, { body: import("./vfs_fs_shim.mjs").RemoteBody | null, size: number }>} objects
 */
function remoteSource(objects) {
  /** @type {string[]} */
  const opens = [];
  /** @type {import("./vfs_fs_shim.mjs").RemoteFileSource} */
  const source = {
    stat: (key) => {
      const obj = Object.hasOwn(objects, key) ? objects[key] : undefined;
      return Promise.resolve(obj ? { size: obj.size, mtime: new Date(5000) } : null);
    },
    open: (key, range) => {
      opens.push(range ? `${key}@${String(range.start)}-${String(range.end)}` : key);
      const obj = Object.hasOwn(objects, key) ? objects[key] : undefined;
      return Promise.resolve(obj ? obj.body : null);
    },
  };
  return { opens, source };
}

/** @param {unknown} err */
function asError(err) {
  return err instanceof Error ? err : new Error("non-Error rejection");
}

void test("mountRemoteFiles lists remote files in a fresh VFS and leaves real files and the old VFS alone", () => {
  const before = g.__nextdeployVFS;
  assert.ok(before);
  const { source } = remoteSource({});
  const vfs = fsShim.mountRemoteFiles("public", ["robots.txt", "img/a.png", "img/b.png", "data.txt"], source);
  assert.equal(g.__nextdeployVFS, vfs);
  assert.notEqual(vfs, before);
  assert.equal(before.dirs["public"], undefined);
  assert.deepEqual(readdirSync("/public"), ["robots.txt", "img", "data.txt"]);
  assert.deepEqual(readdirSync("public/img"), ["a.png", "b.png"]);
  assert.ok(/** @type {string[]} */ (readdirSync("")).includes("public"));
  // Reviewer repro (round 8, D): the sync API cannot reach R2, and a remote
  // file read as "" with size 0. It throws instead, naming the way to read
  // it; it still exists.
  const onR2 = { code: "EIO", message: /public\/robots\.txt is stored on R2; read it with fs\.promises\.readFile \/ fetch/ };
  assert.throws(() => readFileSync("/public/robots.txt", "utf8"), onR2);
  assert.throws(() => statSync("/public/robots.txt"), onR2);
  assert.throws(() => statSync("/public/robots.txt", { throwIfNoEntry: false }), onR2);
  assert.throws(() => fsShim.lstatSync("/public/robots.txt"), onR2);
  assert.equal(fsShim.existsSync("/public/robots.txt"), true);

  // A real VFS file of the same key wins; mounting again keeps the remote set.
  const real = { files: { "public/x.txt": "real" }, dirs: { "": ["public"], public: ["x.txt"] } };
  g.__nextdeployVFS = real;
  fsShim.mountRemoteFiles("public", ["x.txt", "y.txt"], source);
  fsShim.mountRemoteFiles("public", ["y.txt"], source);
  assert.equal(readFileSync("public/x.txt", "utf8"), "real");
  assert.deepEqual(readdirSync("public"), ["x.txt", "y.txt"]);
});

void test("the async fs API reads remote files through their source", async () => {
  const { source, opens } = remoteSource({
    "public/a.txt": { body: "hello", size: 5 },
    "public/b.bin": { body: new Uint8Array([104, 105]), size: 2 },
    "public/c.bin": { body: new Uint8Array([111, 107]).buffer, size: 2 },
    "public/gone.txt": { body: null, size: 3 },
  });
  fsShim.mountRemoteFiles("public", ["a.txt", "b.bin", "c.bin", "gone.txt", "missing.txt"], source);

  const st = await promises.stat("/public/a.txt");
  assert.ok(st);
  assert.equal(st.size, 5);
  assert.equal(st.mtime.getTime(), 5000);
  assert.equal((await promises.lstat("/public/a.txt"))?.mtimeMs, 5000);
  await assert.rejects(promises.stat("/public/missing.txt"), { code: "ENOENT" });

  /** @type {import("./vfs_fs_shim.mjs").VFSStats | undefined} */
  const cbStat = await new Promise((resolve, reject) => {
    stat("/public/a.txt", (err, out) => {
      if (err) reject(asError(err));
      else resolve(out);
    });
  });
  assert.equal(cbStat?.size, 5);

  assert.equal(await promises.readFile("/public/a.txt", "utf8"), "hello");
  assert.equal(new TextDecoder().decode(/** @type {Uint8Array} */ (await promises.readFile("/public/b.bin"))), "hi");
  assert.equal(new TextDecoder().decode(/** @type {Uint8Array} */ (await promises.readFile("/public/c.bin"))), "ok");
  await assert.rejects(promises.readFile("/public/gone.txt"), { code: "ENOENT" });
  /** @type {unknown} */
  const cbRead = await new Promise((resolve, reject) => {
    readFile("/public/a.txt", "base64", (err, out) => {
      if (err) reject(asError(err));
      else resolve(out);
    });
  });
  assert.equal(cbRead, btoa("hello"));
  /** @type {unknown} */
  const cbErr = await new Promise((resolve) => {
    readFile("/public/missing.txt", (err) => {
      resolve(err);
    });
  });
  assert.equal(/** @type {NodeJS.ErrnoException} */ (cbErr).code, "ENOENT");
  assert.deepEqual(opens, ["public/a.txt", "public/b.bin", "public/c.bin", "public/gone.txt", "public/a.txt", "public/missing.txt"]);
});

void test("a remote read stream opens lazily, honours ranges and never asks past the end", async () => {
  const text = "0123456789";
  const bytes = new TextEncoder().encode(text);
  const { source, opens } = remoteSource({
    "public/n.txt": {
      size: 10,
      body: new ReadableStream({
        start(controller) {
          controller.enqueue(bytes.slice(0, 4));
          controller.enqueue(bytes.slice(4));
          controller.close();
        },
      }),
    },
    "public/e.txt": { body: "", size: 0 },
    "public/s.txt": { body: "abc", size: 3 },
  });
  fsShim.mountRemoteFiles("public", ["n.txt", "e.txt", "s.txt", "missing.txt"], source);

  // Whole file: one open, no range, streamed chunk by chunk.
  assert.equal(await collect(createReadStream("/public/n.txt")), text);
  // A range with no stat yet: the size is fetched, the end clamped.
  assert.equal(await collect(createReadStream("/public/s.txt", { start: 1, end: 99, encoding: "utf8" })), "abc");
  // An empty file never reaches the source.
  assert.equal(await collect(createReadStream("/public/e.txt", { start: 0, end: 0 })), "");
  assert.deepEqual(opens, ["public/n.txt", "public/s.txt@1-2"]);

  await assert.rejects(collect(createReadStream("/public/missing.txt", { start: 0 })), { code: "ENOENT" });
  await assert.rejects(collect(createReadStream("/public/missing.txt")), { code: "ENOENT" });

  // Destroying a stream mid-read cancels the source's reader.
  let cancelled = false;
  const { source: slow } = remoteSource({
    "public/slow.txt": {
      size: 4,
      body: new ReadableStream({
        pull(controller) {
          controller.enqueue(new Uint8Array([97]));
        },
        cancel() {
          cancelled = true;
        },
      }),
    },
  });
  fsShim.mountRemoteFiles("public", ["slow.txt"], slow);
  const stream = createReadStream("/public/slow.txt");
  await new Promise((resolve) => {
    stream.once("data", resolve);
  });
  stream.destroy();
  await new Promise((resolve) => setImmediate(resolve));
  assert.equal(cancelled, true);
});

// Reviewer repro (round 8, E): a stream destroyed before the source's open()
// resolved left the opened body unread and uncancelled.
void test("a remote read stream destroyed while opening cancels the body it then gets (bug: leaked)", async () => {
  let cancelled = 0;
  let pulled = 0;
  /** @type {(v?: unknown) => void} */
  let release = () => undefined;
  const gate = new Promise((resolve) => {
    release = resolve;
  });
  /** @type {import("./vfs_fs_shim.mjs").RemoteFileSource} */
  const source = {
    stat: () => Promise.resolve({ size: 1000 }),
    open: async () => {
      await gate;
      return new ReadableStream(
        {
          pull(controller) {
            pulled++;
            controller.enqueue(new Uint8Array(100));
          },
          cancel() {
            cancelled++;
          },
        },
        { highWaterMark: 0 },
      );
    },
  };
  fsShim.mountRemoteFiles("public", ["big.bin"], source);
  const stream = createReadStream("/public/big.bin", { start: 0, end: 999 });
  stream.resume();
  await new Promise((resolve) => setImmediate(resolve));
  stream.destroy();
  release();
  await new Promise((resolve) => setTimeout(resolve, 10));
  assert.equal(cancelled, 1);
  assert.equal(pulled, 0);
});

// Next's serveStatic runs `send`, whose `etag` module takes an object as
// fs.Stats only with a numeric ino, and whose `destroy` module evaluates
// `stream instanceof fs.ReadStream` (bug: both threw on the first public
// file served through the VFS).
void test("stats and read streams satisfy send's etag and destroy modules", () => {
  const st = statSync("data.txt");
  assert.ok(st);
  assert.equal(st.ino, 0);
  assert.equal(st.nlink, 1);
  assert.equal(st.blocks, 1);
  assert.equal(typeof fsShim.ReadStream, "function");
  assert.ok(createReadStream("data.txt") instanceof fsShim.ReadStream);
});

void test("readFile collects a streamed remote body", async () => {
  const bytes = new TextEncoder().encode("streamed");
  const { source } = remoteSource({
    "public/s.txt": {
      size: 8,
      body: new ReadableStream({
        start(controller) {
          controller.enqueue(bytes.slice(0, 3));
          controller.enqueue(bytes.slice(3));
          controller.close();
        },
      }),
    },
  });
  fsShim.mountRemoteFiles("public", ["s.txt"], source);
  assert.equal(await promises.readFile("/public/s.txt", "utf8"), "streamed");
});
