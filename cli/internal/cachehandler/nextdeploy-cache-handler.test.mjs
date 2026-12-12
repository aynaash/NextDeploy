// @ts-check
// Tests for the shared cache handler. Two handler instances over one store
// are two servers. Run: node --test cli/internal/cachehandler/
import assert from "node:assert/strict";
import net from "node:net";
import { test } from "node:test";

import mod from "./nextdeploy-cache-handler.cjs";

const { NextDeployCacheHandler: Handler, RedisClient, install, encode, decode, tagState, parseRedisURL, parseReply, encodeCommand } =
  mod;

/**
 * @typedef {object} FakeOptions
 * @property {boolean} [failGet]
 * @property {boolean} [hang]
 */

/**
 * fakeRedis is an in-memory RedisLike that records TTLs.
 * @param {FakeOptions} [options]
 */
function fakeRedis(options = {}) {
  /** @type {Map<string, string>} */
  const m = new Map();
  /** @type {Map<string, number>} */
  const ttls = new Map();
  const wait = () => (options.hang === true ? new Promise(() => undefined) : Promise.resolve());

  return {
    m,
    ttls,
    /** @param {string} k */
    async get(k) {
      await wait();
      if (options.failGet === true) {
        throw new Error("ECONNREFUSED");
      }

      return m.get(k) ?? null;
    },
    /**
     * @param {string} k
     * @param {string} v
     * @param {number} ttl
     */
    async set(k, v, ttl) {
      await wait();
      m.set(k, v);
      ttls.set(k, ttl);
    },
    /** @param {string[]} ks */
    async mGet(ks) {
      await wait();

      return ks.map((k) => m.get(k) ?? null);
    },
    /** @param {[string, string][]} pairs */
    async mSet(pairs) {
      await wait();
      for (const [k, v] of pairs) {
        m.set(k, v);
      }
    },
    /** @param {string} k */
    async del(k) {
      await wait();
      m.delete(k);
    },
  };
}

/**
 * @param {ReturnType<typeof fakeRedis>} redis
 * @param {string} [buildId]
 */
const servers = (redis, buildId = "b1") => [
  new Handler({ buildId }, redis, "shop"),
  new Handler({ buildId }, redis, "shop"),
];

/**
 * @param {unknown} data
 * @param {string[]} [tags]
 */
const fetchValue = (data, tags = []) => ({ kind: "FETCH", data, revalidate: 60, tags });

/** @param {number} ms */
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

/**
 * @param {unknown} v
 * @returns {Record<string, unknown>}
 */
function rec(v) {
  assert.ok(typeof v === "object" && v !== null, "expected an object");

  return /** @type {Record<string, unknown>} */ (v);
}

void test("a page cached by web-01 is served by web-02, Buffers and Maps intact", async () => {
  const [web01, web02] = servers(fakeRedis());
  const page = {
    kind: "APP_PAGE",
    html: "<h1>hi</h1>",
    rscData: Buffer.from("rsc"),
    segmentData: new Map([["/a", Buffer.from("seg")]]),
    headers: {},
    status: 200,
  };
  await web01?.set("/blog", page, { cacheControl: { revalidate: 60, expire: 3600 } });
  const got = rec(await web02?.get("/blog", { kind: "APP_PAGE" }));
  const value = rec(got["value"]);
  assert.equal(value["html"], "<h1>hi</h1>");
  assert.ok(Buffer.isBuffer(value["rscData"]), "rscData must come back as a Buffer");
  const seg = value["segmentData"];
  assert.ok(seg instanceof Map);
  assert.equal(String(seg.get("/a")), "seg");
  assert.deepEqual(got["cacheControl"], { revalidate: 60, expire: 3600 });
});

void test("revalidateTag on web-01 invalidates the entry on web-02", async () => {
  const [web01, web02] = servers(fakeRedis());
  await web02?.set("posts-fetch", fetchValue("old", ["posts"]), { tags: ["posts"], fetchCache: true });
  await sleep(2);
  await web01?.revalidateTag("posts");
  assert.equal(await web02?.get("posts-fetch", { kind: "FETCH", tags: ["posts"] }), null);
});

void test("page tags come from the x-next-cache-tags header (revalidatePath)", async () => {
  const [web01, web02] = servers(fakeRedis());
  const page = { kind: "APP_PAGE", html: "x", headers: { "x-next-cache-tags": "_N_T_/layout,_N_T_/blog" } };
  await web01?.set("/blog", page, {});
  await sleep(2);
  await web02?.revalidateTag(["_N_T_/blog"]);
  assert.equal(await web01?.get("/blog", { kind: "APP_PAGE" }), null);
});

