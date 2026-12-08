// @ts-check
// Proves: the SSR path runs in workerd end to end with the vendored builds
// faked: dynamic import() of bundled vendor modules (and of a missing one, which
// must degrade, not throw), Flight stream tee() into two consumers, the head
// injector, and Flight <script> interleaving in Web streams.
import assert from "node:assert/strict";
import { composeHtmlWithFlight, loadSSRDeps, renderToHtml } from "../../runtime_src/ssr.mjs";
import { handleServerAction } from "../../runtime_src/actions.mjs";
import { test } from "../t.mjs";

/**
 * @param {string[]} parts
 * @returns {ReadableStream<Uint8Array>}
 */
function streamOf(parts) {
  const enc = new TextEncoder();
  const queue = [...parts];
  return new ReadableStream({
    pull(c) {
      const next = queue.shift();
      if (next === undefined) c.close();
      else c.enqueue(enc.encode(next));
    },
  });
}

test("streams: loadSSRDeps resolves the vendored builds by dynamic import", async () => {
  const deps = await loadSSRDeps();
  assert.ok(deps, "loadSSRDeps returned null with the vendor modules present");
  assert.equal(typeof deps.client.createFromReadableStream, "function");
  assert.equal(typeof deps.dom.renderToReadableStream, "function");
  // vendor/react/index.mjs is absent from the harness bundle: the import must
  // fail inside workerd and loadSSRDeps must fall back to the M1 path.
  assert.equal(/** @type {{ React?: unknown }} */ (/** @type {unknown} */ (deps)).React, null);
});

test("streams: renderToHtml tees one Flight stream into HTML and inline scripts", async () => {
  // "é" split across two chunks: the decoder must not mangle it.
  const flight = new TextEncoder().encode('1:"café </script>"\n');
  const cut = flight.indexOf(0xc3) + 1;
  const stream = new ReadableStream({
    start(c) {
      c.enqueue(flight.slice(0, cut));
      c.enqueue(flight.slice(cut));
      c.close();
    },
  });
  const out = await renderToHtml(stream, { nonce: "n0nce", headMarkup: "<title>T</title>" });
  assert.ok(out, "renderToHtml returned null");
  const html = await new Response(out).text();
  assert.ok(html.startsWith("<!DOCTYPE html><html><head><title>T</title></head>"), html.slice(0, 80));
  // The SSR branch saw the full Flight text (rendered into <body> by the fake).
  assert.ok(html.includes("café &lt;/script>"), "SSR branch of the tee lost bytes");
  // The inline branch carries the same bytes, escaped, after the doctype.
  const scripts = [...html.matchAll(/<script nonce="n0nce">\(self\.__next_f=self\.__next_f\|\|\[\]\)\.push\(\[1,(.*?)\]\)<\/script>/g)];
  assert.ok(scripts.length > 0, "no Flight script was interleaved");
  const inline = scripts.map((m) => JSON.parse(/** @type {string} */ (m[1]).replace(/\\u003c/g, "<").replace(/\\u003e/g, ">").replace(/\\u0026/g, "&"))).join("");
  assert.equal(inline, '1:"café </script>"\n');
  assert.ok(!html.slice(html.indexOf("<body>")).includes("</script>\"]"), "an unescaped </script> leaked");
});

test("streams: composeHtmlWithFlight finishes when the HTML stream is empty", async () => {
  const out = composeHtmlWithFlight(streamOf([]), streamOf(["a", "b"]));
  const text = await new Response(out).text();
  assert.ok(text.includes('push([1,"a"])') && text.includes('push([1,"b"])'), text);
});

test("streams: an erroring Flight stream errors the composed stream", async () => {
  const bad = new ReadableStream({
    pull(c) {
      c.error(new TypeError("flight broke"));
    },
  });
  const out = composeHtmlWithFlight(streamOf(["<html><head></head>"]), bad);
  await assert.rejects(new Response(out).text(), TypeError);
});

test("streams: a server action with no page encoder replies through the vendored Flight encoder", async () => {
  // actions.mjs loads the vendored server.edge.mjs on the first action request
  // (not at module scope, which raced that request). The page module exports
  // no renderToReadableStream, so the reply must come from the vendored one.
  const origin = "https://app.test";
  const page = { __next_app__: { require: () => ({ "act-ok": () => Promise.resolve({ ok: 1 }) }) } };
  const manifest = { actions: { "act-ok": { module: "page.mjs", export: "42", runtime: "edge" } } };
  const loaders = { "page.mjs": () => Promise.resolve(page) };
  const req = new Request(origin + "/", {
    method: "POST",
    headers: { "next-action": "act-ok", "content-type": "application/json", origin },
    body: "[]",
  });
  const res = await handleServerAction(req, {}, { waitUntil() {} }, manifest, loaders);
  assert.equal(res.status, 200);
  assert.match(res.headers.get("content-type") ?? "", /^text\/x-component/);
  // Next's client resolves the action with the root's `a`.
  assert.equal(await res.text(), '0:{"a":{"ok":1},"f":""}\n');
});
