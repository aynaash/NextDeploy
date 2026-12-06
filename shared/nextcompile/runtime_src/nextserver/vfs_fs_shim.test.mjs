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
