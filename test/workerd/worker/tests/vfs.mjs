// @ts-check
// Proves: the VFS fs shims serve build-time files from globalThis.__nextdeployVFS
// inside workerd, with Node's ENOENT contract, Buffer vs string by encoding,
// a node:stream Readable for createReadStream, callback and promise forms, and
// that loadBuiltinModule("fs"/"node:fs"/"fs/promises") resolves to the shims.
import assert from "node:assert/strict";
import { Buffer } from "node:buffer";
import fsShim, * as fs from "../../runtime_src/nextserver/vfs_fs_shim.mjs";
import fsPromises from "../../runtime_src/nextserver/vfs_fs_promises_shim.mjs";
import { loadBuiltinModule } from "../../runtime_src/nextserver/builtin_registry.mjs";
import { test } from "../t.mjs";

const VFS = {
  files: {
    "package.json": '{"name":"app"}',
    ".next/BUILD_ID": "build-123",
    ".next/server/pages-manifest.json": '{"/":"pages/index.js"}',
    ".next/unicode.txt": "héllo ✓",
  },
  dirs: {
    ".next": ["BUILD_ID", "server", "unicode.txt"],
    ".next/server": ["pages-manifest.json"],
  },
};

/**
 * Run fn with the VFS installed, restoring the previous global afterwards.
 * @template T
 * @param {() => T | Promise<T>} fn
 * @returns {Promise<T>}
 */
async function withVFS(fn) {
  const g = /** @type {Record<string, unknown>} */ (/** @type {unknown} */ (globalThis));
  const prev = g["__nextdeployVFS"];
  g["__nextdeployVFS"] = VFS;
  try {
    return await fn();
  } finally {
    g["__nextdeployVFS"] = prev;
  }
}

test("vfs: readFileSync returns a string with an encoding and a Buffer without", () =>
  withVFS(() => {
    assert.equal(fs.readFileSync(".next/BUILD_ID", "utf8"), "build-123");
    assert.equal(fs.readFileSync("/var/task/.next/BUILD_ID", { encoding: "utf8" }), "build-123");
    const raw = fs.readFileSync(".next/unicode.txt");
    assert.ok(Buffer.isBuffer(raw), "expected a Buffer without an encoding");
    assert.equal(raw.toString("utf8"), "héllo ✓");
    assert.equal(fs.readFileSync(new URL("file:///srv/app/package.json"), "utf8"), '{"name":"app"}');
  }));

test("vfs: missing files throw an Error with code ENOENT", () =>
  withVFS(() => {
    /** @param {unknown} e */
    const isENOENT = (e) => e instanceof Error && /** @type {{ code?: string }} */ (e).code === "ENOENT";
    assert.throws(() => fs.readFileSync(".next/missing.json"), isENOENT);
    assert.throws(() => fs.statSync(".next/missing.json"), isENOENT);
    assert.throws(() => fs.readdirSync("nope"), isENOENT);
    assert.equal(fs.statSync("nope", { throwIfNoEntry: false }), undefined);
    assert.equal(fs.existsSync(".next/missing.json"), false);
  }));

test("vfs: stat, readdir and realpath describe the tree", () =>
  withVFS(() => {
    assert.equal(fs.statSync(".next")?.isDirectory(), true);
    const st = fs.statSync(".next/unicode.txt");
    assert.ok(st);
    assert.equal(st.isFile(), true);
    assert.equal(st.size, Buffer.byteLength("héllo ✓", "utf8"));
    assert.deepEqual(fs.readdirSync(".next"), ["BUILD_ID", "server", "unicode.txt"]);
    const typed = /** @type {{ name: string, isDirectory: () => boolean }[]} */ (fs.readdirSync(".next", { withFileTypes: true }));
    assert.deepEqual(typed.map((d) => [d.name, d.isDirectory()]), [["BUILD_ID", false], ["server", true], ["unicode.txt", false]]);
    assert.equal(fs.realpathSync("./.next/../.next/BUILD_ID"), "/.next/BUILD_ID");
  }));

test("vfs: createReadStream is a node:stream Readable that yields the file", () =>
  withVFS(async () => {
    /** @type {Buffer[]} */
    const chunks = [];
    for await (const c of fs.createReadStream(".next/unicode.txt")) chunks.push(Buffer.from(c));
    assert.equal(Buffer.concat(chunks).toString("utf8"), "héllo ✓");
  }));

test("vfs: callback and promise forms match the sync results", () =>
  withVFS(async () => {
    const viaCb = await new Promise((resolve, reject) => {
      fs.readFile(".next/BUILD_ID", "utf8", (/** @type {unknown} */ err, /** @type {unknown} */ data) => { if (err) reject(err); else resolve(data); });
    });
    assert.equal(viaCb, "build-123");
    const cbErr = await new Promise((resolve) => { fs.readFile("missing", (/** @type {unknown} */ err) => { resolve(err); }); });
    assert.equal(/** @type {{ code?: string }} */ (cbErr).code, "ENOENT");
    assert.equal(await fsPromises.readFile(".next/BUILD_ID", "utf8"), "build-123");
    await assert.rejects(fsPromises.readFile("missing"), (/** @type {unknown} */ e) => /** @type {{ code?: string }} */ (e).code === "ENOENT");
  }));

test("vfs: loadBuiltinModule maps fs, node:fs and fs/promises to the shims", () => {
  assert.equal(loadBuiltinModule("fs"), fsShim);
  assert.equal(loadBuiltinModule("node:fs"), fsShim);
  assert.equal(loadBuiltinModule("fs/promises"), fsShim.promises);
});

test("vfs: loadBuiltinModule returns working node:* modules in workerd", () => {
  const path = /** @type {typeof import("node:path")} */ (loadBuiltinModule("node:path"));
  assert.equal(path.join("/a", "b", "../c"), "/a/c");
  const buffer = /** @type {typeof import("node:buffer")} */ (loadBuiltinModule("buffer"));
  assert.equal(buffer.Buffer.from("aGk=", "base64").toString(), "hi");
  const util = /** @type {typeof import("node:util")} */ (loadBuiltinModule("util"));
  assert.equal(util.format("%s=%d", "n", 3), "n=3");
  const zlib = /** @type {typeof import("node:zlib")} */ (loadBuiltinModule("zlib"));
  assert.equal(zlib.gunzipSync(zlib.gzipSync("zz")).toString(), "zz");
  assert.equal(loadBuiltinModule("not-a-builtin"), undefined);
});
