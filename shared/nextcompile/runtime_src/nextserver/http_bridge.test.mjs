// @ts-check
// Behaviour tests for the Fetch <-> Node HTTP bridge.
// Run with: node --test shared/nextcompile/runtime_src/nextserver/http_bridge.test.mjs

import { test } from "node:test";
import assert from "node:assert/strict";
import { Readable } from "node:stream";

import {
  bindPublicInitURL,
  createStreamingServerResponse,
  installNodeStreamRequestBodies,
  invokeNodeHandler,
  nodeReadableToWeb,
  requestToIncomingMessage,
} from "./http_bridge.mjs";

/** @typedef {import("./http_bridge.mjs").NodeRequestHandler} NodeRequestHandler */

/**
 * @param {import("./http_bridge.mjs").IncomingMessageLike} req
 * @returns {Promise<string>}
 */
async function readBody(req) {
  const decoder = new TextDecoder();
  let out = "";
  for await (const chunk of req) {
    assert.ok(chunk instanceof Uint8Array);
    out += decoder.decode(chunk, { stream: true });
  }
  return out + decoder.decode();
}

/**
 * @param {Response} response
 * @returns {ReadableStreamDefaultReader<Uint8Array>}
 */
function readerOf(response) {
  const body = response.body;
  assert.ok(body);
  return /** @type {ReadableStream<Uint8Array>} */ (body).getReader();
}

/** Silence the bridge's console.error for tests that trigger it on purpose. */
function quietConsoleError() {
  const original = console.error;
  console.error = () => undefined;
  return () => {
    console.error = original;
  };
}

void test("requestToIncomingMessage exposes the request line, headers, socket and body", async () => {
  const request = new Request("https://app.example.com/api/x?y=1", {
    method: "POST",
    headers: { "x-a": "1", "cf-connecting-ip": "203.0.113.7" },
    body: "payload",
  });
  const req = requestToIncomingMessage(request);
  assert.equal(req.method, "POST");
  assert.equal(req.url, "/api/x?y=1");
  assert.equal(req.headers["x-a"], "1");
  assert.equal(req.headers["host"], "app.example.com");
  assert.ok(req.rawHeaders.includes("host"));
  assert.equal(req.socket.encrypted, true);
  assert.equal(req.socket.remoteAddress, "203.0.113.7");
  assert.equal(req.connection, req.socket);
  assert.equal(req.complete, false);
  assert.equal(await readBody(req), "payload");
  assert.equal(req.complete, true);
});

void test("requestToIncomingMessage ignores a GET body and defaults the remote address", async () => {
  const req = requestToIncomingMessage(new Request("http://localhost/"));
  assert.equal(req.complete, true);
  assert.equal(req.socket.encrypted, false);
  assert.equal(req.socket.remoteAddress, "127.0.0.1");
  assert.equal(await readBody(req), "");
});

void test("requestToIncomingMessage turns a failing body into a stream error", async () => {
  const body = new ReadableStream({
    pull(controller) {
      controller.error(new TypeError("upstream reset"));
    },
  });
  // Node needs duplex: "half" for a stream body; workers-types does not know the field.
  /** @type {RequestInit & { duplex: "half" }} */
  const init = { method: "PUT", body, duplex: "half" };
  const request = new Request("https://app.example.com/upload", init);
  const req = requestToIncomingMessage(request);
  await assert.rejects(readBody(req), TypeError);
});

