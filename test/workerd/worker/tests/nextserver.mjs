// @ts-check
// Proves: the NextServer engine's request path works in workerd with a fake
// Next server: installNextServerGlobals + dispatchNextServer boot the server
// once, the handler reads the build through the VFS-backed fs from the builtin
// loader, sees env vars in process.env (secrets never come from the host), sees
// its own bindings through getCloudflareContext's symbol, and static assets are
// served from R2 without touching the server.
import assert from "node:assert/strict";
import {
  dispatchNextServer,
  ensureProcessCompat,
  installNextServerGlobals,
  resetNextServerHandlerForTests,
} from "../../runtime_src/nextserver/nextserver_driver.mjs";
import { fakeR2 } from "../fakes.mjs";
import { test } from "../t.mjs";

/** @typedef {import("../../runtime_src/nextserver/http_bridge.mjs").IncomingMessageLike} Req */
/** @typedef {import("../../runtime_src/nextserver/http_bridge.mjs").StreamingServerResponse} Res */

const CF_SYMBOL = Symbol.for("__cloudflare-context__");

test("nextserver: ensureProcessCompat leaves a usable process object", () => {
  // The driver types process as an opaque record; check each member at runtime.
  const p = ensureProcessCompat();
  assert.equal(typeof p, "object");
  assert.equal(typeof p["env"], "object");
  const on = p["on"];
  const cwd = p["cwd"];
  const hrtime = p["hrtime"];
  assert.ok(typeof on === "function" && typeof cwd === "function", "process.on / process.cwd missing");
  assert.equal(Reflect.apply(on, p, ["exit", () => {}]), p);
  assert.equal(typeof Reflect.apply(cwd, p, []), "string");
  assert.ok(typeof hrtime === "function" && "bigint" in hrtime, "process.hrtime.bigint missing");
  const bigint = /** @type {unknown} */ (Reflect.get(hrtime, "bigint"));
  assert.ok(typeof bigint === "function", "process.hrtime.bigint is not a function");
  assert.equal(typeof Reflect.apply(bigint, hrtime, []), "bigint");
});

test("nextserver: dispatch boots the server once and runs requests through the bridge", async () => {
  resetNextServerHandlerForTests();
  installNextServerGlobals({
    vfs: { files: { ".next/BUILD_ID": "b-42" }, dirs: { ".next": ["BUILD_ID"] } },
    loadServerModule: () => undefined,
    assetVersion: "",
  });
  let created = 0;
  let prepared = 0;
  const createServer = async () => {
    created++;
    return {
      prepare: async () => { prepared++; },
      getRequestHandler: () => async (/** @type {Req} */ req, /** @type {Res} */ res) => {
        const g = /** @type {Record<string | symbol, any>} */ (/** @type {unknown} */ (globalThis));
        const fs = g["__nextdeployLoadBuiltin"]("fs");
        const cf = g[CF_SYMBOL];
        await new Promise((r) => setTimeout(r, 1));
        res.setHeader("content-type", "application/json");
        res.end(JSON.stringify({
          url: req.url,
          buildId: fs.readFileSync("/var/task/.next/BUILD_ID", "utf8"),
          nodeEnv: g["process"].env.NODE_ENV,
          cfEnv: cf?.env?.APP_NAME,
        }));
      },
    };
  };
  /** @type {Promise<unknown>[]} */
  const waited = [];
  const ctx = { waitUntil: (/** @type {Promise<unknown>} */ p) => { waited.push(p); } };
  const call = (/** @type {string} */ path, /** @type {string} */ name) =>
    dispatchNextServer(new Request(`https://app.test${path}`), { APP_NAME: name, ASSETS: fakeR2({}) }, ctx, { manifest: {}, createServer });
  const [a, b] = await Promise.all([call("/a?x=1", "one"), call("/b", "two")]);
  assert.equal(a.status, 200);
  const ja = /** @type {Record<string, string>} */ (await a.json());
  const jb = /** @type {Record<string, string>} */ (await b.json());
  assert.equal(ja["url"], "/a?x=1");
  assert.equal(ja["buildId"], "b-42");
  assert.equal(ja["nodeEnv"], "production");
  assert.equal(ja["cfEnv"], "one", "request a saw another request's bindings");
  assert.equal(jb["cfEnv"], "two", "request b saw another request's bindings");
  assert.equal(created, 1);
  assert.equal(prepared, 1);
  await Promise.all(waited);
});

