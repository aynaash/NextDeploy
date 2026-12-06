// @ts-check
// Tests for Server Action body parsing. Run with: node --test action.test.mjs
import { test } from "node:test";
import assert from "node:assert/strict";

import { parseArgs, BodyTooLargeError, isServerAction } from "./actions.mjs";

const CAP = 2 * 1024 * 1024;
const URL_ = "https://app.example.com/act";

/**
 * @param {number | null} contentLength
 * @returns {Request}
 */
function multipartReq(contentLength) {
  /** @type {Record<string, string>} */
  const headers = { "content-type": "multipart/form-data; boundary=x" };
  if (contentLength != null) headers["content-length"] = String(contentLength);
  // Body is never read for the over-cap case — the header gate rejects first.
  return new Request(URL_, { method: "POST", headers, body: "--x--" });
}

/**
 * @param {string} contentType
 * @param {string} body
 * @returns {Request}
 */
function req(contentType, body) {
  return new Request(URL_, { method: "POST", headers: { "content-type": contentType }, body });
}

/**
 * @param {unknown} err
 * @returns {boolean}
 */
function isTooLarge(err) {
  assert.ok(err instanceof BodyTooLargeError);
  assert.equal(err.status, 413);
  return true;
}

void test("multipart over the cap throws BodyTooLargeError", async () => {
  await assert.rejects(() => parseArgs(multipartReq(CAP + 1)), isTooLarge);
});

// A string body makes the runtime set Content-Length for you, so exercising
// the streaming path needs a ReadableStream — which is also what a real
// chunked upload looks like.
/**
 * @param {string} contentType
 * @param {string[]} chunks
 * @returns {Request}
 */
function chunkedReq(contentType, chunks) {
  const body = new ReadableStream({
    start(c) {
      for (const chunk of chunks) c.enqueue(new TextEncoder().encode(chunk));
      c.close();
    },
  });
  return streamReq(contentType, body);
}

/**
 * A POST whose body is a stream. Node's fetch requires `duplex: "half"` for
 * that; the Workers RequestInit type doesn't declare it, so it rides on a
 * widened init object.
 *
 * @param {string} contentType
 * @param {ReadableStream} body
 * @returns {Request}
 */
function streamReq(contentType, body) {
  /** @type {RequestInit & { duplex: "half" }} */
  const init = { method: "POST", headers: { "content-type": contentType }, body, duplex: "half" };
  return new Request(URL_, init);
}

// A chunked upload carries no Content-Length, so the header gate can't see it.
// The cap must be enforced while streaming — and it must abort mid-read rather
// than buffer the whole thing and check afterwards, which is what makes it a
// DoS guard rather than a report.
void test("chunked body over the cap is rejected without draining the producer", async () => {
  const chunk = "x".repeat(64 * 1024);
  const chunkCount = Math.ceil(CAP / chunk.length) + 4;
  let produced = 0;
  const body = new ReadableStream({
    pull(c) {
      if (produced >= chunkCount) {
        c.close();
        return;
      }
      produced++;
      c.enqueue(new TextEncoder().encode(chunk));
    },
  });
  const request = streamReq("text/plain", body);
  assert.equal(request.headers.get("content-length"), null, "precondition: no content-length");

  await assert.rejects(() => parseArgs(request), isTooLarge);
  // It stopped before reading everything the client offered.
  assert.ok(produced < chunkCount, `read ${String(produced)}/${String(chunkCount)} chunks — should have aborted early`);
});

// The flip side: a legitimate chunked body under the cap must still parse.
// Rejecting every request without a Content-Length would break real traffic.
void test("chunked body under the cap parses normally", async () => {
  const request = chunkedReq("application/json", ['[{"name":', '"ada"}]']);
  assert.equal(request.headers.get("content-length"), null, "precondition: no content-length");
  assert.deepEqual(await parseArgs(request), [{ name: "ada" }]);
});

void test("multipart under the cap parses to a single args object", async () => {
  const form = new FormData();
  form.append("name", "ada");
  const request = new Request(URL_, { method: "POST", body: form });
  assert.deepEqual(await parseArgs(request), [{ name: "ada" }]);
});

void test("urlencoded bodies parse, and repeated keys become arrays", async () => {
  const args = await parseArgs(req("application/x-www-form-urlencoded", "tag=a&tag=b&tag=c&name=ada"));
  assert.deepEqual(args, [{ tag: ["a", "b", "c"], name: "ada" }]);
});

void test("Next's $ACTION_ markers are stripped from the args object", async () => {
  const args = await parseArgs(
    req("application/x-www-form-urlencoded", "%24ACTION_ID_abc=&1_%24ACTION_ID_abc=&name=ada"),
  );
  assert.deepEqual(args, [{ name: "ada" }]);
});

void test("json over the cap also throws BodyTooLargeError", async () => {
  const big = "x".repeat(CAP + 1);
  await assert.rejects(() => parseArgs(req("application/json", JSON.stringify([big]))), BodyTooLargeError);
});