void test("http_bridge streams progressive chunks before the handler finishes", async () => {
  /** @type {() => void} */
  let releaseSecondChunk = () => undefined;
  /** @type {Promise<void>} */
  const secondChunkGate = new Promise((resolve) => {
    releaseSecondChunk = resolve;
  });

  const handler = /** @satisfies {NodeRequestHandler} */ (
    async (req, res) => {
      const reqBody = await readBody(req);
      res.statusCode = 200;
      res.setHeader("content-type", "text/html; charset=utf-8");
      res.appendHeader("set-cookie", "a=1; Path=/");
      res.appendHeader("set-cookie", "b=2; Path=/");
      res.write(`<shell>${reqBody}</shell>`);
      await secondChunkGate;
      res.end("<resolved>done</resolved>");
    }
  );

  /** @type {Promise<unknown>[]} */
  const waitUntilPromises = [];
  const req = new Request("https://app.example.com/api/echo?x=1", { method: "POST", body: "hello" });
  const response = await invokeNodeHandler(handler, req, {
    waitUntil: (p) => {
      waitUntilPromises.push(p);
    },
  });

  assert.equal(response.status, 200);
  assert.deepEqual(response.headers.getSetCookie(), ["a=1; Path=/", "b=2; Path=/"]);
  const reader = readerOf(response);
  const decoder = new TextDecoder();
  const first = await reader.read();
  assert.equal(first.done, false);
  assert.equal(decoder.decode(first.value), "<shell>hello</shell>");

  releaseSecondChunk();
  const second = await reader.read();
  assert.equal(decoder.decode(second.value), "<resolved>done</resolved>");
  assert.equal((await reader.read()).done, true);
  await Promise.all(waitUntilPromises);
});

void test("write() returning false is followed by 'drain' once the consumer reads (bug: no drain, Next stalled)", async () => {
  const { res, responsePromise } = createStreamingServerResponse("GET");
  let drains = 0;
  res.on("drain", () => {
    drains++;
  });
  const big = "x".repeat(20 * 1024);
  // Nobody is reading yet: past the high-water mark write() reports
  // backpressure, as Node's ServerResponse does.
  assert.equal(res.write("small"), true);
  assert.equal(res.write(big), false);
  assert.equal(drains, 0);

  // A pipeToNodeResponse-style writer waits for drain; it comes once the
  // consumer has taken what was waiting.
  const drained = new Promise((resolve) => {
    res.once("drain", resolve);
  });
  const reader = readerOf(await responsePromise);
  const decoder = new TextDecoder();
  let received = "";
  while (received.length < big.length + 5) {
    const { done, value } = await reader.read();
    assert.equal(done, false);
    received += decoder.decode(value);
  }
  await drained;
  assert.equal(drains, 1);
  assert.equal(received, "small" + big);

  // Chunks still waiting when end() is called are delivered before close.
  res.write(big);
  res.end("tail");
  let rest = "";
  for (;;) {
    const { done, value } = await reader.read();
    if (done) break;
    rest += decoder.decode(value);
  }
  assert.equal(rest, big + "tail");
});

void test("an invalid header value resolves a 500 instead of hanging (bug: response promise never settled)", async () => {
  const restore = quietConsoleError();
  try {
    /** @type {NodeRequestHandler} */
    const handler = (_req, res) => {
      res.setHeader("x-bad", "a\nb");
      res.end("body");
    };
    const response = await invokeNodeHandler(handler, new Request("https://app.example.com/"), null);
    assert.equal(response.status, 500);
    assert.equal(await response.text(), "Internal Server Error");
  } finally {
    restore();
  }
});

void test("an out-of-range status resolves a 500 instead of hanging", async () => {
  const restore = quietConsoleError();
  try {
    const { res, responsePromise } = createStreamingServerResponse("GET");
    res.writeHead(99);
    res.end("x");
    const response = await responsePromise;
    assert.equal(response.status, 500);
  } finally {
    restore();
  }
});

void test("HEAD and 204 responses have a null body and drop writes", async () => {
  const head = createStreamingServerResponse("HEAD");
  head.res.end("ignored");
  const headRes = await head.responsePromise;
  assert.equal(headRes.body, null);

  const empty = createStreamingServerResponse("GET");
  empty.res.writeHead(204, "No Content");
  empty.res.end("ignored");
  const emptyRes = await empty.responsePromise;
  assert.equal(emptyRes.status, 204);
  assert.equal(emptyRes.statusText, "No Content");
  assert.equal(emptyRes.body, null);
});