test("nextserver: a server that fails to boot gives a 500 and is retried next request", async () => {
  resetNextServerHandlerForTests();
  let attempts = 0;
  const createServer = async () => {
    attempts++;
    if (attempts === 1) throw new TypeError("boot failed");
    return { getRequestHandler: () => (/** @type {Req} */ _req, /** @type {Res} */ res) => { res.end("ok"); } };
  };
  const prev = console.error;
  console.error = () => {};
  try {
    const first = await dispatchNextServer(new Request("https://app.test/"), {}, { waitUntil: () => {} }, { manifest: {}, createServer });
    assert.equal(first.status, 500);
    const second = await dispatchNextServer(new Request("https://app.test/"), {}, { waitUntil: () => {} }, { manifest: {}, createServer });
    assert.equal(second.status, 200);
    assert.equal(await second.text(), "ok");
  } finally {
    console.error = prev;
    resetNextServerHandlerForTests();
  }
});

test("nextserver: /_next/static is served from R2 without booting the server", async () => {
  resetNextServerHandlerForTests();
  let created = 0;
  const createServer = async () => {
    created++;
    return { getRequestHandler: () => () => {} };
  };
  const env = { ASSETS: fakeR2({ "_next/static/c/x.css": { body: "body{}", contentType: "text/css" } }) };
  const res = await dispatchNextServer(new Request("https://app.test/_next/static/c/x.css"), env, { waitUntil: () => {} }, { manifest: {}, createServer });
  assert.equal(res.status, 200);
  assert.equal(await res.text(), "body{}");
  assert.equal(created, 0);
});

// Smoke repro (Next 16.5.1 on Cloudflare, middleware present): router-server
// answered public/ files through the bundle's serve-static.js shim, which
// always rejected with ENOENT, so /robots.txt was a plain-text 500. The shim
// now calls globalThis.__nextdeployServeStatic (serve_static.mjs); this runs
// that path in workerd: middleware first, then the file's bytes from R2
// through the VFS, as a real workerd ReadableStream.
test("nextserver: a public file is served through Next's router path when middleware is present", async () => {
  resetNextServerHandlerForTests();
  installNextServerGlobals({ vfs: { files: { "package.json": "{}" }, dirs: { "": ["package.json"] } }, loadServerModule: () => undefined, assetVersion: "v1" });
  const g = /** @type {Record<string, any>} */ (/** @type {unknown} */ (globalThis));
  const lookup = (/** @type {string} */ ext) => (ext === "txt" ? "text/plain" : null);
  const createServer = async () => ({
    getRequestHandler: () => async (/** @type {Req} */ req, /** @type {Res} */ res) => {
      // Middleware runs ahead of the filesystem phase and its headers stay.
      res.setHeader("x-middleware", "ran");
      const pathname = new URL(req.url, "http://n").pathname;
      // What the serve-static.js shim does for router-server.
      const serve = g["__nextdeployServeStatic"];
      if (typeof serve !== "function") {
        res.statusCode = 500;
        res.end("Internal Server Error");
        return;
      }
      await serve(req, res, pathname, { root: "/public", etag: true }, lookup);
    },
  });
  const env = { ASSETS: fakeR2({ "_nextdeploy/releases/v1/robots.txt": { body: "User-agent: *" } }) };
  const manifest = { assetVersion: "v1", publicFiles: ["robots.txt"], features: { middleware: true } };
  /** @type {Promise<unknown>[]} */
  const waited = [];
  const ctx = { waitUntil: (/** @type {Promise<unknown>} */ p) => { waited.push(p); } };
  const res = await dispatchNextServer(new Request("https://app.test/robots.txt"), env, ctx, { manifest, createServer, ssgFastPath: true });
  assert.equal(res.status, 200);
  assert.equal(await res.text(), "User-agent: *");
  assert.equal(res.headers.get("x-middleware"), "ran");
  assert.equal(res.headers.get("content-type"), "text/plain; charset=UTF-8");
  assert.equal(res.headers.get("content-length"), "13");
  const ranged = await dispatchNextServer(new Request("https://app.test/robots.txt", { headers: { range: "bytes=0-3" } }), env, ctx, { manifest, createServer, ssgFastPath: true });
  assert.equal(ranged.status, 206);
  assert.equal(await ranged.text(), "User");
  await Promise.all(waited);
  resetNextServerHandlerForTests();
});

