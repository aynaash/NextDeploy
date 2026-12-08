// @ts-check
// raw_body.mjs reads a pages/api request body the way Next's compiled
// raw-body does, without the new Function call (depd) workerd refuses.
//
// Smoke repro (Next 16.5.1 Turbopack on Cloudflare): the compiled raw-body
// threw "Code generation from strings disallowed" when it loaded, Next turned
// that into a body error, and every pages/api route answered 400
// "Invalid body", GET included.
// Run with: node --test shared/nextcompile/runtime_src/nextserver/raw_body.test.mjs

import { test } from "node:test";
import assert from "node:assert/strict";
import { Readable } from "node:stream";

import { Buffer, requestToIncomingMessage } from "./http_bridge.mjs";
import { installNextServerGlobals } from "./nextserver_driver.mjs";
import { getRawBody, parseLimit } from "./raw_body.mjs";

/** @typedef {Error & { status?: number, statusCode?: number, expose?: boolean, type?: string, limit?: number, received?: number, expected?: number, encoding?: string }} HttpErr */

/** @param {...(string | Uint8Array)} chunks */
const stream = (...chunks) => Readable.from(chunks);

/** @param {string | null} body @param {string} [method] */
const incoming = (body, method = "POST") => requestToIncomingMessage(new Request("https://app.test/api/echo", { method, body }));

/**
 * @param {Promise<unknown> | undefined} p
 * @returns {Promise<HttpErr>}
 */
async function rejection(p) {
  try {
    await p;
  } catch (err) {
    assert.ok(err instanceof Error);
    return err;
  }
  assert.fail("expected a rejection");
}

void test("parseLimit reads limits the way the bytes package does", () => {
  assert.equal(parseLimit("1mb"), 1024 * 1024);
  assert.equal(parseLimit(" 512KB "), 512 * 1024);
  assert.equal(parseLimit("1.5kb"), 1536);
  assert.equal(parseLimit("100"), 100);
  assert.equal(parseLimit("2gb"), 2 * 1024 ** 3);
  assert.equal(parseLimit(4096), 4096);
  assert.equal(parseLimit(Infinity), null);
  assert.equal(parseLimit("lots"), null);
  assert.equal(parseLimit(null), null);
  assert.equal(parseLimit(undefined), null);
});

void test("a pages/api request body reads as Next asks for it: a decoded string under the limit", async () => {
  assert.equal(await getRawBody(incoming('{"a":1}'), { encoding: "utf-8", limit: "1mb" }), '{"a":1}');
  // A GET has no body: the empty string, not an error (the 400 regression).
  assert.equal(await getRawBody(incoming(null, "GET"), { encoding: "utf-8", limit: "1mb" }), "");
});

void test("without an encoding the body is a Buffer; true and a bare string pick the encoding", async () => {
  const buf = await getRawBody(stream("hé", new Uint8Array([33])));
  assert.ok(Buffer.isBuffer(buf));
  assert.equal(buf.toString("utf8"), "hé!");
  assert.equal(await getRawBody(stream("ok"), true), "ok");
  assert.equal(await getRawBody(stream("ok"), "latin1"), "ok");
  assert.equal(await getRawBody(stream(new Uint8Array([0xe9])), { encoding: "windows-1252" }), "é");
});

void test("a body over the limit is raw-body's 413 entity.too.large, which Next maps to its 413", async () => {
  const err = await rejection(getRawBody(stream("12345", "67890"), { limit: 8, encoding: "utf-8" }));
  assert.equal(err.message, "request entity too large");
  assert.equal(err.type, "entity.too.large");
  assert.equal(err.status, 413);
  assert.equal(err.statusCode, 413);
  assert.equal(err.expose, true);
  assert.equal(err.limit, 8);
  assert.equal(err.received, 10);

  const declared = await rejection(getRawBody(stream("x"), { limit: "1kb", length: 4096 }));
  assert.equal(declared.type, "entity.too.large");
  assert.equal(declared.expected, 4096);
});

void test("a body shorter than its declared length is 400 request.size.invalid", async () => {
  const err = await rejection(getRawBody(stream("abc"), { length: "5" }));
  assert.equal(err.type, "request.size.invalid");
  assert.equal(err.status, 400);
  assert.equal(err.expected, 5);
  assert.equal(err.received, 3);
  assert.equal(await getRawBody(stream("abc"), { length: "nope", encoding: "utf8" }), "abc");
});

void test("an unknown encoding is 415 encoding.unsupported", async () => {
  const err = await rejection(getRawBody(stream("x"), { encoding: "x-no-such-charset" }));
  assert.equal(err.type, "encoding.unsupported");
  assert.equal(err.status, 415);
  assert.equal(err.encoding, "x-no-such-charset");
});

void test("a chunk that is neither a string nor bytes rejects", async () => {
  const err = await rejection(getRawBody(Readable.from([{ not: "bytes" }])));
  assert.ok(err instanceof TypeError);
});

void test("the callback form gets the body, or the error, and returns undefined", async () => {
  /**
   * @param {(cb: (err: Error | null, body?: Buffer | string) => void) => unknown} start
   * @returns {Promise<string>}
   */
  const viaCallback = (start) =>
    new Promise((resolve) => {
      assert.equal(
        start((err, body) => {
          if (err) resolve(`err:${String(/** @type {HttpErr} */ (err).type)}`);
          else resolve(typeof body === "string" ? `str:${body}` : `buf:${String(body?.toString("utf8"))}`);
        }),
        undefined,
      );
    });
  assert.equal(await viaCallback((cb) => getRawBody(stream("cb"), { encoding: "utf-8" }, cb)), "str:cb");
  assert.equal(await viaCallback((cb) => getRawBody(stream("fn"), cb)), "buf:fn");
  assert.equal(await viaCallback((cb) => getRawBody(stream("12"), { limit: 1 }, cb)), "err:entity.too.large");
});

void test("installNextServerGlobals publishes getRawBody for the bundle's raw-body shim", () => {
  installNextServerGlobals({});
  assert.equal(Reflect.get(globalThis, "__nextdeployRawBody"), getRawBody);
});