void test("writeHead accepts headers as an object and as a flat name/value list", async () => {
  const objectForm = createStreamingServerResponse("GET");
  objectForm.res.writeHead(201, { "x-one": "1", "x-skip": undefined, "x-num": 5 });
  objectForm.res.end();
  const a = await objectForm.responsePromise;
  assert.equal(a.status, 201);
  assert.equal(a.headers.get("x-one"), "1");
  assert.equal(a.headers.get("x-num"), "5");
  assert.equal(a.headers.has("x-skip"), false);

  const listForm = createStreamingServerResponse("GET");
  listForm.res.writeHead(200, ["x-list", "a", "x-list", "b"]);
  listForm.res.end();
  const b = await listForm.responsePromise;
  assert.equal(b.headers.get("x-list"), "a, b");
});

void test("header accessors behave like Node's ServerResponse", () => {
  const { res } = createStreamingServerResponse("GET");
  res.setHeader("Content-Type", "text/plain");
  res.setHeader("set-cookie", ["a=1", "b=2"]);
  assert.equal(res.getHeader("content-type"), "text/plain");
  assert.equal(res.hasHeader("CONTENT-TYPE"), true);
  assert.deepEqual(res.getHeaderNames(), ["content-type", "set-cookie"]);
  const headers = res.getHeaders();
  assert.equal(Object.getPrototypeOf(headers), null);
  assert.deepEqual({ ...headers }, { "content-type": "text/plain", "set-cookie": ["a=1", "b=2"] });
  res.removeHeader("content-type");
  assert.equal(res.hasHeader("content-type"), false);
  res.statusCode = 404;
  res.statusMessage = "Gone Fishing";
  assert.equal(res.statusCode, 404);
  assert.equal(res.statusMessage, "Gone Fishing");
});

void test("end() finishes once, runs its callback and emits finish then close", async () => {
  const { res, responsePromise } = createStreamingServerResponse("GET");
  /** @type {string[]} */
  const events = [];
  res.on("finish", () => events.push("finish"));
  res.on("close", () => events.push("close"));
  const done = new Promise((resolve) => {
    res.end("x", "utf8", () => {
      resolve(undefined);
    });
  });
  res.end("y");
  await done;
  assert.deepEqual(events, ["finish", "close"]);
  assert.equal(res.writableEnded, true);
  assert.equal(res.finished, true);
  assert.equal(await (await responsePromise).text(), "x");
});

void test("write() honours a non-UTF-8 string encoding", async () => {
  const { res, responsePromise } = createStreamingServerResponse("GET");
  res.write("aGk=", "base64");
  res.end();
  assert.equal(await (await responsePromise).text(), "hi");
});

void test("destroy before headers resolves a generic 500 without leaking the error", async () => {
  const restore = quietConsoleError();
  try {
    const { res, responsePromise } = createStreamingServerResponse("GET");
    res.destroy(new Error("SECRET_DB_PASSWORD_LEAK"));
    assert.equal(res.destroyed, true);
    const response = await responsePromise;
    assert.equal(response.status, 500);
    const body = await response.text();
    assert.equal(body, "Internal Server Error");
    assert.ok(!body.includes("SECRET_DB_PASSWORD_LEAK"));
  } finally {
    restore();
  }
});

void test("destroy after headers errors the body stream", async () => {
  const { res, responsePromise } = createStreamingServerResponse("GET");
  res.write("partial");
  const reader = readerOf(await responsePromise);
  await reader.read();
  res.destroy(new RangeError("render failed"));
  await assert.rejects(reader.read(), RangeError);
});

void test("a client cancel marks the response destroyed and emits close", async () => {
  const { res, responsePromise } = createStreamingServerResponse("GET");
  let closed = false;
  res.on("close", () => {
    closed = true;
  });
  res.write("x");
  await readerOf(await responsePromise).cancel();
  assert.equal(closed, true);
  assert.equal(res.destroyed, true);
});

void test("a handler that throws before headers yields a plain 500", async () => {
  const restore = quietConsoleError();
  try {
    const response = await invokeNodeHandler(
      () => {
        throw new Error("boom");
      },
      new Request("https://app.example.com/"),
      undefined,
    );
    assert.equal(response.status, 500);
    assert.equal(response.headers.get("content-type"), "text/plain; charset=utf-8");
    assert.equal(await response.text(), "Internal Server Error");
  } finally {
    restore();
  }
});