// Smoke repro (Next 16.0.10 / 16.4.6 / 16.5.1 Turbopack on Cloudflare): Next
// runs an Edge middleware.ts through web/sandbox, whose edge-runtime VM the
// bundle trimmed, so the middleware never ran and /private/* answered 404
// instead of its 401. The sandbox shim now calls
// globalThis.__nextdeployEdgeSandbox (edge_sandbox.mjs); this runs it in
// workerd with chunks that register on self._ENTRIES as Turbopack's do.
test("nextserver: an Edge middleware runs through the edge sandbox in workerd", async () => {
  resetNextServerHandlerForTests();
  const files = ["/.next/server/edge/chunks/wrapper.js", "/.next/server/edge/chunks/turbopack-runtime.js"];
  const s = /** @type {Record<string, any>} */ (/** @type {unknown} */ (self));
  /** @type {Record<string, () => void>} */
  const chunks = {
    [files[0] ?? ""]: () => {},
    [files[1] ?? ""]: () => {
      s["_ENTRIES"] ??= {};
      s["_ENTRIES"]["middleware_middleware"] = Promise.resolve({
        default: async (/** @type {{ request: { url: string } }} */ input) => ({
          response: new Response(`MW-DENIED ${new URL(input.request.url).pathname}`, { status: 401 }),
          waitUntil: Promise.resolve(),
        }),
      });
    },
  };
  installNextServerGlobals({
    vfs: { files: {}, dirs: {} },
    loadServerModule: (/** @type {string} */ p) => {
      const chunk = chunks[p];
      if (!chunk) return undefined;
      chunk();
      return {};
    },
    assetVersion: "",
  });
  const g = /** @type {Record<string, any>} */ (/** @type {unknown} */ (globalThis));
  const createServer = async () => ({
    getRequestHandler: () => async (/** @type {Req} */ req, /** @type {Res} */ res) => {
      // What NextNodeServer.runMiddleware does for an Edge middleware.
      const run = g["__nextdeployEdgeSandbox"];
      if (typeof run !== "function") {
        res.statusCode = 404;
        res.end("middleware skipped");
        return;
      }
      const result = await run({ name: "middleware", paths: files, request: { url: `http://localhost${req.url}`, method: req.method, headers: req.headers } });
      res.statusCode = result.response.status;
      res.end(await result.response.text());
    },
  });
  const res = await dispatchNextServer(new Request("https://app.test/private/secret.png"), {}, { waitUntil: () => {} }, { manifest: { features: { middleware: true } }, createServer });
  assert.equal(res.status, 401);
  assert.equal(await res.text(), "MW-DENIED /private/secret.png");
  delete s["_ENTRIES"];
  resetNextServerHandlerForTests();
});

// Smoke repro (Next 16.5.1 Turbopack on Cloudflare): the Pages Router API
// runtime reads every pages/api body with next/dist/compiled/raw-body, whose
// depd calls new Function when it loads. workerd refuses, Next caught that as
// a body error, and every pages/api route answered 400 "Invalid body". The
// bundle's raw-body shim now calls globalThis.__nextdeployRawBody
// (raw_body.mjs); this runs that path in workerd the way Next's parseBody
// does: the request stream, a charset and the 1mb default limit.
test("nextserver: a pages/api body is read in workerd without code generation", async () => {
  assert.throws(() => new Function("return 1"), EvalError, "workerd allowed code generation from strings");
  resetNextServerHandlerForTests();
  installNextServerGlobals({ vfs: { files: {}, dirs: {} }, assetVersion: "" });
  const g = /** @type {Record<string, any>} */ (/** @type {unknown} */ (globalThis));
  const createServer = async () => ({
    getRequestHandler: () => async (/** @type {Req} */ req, /** @type {Res} */ res) => {
      const read = g["__nextdeployRawBody"];
      if (typeof read !== "function") {
        res.statusCode = 400;
        res.end("Invalid body");
        return;
      }
      try {
        /** @type {string} */
        const text = await read(req, { encoding: "utf-8", limit: "1mb" });
        res.setHeader("content-type", "application/json");
        res.end(JSON.stringify({ method: req.method, body: text }));
      } catch (err) {
        const e = /** @type {{ type?: string }} */ (err);
        res.statusCode = e.type === "entity.too.large" ? 413 : 400;
        res.end(e.type === "entity.too.large" ? "Body exceeded 1mb limit" : "Invalid body");
      }
    },
  });
  const ctx = { waitUntil: () => {} };
  const call = (/** @type {string} */ method, /** @type {string | null} */ body) =>
    dispatchNextServer(new Request("https://app.test/api/echo", { method, body }), {}, ctx, { manifest: {}, createServer });
  const posted = await call("POST", '{"a":1}');
  assert.equal(posted.status, 200);
  assert.deepEqual(await posted.json(), { method: "POST", body: '{"a":1}' });
  const got = await call("GET", null);
  assert.equal(got.status, 200);
  assert.deepEqual(await got.json(), { method: "GET", body: "" });
  const big = await call("POST", "x".repeat(1024 * 1024 + 1));
  assert.equal(big.status, 413);
  assert.equal(await big.text(), "Body exceeded 1mb limit");
  resetNextServerHandlerForTests();
});

