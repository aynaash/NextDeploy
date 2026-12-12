// @ts-check
// Local stand-ins for the Cloudflare bindings nextdeploy-frontend uses (D1,
// R2, KV, Workers AI, Queues), shared by both sides of the differential test:
//
//   - reference-preload.mjs installs them under `next start` (Node);
//   - workerd-main.mjs installs them around the NextDeploy Worker (workerd).
//
// Both sides get the same code, so a difference the test reports comes from
// NextDeploy's runtime, not from two different fakes. Nothing here ships:
// it lives outside frontend/ and is never imported by the app.
//
// Only Web platform APIs are used (no node:*), so the module loads in both.

/** @typedef {{ contentType?: string, cacheControl?: string, contentDisposition?: string, contentEncoding?: string, contentLanguage?: string }} HttpMetadata */
/** @typedef {{ bytes: Uint8Array, etag: string, uploaded: Date, httpMetadata: HttpMetadata, customMetadata: Record<string, string> }} StoredObject */
/** @typedef {(key: string) => Promise<StoredObject | null>} ObjectReader */

const enc = new TextEncoder();
const dec = new TextDecoder();

/** @param {unknown} value @returns {Promise<Uint8Array>} */
async function toBytes(value) {
  if (value == null) return new Uint8Array();
  if (typeof value === "string") return enc.encode(value);
  if (value instanceof Uint8Array) return value;
  if (value instanceof ArrayBuffer) return new Uint8Array(value);
  if (ArrayBuffer.isView(value)) return new Uint8Array(value.buffer, value.byteOffset, value.byteLength);
  if (value instanceof Blob) return new Uint8Array(await value.arrayBuffer());
  if (value instanceof ReadableStream) return new Uint8Array(await new Response(value).arrayBuffer());
  throw new TypeError(`unsupported R2/KV value: ${Object.prototype.toString.call(value)}`);
}

function newEtag() {
  return crypto.randomUUID().replace(/-/g, "");
}

/**
 * @param {Headers} headers
 * @param {HttpMetadata} m
 */
function writeHttpMetadata(headers, m) {
  if (m.contentType) headers.set("content-type", m.contentType);
  if (m.cacheControl) headers.set("cache-control", m.cacheControl);
  if (m.contentDisposition) headers.set("content-disposition", m.contentDisposition);
  if (m.contentEncoding) headers.set("content-encoding", m.contentEncoding);
  if (m.contentLanguage) headers.set("content-language", m.contentLanguage);
}

/**
 * @param {string} key
 * @param {StoredObject} o
 */
function objectHead(key, o) {
  return {
    key,
    version: o.etag,
    size: o.bytes.byteLength,
    etag: o.etag,
    httpEtag: `"${o.etag}"`,
    uploaded: o.uploaded,
    httpMetadata: { ...o.httpMetadata },
    customMetadata: { ...o.customMetadata },
    checksums: {},
    storageClass: "Standard",
    /** @param {Headers} h */
    writeHttpMetadata(h) {
      writeHttpMetadata(h, o.httpMetadata);
    },
  };
}

/**
 * @param {{ offset?: number, length?: number, suffix?: number } | undefined} range
 * @param {number} size
 */
function sliceFor(range, size) {
  if (!range) return null;
  if (typeof range.suffix === "number") return { offset: Math.max(0, size - range.suffix), length: Math.min(size, range.suffix) };
  const offset = range.offset ?? 0;
  const length = range.length ?? size - offset;
  return { offset, length: Math.max(0, Math.min(length, size - offset)) };
}

/**
 * @param {{ etagMatches?: string, etagDoesNotMatch?: string } | undefined} cond
 * @param {StoredObject | null} current
 */