void test("json: an array is the arg list, anything else is the single arg", async () => {
  assert.deepEqual(await parseArgs(req("application/json", "[1,2]")), [1, 2]);
  assert.deepEqual(await parseArgs(req("application/json", '{"a":1}')), [{ a: 1 }]);
  assert.deepEqual(await parseArgs(req("application/json; charset=utf-8", "7")), [7]);
});

void test("malformed json is a SyntaxError", async () => {
  await assert.rejects(() => parseArgs(req("application/json", "{nope")), SyntaxError);
});

void test("text/plain: JSON, a Flight row 0, or the raw text", async () => {
  assert.deepEqual(await parseArgs(req("text/plain", "[1]")), [1]);
  assert.deepEqual(await parseArgs(req("text/plain;charset=UTF-8", "0:[7, 8]\n")), [7, 8]);
  assert.deepEqual(await parseArgs(req("text/plain", "0:{not json\n")), ["0:{not json\n"]);
  assert.deepEqual(await parseArgs(req("text/plain", "hello")), ["hello"]);
  assert.deepEqual(await parseArgs(req("text/plain", "")), []);
});

void test("a body with no content-type is treated as text", async () => {
  const request = new Request(URL_, { method: "POST" });
  assert.deepEqual(await parseArgs(request), []);
});

// The Content-Type is matched on its MIME essence, not a prefix: a type that
// merely starts with a supported one is not that type.
void test("unsupported or look-alike content types are a TypeError", async () => {
  await assert.rejects(() => parseArgs(req("application/xml", "<a/>")), TypeError);
  await assert.rejects(() => parseArgs(req("application/jsonp", "[1]")), TypeError);
  await assert.rejects(() => parseArgs(req("text/plainish", "x")), TypeError);
});

// Bound arguments come first, JSON-decoded when they parse, in index order.
void test("$ACTION_ARG_<n> fields become leading bound args", async () => {
  const form = new FormData();
  form.append("$ACTION_ARG_1", "not json");
  form.append("$ACTION_ARG_0", '{"id":3}');
  form.append("note", "hi");
  const args = await parseArgs(new Request(URL_, { method: "POST", body: form }));
  assert.deepEqual(args, [{ id: 3 }, "not json", { note: "hi" }]);
});

// Bug: the index was used as-is, so one tiny field made a sparse array whose
// spread allocated billions of slots and took down the isolate (and every
// other request on it).
void test("a huge $ACTION_ARG_ index is a RangeError, not an allocation", async () => {
  const form = new FormData();
  form.append("$ACTION_ARG_4294967294", "1");
  await assert.rejects(() => parseArgs(new Request(URL_, { method: "POST", body: form })), RangeError);
});

void test("a $ACTION_ARG_ index past the number of bound args is a RangeError", async () => {
  const form = new FormData();
  form.append("$ACTION_ARG_0", "1");
  form.append("$ACTION_ARG_5", "2");
  await assert.rejects(() => parseArgs(new Request(URL_, { method: "POST", body: form })), RangeError);
});

// Bug: the args object was a plain {} filled by assignment, so field names that
// exist on Object.prototype merged with the inherited function
// ("constructor" became [Object, "x"]) and "__proto__" could replace the
// object's prototype.
void test("field names from Object.prototype become ordinary own string fields", async () => {
  const args = await parseArgs(
    req("application/x-www-form-urlencoded", "constructor=x&toString=y&__proto__=z&hasOwnProperty=w"),
  );
  assert.equal(args.length, 1);
  const out = /** @type {Record<string, unknown>} */ (args[0]);
  assert.equal(Object.getPrototypeOf(out), Object.prototype, "prototype must not change");
  assert.deepEqual(Object.entries(out), [
    ["constructor", "x"],
    ["toString", "y"],
    ["__proto__", "z"],
    ["hasOwnProperty", "w"],
  ]);
});

void test("a File field named __proto__ cannot become the prototype", async () => {
  const form = new FormData();
  form.append("__proto__", new File(["x"], "evil.txt"));
  form.append("name", "ada");
  const args = await parseArgs(new Request(URL_, { method: "POST", body: form }));
  const out = /** @type {Record<string, unknown>} */ (args[0]);
  assert.equal(Object.getPrototypeOf(out), Object.prototype);
  assert.equal(out["name"], "ada");
  assert.ok(Object.hasOwn(out, "__proto__"));
});

void test("isServerAction needs POST and a Next-Action header", () => {
  const mk = (/** @type {string} */ method, /** @type {Record<string, string>} */ headers) =>
    new Request(URL_, { method, headers });
  assert.equal(isServerAction(mk("POST", { "next-action": "abc" })), true);
  assert.equal(isServerAction(mk("POST", {})), false);
  assert.equal(isServerAction(mk("GET", { "next-action": "abc" })), false);
  assert.equal(isServerAction(mk("POST", { "next-action": "" })), false);
});