void test("soft tags passed at read time also invalidate", async () => {
  const [web01, web02] = servers(fakeRedis());
  await web01?.set("k", fetchValue("v"), {});
  await sleep(2);
  await web02?.revalidateTag("_N_T_/shop");
  assert.equal(await web01?.get("k", { kind: "FETCH", softTags: ["_N_T_/shop"] }), null);
});

void test("an entry written after the invalidation is served", async () => {
  const [web01, web02] = servers(fakeRedis());
  await web01?.revalidateTag("posts");
  await sleep(2);
  await web02?.set("k", fetchValue("new", ["posts"]), { tags: ["posts"] });
  const got = rec(await web01?.get("k", { kind: "FETCH", tags: ["posts"] }));
  assert.equal(rec(got["value"])["data"], "new");
});

void test("revalidateTag with expire marks the entry stale instead of dropping it", async () => {
  const [web01, web02] = servers(fakeRedis());
  await web01?.set("k", fetchValue("v", ["t"]), { tags: ["t"] });
  await sleep(2);
  await web02?.revalidateTag("t", { expire: 3600 });
  const got = rec(await web01?.get("k", { kind: "FETCH", tags: ["t"] }));
  assert.equal(got["lastModified"], -1);
  assert.equal(rec(got["value"])["data"], "v");
});

void test("a new build does not read the old build's pages", async () => {
  const redis = fakeRedis();
  await new Handler({ buildId: "old" }, redis, "shop").set("/", { kind: "APP_PAGE", html: "old" }, {});
  assert.equal(await new Handler({ buildId: "new" }, redis, "shop").get("/", { kind: "APP_PAGE" }), null);
});

void test("two apps on one Redis share neither pages nor tags", async () => {
  const redis = fakeRedis();
  const shop = new Handler({ buildId: "b" }, redis, "shop");
  const blog = new Handler({ buildId: "b" }, redis, "blog");
  await shop.set("k", fetchValue("shop", ["posts"]), { tags: ["posts"] });
  assert.equal(await blog.get("k", { kind: "FETCH" }), null);
  await sleep(2);
  await blog.revalidateTag("posts");
  assert.notEqual(await shop.get("k", { kind: "FETCH", tags: ["posts"] }), null);
});

void test("the build id comes from <distDir>/BUILD_ID when Next passes serverDistDir", () => {
  const h = new Handler({ serverDistDir: "/nonexistent/.next/server" }, fakeRedis(), "shop");
  assert.equal(h.build, "nobuild");
});

void test("TTL follows cacheControl.expire, with a 30 day default", async () => {
  const redis = fakeRedis();
  const h = new Handler({ buildId: "b" }, redis, "shop");
  await h.set("a", fetchValue(1), { cacheControl: { revalidate: 10, expire: 120 } });
  await h.set("b", fetchValue(2), {});
  assert.equal(redis.ttls.get("nd:shop:b:a"), 120);
  assert.equal(redis.ttls.get("nd:shop:b:b"), 30 * 24 * 60 * 60);
});

void test("setting null deletes the entry", async () => {
  const redis = fakeRedis();
  const h = new Handler({ buildId: "b" }, redis, "shop");
  await h.set("a", fetchValue(1), {});
  await h.set("a", null, {});
  assert.equal(redis.m.has("nd:shop:b:a"), false);
});

void test("a corrupt entry is a miss", async () => {
  const redis = fakeRedis();
  redis.m.set("nd:shop:b:a", JSON.stringify({ value: 1 }));
  assert.equal(await new Handler({ buildId: "b" }, redis, "shop").get("a", {}), null);
});

void test("redis down: reads are misses, nothing throws", async () => {
  const h = new Handler({ buildId: "b" }, fakeRedis({ failGet: true }), "shop");
  assert.equal(await h.get("x", { kind: "FETCH" }), null);
});

void test("no client (no NEXTDEPLOY_REDIS_URL): every call is a no-op", async () => {
  const h = new Handler({ buildId: "b" }, null, "shop");
  await h.set("k", fetchValue(1), {});
  assert.equal(await h.get("k", { kind: "FETCH" }), null);
  await h.revalidateTag("t");
  h.resetRequestCache();
});

void test("encode/decode round-trips Buffers and Maps, nested", () => {
  const v = { a: Buffer.from([0, 255, 1]), m: new Map([["x", { b: Buffer.from("y") }]]), s: "plain" };
  const back = rec(decode(encode(v)));
  assert.deepEqual([...(/** @type {Buffer} */ (back["a"]))], [0, 255, 1]);
  const m = back["m"];
  assert.ok(m instanceof Map);
  assert.equal(String(rec(m.get("x"))["b"]), "y");
  assert.equal(back["s"], "plain");
});