void test("a handler that resolves without ending still completes the response", async () => {
  /** @type {NodeRequestHandler} */
  const handler = (_req, res) => {
    res.write("only");
  };
  const response = await invokeNodeHandler(handler, new Request("https://app.example.com/"), null);
  assert.equal(await response.text(), "only");
});

/**
 * workerd's Request before compatibility date 2026-02-19
 * (fetch_iterable_type_support): a body that is not a BodyInit is converted
 * to a string. Node's Request takes any async iterable, so without this the
 * tests below would pass with or without the fix.
 */
class WorkerdRequest extends Request {
  /**
   * @param {RequestInfo | URL} input
   * @param {RequestInit} [init]
   */
  constructor(input, init) {
    const body = /** @type {unknown} */ (init?.body);
    const isBodyInit =
      body == null ||
      typeof body === "string" ||
      body instanceof ReadableStream ||
      body instanceof ArrayBuffer ||
      ArrayBuffer.isView(body) ||
      body instanceof Blob ||
      body instanceof FormData ||
      body instanceof URLSearchParams;
    // workerd stringifies the object as JS does: "[object Object]".
    super(input, isBodyInit ? init : { ...init, body: Object.prototype.toString.call(body) });
  }
}

/** A scope whose Request behaves like workerd's, with the fix installed. */
function workerdScope() {
  const scope = { Request: /** @type {typeof Request} */ (WorkerdRequest) };
  installNodeStreamRequestBodies(scope);
  return scope;
}

/**
 * What Next's NextRequestAdapter.fromNodeNextRequest builds: a Request
 * subclass with the Node request stream as its body.
 *
 * @param {typeof Request} Base
 * @param {string} method
 * @param {Readable} body
 */
function nextRequestFrom(Base, method, body) {
  class NextRequest extends Base {}
  // duplex is in Node's RequestInit, not workers-types'.
  /** @type {RequestInit} */
  const init = /** @type {RequestInit} */ ({ method, body: /** @type {BodyInit} */ (/** @type {unknown} */ (body)), duplex: "half" });
  return new NextRequest("https://app.test/api/echo", init);
}

/** 200 KiB of every byte value: several stream chunks, not valid UTF-8. */
function binaryBody() {
  const bytes = new Uint8Array(200 * 1024);
  for (let i = 0; i < bytes.length; i++) bytes[i] = (i * 7 + 3) % 256;
  return bytes;
}

void test("installNodeStreamRequestBodies: a Node stream body reaches the Request byte for byte (#180)", async () => {
  const { Request: R } = workerdScope();
  const json = JSON.stringify({ event: "payment.succeeded", amount: 4200, note: "ünïcödé" });
  const fromJSON = nextRequestFrom(R, "POST", Readable.from([new TextEncoder().encode(json)]));
  assert.equal(await fromJSON.text(), json);

  const bytes = binaryBody();
  // 16 KiB chunks, as a Node request stream delivers them.
  const chunks = [];
  for (let i = 0; i < bytes.length; i += 16 * 1024) chunks.push(bytes.slice(i, i + 16 * 1024));
  const fromBinary = nextRequestFrom(R, "PUT", Readable.from(chunks));
  assert.deepEqual(new Uint8Array(await fromBinary.arrayBuffer()), bytes);
});

void test("installNodeStreamRequestBodies: the request bridge's own stream round-trips through it (#180)", async () => {
  const { Request: R } = workerdScope();
  const bytes = binaryBody();
  const req = requestToIncomingMessage(new Request("https://app.test/api/echo", { method: "POST", body: bytes }));
  const request = nextRequestFrom(R, "POST", req);
  assert.deepEqual(new Uint8Array(await request.arrayBuffer()), bytes);
});

