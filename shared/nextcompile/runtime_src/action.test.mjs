// @ts-check
// Tests for Server Action body parsing. Run with: node --test action.test.mjs
import { test, mock } from "node:test";
import assert from "node:assert/strict";

import { parseArgs, BodyTooLargeError, isServerAction, actionReplyProtocol, handEncodedFlight } from "./actions.mjs";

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

void test("a File in a $ACTION_ARG_ field is passed through as the File", async () => {
  const form = new FormData();
  form.append("$ACTION_ARG_0", new File(["x"], "a.txt"));
  const args = await parseArgs(new Request(URL_, { method: "POST", body: form }));
  assert.equal(args.length, 2);
  assert.ok(args[0] instanceof File);
  assert.deepEqual(args[1], {});
});

void test("actionReplyProtocol: a range with an alternative after it is unknown", () => {
  assert.equal(actionReplyProtocol("16.1.0"), "kind");
  assert.equal(actionReplyProtocol("16.1.0 || 17.0.0"), "unknown");
  assert.equal(actionReplyProtocol("^15.3.0"), "legacy");
  assert.equal(actionReplyProtocol("^15.3.0 || ^16.1.0"), "unknown");
  assert.equal(actionReplyProtocol("^0.9.0"), "unknown");
});

void test("handEncodedFlight encodes a bigint as $n", () => {
  assert.equal(handEncodedFlight({ n: 12n }).includes('"$n12"'), true);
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

// ── FormData field prefixes: client and decoder from different React builds ──
//
// React's encodeReply writes a FormData argument's entries as "<id>_<name>"
// (Next <= 16.0.11, 15.5 < 15.5.28) or "_<id>_<name>" (newer), and the
// matching decodeReply reads only its own form: a mismatch decodes an EMPTY
// FormData, silently. Fixtures are real encodeReply output for
// encodeReply([formData{title, tags, tags}, 7]).

const OLD_CLIENT_FIELDS = [["1_title", "hello"], ["1_tags", "a"], ["1_tags", "b"], ["0", '["$K1",7]']];
const NEW_CLIENT_FIELDS = [["_1_title", "hello"], ["_1_tags", "a"], ["_1_tags", "b"], ["0", '["$K1",7]']];

/**
 * A decodeReply that resolves "$K<hex>" the way one React build does:
 * old builds read "<id>_<name>", new builds "_<id>_<name>".
 *
 * @param {"old" | "new"} style
 * @returns {(body: string | FormData) => Promise<unknown>}
 */
function styledDecoder(style) {
  return (body) => {
    if (!(body instanceof FormData)) return Promise.resolve(JSON.parse(body));
    const raw = body.get("0");
    /** @type {unknown} */
    const root = JSON.parse(typeof raw === "string" ? raw : "null");
    /** @param {unknown} v */
    const revive = (v) => {
      if (typeof v !== "string" || !v.startsWith("$K")) return v;
      const id = Number.parseInt(v.slice(2), 16);
      const prefix = style === "old" ? `${String(id)}_` : `_${String(id)}_`;
      const out = new FormData();
      for (const [k, val] of body) if (k.startsWith(prefix)) out.append(k.slice(prefix.length), val);
      return out;
    };
    return Promise.resolve(Array.isArray(root) ? root.map(revive) : revive(root));
  };
}

/**
 * @param {string[][]} fields
 * @returns {Request}
 */
function replyRequest(fields) {
  const form = new FormData();
  for (const [k, v] of fields) form.append(k ?? "", v ?? "");
  return new Request("https://app.example.com/", { method: "POST", body: form });
}

for (const [clientStyle, fields] of /** @type {const} */ ([["old", OLD_CLIENT_FIELDS], ["new", NEW_CLIENT_FIELDS]])) {
  for (const decoderStyle of /** @type {const} */ (["old", "new"])) {
    void test(`parseArgs: a ${clientStyle} client's FormData argument survives a ${decoderStyle} decoder`, async () => {
      const args = await parseArgs(replyRequest(fields), styledDecoder(decoderStyle));
      const form = args[0];
      assert.ok(form instanceof FormData);
      assert.deepEqual([...form.entries()], [["title", "hello"], ["tags", "a"], ["tags", "b"]]);
      assert.equal(args[1], 7);
    });
  }
}

void test("parseArgs: a decoder that recognises neither probe field is left alone", async () => {
  /** @type {FormData[]} */
  const seen = [];
  const opaque = (/** @type {string | FormData} */ body) => {
    if (body instanceof FormData) seen.push(body);
    return Promise.resolve(["x"]);
  };
  await parseArgs(replyRequest(OLD_CLIENT_FIELDS), opaque);
  const last = seen.at(-1);
  assert.ok(last);
  assert.deepEqual([...last.keys()], ["1_title", "1_tags", "1_tags", "0"], "fields reach the decoder as sent");
});

void test("parseArgs: a decoder that throws on the prefix probe gets the body as sent", async () => {
  /** @type {FormData[]} */
  const seen = [];
  const picky = (/** @type {string | FormData} */ body) => {
    if (body instanceof FormData && body.has("_1_p")) return Promise.reject(new Error("unexpected field"));
    if (body instanceof FormData) seen.push(body);
    return Promise.resolve(["x"]);
  };
  await parseArgs(replyRequest(NEW_CLIENT_FIELDS), picky);
  assert.deepEqual([...(seen.at(-1)?.keys() ?? [])], ["_1_title", "_1_tags", "_1_tags", "0"]);
});

void test("parseArgs without decodeReply treats $undefined as React's decoder does (bug: array holes)", async () => {
  // Real encodeReply output (Next 16.0.10 and 16.4.6 write it alike) for
  // fn(new Date(0), undefined, 10n, "$dollar", -0, Infinity, NaN, [1, [2]]).
  const rich = '["$D1970-01-01T00:00:00.000Z","$undefined","$n10","$$dollar","$-0","$Infinity","$NaN",[1,[2]]]';
  const args = await parseArgs(new Request("https://a.example/", { method: "POST", body: rich, headers: { "content-type": "text/plain;charset=UTF-8" } }));
  assert.equal(args.length, 8);
  assert.ok(1 in args, "undefined argument became a hole");
  assert.deepEqual(args, [new Date(0), undefined, 10n, "$dollar", -0, Infinity, NaN, [1, [2]]]);

  // React's decodeReply (checked against Next 16.0.10 and 16.4.6): an array
  // keeps an undefined element, an object drops an undefined property.
  const mixed = '[{"a":"$undefined","b":1},["$undefined"],"$undefined"]';
  const out = await parseArgs(new Request("https://a.example/", { method: "POST", body: mixed, headers: { "content-type": "text/plain" } }));
  assert.equal(out.length, 3);
  assert.ok(2 in out);
  assert.ok(0 in /** @type {unknown[]} */ (out[1]));
  assert.ok(!("a" in /** @type {object} */ (out[0])));
  assert.deepEqual(out, [{ b: 1 }, [undefined], undefined]);
});

void test("fallback decoder: outlined parts and Blobs are looked up once per form, not with a FormData scan each", async () => {
  // A reply naming thousands of parts ("$1", "$2", …) or Blobs ("$B…") used
  // to call FormData get, itself a scan of every field, once per reference:
  // quadratic in the body (40,000 parts took 2 s).
  const n = 3000;
  const form = new FormData();
  const refs = Array.from({ length: n }, (_, i) => `$${(i + 1).toString(16)}`);
  form.append("0", JSON.stringify([...refs, ...Array.from({ length: n }, () => "$Bffffff"), "$B1"]));
  for (let i = 1; i <= n; i++) form.append(String(i), String(i));
  const get = mock.method(FormData.prototype, "get");
  /** @type {unknown[]} */
  let args;
  try {
    args = await parseArgs(new Request(URL_, { method: "POST", body: form }));
  } finally {
    get.mock.restore();
  }
  const gets = get.mock.callCount();
  assert.ok(gets <= 2, `FormData get calls: ${String(gets)}`);
  assert.equal(args.length, 2 * n + 1);
  assert.equal(args[0], 1);
  assert.equal(args[n - 1], n);
  assert.equal(args[n], null, "a Blob the form lacks is null, as form.get gives");
  assert.equal(args[2 * n], "1", "$B reads the field as sent");
});