void test("tagState ignores an expiry still in the future", () => {
  assert.deepEqual(tagState(["a", "b"], ["900", "2000", null, "950"], 1000), { expiredAt: 900, staleAt: 950 });
});

void test("parseRedisURL", () => {
  assert.deepEqual(parseRedisURL("redis://10.0.0.5:6380/2"), {
    host: "10.0.0.5",
    port: 6380,
    tls: false,
    username: "",
    password: "",
    db: 2,
  });
  const auth = parseRedisURL("rediss://app:p%40ss@cache.internal");
  assert.equal(auth.tls, true);
  assert.equal(auth.port, 6379);
  assert.equal(auth.username, "app");
  assert.equal(auth.password, "p@ss");
  assert.equal(parseRedisURL("redis://:secret@[::1]:6379").host, "::1");
  assert.throws(() => parseRedisURL("http://x"), /redis:\/\/ or rediss:\/\//);
  assert.throws(() => parseRedisURL("not a url"), /not a URL/);
  assert.throws(() => parseRedisURL("redis://x/abc"), /database must be a number/);
  assert.throws(
    () => parseRedisURL("redis://:hunter2@/0"),
    (err) => err instanceof Error && !err.message.includes("hunter2"),
  );
});

void test("RESP: encodeCommand and parseReply", () => {
  assert.equal(encodeCommand(["SET", "k", "é"]).toString(), "*3\r\n$3\r\nSET\r\n$1\r\nk\r\n$2\r\né\r\n");
  const buf = Buffer.from("+OK\r\n:5\r\n$-1\r\n*2\r\n$1\r\na\r\n$-1\r\n-ERR bad\r\n");
  let at = 0;
  /** @type {unknown[]} */
  const got = [];
  for (;;) {
    const r = parseReply(buf, at);
    if (r === null) {
      break;
    }

    got.push(r.value instanceof Error ? `error:${r.value.message}` : r.value);
    at = r.next;
  }
  assert.deepEqual(got, ["OK", 5, null, ["a", null], "error:ERR bad"]);
  assert.equal(parseReply(Buffer.from("$5\r\nab"), 0), null, "a partial bulk string waits for more data");
  assert.equal(parseReply(Buffer.from("*2\r\n$1\r\na\r\n"), 0), null, "a partial array waits for more data");
  assert.throws(() => parseReply(Buffer.from("?x\r\n"), 0), /unexpected reply type/);
});

/**
 * @typedef {object} FakeServer
 * @property {number} port
 * @property {Map<string, string>} data
 * @property {string[][]} commands
 * @property {() => Promise<void>} close
 */

/**
 * fakeRedisServer speaks enough RESP2 for the client: AUTH, SELECT, GET,
 * SET, MGET, MSET, DEL. mode "hang" never answers; mode "close" hangs up on
 * the first command; mode "garbage" answers with bytes that are not RESP.
 * @param {{ password?: string, mode?: "hang" | "close" | "garbage" }} [options]
 * @returns {Promise<FakeServer>}
 */
async function fakeRedisServer(options = {}) {
  /** @type {Map<string, string>} */
  const data = new Map();
  /** @type {string[][]} */
  const commands = [];
  /** @type {Set<net.Socket>} */
  const sockets = new Set();
  const server = net.createServer((socket) => {
    sockets.add(socket);
    let authed = options.password === undefined;
    let buf = Buffer.alloc(0);
    socket.on("data", (chunk) => {
      buf = Buffer.concat([buf, typeof chunk === "string" ? Buffer.from(chunk) : chunk]);
      for (;;) {
        // A client that does not speak RESP (a TLS ClientHello starts with
        // 0x16) makes parseReply throw. Thrown inside this event handler it
        // would be an uncaught exception that fails the whole file, whenever
        // the bytes land. Real Redis drops such a connection; so do we.
        let r;
        try {
          r = parseReply(buf, 0);
        } catch {
          socket.destroy();

          return;
        }

        if (r === null) {
          return;
        }

        buf = buf.subarray(r.next);
        const args = /** @type {string[]} */ (r.value);
        commands.push(args);
        if (options.mode === "hang") {
          continue;
        }

        if (options.mode === "close") {
          socket.destroy();

          return;
        }

        if (options.mode === "garbage") {
          socket.write("?not resp\r\n");
          continue;
        }

        const [cmd = "", ...rest] = args;
        if (cmd === "AUTH") {
          authed = rest[rest.length - 1] === options.password;
          socket.write(authed ? "+OK\r\n" : "-WRONGPASS invalid password\r\n");
          continue;
        }

        if (!authed) {
          socket.write("-NOAUTH Authentication required.\r\n");
          continue;
        }

        socket.write(answer(data, cmd, rest));
      }
    });
    socket.on("close", () => {
      sockets.delete(socket);
    });
  });
  await new Promise((resolve) => {
    server.listen(0, "127.0.0.1", () => {
      resolve(undefined);
    });
  });
  const address = server.address();
  assert.ok(address !== null && typeof address === "object");

  return {
    port: address.port,
    data,
    commands,
    close: () =>
      new Promise((resolve) => {
        for (const s of sockets) {
          s.destroy();
        }
        server.close(() => {
          resolve(undefined);
        });
      }),
  };
}

/**
 * @param {Map<string, string>} data
 * @param {string} cmd
 * @param {string[]} rest
 * @returns {string}
 */
function answer(data, cmd, rest) {
  /** @param {string | undefined} v */
  const bulk = (v) => (v === undefined ? "$-1\r\n" : `$${String(Buffer.byteLength(v))}\r\n${v}\r\n`);
  switch (cmd) {
    case "SELECT":
      return "+OK\r\n";
    case "GET":
      return bulk(data.get(rest[0] ?? ""));
    case "SET":
      data.set(rest[0] ?? "", rest[1] ?? "");
      return "+OK\r\n";
    case "DEL":
      return `:${data.delete(rest[0] ?? "") ? "1" : "0"}\r\n`;
    case "MGET":
      return `*${String(rest.length)}\r\n${rest.map((k) => bulk(data.get(k))).join("")}`;
    case "MSET":
      for (let i = 0; i + 1 < rest.length; i += 2) {
        data.set(rest[i] ?? "", rest[i + 1] ?? "");
      }
      return "+OK\r\n";
    default:
      return `-ERR unknown command '${cmd}'\r\n`;
  }
}

void test("RedisClient: two servers share pages and invalidations through a real socket", async () => {
  const srv = await fakeRedisServer({ password: "s3cret" });
  const target = parseRedisURL(`redis://app:s3cret@127.0.0.1:${String(srv.port)}/3`);
  const c1 = new RedisClient(target, 1000);
  const c2 = new RedisClient(target, 1000);
  try {
    const web01 = new Handler({ buildId: "b" }, c1, "shop");
    const web02 = new Handler({ buildId: "b" }, c2, "shop");
    const page = { kind: "APP_PAGE", html: "é".repeat(10_000), rscData: Buffer.alloc(70_000, 7), headers: {} };
    await Promise.all([
      web01.set("/", page, { cacheControl: { revalidate: 60, expire: 600 } }),
      web01.set("/b", page, {}),
    ]);
    const got = rec(await web02.get("/", { kind: "APP_PAGE", softTags: ["_N_T_/"] }));
    assert.equal(rec(got["value"])["html"], "é".repeat(10_000));
    await sleep(2);
    await web02.revalidateTag("_N_T_/");
    assert.equal(await web01.get("/", { kind: "APP_PAGE", softTags: ["_N_T_/"] }), null);
    assert.deepEqual(srv.commands[0], ["AUTH", "app", "s3cret"]);
    assert.deepEqual(srv.commands[1], ["SELECT", "3"]);
    await web01.set("/b", null, {});
    assert.equal(srv.data.has("nd:shop:b:/b"), false);
  } finally {
    c1.close();
    c2.close();
    await srv.close();
  }
});

void test("RedisClient: a wrong password fails the command instead of running it unauthenticated", async () => {
  const srv = await fakeRedisServer({ password: "right" });
  const client = new RedisClient(parseRedisURL(`redis://:wrong@127.0.0.1:${String(srv.port)}`), 1000);
  try {
    await assert.rejects(client.get("k"), /WRONGPASS|closed/);
  } finally {
    client.close();
    await srv.close();
  }
});

void test("RedisClient: a Redis that stops answering times out, and the next call fails fast", async () => {
  const srv = await fakeRedisServer({ mode: "hang" });
  const client = new RedisClient(parseRedisURL(`redis://127.0.0.1:${String(srv.port)}`), 100);
  try {
    const t0 = Date.now();
    await assert.rejects(client.get("k"), /took over 100ms/);
    assert.ok(Date.now() - t0 < 2000);
    await assert.rejects(client.get("k"), /retrying shortly/);
    const h = new Handler({ buildId: "b" }, client, "shop");
    assert.equal(await h.get("k", {}), null, "get stays a miss during an outage");
    await assert.rejects(h.revalidateTag("posts"), /retrying shortly/, "revalidateTag fails loudly");
  } finally {
    client.close();
    await srv.close();
  }
});

void test("RedisClient: a dropped connection rejects in-flight commands and reconnects later", async () => {
  const srv = await fakeRedisServer({ mode: "close" });
  const client = new RedisClient(parseRedisURL(`redis://127.0.0.1:${String(srv.port)}`), 1000);
  try {
    await assert.rejects(client.get("k"), /closed|ECONNRESET/);
    client.lastFailure = 0;
    await assert.rejects(client.get("k"), /closed|ECONNRESET/);
    assert.equal(srv.commands.length, 2, "the second call opened a new connection");
  } finally {
    client.close();
    await srv.close();
  }
});

void test("RedisClient: nothing listening is an error, not a hang", async () => {
  const srv = await fakeRedisServer();
  const port = srv.port;
  await srv.close();
  const client = new RedisClient(parseRedisURL(`redis://127.0.0.1:${String(port)}`), 1000);
  await assert.rejects(client.mSet([["a", "1"]]), /ECONNREFUSED|closed/);
});

void test("install registers FetchCache only with NEXTDEPLOY_REDIS_URL, and never replaces another one", () => {
  const sym = Symbol.for("@next/cache-handlers");
  const before = /** @type {unknown} */ (Reflect.get(globalThis, sym));
  const url = process.env["NEXTDEPLOY_REDIS_URL"];
  try {
    Reflect.deleteProperty(globalThis, sym);
    delete process.env["NEXTDEPLOY_REDIS_URL"];
    assert.equal(install({ namespace: "shop" }), false);
    assert.equal(Reflect.get(globalThis, sym), undefined);

    process.env["NEXTDEPLOY_REDIS_URL"] = "http://wrong";
    assert.equal(install({ namespace: "shop" }), false);

    process.env["NEXTDEPLOY_REDIS_URL"] = "redis://127.0.0.1:1";
    assert.equal(install({ namespace: "shop" }), true);
    assert.equal(rec(Reflect.get(globalThis, sym))["FetchCache"], Handler);
    assert.equal(new Handler({ buildId: "b" }, null).prefix, "nd:shop");

    const theirs = class Theirs {
      kind = "theirs";
    };
    Reflect.set(globalThis, sym, { FetchCache: theirs });
    assert.equal(install({ namespace: "shop" }), false);
    assert.equal(rec(Reflect.get(globalThis, sym))["FetchCache"], theirs);

    Reflect.set(globalThis, sym, { DefaultCache: theirs });
    assert.equal(install({}), true);
    assert.equal(rec(Reflect.get(globalThis, sym))["FetchCache"], Handler);
  } finally {
    Reflect.set(globalThis, sym, before);
    if (url === undefined) {
      delete process.env["NEXTDEPLOY_REDIS_URL"];
    } else {
      process.env["NEXTDEPLOY_REDIS_URL"] = url;
    }
  }
});

void test("parseReply: partial input waits, null arrays, errors inside arrays, unknown types", () => {
  assert.equal(parseReply(Buffer.from("+OK"), 0), null, "no CRLF yet");
  assert.equal(parseReply(Buffer.from(""), 0), null);
  assert.deepEqual(parseReply(Buffer.from("*-1\r\n"), 0), { value: null, next: 5 });
  assert.equal(parseReply(Buffer.from("*2\r\n$1\r\na\r\n"), 0), null, "second item not here yet");
  const withError = parseReply(Buffer.from("*2\r\n-ERR nope\r\n:1\r\n"), 0);
  assert.ok(withError !== null && withError.value instanceof Error);
  assert.throws(() => parseReply(Buffer.from("?x\r\n"), 0), /unexpected reply type/);
});

void test("parseRedisURL refuses a URL without a host", () => {
  assert.throws(() => parseRedisURL("redis://"), /has no host/);
});

void test("RedisClient: a reply that is not RESP drops the connection and fails the command", async () => {
  const srv = await fakeRedisServer({ mode: "garbage" });
  const client = new RedisClient(parseRedisURL(`redis://127.0.0.1:${String(srv.port)}`), 1000);
  try {
    await assert.rejects(client.get("k"), /unexpected reply type/);
  } finally {
    client.close();
    await srv.close();
  }
});

void test("RedisClient: rediss:// to a server without TLS fails instead of sending in the clear", async () => {
  const srv = await fakeRedisServer();
  const client = new RedisClient(parseRedisURL(`rediss://127.0.0.1:${String(srv.port)}`), 1000);
  try {
    await assert.rejects(client.get("k"));
    assert.equal(srv.commands.length, 0, "no command reached the plain-text server");
  } finally {
    client.close();
    await srv.close();
  }
});

void test("fake Redis server drops a client that does not speak RESP instead of throwing", { timeout: 5000 }, async () => {
  // A TLS ClientHello starts with 0x16 and, by chance, can carry "\r\n" in
  // its random bytes. That used to throw inside the server's data handler and
  // fail this whole file at random.
  const srv = await fakeRedisServer();
  try {
    const sock = net.connect(srv.port, "127.0.0.1");
    await new Promise((resolve, reject) => {
      sock.once("connect", resolve);
      sock.once("error", reject);
    });
    const closed = new Promise((resolve) => sock.once("close", resolve));
    sock.write(Buffer.from([0x16, 0x03, 0x01, 0x0d, 0x0a]));
    await closed;
    assert.equal(srv.commands.length, 0);
  } finally {
    await srv.close();
  }
});

void test("Handler reads the build id from BUILD_ID next to serverDistDir", async () => {
  const fs = await import("node:fs");
  const os = await import("node:os");
  const path = await import("node:path");
  const dist = fs.mkdtempSync(path.join(os.tmpdir(), "nd-cache-"));
  try {
    fs.writeFileSync(path.join(dist, "BUILD_ID"), "abc123\n");
    const redis = fakeRedis();
    assert.equal(new Handler({ serverDistDir: path.join(dist, "server") }, redis, "shop").entryKey("/"), "nd:shop:abc123:/");
    assert.equal(new Handler({ serverDistDir: path.join(dist, "missing", "server") }, redis, "shop").entryKey("/"), "nd:shop:nobuild:/");
    assert.equal(new Handler({}, redis, "").entryKey("/"), "nd:nobuild:/");
  } finally {
    fs.rmSync(dist, { recursive: true, force: true });
  }
});

void test("Handler without a client: no URL means every get misses and nothing is written", async () => {
  const url = process.env["NEXTDEPLOY_REDIS_URL"];
  try {
    delete process.env["NEXTDEPLOY_REDIS_URL"];
    const h = new Handler({ buildId: "b" });
    assert.equal(h.client, null);
    assert.equal(await h.get("k", {}), null);
    await h.set("k", fetchValue(1), {});
  } finally {
    if (url !== undefined) {
      process.env["NEXTDEPLOY_REDIS_URL"] = url;
    }
  }
});

void test("Handler.set never throws: a failed write is only logged", async () => {
  const redis = fakeRedis();
  redis.set = () => Promise.reject(new Error("READONLY You can't write against a read only replica."));
  const [web01] = servers(redis);
  assert.ok(web01 !== undefined);
  await web01.set("k", fetchValue(1), {});
  redis.set = () => Promise.reject(new Error("still read-only"));
  await web01.set("k2", fetchValue(2), {});
});

void test("a revalidateTag that cannot reach Redis is retried by the next request that can", async () => {
  const redis = fakeRedis();
  const deliver = redis.mSet.bind(redis);
  const [web01, web02] = servers(redis);
  assert.ok(web01 !== undefined && web02 !== undefined);
  await web01.set("posts-fetch", fetchValue("v1", ["posts"]), { tags: ["posts"], fetchCache: true });
  await sleep(2);

  redis.mSet = () => Promise.reject(new Error("ECONNREFUSED"));
  await assert.rejects(web01.revalidateTag("posts"), /ECONNREFUSED/, "Next logs the failure");
  assert.equal(redis.m.has("nd:shop:tag:expired:posts"), false, "not delivered yet");
  // While a write is pending and cannot be delivered, reads are misses: the
  // server never serves a page it knows was invalidated.
  assert.equal(await web01.get("posts-fetch", { kind: "FETCH", tags: ["posts"] }), null);

  redis.mSet = deliver;
  assert.equal(await web01.get("/other", {}), null, "web-01's next request delivers it");
  assert.equal(await web02.get("posts-fetch", { kind: "FETCH", tags: ["posts"] }), null, "web-02 now sees the invalidation");
  assert.ok([...redis.m.keys()].includes("nd:shop:tag:expired:posts"));
});

void test("pending tag writes are bounded while Redis is down", async () => {
  const redis = fakeRedis();
  redis.mSet = () => Promise.reject(new Error("ECONNREFUSED"));
  const [web01] = servers(redis);
  assert.ok(web01 !== undefined);
  const tags = Array.from({ length: 10_005 }, (_, i) => `t${String(i)}`);
  await assert.rejects(web01.revalidateTag(tags));
  /** @type {[string, string][]} */
  let sent = [];
  redis.mSet = (pairs) => {
    sent = pairs;
    return Promise.resolve();
  };
  await web01.revalidateTag("last");
  assert.equal(sent.length, 10_000, "the oldest were dropped");
  assert.equal(sent[sent.length - 1]?.[0], "nd:shop:tag:expired:last");
  await web01.revalidateTag("again");
  assert.equal(sent.length, 1, "delivered writes are not sent twice");
});

// ---- "use cache" (cacheHandlers) ------------------------------------------

const { NextDeployUseCacheHandler: UseCache } = mod;

/**
 * @param {string} text
 * @param {string[]} [tags]
 * @param {number} [timestamp]
 */
function useCacheEntry(text, tags = [], timestamp = Date.now()) {
  return {
    value: new ReadableStream({
      /** @param {ReadableStreamDefaultController<Uint8Array>} c */
      start(c) {
        c.enqueue(new TextEncoder().encode(text));
        c.close();
      },
    }),
    tags,
    stale: 30,
    timestamp,
    expire: 3600,
    revalidate: 900,
  };
}

/**
 * @param {ReadableStream<Uint8Array> | undefined} stream
 * @returns {Promise<string>}
 */
async function textOf(stream) {
  assert.ok(stream !== undefined);

  return new Response(stream).text();
}

/** @param {ReturnType<typeof fakeRedis>} redis */
const useCacheServers = (redis) => [new UseCache(redis, "shop", "b1"), new UseCache(redis, "shop", "b1")];

void test('"use cache": an entry stored by web-01 is served by web-02, as a new stream each time', async () => {
  const redis = fakeRedis();
  const [web01, web02] = useCacheServers(redis);
  assert.ok(web01 !== undefined && web02 !== undefined);

  await web01.set("k", Promise.resolve(useCacheEntry("hello", ["products"])));
  const first = await web02.get("k", []);
  const second = await web02.get("k", []);
  assert.equal(await textOf(first?.value), "hello");
  assert.equal(await textOf(second?.value), "hello", "every get returns a fresh stream");
  assert.deepEqual(first?.tags, ["products"]);
  assert.equal(first.revalidate, 900);
  assert.equal(redis.ttls.get("nd:shop:b1:use-cache:k"), 3600, "Redis evicts at Next's expire");
  assert.equal(await web02.get("missing", []), undefined);
});

void test('"use cache": updateTags on one server expires the entry on the others, for its tags and soft tags', async () => {
  const redis = fakeRedis();
  const [web01, web02] = useCacheServers(redis);
  assert.ok(web01 !== undefined && web02 !== undefined);
  const old = Date.now() - 10;

  await web01.set("tagged", Promise.resolve(useCacheEntry("v", ["products"], old)));
  await web01.set("soft", Promise.resolve(useCacheEntry("v", [], old)));
  await web02.updateTags(["products", "_N_T_/shop"]);
  assert.equal(await web01.get("tagged", []), undefined);
  assert.equal(await web01.get("soft", ["_N_T_/shop"]), undefined, "soft tags come in through get");
  assert.equal(await web01.getExpiration(), Infinity);
});

void test('"use cache": Next 15\'s expireTags expires on every server too', async () => {
  const redis = fakeRedis();
  const [web01, web02] = useCacheServers(redis);
  assert.ok(web01 !== undefined && web02 !== undefined);

  await web01.set("k", Promise.resolve(useCacheEntry("v", ["products"], Date.now() - 10)));
  await web02.expireTags("products", "other");
  assert.equal(await web01.get("k", []), undefined);
  await web02.receiveExpiredTags();
});

void test('"use cache": a stale tag serves the entry once more with revalidate -1', async () => {
  const redis = fakeRedis();
  const [web01, web02] = useCacheServers(redis);
  assert.ok(web01 !== undefined && web02 !== undefined);

  await web01.set("k", Promise.resolve(useCacheEntry("v", ["products"], Date.now() - 10)));
  await web02.updateTags(["products"], { expire: 3600 });
  const got = await web01.get("k", []);
  assert.equal(got?.revalidate, -1);
  assert.equal(await textOf(got.value), "v");
});

void test('"use cache": FetchCache revalidateTag and "use cache" share one set of tags', async () => {
  const redis = fakeRedis();
  const [useCache] = useCacheServers(redis);
  const [fetchCache] = servers(redis);
  assert.ok(useCache !== undefined && fetchCache !== undefined);

  await useCache.set("k", Promise.resolve(useCacheEntry("v", ["products"], Date.now() - 10)));
  await fetchCache.revalidateTag("products");
  assert.equal(await useCache.get("k", []), undefined);
});

void test('"use cache": a get waits for a set of the same key that is still in flight', async () => {
  const redis = fakeRedis();
  const [web01] = useCacheServers(redis);
  assert.ok(web01 !== undefined);
  /** @type {(entry: ReturnType<typeof useCacheEntry>) => void} */
  let finish = () => undefined;
  /** @type {Promise<ReturnType<typeof useCacheEntry>>} */
  const pending = new Promise((resolve) => {
    finish = resolve;
  });

  const setting = web01.set("k", pending);
  const getting = web01.get("k", []);
  finish(useCacheEntry("late"));
  await setting;
  assert.equal(await textOf((await getting)?.value), "late");
  assert.equal(web01.inFlight.size, 0, "nothing outlives the set");
});

void test('"use cache": a Redis that fails is a miss, and a failed write is only logged', async () => {
  const redis = fakeRedis({ failGet: true });
  const [web01] = useCacheServers(redis);
  assert.ok(web01 !== undefined);
  assert.equal(await web01.get("k", []), undefined);

  redis.set = () => Promise.reject(new Error("READONLY"));
  await web01.set("k", Promise.resolve(useCacheEntry("v")));
  await web01.set("k", Promise.reject(new Error("render failed")));

  redis.get = () => Promise.resolve("not json");
  assert.equal(await web01.get("k", []), undefined);
  redis.get = () => Promise.resolve(JSON.stringify({ bytes: 1 }));
  assert.equal(await web01.get("k", []), undefined);

  const offline = new UseCache(null, "shop", "b1");
  assert.equal(await offline.get("k", []), undefined);
  await offline.set("k", Promise.resolve(useCacheEntry("v")));
  await offline.refreshTags();
});

void test('"use cache": odd entries and expiries fall back to safe values', async () => {
  const redis = fakeRedis();
  const [web01] = useCacheServers(redis);
  assert.ok(web01 !== undefined);

  const forever = { ...useCacheEntry("v"), expire: Infinity };
  await web01.set("forever", Promise.resolve(forever));
  const ttl = redis.ttls.get("nd:shop:b1:use-cache:forever");
  assert.ok(ttl !== undefined && ttl > 3600, `an unbounded expire gets the default TTL, got ${String(ttl)}`);
  await web01.set("brief", Promise.resolve({ ...useCacheEntry("v"), expire: 0.2 }));
  assert.equal(redis.ttls.get("nd:shop:b1:use-cache:brief"), 1);

  const stored = JSON.stringify({ bytes: "dg==", tags: ["t"], timestamp: Date.now(), stale: "x", expire: null });
  redis.get = () => Promise.resolve(stored);
  const got = await web01.get("odd", []);
  assert.equal(got?.stale, 0);
  assert.equal(got.expire, 0);
  assert.equal(await textOf(got.value), "v");

  const url = process.env["NEXTDEPLOY_REDIS_URL"];
  try {
    delete process.env["NEXTDEPLOY_REDIS_URL"];
    const local = new UseCache(undefined, "shop");
    assert.equal(local.client, null, "no URL: no client, every get a miss");
    assert.equal(await local.get("k", []), undefined);
  } finally {
    if (url !== undefined) {
      process.env["NEXTDEPLOY_REDIS_URL"] = url;
    }
  }
});

void test('"use cache": install registers DefaultCache and RemoteCache once, keeping the app\'s own', () => {
  const sym = Symbol.for("@next/cache-handlers");
  const before = /** @type {unknown} */ (Reflect.get(globalThis, sym));
  const url = process.env["NEXTDEPLOY_REDIS_URL"];
  try {
    process.env["NEXTDEPLOY_REDIS_URL"] = "redis://127.0.0.1:1";
    Reflect.deleteProperty(globalThis, sym);
    assert.equal(install({ namespace: "shop" }), true);
    const handlers = rec(Reflect.get(globalThis, sym));
    assert.ok(handlers["DefaultCache"] instanceof UseCache);
    assert.equal(handlers["RemoteCache"], handlers["DefaultCache"]);

    const theirs = { kind: "theirs" };
    Reflect.set(globalThis, sym, { DefaultCache: theirs });
    install({ namespace: "shop" });
    const mixed = rec(Reflect.get(globalThis, sym));
    assert.equal(mixed["DefaultCache"], theirs);
    assert.ok(mixed["RemoteCache"] instanceof UseCache);
  } finally {
    Reflect.set(globalThis, sym, before);
    if (url === undefined) {
      delete process.env["NEXTDEPLOY_REDIS_URL"];
    } else {
      process.env["NEXTDEPLOY_REDIS_URL"] = url;
    }
  }
});
