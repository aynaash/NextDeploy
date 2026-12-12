// @ts-check
// Cloudflare side of the differential test: the main module workerd runs. It
// wraps the NextDeploy Worker bundle (worker.mjs, exactly what `ship` would
// upload) and hands it an env with local stand-ins for the bindings the
// Worker was built with, from test/differential/bindings.mjs:
//
//   ASSETS (R2)  the uploaded static assets, read from disk through a workerd
//                disk service (__DIFF_ASSETS_DISK), writes kept in memory
//   other R2/KV  in memory
//   D1           a SQLite-backed Durable Object (D1 itself is SQLite in a DO)
//   AI           deterministic SSE stream
//   Queues       delivered to the Worker's own queue() handler
//
// diff-spec.mjs is written by the Go harness next to this file.
import { DurableObject } from "cloudflare:workers";
import worker from "./worker.mjs";
import spec from "./diff-spec.mjs";
import { createAI, createD1, createKV, createQueue, createR2, splitSql } from "./bindings.mjs";

/**
 * @typedef {{ name: string, type: string, queue?: string }} BindingSpec
 * @typedef {{ contentType?: string, cacheControl?: string, etag: string }} AssetMeta
 * @typedef {{ bindings: BindingSpec[], assetsBinding: string, assets: Record<string, AssetMeta>, migrations: string[], seed: string[] }} DiffSpec
 * @typedef {{ fetch: (input: string) => Promise<Response> }} Fetcher
 * @typedef {{ get: (id: unknown) => { query: (sql: string, params: unknown[]) => Promise<SqlResult> }, idFromName: (name: string) => unknown }} StoreNamespace
 * @typedef {{ rows: Record<string, unknown>[], columns: string[], changes: number, lastRowId: number }} SqlResult
 * @typedef {{ waitUntil: (p: Promise<unknown>) => void, passThroughOnException?: () => void }} Ctx
 */

const diffSpec = /** @type {DiffSpec} */ (spec);

/** One D1 database. Migrations and the seed run once, when it starts. */
export class D1Store extends DurableObject {
  /**
   * @param {DurableObjectState} ctx
   * @param {unknown} env
   */
  constructor(ctx, env) {
    super(ctx, env);
    this.sql = ctx.storage.sql;
    void ctx.blockConcurrencyWhile(async () => {
      const done = this.sql.exec("SELECT name FROM sqlite_master WHERE type = 'table' AND name = '__diff_migrated'").toArray();
      if (done.length > 0) return;
      for (const file of [...diffSpec.migrations, ...diffSpec.seed]) {
        for (const stmt of splitSql(file)) this.sql.exec(stmt);
      }
      this.sql.exec("CREATE TABLE __diff_migrated (at INTEGER)");
    });
  }

  /**
   * @param {string} sql
   * @param {unknown[]} params
   * @returns {SqlResult}
   */
  query(sql, params) {
    const cursor = this.sql.exec(sql, ...params);
    const rows = /** @type {Record<string, unknown>[]} */ (cursor.toArray());
    const changes = cursor.rowsWritten;
    const last = this.sql.exec("SELECT last_insert_rowid() AS id").one();
    return { rows, columns: cursor.columnNames, changes, lastRowId: Number(last["id"]) };
  }
}

/** @type {Map<string, unknown>} R2 buckets and KV namespaces live as long as the isolate. */
const stores = new Map();

/**
 * @param {Fetcher} disk
 * @returns {import("./bindings.mjs").ObjectReader}
 */
function diskReader(disk) {
  return async (key) => {
    const meta = diffSpec.assets[key];
    if (!meta) return null;
    const res = await disk.fetch(`http://assets/${key.split("/").map(encodeURIComponent).join("/")}`);
    if (!res.ok) return null;
    return {
      bytes: new Uint8Array(await res.arrayBuffer()),
      etag: meta.etag,
      uploaded: new Date(diffSpec.uploadedAt),
      httpMetadata: { contentType: meta.contentType, cacheControl: meta.cacheControl },
      customMetadata: {},
    };
  };
}

/**
 * @template T
 * @param {string} key
 * @param {() => T} make
 * @returns {T}
 */
function store(key, make) {
  if (!stores.has(key)) stores.set(key, make());
  return /** @type {T} */ (stores.get(key));
}

/**
 * The env the NextDeploy Worker sees for one request or event.
 * @param {Record<string, unknown>} raw workerd's env (plain vars, secrets, internals)
 * @param {Ctx} ctx
 */
function buildEnv(raw, ctx) {
  /** @type {Record<string, unknown>} */
  const env = {};
  for (const [k, v] of Object.entries(raw)) if (!k.startsWith("__DIFF_")) env[k] = v;
  const d1 = /** @type {StoreNamespace} */ (raw["__DIFF_D1"]);
  for (const b of diffSpec.bindings) {
    switch (b.type) {
      case "r2_bucket":
        env[b.name] = store(`r2:${b.name}`, () =>
          createR2(b.name === diffSpec.assetsBinding ? { base: diskReader(/** @type {Fetcher} */ (raw["__DIFF_ASSETS_DISK"])) } : {}),
        );
        break;
      case "kv_namespace":
        env[b.name] = store(`kv:${b.name}`, createKV);
        break;
      case "d1":
        env[b.name] = createD1(async (sql, params) => d1.get(d1.idFromName(b.name)).query(sql, params));
        break;
      case "ai":
        env[b.name] = createAI();
        break;
      case "queue":
        env[b.name] = createQueue(b.queue ?? b.name, (queue, messages) => deliver(queue, messages, raw, ctx), {
          schedule: (p) => {
            ctx.waitUntil(p);
          },
        });
        break;
      default:
        break;
    }
  }
  return env;
}

/**
 * Calls the Worker's queue() handler the way Cloudflare does and reports
 * which messages it acked or asked to retry.
 * @param {string} queue
 * @param {import("./bindings.mjs").QueueMessage[]} messages
 * @param {Record<string, unknown>} raw
 * @param {Ctx} ctx
 */
async function deliver(queue, messages, raw, ctx) {
  /** @type {string[]} */
  const ack = [];
  /** @type {Array<{ id: string, delaySeconds?: number }>} */
  const retry = [];
  const batch = {
    queue,
    messages: messages.map((m) => ({
      ...m,
      ack: () => ack.push(m.id),
      retry: (/** @type {{ delaySeconds?: number } | undefined} */ o) => retry.push({ id: m.id, delaySeconds: o?.delaySeconds }),
    })),
    ackAll: () => ack.push(...messages.map((m) => m.id)),
    retryAll: () => retry.push(...messages.map((m) => ({ id: m.id }))),
  };
  const w = /** @type {{ queue: (b: unknown, e: unknown, c: Ctx) => Promise<void> }} */ (/** @type {unknown} */ (worker));
  await w.queue(batch, buildEnv(raw, ctx), ctx);
  return { ack, retry };
}

export default {
  /**
   * @param {Request} request
   * @param {Record<string, unknown>} raw
   * @param {Ctx} ctx
   */
  fetch(request, raw, ctx) {
    const w = /** @type {{ fetch: (r: Request, e: unknown, c: Ctx) => Promise<Response> }} */ (/** @type {unknown} */ (worker));
    return w.fetch(request, buildEnv(raw, ctx), ctx);
  },
};