function conditionHolds(cond, current) {
  if (!cond) return true;
  const strip = (/** @type {string} */ s) => s.replace(/^W\//, "").replace(/"/g, "");
  if (cond.etagMatches !== undefined) {
    if (!current) return false;
    if (cond.etagMatches !== "*" && strip(cond.etagMatches) !== current.etag) return false;
  }
  if (cond.etagDoesNotMatch !== undefined) {
    if (cond.etagDoesNotMatch === "*" ? current !== null : current !== null && strip(cond.etagDoesNotMatch) === current.etag) return false;
  }
  return true;
}

/**
 * An R2 bucket: writes go to memory; reads fall back to `base` (the
 * uploaded static assets) for keys never written or deleted here.
 * @param {{ base?: ObjectReader }} [opts]
 */
export function createR2(opts = {}) {
  /** @type {Map<string, StoredObject | null>} null = deleted over the base */
  const mem = new Map();
  /** @param {string} key @returns {Promise<StoredObject | null>} */
  const read = async (key) => {
    if (mem.has(key)) return mem.get(key) ?? null;
    return opts.base ? opts.base(key) : null;
  };
  return {
    /** @param {string} key */
    async head(key) {
      const o = await read(key);
      return o ? objectHead(key, o) : null;
    },
    /**
     * @param {string} key
     * @param {{ range?: { offset?: number, length?: number, suffix?: number }, onlyIf?: { etagMatches?: string, etagDoesNotMatch?: string } }} [options]
     */
    async get(key, options) {
      const o = await read(key);
      if (!o) return null;
      const head = objectHead(key, o);
      if (!conditionHolds(options?.onlyIf, o)) return head;
      const span = sliceFor(options?.range, o.bytes.byteLength);
      const bytes = span ? o.bytes.slice(span.offset, span.offset + span.length) : o.bytes;
      return {
        ...head,
        range: span ?? undefined,
        get body() {
          return new Response(bytes).body;
        },
        bodyUsed: false,
        arrayBuffer: async () => bytes.slice().buffer,
        text: async () => dec.decode(bytes),
        json: async () => JSON.parse(dec.decode(bytes)),
        blob: async () => new Blob([bytes]),
      };
    },
    /**
     * @param {string} key
     * @param {unknown} value
     * @param {{ httpMetadata?: HttpMetadata | Headers, customMetadata?: Record<string, string>, onlyIf?: { etagMatches?: string, etagDoesNotMatch?: string } }} [options]
     */
    async put(key, value, options) {
      const current = await read(key);
      if (!conditionHolds(options?.onlyIf, current)) return null;
      let httpMetadata = options?.httpMetadata ?? {};
      if (httpMetadata instanceof Headers) {
        const h = httpMetadata;
        httpMetadata = { contentType: h.get("content-type") ?? undefined, cacheControl: h.get("cache-control") ?? undefined };
      }
      /** @type {StoredObject} */
      const o = {
        bytes: await toBytes(value),
        etag: newEtag(),
        uploaded: new Date(),
        httpMetadata: { ...httpMetadata },
        customMetadata: { ...(options?.customMetadata ?? {}) },
      };
      mem.set(key, o);
      return objectHead(key, o);
    },
    /** @param {string | string[]} keys */
    async delete(keys) {
      for (const k of Array.isArray(keys) ? keys : [keys]) mem.set(k, null);
    },
    /** @param {{ prefix?: string, limit?: number, cursor?: string, delimiter?: string }} [options] */
    async list(options = {}) {
      // Lists what was written here only; the read-only base is not listable.
      const prefix = options.prefix ?? "";
      const keys = [...mem.entries()].filter(([k, v]) => v && k.startsWith(prefix)).map(([k]) => k).sort();
      const start = options.cursor ? Number(options.cursor) : 0;
      const limit = options.limit ?? 1000;
      const page = keys.slice(start, start + limit);
      const truncated = start + limit < keys.length;
      return {
        objects: page.map((k) => objectHead(k, /** @type {StoredObject} */ (mem.get(k)))),
        truncated,
        cursor: truncated ? String(start + limit) : undefined,
        delimitedPrefixes: [],
      };
    },
  };
}

/** A KV namespace in memory, with expirations. */
export function createKV() {
  /** @type {Map<string, { bytes: Uint8Array, expires: number | null, metadata: unknown }>} */
  const mem = new Map();
  /** @param {string} key */
  const live = (key) => {
    const e = mem.get(key);
    if (!e) return null;
    if (e.expires !== null && e.expires <= Date.now()) {
      mem.delete(key);
      return null;
    }
    return e;
  };
  /**
   * @param {Uint8Array} bytes
   * @param {unknown} type
   */
  const decode = (bytes, type) => {
    const t = typeof type === "string" ? type : /** @type {{ type?: string } | undefined} */ (type)?.type ?? "text";
    if (t === "json") return JSON.parse(dec.decode(bytes));
    if (t === "arrayBuffer") return bytes.slice().buffer;
    if (t === "stream") return new Response(bytes).body;
    return dec.decode(bytes);
  };
  return {
    /** @param {string} key @param {unknown} [type] */
    async get(key, type) {
      const e = live(key);
      return e ? decode(e.bytes, type) : null;
    },
    /** @param {string} key @param {unknown} [type] */
    async getWithMetadata(key, type) {
      const e = live(key);
      return e ? { value: decode(e.bytes, type), metadata: e.metadata ?? null } : { value: null, metadata: null };
    },
    /**
     * @param {string} key
     * @param {unknown} value
     * @param {{ expiration?: number, expirationTtl?: number, metadata?: unknown }} [options]
     */
    async put(key, value, options = {}) {
      let expires = null;
      if (options.expirationTtl) expires = Date.now() + options.expirationTtl * 1000;
      else if (options.expiration) expires = options.expiration * 1000;
      mem.set(key, { bytes: await toBytes(value), expires, metadata: options.metadata });
    },
    /** @param {string} key */
    async delete(key) {
      mem.delete(key);
    },
    /** @param {{ prefix?: string, limit?: number, cursor?: string }} [options] */
    async list(options = {}) {
      const prefix = options.prefix ?? "";
      const keys = [...mem.keys()].filter((k) => k.startsWith(prefix) && live(k)).sort();
      const start = options.cursor ? Number(options.cursor) : 0;
      const limit = options.limit ?? 1000;
      const page = keys.slice(start, start + limit);
      const done = start + limit >= keys.length;
      return {
        keys: page.map((name) => ({ name })),
        list_complete: done,
        cursor: done ? undefined : String(start + limit),
      };
    },
  };
}

/**
 * The SQL engine under the D1 fake: node:sqlite on the reference side, a
 * SQLite-backed Durable Object on the workerd side.
 * @typedef {(sql: string, params: unknown[]) => Promise<{ rows: Record<string, unknown>[], columns: string[], changes: number, lastRowId: number }>} SqlExec
 */

/**
 * D1's prepared statement API over an SqlExec.
 * @param {SqlExec} exec
 */
export function createD1(exec) {
  /**
   * @param {string} sql
   * @param {unknown[]} params
   */
  const statement = (sql, params) => {
    const run = async () => {
      const out = await exec(sql, params);
      return {
        results: out.rows,
        success: true,
        meta: { changes: out.changes, last_row_id: out.lastRowId, duration: 0, rows_read: out.rows.length, rows_written: out.changes },
      };
    };
    return {
      sql,
      params,
      /** @param {...unknown} values */
      bind: (...values) => statement(sql, values.map((v) => (v === undefined ? null : v))),
      /** @param {string} [column] */
      async first(column) {
        const { rows } = await exec(sql, params);
        const row = rows[0];
        if (!row) return null;
        if (column === undefined) return row;
        if (!(column in row)) throw new Error(`D1_ERROR: no such column: ${column}`);
        return row[column];
      },
      all: run,
      run,
      /** @param {{ columnNames?: boolean }} [options] */
      async raw(options) {
        const { rows, columns } = await exec(sql, params);
        const values = rows.map((r) => columns.map((c) => r[c]));
        return options?.columnNames ? [columns, ...values] : values;
      },
    };
  };
  return {
    /** @param {string} sql */
    prepare: (sql) => statement(sql, []),
    /** @param {Array<{ all: () => Promise<unknown> }>} statements */
    async batch(statements) {
      const out = [];
      for (const s of statements) out.push(await s.all());
      return out;
    },
    /** @param {string} sql */
    async exec(sql) {
      const parts = splitSql(sql);
      for (const p of parts) await exec(p, []);
      return { count: parts.length, duration: 0 };
    },
  };
}

/**
 * Splits a migration file into statements: strips `--` comments and splits
 * on semicolons outside quotes. Enough for plain DDL migrations.
 * @param {string} sql
 * @returns {string[]}
 */
export function splitSql(sql) {
  const out = [];
  let cur = "";
  let quote = "";
  for (let i = 0; i < sql.length; i++) {
    const c = sql[i] ?? "";
    if (quote) {
      cur += c;
      if (c === quote) quote = "";
      continue;
    }
    if (c === "'" || c === '"') {
      quote = c;
      cur += c;
      continue;
    }
    if (c === "-" && sql[i + 1] === "-") {
      while (i < sql.length && sql[i] !== "\n") i++;
      cur += "\n";
      continue;
    }
    if (c === ";") {
      if (cur.trim()) out.push(cur.trim());
      cur = "";
      continue;
    }
    cur += c;
  }
  if (cur.trim()) out.push(cur.trim());
  return out;
}

/**
 * The deterministic answer for a Workers AI chat input: the same prompt gives
 * the same tokens on both sides.
 * @param {Record<string, unknown>} input
 * @returns {string[]}
 */
export function aiTokens(input) {
  const messages = /** @type {Array<{ role?: string, content?: string }>} */ (Array.isArray(input["messages"]) ? input["messages"] : []);
  const user = messages.filter((m) => m.role === "user").map((m) => m.content ?? "").join(" ");
  const words = `stub model answer to: ${user}`.split(/\s+/).filter(Boolean).slice(0, 40);
  return words.map((w, i) => (i === 0 ? w : ` ${w}`));
}

/**
 * Workers AI: `run(model, { stream: true })` returns an SSE stream of
 * `data: {"response":"…"}` events ending in `data: [DONE]`, one token every
 * `delayMs`, so a client can see chunks arrive one by one.
 * @param {{ delayMs?: number }} [opts]
 */
export function createAI(opts = {}) {
  const delayMs = opts.delayMs ?? 40;
  return {
    /**
     * @param {string} _model
     * @param {Record<string, unknown>} input
     */
    async run(_model, input) {
      const tokens = aiTokens(input);
      if (!input["stream"]) return { response: tokens.join("") };
      let i = 0;
      return new ReadableStream({
        async pull(controller) {
          if (i > 0) await new Promise((r) => setTimeout(r, delayMs));
          if (i < tokens.length) {
            controller.enqueue(enc.encode(`data: ${JSON.stringify({ response: tokens[i] })}\n\n`));
            i++;
            return;
          }
          controller.enqueue(enc.encode("data: [DONE]\n\n"));
          controller.close();
        },
      });
    },
  };
}

/**
 * @typedef {{ id: string, timestamp: Date, attempts: number, body: unknown }} QueueMessage
 * @typedef {(queue: string, messages: QueueMessage[]) => Promise<{ ack: string[], retry: Array<{ id: string, delaySeconds?: number }> } | null>} QueueDeliver
 */

/**
 * A queue producer that delivers each message straight to the consumer
 * (`deliver`), off the request, retrying up to maxRetries like Cloudflare.
 * `schedule` keeps the delivery alive: workerd passes ctx.waitUntil (a timer
 * left behind by a finished request never fires there); Node needs nothing.
 * @param {string} queue
 * @param {QueueDeliver} deliver
 * @param {{ maxRetries?: number, retryDelayMs?: number, schedule?: (p: Promise<unknown>) => void }} [opts]
 */
export function createQueue(queue, deliver, opts = {}) {
  const maxRetries = opts.maxRetries ?? 3;
  const schedule = opts.schedule ?? ((/** @type {Promise<unknown>} */ p) => void p);
  const sleep = (/** @type {number} */ ms) => new Promise((r) => setTimeout(r, ms));
  /** @param {QueueMessage} first */
  const deliverWithRetries = async (first) => {
    let msg = first;
    for (;;) {
      await sleep(msg.attempts === 1 ? 0 : (opts.retryDelayMs ?? 200));
      let again = false;
      try {
        const res = await deliver(queue, [msg]);
        again = Boolean(res?.retry.some((r) => r.id === msg.id));
      } catch (err) {
        console.error(`queue ${queue}: delivery failed: ${err instanceof Error ? err.message : String(err)}`);
        again = true;
      }
      if (!again || msg.attempts >= maxRetries) return;
      msg = { ...msg, attempts: msg.attempts + 1 };
    }
  };
  /** @param {unknown} body */
  const enqueue = (body) => {
    schedule(deliverWithRetries({ id: crypto.randomUUID(), timestamp: new Date(), attempts: 1, body }));
  };
  return {
    /** @param {unknown} body */
    async send(body) {
      enqueue(body);
    },
    /** @param {Array<{ body: unknown }>} batch */
    async sendBatch(batch) {
      for (const m of batch) enqueue(m.body);
    },
  };
}