/**
 * What Next 16's NextRequestAdapter.fromNodeNextRequest does with the Node
 * request (next/dist/server/web/spec-extension/adapters/next-request.js): the
 * route handler's Request is built from initURL plus the relative req.url,
 * with the Node request itself (a Readable) as the body. The class is
 * declared per call, as Next's NextRequest extends whatever Request is global
 * when its module loads.
 *
 * @param {Req} req
 * @returns {Request}
 */
function nextRouteRequest(req) {
  class NextRequest extends Request {}
  const meta = /** @type {Record<string, unknown> | undefined} */ (Reflect.get(req, Symbol.for("NextInternalRequestMeta")));
  const base = meta?.["initURL"];
  const url = typeof base === "string" && base.startsWith("http") ? new URL(req.url, base) : new URL(req.url, "http://n");
  const hasBody = req.method !== "GET" && req.method !== "HEAD";
  /** @type {RequestInit & { duplex: "half" }} */
  const init = { method: req.method, duplex: "half" };
  if (hasBody) init.body = /** @type {BodyInit} */ (/** @type {unknown} */ (req));
  return new NextRequest(url, init);
}

/**
 * What router-server and NextNodeServer do on every request: record initURL
 * from the hostname and port Next was started with (resolve-routes.js,
 * next-server.js attachRequestMeta). The Worker entry starts Next as
 * localhost:443.
 *
 * @param {Req} req
 */
function attachNextInitURL(req) {
  const key = Symbol.for("NextInternalRequestMeta");
  const meta = /** @type {Record<string, unknown>} */ (Reflect.get(req, key) ?? {});
  meta["initURL"] = `https://localhost:443${req.url}`;
  Reflect.set(req, key, meta);
}

// Issue #180: workerd's Request turns a body that is not a BodyInit (Next
// passes the Node request stream) into the string "[object Object]", so every
// route handler read 15 bytes whatever the client sent.
test("nextserver: a route handler reads the exact request body in workerd", async () => {
  resetNextServerHandlerForTests();
  installNextServerGlobals({ vfs: { files: {}, dirs: {} }, assetVersion: "" });
  const createServer = async () => ({
    getRequestHandler: () => async (/** @type {Req} */ req, /** @type {Res} */ res) => {
      attachNextInitURL(req);
      const request = nextRouteRequest(req);
      const bytes = new Uint8Array(await request.arrayBuffer());
      res.setHeader("content-type", "application/octet-stream");
      res.setHeader("x-method", request.method);
      res.end(bytes);
    },
  });
  const ctx = { waitUntil: () => {} };
  const call = (/** @type {string} */ method, /** @type {BodyInit | null} */ body) =>
    dispatchNextServer(new Request("https://app.test/api/echo", { method, body }), {}, ctx, { manifest: {}, createServer });

  const json = JSON.stringify({ event: "payment.succeeded", amount: 4200, note: "ünïcödé" });
  const posted = await call("POST", json);
  assert.equal(posted.status, 200);
  assert.equal(await posted.text(), json);

  // Larger than one chunk, every byte value, so nothing is decoded as text.
  const binary = new Uint8Array(200 * 1024);
  for (let i = 0; i < binary.length; i++) binary[i] = (i * 7 + 3) % 256;
  const put = await call("PUT", binary);
  assert.equal(put.status, 200);
  assert.deepEqual(new Uint8Array(await put.arrayBuffer()), binary);

  const got = await call("GET", null);
  assert.equal(got.status, 200);
  assert.equal(got.headers.get("x-method"), "GET");
  assert.equal((await got.arrayBuffer()).byteLength, 0);
  resetNextServerHandlerForTests();
});

// Issue #164: request.url in a route handler is the URL the client asked for,
// not https://localhost/..., so new URL("/x", request.url) stays on the site.
test("nextserver: a route handler's request.url is the public URL in workerd", async () => {
  resetNextServerHandlerForTests();
  installNextServerGlobals({ vfs: { files: {}, dirs: {} }, assetVersion: "" });
  const createServer = async () => ({
    getRequestHandler: () => async (/** @type {Req} */ req, /** @type {Res} */ res) => {
      attachNextInitURL(req);
      res.end(nextRouteRequest(req).url);
    },
  });
  const ctx = { waitUntil: () => {} };
  const res = await dispatchNextServer(new Request("https://shop.example.com/api/routes/redirect?a=1&b=%20"), {}, ctx, { manifest: {}, createServer });
  assert.equal(await res.text(), "https://shop.example.com/api/routes/redirect?a=1&b=%20");
  resetNextServerHandlerForTests();
});