void test("installNodeStreamRequestBodies: Request stays the native class and other bodies pass through", async () => {
  const scope = workerdScope();
  const R = scope.Request;
  installNodeStreamRequestBodies(scope);
  assert.equal(scope.Request, R, "installing twice wrapped twice");
  assert.equal(R.prototype, WorkerdRequest.prototype);
  const native = new WorkerdRequest("https://app.test/");
  assert.ok(native instanceof R);
  const made = new R("https://app.test/", { method: "POST", body: "plain" });
  assert.ok(made instanceof WorkerdRequest);
  assert.equal(await made.text(), "plain");
  class Sub extends R {}
  const sub = new Sub("https://app.test/");
  assert.ok(sub instanceof Sub && sub instanceof WorkerdRequest);
  assert.equal(new R("https://app.test/", { method: "POST", body: new URLSearchParams("a=1") }).headers.get("content-type"), "application/x-www-form-urlencoded;charset=UTF-8");
  // A GET has no body, as Next passes it (body: null).
  assert.equal(new R("https://app.test/", { method: "GET", body: null }).body, null);
});

void test("nodeReadableToWeb: string chunks are UTF-8, other chunks error, cancel stops the source", async () => {
  const text = await new Response(nodeReadableToWeb(Readable.from(["héllo ", "wörld"]))).text();
  assert.equal(text, "héllo wörld");

  await assert.rejects(new Response(nodeReadableToWeb(Readable.from([{ not: "bytes" }]))).text(), TypeError);

  let destroyed = false;
  const source = new Readable({ read() { this.push(new Uint8Array([120])); } });
  source.on("close", () => { destroyed = true; });
  const reader = nodeReadableToWeb(source).getReader();
  await reader.read();
  await reader.cancel();
  await new Promise((r) => setImmediate(r));
  assert.ok(destroyed, "cancelling the web stream left the Node stream open");
});

void test("bindPublicInitURL: Next's initURL carries the request's own origin (#164)", () => {
  const NEXT_REQUEST_META = Symbol.for("NextInternalRequestMeta");
  const req = {};
  bindPublicInitURL(req, "https://shop.example.com");
  /** @type {unknown} */
  const stored = Reflect.get(req, NEXT_REQUEST_META);
  const meta = /** @type {Record<string, unknown>} */ (stored);
  // What router-server and NextNodeServer write (addRequestMeta).
  meta["initURL"] = "https://localhost:443/api/a%20b?x=1&y=%2F#h";
  assert.equal(meta["initURL"], "https://shop.example.com/api/a%20b?x=1&y=%2F#h");
  assert.equal(new URL("/x", /** @type {string} */ (meta["initURL"])).href, "https://shop.example.com/x");
  meta["initURL"] = "http://localhost:443/";
  assert.equal(meta["initURL"], "https://shop.example.com/");
  // Relative (no hostname configured) stays as Next wrote it.
  meta["initURL"] = "/relative?q=1";
  assert.equal(meta["initURL"], "/relative?q=1");
  // A copy of the record (setRequestMeta with a spread) keeps the value.
  meta["initURL"] = "https://localhost:443/copied";
  assert.deepEqual({ ...meta }, { initURL: "https://shop.example.com/copied" });
  // removeRequestMeta deletes it.
  delete meta["initURL"];
  assert.equal(meta["initURL"], undefined);
});

void test("invokeNodeHandler: publicInitURL binds the request's origin, off by default (#164)", async () => {
  const NEXT_REQUEST_META = Symbol.for("NextInternalRequestMeta");
  /** @type {NodeRequestHandler} */
  const handler = (req, res) => {
    /** @type {unknown} */
    const stored = Reflect.get(req, NEXT_REQUEST_META);
    const meta = /** @type {Record<string, unknown>} */ (stored ?? {});
    meta["initURL"] = `https://localhost:443${req.url}`;
    Reflect.set(req, NEXT_REQUEST_META, meta);
    res.end(String(meta["initURL"]));
  };
  const on = await invokeNodeHandler(handler, new Request("https://shop.example.com/p?q=1"), null, { publicInitURL: true });
  assert.equal(await on.text(), "https://shop.example.com/p?q=1");
  const off = await invokeNodeHandler(handler, new Request("https://shop.example.com/p?q=1"), null);
  assert.equal(await off.text(), "https://localhost:443/p?q=1");
});
