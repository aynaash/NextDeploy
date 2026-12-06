// @ts-check
// Proves: http_bridge.mjs turns a Fetch Request into a Node IncomingMessage and
// a Node ServerResponse into a streaming Web Response inside workerd, using the
// runtime's node:stream, node:events and node:buffer.
import assert from "node:assert/strict";
import { Buffer } from "node:buffer";
import { invokeNodeHandler, requestToIncomingMessage } from "../../runtime_src/nextserver/http_bridge.mjs";
import { test } from "../t.mjs";

/** @typedef {import("../../runtime_src/nextserver/http_bridge.mjs").IncomingMessageLike} Req */
/** @typedef {import("../../runtime_src/nextserver/http_bridge.mjs").StreamingServerResponse} Res */

test("node bridge: a POST body reaches the handler as Buffers and echoes back", async () => {
  const body = "x".repeat(70000) + "✓";
  const request = new Request("https://app.test/api/echo?q=1", {
    method: "POST",
    body,
    headers: { "content-type": "text/plain", "x-a": "1" },
  });
  /** @type {Promise<unknown>[]} */
  const waited = [];
  const res = await invokeNodeHandler(
    async (/** @type {Req} */ req, /** @type {Res} */ out) => {
      /** @type {Buffer[]} */
      const chunks = [];
      for await (const c of req) {
        assert.ok(Buffer.isBuffer(c), "body chunks must be Buffers");
        chunks.push(c);
      }
      out.statusCode = 201;
      out.setHeader("x-method", String(req.method));
      out.setHeader("x-url", String(req.url));
      out.setHeader("x-header", String(req.headers["x-a"]));
      out.end(Buffer.concat(chunks));
    },
    request,
    { waitUntil: (/** @type {Promise<unknown>} */ p) => { waited.push(p); } },
  );
  assert.equal(res.status, 201);
  assert.equal(res.headers.get("x-method"), "POST");
  assert.equal(res.headers.get("x-url"), "/api/echo?q=1");
  assert.equal(res.headers.get("x-header"), "1");
  assert.equal(await res.text(), body);
  assert.equal(waited.length, 1);
  await Promise.all(waited);
});

test("node bridge: the Response resolves at the first write and streams the rest", async () => {
  /** @type {() => void} */
  let release = () => {};
  const gate = new Promise((r) => { release = () => { r(undefined); }; });
  const res = await invokeNodeHandler(
    async (/** @type {Req} */ _req, /** @type {Res} */ out) => {
      out.setHeader("content-type", "text/plain");
      out.write("first;");
      await gate;
      out.write(Buffer.from("second;"));
      out.end("end");
    },
    new Request("https://app.test/stream"),
    { waitUntil: () => {} },
  );
  // Headers are here before the handler finished.
  assert.equal(res.status, 200);
  const reader = /** @type {ReadableStream<Uint8Array>} */ (res.body).getReader();
  const first = await reader.read();
  assert.equal(new TextDecoder().decode(first.value), "first;");
  release();
  let rest = "";
  for (;;) {
    const { value, done } = await reader.read();
    if (done) break;
    rest += new TextDecoder().decode(value);
  }
  assert.equal(rest, "second;end");
});

test("node bridge: a throwing handler becomes a 500, never an unhandled rejection", async () => {
  const res = await invokeNodeHandler(
    () => { throw new RangeError("boom"); },
    new Request("https://app.test/err"),
    { waitUntil: () => {} },
  );
  assert.equal(res.status, 500);
});

test("node bridge: HEAD and 204 responses have a null body", async () => {
  const head = await invokeNodeHandler(
    (/** @type {Req} */ _req, /** @type {Res} */ out) => { out.end("ignored"); },
    new Request("https://app.test/h", { method: "HEAD" }),
    { waitUntil: () => {} },
  );
  assert.equal(head.body, null);
  const empty = await invokeNodeHandler(
    (/** @type {Req} */ _req, /** @type {Res} */ out) => { out.statusCode = 204; out.end(); },
    new Request("https://app.test/n"),
    { waitUntil: () => {} },
  );
  assert.equal(empty.status, 204);
  assert.equal(empty.body, null);
});

test("node bridge: requestToIncomingMessage keeps host, method and repeated headers", async () => {
  const h = new Headers();
  h.append("x-multi", "a");
  h.append("x-multi", "b");
  const req = /** @type {Req} */ (requestToIncomingMessage(new Request("https://app.test:8443/p?x=1", { headers: h })));
  assert.equal(req.method, "GET");
  assert.equal(req.url, "/p?x=1");
  assert.equal(req.headers["host"], "app.test:8443");
  assert.equal(req.headers["x-multi"], "a, b");
  /** @type {unknown[]} */
  const chunks = [];
  for await (const c of req) chunks.push(c);
  assert.equal(chunks.length, 0);
});
