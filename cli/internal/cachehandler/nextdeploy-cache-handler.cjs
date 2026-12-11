// @ts-check
'use strict';

// NextDeploy shared cache for Next.js on several servers (VPS fleet).
//
// Next keeps ISR pages, the data cache (fetch, unstable_cache) and the
// revalidateTag state in each server's own memory and disk. With two servers,
// revalidatePath('/blog') on web-01 leaves web-02 serving the old page until
// its own revalidate timer runs out. This handler keeps all of it in one Redis,
// so every server sees the same pages and the same invalidations.
//
// How it is wired: with `deployment.shared_cache: redis` in nextdeploy.yml,
// `nextdeploy ship` copies this file next to the standalone server.js and adds
// one line before server.js loads Next:
//
//   require('./nextdeploy-cache-handler.cjs').install({ namespace: '<app>' });
//
// install() registers the handler as FetchCache on
// globalThis[Symbol.for('@next/cache-handlers')]. Next's IncrementalCache uses
// that hook whenever next.config sets no cacheHandler. It is the same hook the
// Cloudflare engine uses (shared/nextcompile/runtime_src/nextserver/
// nextserver_driver.mjs), so next.config needs no edits and the app needs no
// extra npm package: the Redis client below is built in.
//
// Each server reads NEXTDEPLOY_REDIS_URL (redis:// or rediss://, with optional
// user:password and /db). Without it install() does nothing and Next keeps
// its default per-server cache, exactly as before.
//
// Source of truth for the copy embedded in the nextdeploy binary
// (cli/internal/cachehandler). What is tested here ships as-is.

const fs = require('node:fs');
const net = require('node:net');
const path = require('node:path');
const tls = require('node:tls');

const REDIS_URL_ENV = 'NEXTDEPLOY_REDIS_URL';
const TIMEOUT_ENV = 'NEXTDEPLOY_CACHE_TIMEOUT_MS';
const DEFAULT_TIMEOUT_MS = 500;
const CONNECT_TIMEOUT_MS = 2000;
const RECONNECT_COOLDOWN_MS = 1000;
const DEFAULT_REDIS_PORT = 6379;
const DEFAULT_TTL_SECONDS = 30 * 24 * 60 * 60;
const TAGS_HEADER = 'x-next-cache-tags';
const CACHE_HANDLERS = Symbol.for('@next/cache-handlers');
const LOG_PREFIX = '[nextdeploy-cache]';

/**
 * @typedef {string | number | null | unknown[]} RespValue
 * A decoded RESP2 reply. Errors are thrown, never returned. An array's items
 * are RespValues too; JSDoc cannot spell a recursive alias, so they are
 * unknown and every reader narrows them.
 */

/**
 * @typedef {object} RedisLike
 * The four calls the handler makes, plus del. The built-in client implements
 * them; tests pass a fake.
 * @property {(key: string) => Promise<string | null>} get
 * @property {(key: string, value: string, ttlSeconds: number) => Promise<unknown>} set
 * @property {(keys: string[]) => Promise<(string | null)[]>} mGet
 * @property {(pairs: [string, string][]) => Promise<unknown>} mSet
 * @property {(key: string) => Promise<unknown>} del
 */

/**
 * @typedef {object} RedisTarget
 * @property {string} host
 * @property {number} port
 * @property {boolean} tls
 * @property {string} username
 * @property {string} password
 * @property {number} db
 */

/**
 * @typedef {object} CacheEntry
 * What is stored under one key.
 * @property {number} lastModified
 * @property {unknown} value
 * @property {string[]} tags
 * @property {unknown} cacheControl
 */

/**
 * @typedef {object} TagState
 * @property {number} expiredAt
 * @property {number} staleAt
 */

const warned = new Set();

/**
 * warnOnce logs a message the first time its id is seen, so an outage does
 * not print one line per request.
 * @param {string} id
 * @param {string} message
 */
function warnOnce(id, message) {
  if (warned.has(id)) {
    return;
  }

  warned.add(id);
  console.warn(`${LOG_PREFIX} ${message}`);
}

/**
 * @param {unknown} err
 * @returns {string}
 */
function errorMessage(err) {
  return err instanceof Error ? err.message : String(err);
}

/**
 * positiveInt reads a positive integer, or returns fallback.
 * @param {string | undefined} raw
 * @param {number} fallback
 * @returns {number}
 */
function positiveInt(raw, fallback) {
  const n = Number(raw);

  return Number.isInteger(n) && n > 0 ? n : fallback;
}

// ---- Redis URL ------------------------------------------------------------

/**
 * parseRedisURL reads redis://[user[:password]@]host[:port][/db] (rediss://
 * for TLS). It throws on anything else, naming the problem but never the
 * password.
 * @param {string} raw
 * @returns {RedisTarget}
 */
function parseRedisURL(raw) {
  /** @type {URL} */
  let url;
  try {
    url = new URL(raw);
  } catch {
    throw new Error(`${REDIS_URL_ENV} is not a URL (want redis://host:6379)`);
  }

  if (url.protocol !== 'redis:' && url.protocol !== 'rediss:') {
    throw new Error(`${REDIS_URL_ENV} must start with redis:// or rediss:// (got ${url.protocol}//)`);
  }

  const host = url.hostname.replace(/^\[(.*)\]$/, '$1');
  if (host === '') {
    throw new Error(`${REDIS_URL_ENV} has no host`);
  }

  const dbText = url.pathname.replace(/^\//, '');
  const db = dbText === '' ? 0 : Number(dbText);
  if (!Number.isInteger(db) || db < 0) {
    throw new Error(`${REDIS_URL_ENV} database must be a number (got /${dbText})`);
  }

  return {
    host,
    port: url.port === '' ? DEFAULT_REDIS_PORT : Number(url.port),
    tls: url.protocol === 'rediss:',
    username: decodeURIComponent(url.username),
    password: decodeURIComponent(url.password),
    db,
  };
}

// ---- RESP2 ----------------------------------------------------------------

/**
 * encodeCommand renders one command as a RESP2 array of bulk strings.
 * @param {string[]} args
 * @returns {Buffer}
 */
function encodeCommand(args) {
  let out = `*${String(args.length)}\r\n`;
  for (const arg of args) {
    out += `$${String(Buffer.byteLength(arg))}\r\n${arg}\r\n`;
  }

  return Buffer.from(out);
}

/** A Redis error reply (-ERR ...). */
class RedisReplyError extends Error {}

/**
 * @typedef {{ value: RespValue | RedisReplyError, next: number }} Parsed
 */

/**
 * parseReply decodes one RESP2 reply starting at offset. It returns null when
 * buf does not hold the whole reply yet.
 * @param {Buffer} buf
 * @param {number} offset
 * @returns {Parsed | null}
 */
function parseReply(buf, offset) {
  if (offset >= buf.length) {
    return null;
  }

  const lineEnd = buf.indexOf('\r\n', offset);
  if (lineEnd === -1) {
    return null;
  }

  const type = String.fromCharCode(buf[offset] ?? 0);
  const line = buf.toString('utf8', offset + 1, lineEnd);
  const next = lineEnd + 2;

  switch (type) {
    case '+':
      return { value: line, next };
    case '-':
      return { value: new RedisReplyError(line), next };
    case ':':
      return { value: Number(line), next };
    case '$':
      return parseBulk(buf, Number(line), next);
    case '*':
      return parseArray(buf, Number(line), next);
    default:
      throw new Error(`unexpected reply type ${JSON.stringify(type)} from Redis`);
  }
}

/**
 * @param {Buffer} buf
 * @param {number} length
 * @param {number} start
 * @returns {Parsed | null}
 */
function parseBulk(buf, length, start) {
  if (length < 0) {
    return { value: null, next: start };
  }

  if (buf.length < start + length + 2) {
    return null;
  }

  return { value: buf.toString('utf8', start, start + length), next: start + length + 2 };
}

/**
 * @param {Buffer} buf
 * @param {number} count
 * @param {number} start
 * @returns {Parsed | null}
 */
function parseArray(buf, count, start) {
  if (count < 0) {
    return { value: null, next: start };
  }

  /** @type {RespValue[]} */
  const items = [];
  let next = start;
  for (let i = 0; i < count; i++) {
    const item = parseReply(buf, next);
    if (item === null) {
      return null;
    }

    if (item.value instanceof RedisReplyError) {
      return { value: item.value, next: item.next };
    }

    items.push(item.value);
    next = item.next;
  }

  return { value: items, next };
}

/**
 * @typedef {object} Pending
 * @property {(value: RespValue) => void} resolve
 * @property {(err: Error) => void} reject
 */

/**
 * RedisClient is a small RESP2 client: one connection, pipelined commands,
 * replies matched in order. It speaks only what the handler needs. On any
 * socket error or timeout it drops the connection and fails what is in
 * flight; the next command reconnects (at most once per second).
 */
class RedisClient {
  /**
   * @param {RedisTarget} target
   * @param {number} timeoutMs
   */
  constructor(target, timeoutMs) {
    this.target = target;
    this.timeoutMs = timeoutMs;
    /** @type {net.Socket | null} */
    this.socket = null;
    /** @type {Pending[]} */
    this.pending = [];
    /** @type {Buffer} */
    this.buffer = Buffer.alloc(0);
    this.lastFailure = 0;
  }

  /** @returns {net.Socket} */
  open() {
    if (this.socket !== null) {
      return this.socket;
    }

    if (Date.now() - this.lastFailure < RECONNECT_COOLDOWN_MS) {
      throw new Error('redis unreachable (retrying shortly)');
    }

    const { host, port } = this.target;
    const socket = this.target.tls
      ? tls.connect({ host, port, servername: net.isIP(host) === 0 ? host : '' })
      : net.connect({ host, port });
    socket.setNoDelay(true);
    socket.setTimeout(CONNECT_TIMEOUT_MS, () => {
      this.fail(socket, new Error(`redis connect to ${host}:${String(port)} timed out`));
    });
    socket.once(this.target.tls ? 'secureConnect' : 'connect', () => {
      socket.setTimeout(0);
    });
    socket.on('data', (chunk) => {
      // setEncoding is never called on this socket, so every chunk is a Buffer.
      this.receive(socket, /** @type {Buffer} */ (chunk));
    });
    socket.on('error', (err) => {
      this.fail(socket, err);
    });
    socket.on('close', () => {
      this.fail(socket, new Error('redis connection closed'));
    });

    this.socket = socket;
    this.buffer = Buffer.alloc(0);
    this.handshake(socket);

    return socket;
  }

  /**
   * handshake queues AUTH and SELECT ahead of any command. Their replies are
   * matched in order like any other; a failure is logged once and the
   * connection dropped, so commands never run unauthenticated.
   * @param {net.Socket} socket
   */
  handshake(socket) {
    /** @type {string[][]} */
    const steps = [];
    const { username, password, db } = this.target;
    if (password !== '') {
      steps.push(username === '' ? ['AUTH', password] : ['AUTH', username, password]);
    }

    if (db !== 0) {
      steps.push(['SELECT', String(db)]);
    }

    for (const step of steps) {
      this.pending.push({
        resolve: () => undefined,
        reject: (err) => {
          warnOnce('handshake', `redis ${step[0] ?? ''} failed: ${err.message}`);
          this.fail(socket, err);
        },
      });
      socket.write(encodeCommand(step));
    }
  }

  /**
   * @param {net.Socket} socket
   * @param {Buffer} chunk
   */
  receive(socket, chunk) {
    this.buffer = this.buffer.length === 0 ? chunk : Buffer.concat([this.buffer, chunk]);
    let offset = 0;
    for (;;) {
      /** @type {Parsed | null} */
      let reply;
      try {
        reply = parseReply(this.buffer, offset);
      } catch (err) {
        this.fail(socket, err instanceof Error ? err : new Error(String(err)));

        return;
      }

      if (reply === null) {
        break;
      }

      offset = reply.next;
      const waiter = this.pending.shift();
      if (waiter === undefined) {
        this.fail(socket, new Error('redis sent a reply nobody asked for'));

        return;
      }

      if (reply.value instanceof RedisReplyError) {
        waiter.reject(reply.value);
      } else {
        waiter.resolve(reply.value);
      }
    }

    this.buffer = this.buffer.subarray(offset);
  }

  /**
   * fail drops socket (if it is still the live one) and rejects everything
   * in flight on it.
   * @param {net.Socket} socket
   * @param {Error} err
   */
  fail(socket, err) {
    if (this.socket !== socket) {
      return;
    }

    this.socket = null;
    this.lastFailure = Date.now();
    const inFlight = this.pending;
    this.pending = [];
    socket.destroy();
    for (const waiter of inFlight) {
      waiter.reject(err);
    }
  }

  /**
   * command sends one command and waits for its reply, at most timeoutMs.
   * A timeout drops the connection: a Redis that stopped answering is not
   * waited on by every later request.
   * @param {string[]} args
   * @returns {Promise<RespValue>}
   */
  command(args) {
    return new Promise((resolve, reject) => {
      /** @type {net.Socket} */
      let socket;
      try {
        socket = this.open();
      } catch (err) {
        reject(err instanceof Error ? err : new Error(String(err)));

        return;
      }

      const timer = setTimeout(() => {
        this.fail(socket, new Error(`redis ${args[0] ?? ''} took over ${String(this.timeoutMs)}ms`));
      }, this.timeoutMs);
      timer.unref();

      this.pending.push({
        resolve: (value) => {
          clearTimeout(timer);
          resolve(value);
        },
        reject: (err) => {
          clearTimeout(timer);
          reject(err);
        },
      });
      socket.write(encodeCommand(args));
    });
  }

  /**
   * @param {string} key
   * @returns {Promise<string | null>}
   */
  async get(key) {
    const value = await this.command(['GET', key]);

    return typeof value === 'string' ? value : null;
  }

  /**
   * @param {string} key
   * @param {string} value
   * @param {number} ttlSeconds
   */
  async set(key, value, ttlSeconds) {
    return this.command(['SET', key, value, 'EX', String(ttlSeconds)]);
  }

  /**
   * @param {string[]} keys
   * @returns {Promise<(string | null)[]>}
   */
  async mGet(keys) {
    const value = await this.command(['MGET', ...keys]);
    if (!Array.isArray(value)) {
      return keys.map(() => null);
    }

    return value.map((item) => (typeof item === 'string' ? item : null));
  }

  /** @param {[string, string][]} pairs */
  async mSet(pairs) {
    return this.command(['MSET', ...pairs.flat()]);
  }

  /** @param {string} key */
  async del(key) {
    return this.command(['DEL', key]);
  }

  /** close ends the connection; used by tests. */
  close() {
    if (this.socket !== null) {
      this.fail(this.socket, new Error('redis client closed'));
    }
  }
}

// ---- encoding -------------------------------------------------------------
// Cached pages hold Buffers (rscData, route bodies) and a Map (segmentData).
// JSON.stringify turns a Buffer into {type:'Buffer',data:[...]} before the
// replacer sees it, so the replacer reads the original value from this[key].

/**
 * @param {unknown} value
 * @returns {string}
 */
function encode(value) {
  return JSON.stringify(
    value,
    /**
     * @this {Record<string, unknown>}
     * @param {string} key
     * @param {unknown} v
     * @returns {unknown}
     */
    function replacer(key, v) {
      const raw = this[key];
      if (Buffer.isBuffer(raw)) {
        return { __nd: 'b', d: raw.toString('base64') };
      }

      if (raw instanceof Map) {
        return { __nd: 'm', d: [...raw.entries()] };
      }

      return v;
    },
  );
}

/**
 * @param {unknown} v
 * @returns {v is { __nd: string, d: unknown }}
 */
function isTagged(v) {
  return typeof v === 'object' && v !== null && '__nd' in v && 'd' in v;
}

/**
 * @param {string} text
 * @returns {unknown}
 */
function decode(text) {
  return JSON.parse(text, (_key, v) => {
    /** @type {unknown} */
    const value = v;
    if (isTagged(value) && value.__nd === 'b' && typeof value.d === 'string') {
      return Buffer.from(value.d, 'base64');
    }

    if (isTagged(value) && value.__nd === 'm' && Array.isArray(value.d)) {
      return new Map(/** @type {[unknown, unknown][]} */ (value.d));
    }

    return value;
  });
}

// ---- tags -----------------------------------------------------------------
// Same rules as Next's own tags manifest (server/lib/incremental-cache/
// tags-manifest.external.js), kept in Redis instead of process memory:
//   expired: invalidated at this time; older entries are gone
//   stale:   older entries are served once more while a fresh render runs

/**
 * tagState folds the expired and stale times of tags. values holds every
 * expired time, then every stale time, in tag order. An expiry still in the
 * future (revalidateTag(tag, { expire })) does not count yet.
 * @param {string[]} tags
 * @param {(string | null)[]} values
 * @param {number} now
 * @returns {TagState}
 */
function tagState(tags, values, now) {
  let expiredAt = 0;
  let staleAt = 0;
  tags.forEach((_tag, i) => {
    const expired = Number(values[i] ?? 0) || 0;
    const stale = Number(values[tags.length + i] ?? 0) || 0;
    if (expired > 0 && expired <= now && expired > expiredAt) {
      expiredAt = expired;
    }

    if (stale > staleAt) {
      staleAt = stale;
    }
  });

  return { expiredAt, staleAt };
}

/**
 * @param {unknown} v
 * @returns {Record<string, unknown> | null}
 */
function asRecord(v) {
  return typeof v === 'object' && v !== null ? /** @type {Record<string, unknown>} */ (v) : null;
}

/**
 * @param {unknown} v
 * @returns {string[]}
 */
function stringList(v) {
  return Array.isArray(v) ? v.filter((t) => typeof t === 'string') : [];
}

/**
 * entryTags is every tag that can invalidate entry on this read: its own,
 * the caller's tags and the caller's soft (implicit path) tags.
 * @param {CacheEntry} entry
 * @param {unknown} ctx
 * @returns {string[]}
 */
function entryTags(entry, ctx) {
  const c = asRecord(ctx);

  return [...new Set([...entry.tags, ...stringList(c?.['tags']), ...stringList(c?.['softTags'])])];
}

/**
 * tagsOf is the tags a new entry carries: the caller's, the page's
 * x-next-cache-tags header (revalidatePath) and a fetch entry's own.
 * @param {unknown} value
 * @param {unknown} ctx
 * @returns {string[]}
 */
function tagsOf(value, ctx) {
  const out = new Set(stringList(asRecord(ctx)?.['tags']));
  const v = asRecord(value);
  const header = asRecord(v?.['headers'])?.[TAGS_HEADER];
  if (typeof header === 'string') {
    for (const tag of header.split(',')) {
      if (tag !== '') {
        out.add(tag);
      }
    }
  }

  for (const tag of stringList(v?.['tags'])) {
    out.add(tag);
  }

  return [...out];
}

/**
 * ttlOf is how long Redis keeps an entry: cacheControl.expire, else 30 days.
 * @param {unknown} cacheControl
 * @returns {number}
 */
function ttlOf(cacheControl) {
  const expire = asRecord(cacheControl)?.['expire'];
  if (typeof expire === 'number' && Number.isFinite(expire) && expire > 0) {
    return Math.max(1, Math.ceil(expire));
  }

  return DEFAULT_TTL_SECONDS;
}

/**
 * @param {string} text
 * @returns {CacheEntry | null}
 */
function decodeEntry(text) {
  const raw = asRecord(decode(text));
  if (raw === null || typeof raw['lastModified'] !== 'number') {
    return null;
  }

  return {
    lastModified: raw['lastModified'],
    value: raw['value'],
    tags: stringList(raw['tags']),
    cacheControl: raw['cacheControl'],
  };
}

/**
 * readBuildId reads <distDir>/BUILD_ID next to serverDistDir (<distDir>/server).
 * @param {unknown} serverDistDir
 * @returns {string}
 */
function readBuildId(serverDistDir) {
  if (typeof serverDistDir !== 'string' || serverDistDir === '') {
    return '';
  }

  try {
    return fs.readFileSync(path.join(serverDistDir, '..', 'BUILD_ID'), 'utf8').trim();
  } catch {
    return '';
  }
}

// ---- the handler ----------------------------------------------------------

/** settings install() sets for every handler this process creates. */
const settings = {
  namespace: '',
  timeoutMs: positiveInt(process.env[TIMEOUT_ENV], DEFAULT_TIMEOUT_MS),
};

/** @type {RedisLike | null} */
let sharedClient = null;

/**
 * defaultClient is this process's one connection, built from
 * NEXTDEPLOY_REDIS_URL on first use. null when the variable is unset.
 * @returns {RedisLike | null}
 */
function defaultClient() {
  const url = process.env[REDIS_URL_ENV] ?? '';
  if (url === '') {
    return null;
  }

  if (sharedClient !== null) {
    return sharedClient;
  }

  sharedClient = new RedisClient(parseRedisURL(url), settings.timeoutMs);

  return sharedClient;
}

/**
 * MAX_PENDING_TAG_WRITES bounds the tag writes kept for retry while Redis is
 * unreachable. Past it the oldest are dropped (and logged): those tags then
 * only reach the other servers when their entries expire.
 */
const MAX_PENDING_TAG_WRITES = 10_000;

/**
 * pendingTagWrites holds, per client, the tag writes (Redis key -> time) a
 * revalidateTag could not deliver. Next 16 logs a failed revalidateTag but
 * still answers the request 200, so nobody retries it; the handler does, on
 * the next request that reaches Redis.
 * @type {WeakMap<RedisLike, Map<string, string>>}
 */
const pendingTagWrites = new WeakMap();

/**
 * @param {RedisLike} client
 * @returns {Map<string, string>}
 */
function pendingFor(client) {
  let pending = pendingTagWrites.get(client);
  if (pending === undefined) {
    pending = new Map();
    pendingTagWrites.set(client, pending);
  }

  return pending;
}

/**
 * rememberTagWrites keeps pairs for retry. For a key written twice the later
 * time wins, as it would in Redis.
 * @param {Map<string, string>} pending
 * @param {[string, string][]} pairs
 */
function rememberTagWrites(pending, pairs) {
  for (const [key, value] of pairs) {
    const previous = pending.get(key);
    if (previous === undefined || Number(value) >= Number(previous)) {
      pending.delete(key);
      pending.set(key, value);
    }
  }

  let dropped = 0;
  for (const key of pending.keys()) {
    if (pending.size <= MAX_PENDING_TAG_WRITES) {
      break;
    }

    pending.delete(key);
    dropped++;
  }

  if (dropped > 0) {
    warnOnce('pending', `dropped ${String(dropped)} tag invalidation(s) waiting for Redis; those pages refresh when they expire`);
  }
}

/**
 * forgetDelivered removes the pairs that were written, unless a newer
 * revalidate replaced them meanwhile.
 * @param {Map<string, string>} pending
 * @param {[string, string][]} pairs
 */
function forgetDelivered(pending, pairs) {
  for (const [key, value] of pairs) {
    if (pending.get(key) === value) {
      pending.delete(key);
    }
  }
}

/**
 * prefixFor is the key prefix: "nd" plus the app's namespace, so two apps
 * on one Redis never share pages or tags.
 * @param {string} namespace
 * @returns {string}
 */
function prefixFor(namespace) {
  return namespace === '' ? 'nd' : `nd:${namespace}`;
}

/**
 * NextDeployCacheHandler implements Next's incremental cache handler
 * (get, set, revalidateTag, resetRequestCache) over one shared Redis.
 */
class NextDeployCacheHandler {
  /**
   * Next passes ctx (serverDistDir among others). client and namespace are
   * for tests.
   * @param {unknown} [ctx]
   * @param {RedisLike | null} [client]
   * @param {string} [namespace]
   */
  constructor(ctx, client, namespace) {
    const c = asRecord(ctx);
    this.client = client === undefined ? defaultClient() : client;
    this.prefix = prefixFor(namespace ?? settings.namespace);
    // Entries are per build: a new release must not serve pages rendered by
    // the old code. Tags are shared across builds, so an invalidation made
    // during a rollout reaches both releases.
    const buildId = typeof c?.['buildId'] === 'string' ? c['buildId'] : readBuildId(c?.['serverDistDir']);
    this.build = buildId === '' ? 'nobuild' : buildId;
  }

  /**
   * @param {string} cacheKey
   * @returns {string}
   */
  entryKey(cacheKey) {
    return `${this.prefix}:${this.build}:${cacheKey}`;
  }

  /**
   * @param {'expired' | 'stale'} field
   * @param {string} tag
   * @returns {string}
   */
  tagKey(field, tag) {
    return `${this.prefix}:tag:${field}:${tag}`;
  }

  /**
   * get returns the entry, null when there is none or it was invalidated,
   * and lastModified -1 (Next's "revalidate now") when it is stale. A Redis
   * that is down is a miss: Next renders fresh instead of failing.
   * @param {string} cacheKey
   * @param {unknown} [ctx]
   */
  async get(cacheKey, ctx) {
    if (this.client === null) {
      return null;
    }

    try {
      await this.retryTagWrites();
      const raw = await this.client.get(this.entryKey(cacheKey));
      if (raw === null) {
        return null;
      }

      const entry = decodeEntry(raw);
      if (entry === null) {
        return null;
      }

      const tags = entryTags(entry, ctx);
      if (tags.length > 0) {
        const keys = [...tags.map((t) => this.tagKey('expired', t)), ...tags.map((t) => this.tagKey('stale', t))];
        const state = tagState(tags, await this.client.mGet(keys), Date.now());
        if (state.expiredAt > entry.lastModified) {
          return null;
        }

        if (state.staleAt > entry.lastModified) {
          return { lastModified: -1, value: entry.value, cacheControl: entry.cacheControl };
        }
      }

      return { lastModified: entry.lastModified, value: entry.value, cacheControl: entry.cacheControl };
    } catch (err) {
      warnOnce('get', `read failed, rendering without the shared cache: ${errorMessage(err)}`);

      return null;
    }
  }

  /**
   * set stores value for every server. A failed write only means the next
   * request renders again, so it is logged, not thrown.
   * @param {string} cacheKey
   * @param {unknown} value
   * @param {unknown} [ctx]
   */
  async set(cacheKey, value, ctx) {
    if (this.client === null) {
      return;
    }

    try {
      if (value === null || value === undefined) {
        await this.client.del(this.entryKey(cacheKey));

        return;
      }

      const c = asRecord(ctx);
      const cacheControl = c?.['fetchCache'] === true ? undefined : c?.['cacheControl'];
      /** @type {CacheEntry} */
      const entry = { lastModified: Date.now(), value, tags: tagsOf(value, ctx), cacheControl };
      await this.client.set(this.entryKey(cacheKey), encode(entry), ttlOf(cacheControl));
    } catch (err) {
      warnOnce('set', `write failed, page not shared: ${errorMessage(err)}`);
    }
  }

  /**
   * retryTagWrites delivers the tag writes an earlier revalidateTag could not.
   * A failure leaves them pending for the next request.
   */
  async retryTagWrites() {
    if (this.client === null) {
      return;
    }

    const pending = pendingFor(this.client);
    if (pending.size === 0) {
      return;
    }

    /** @type {[string, string][]} */
    const pairs = [...pending.entries()];
    await this.client.mSet(pairs);
    forgetDelivered(pending, pairs);
    console.warn(`${LOG_PREFIX} delivered ${String(pairs.length)} tag invalidation(s) that waited for Redis`);
  }

  /**
   * revalidateTag marks tags stale (with durations) or expired (without),
   * for every server. A failure throws, so Next logs it, and the writes are
   * kept and retried on the next request that reaches Redis: Next 16 still
   * answers the request that revalidated, so nobody else would retry it.
   * @param {string | string[]} tags
   * @param {{ expire?: number }} [durations]
   */
  async revalidateTag(tags, durations) {
    const list = typeof tags === 'string' ? [tags] : tags;
    if (list.length === 0 || this.client === null) {
      return;
    }

    const now = Date.now();
    /** @type {[string, string][]} */
    const pairs = [];
    for (const tag of list) {
      if (durations === undefined) {
        pairs.push([this.tagKey('expired', tag), String(now)]);
        continue;
      }

      pairs.push([this.tagKey('stale', tag), String(now)]);
      if (durations.expire !== undefined) {
        pairs.push([this.tagKey('expired', tag), String(now + durations.expire * 1000)]);
      }
    }

    const pending = pendingFor(this.client);
    rememberTagWrites(pending, pairs);
    /** @type {[string, string][]} */
    const all = [...pending.entries()];
    await this.client.mSet(all);
    forgetDelivered(pending, all);
  }

  resetRequestCache() {
    // Nothing is cached per request: every read goes to Redis.
  }
}

/**
 * @typedef {object} UseCacheEntry
 * What Next's "use cache" hands a cacheHandlers handler, and gets back.
 * @property {ReadableStream<Uint8Array>} value
 * @property {string[]} tags
 * @property {number} stale
 * @property {number} timestamp
 * @property {number} expire
 * @property {number} revalidate
 */

/**
 * @typedef {object} StoredUseCacheEntry
 * A "use cache" entry as stored in Redis: the value's bytes in base64.
 * @property {string} bytes
 * @property {string[]} tags
 * @property {number} stale
 * @property {number} timestamp
 * @property {number} expire
 * @property {number} revalidate
 */

/**
 * readStream reads a value stream to the end.
 * @param {ReadableStream<Uint8Array>} stream
 * @returns {Promise<Buffer>}
 */
async function readStream(stream) {
  const reader = stream.getReader();
  /** @type {Buffer[]} */
  const chunks = [];
  for (;;) {
    const { done, value } = await reader.read();
    if (done) {
      break;
    }

    chunks.push(Buffer.from(value));
  }

  return Buffer.concat(chunks);
}

/**
 * streamOf is a new one-chunk stream over bytes: Next reads each returned
 * value once.
 * @param {Buffer} bytes
 * @returns {ReadableStream<Uint8Array>}
 */
function streamOf(bytes) {
  return new ReadableStream({
    start(controller) {
      controller.enqueue(new Uint8Array(bytes));
      controller.close();
    },
  });
}

/**
 * @param {string} text
 * @returns {StoredUseCacheEntry | null}
 */
function decodeUseCacheEntry(text) {
  /** @type {unknown} */
  let parsed;
  try {
    parsed = JSON.parse(text);
  } catch {
    return null;
  }

  const raw = asRecord(parsed);
  if (raw === null || typeof raw['bytes'] !== 'string' || typeof raw['timestamp'] !== 'number') {
    return null;
  }

  const num = (/** @type {unknown} */ v) => (typeof v === 'number' ? v : 0);

  return {
    bytes: raw['bytes'],
    tags: stringList(raw['tags']),
    stale: num(raw['stale']),
    timestamp: raw['timestamp'],
    expire: num(raw['expire']),
    revalidate: num(raw['revalidate']),
  };
}

/**
 * useCacheTTL is how long Redis keeps an entry: Next's expire (seconds),
 * within 1 second and DEFAULT_TTL_SECONDS. Next never deletes entries itself.
 * @param {number} expire
 * @returns {number}
 */
function useCacheTTL(expire) {
  if (!Number.isFinite(expire) || expire <= 0) {
    return DEFAULT_TTL_SECONDS;
  }

  return Math.max(1, Math.min(Math.ceil(expire), DEFAULT_TTL_SECONDS));
}

/**
 * NextDeployUseCacheHandler implements Next 16's cacheHandlers interface
 * (the "use cache" directive) over the same Redis, keys and tags as the
 * FetchCache handler: a revalidateTag or updateTag on one server expires the
 * entry on all of them, whichever handler stored it.
 */
class NextDeployUseCacheHandler {
  /**
   * @param {RedisLike | null} [client]
   * @param {string} [namespace]
   * @param {string} [buildId]
   */
  constructor(client, namespace, buildId) {
    this.client = client === undefined ? defaultClient() : client;
    // Tag keys and the retry of undelivered tag writes are the FetchCache
    // handler's own, so both handlers see one set of invalidations.
    this.tagHandler = new NextDeployCacheHandler({ buildId: buildId ?? '' }, this.client, namespace);
    /**
     * Sets in flight in this process, so a get for the same key waits for
     * them (Next's contract). Each is removed when it settles.
     * @type {Map<string, Promise<void>>}
     */
    this.inFlight = new Map();
  }

  /**
   * @param {string} cacheKey
   * @returns {string}
   */
  entryKey(cacheKey) {
    return this.tagHandler.entryKey(`use-cache:${cacheKey}`);
  }

  /**
   * get returns the entry, undefined when there is none or a tag (its own or
   * a soft tag) expired after it was stored, and revalidate -1 when a tag is
   * stale (serve once, refresh in the background). A Redis that is down is a
   * miss.
   * @param {string} cacheKey
   * @param {string[]} softTags
   * @returns {Promise<UseCacheEntry | undefined>}
   */
  async get(cacheKey, softTags) {
    await this.inFlight.get(cacheKey);
    if (this.client === null) {
      return undefined;
    }

    try {
      await this.tagHandler.retryTagWrites();
      const raw = await this.client.get(this.entryKey(cacheKey));
      const stored = raw === null ? null : decodeUseCacheEntry(raw);
      if (stored === null) {
        return undefined;
      }

      let revalidate = stored.revalidate;
      const tags = [...stored.tags, ...softTags];
      if (tags.length > 0) {
        const t = this.tagHandler;
        const keys = [...tags.map((tag) => t.tagKey('expired', tag)), ...tags.map((tag) => t.tagKey('stale', tag))];
        const state = tagState(tags, await this.client.mGet(keys), Date.now());
        if (state.expiredAt > stored.timestamp) {
          return undefined;
        }

        if (state.staleAt > stored.timestamp) {
          revalidate = -1;
        }
      }

      return {
        value: streamOf(Buffer.from(stored.bytes, 'base64')),
        tags: stored.tags,
        stale: stored.stale,
        timestamp: stored.timestamp,
        expire: stored.expire,
        revalidate,
      };
    } catch (err) {
      warnOnce('use-cache-get', `"use cache" read failed, rendering without the shared cache: ${errorMessage(err)}`);

      return undefined;
    }
  }

  /**
   * set stores the entry once its value is complete. A failed write only
   * means the next request computes it again, so it is logged, not thrown.
   * @param {string} cacheKey
   * @param {Promise<UseCacheEntry>} pendingEntry
   */
  async set(cacheKey, pendingEntry) {
    const done = this.store(cacheKey, pendingEntry);
    this.inFlight.set(cacheKey, done);
    try {
      await done;
    } finally {
      if (this.inFlight.get(cacheKey) === done) {
        this.inFlight.delete(cacheKey);
      }
    }
  }

  /**
   * @param {string} cacheKey
   * @param {Promise<UseCacheEntry>} pendingEntry
   */
  async store(cacheKey, pendingEntry) {
    try {
      const entry = await pendingEntry;
      const bytes = await readStream(entry.value);
      if (this.client === null) {
        return;
      }

      /** @type {StoredUseCacheEntry} */
      const stored = {
        bytes: bytes.toString('base64'),
        tags: entry.tags,
        stale: entry.stale,
        timestamp: entry.timestamp,
        expire: entry.expire,
        revalidate: entry.revalidate,
      };
      await this.client.set(this.entryKey(cacheKey), JSON.stringify(stored), useCacheTTL(entry.expire));
    } catch (err) {
      warnOnce('use-cache-set', `"use cache" write failed, entry not shared: ${errorMessage(err)}`);
    }
  }

  /** refreshTags has nothing to do: every get reads the tags from Redis. */
  async refreshTags() {
    // Intentionally empty.
  }

  /**
   * getExpiration returns Infinity: Next then passes the soft tags to get,
   * which checks them against Redis with the entry's own tags. (Next passes
   * the tags; they are not needed here.)
   * @returns {Promise<number>}
   */
  getExpiration() {
    return Promise.resolve(Infinity);
  }

  /**
   * updateTags is revalidateTag for "use cache" entries: the same tag keys,
   * the same retry when Redis is down.
   * @param {string[]} tags
   * @param {{ expire?: number }} [durations]
   */
  async updateTags(tags, durations) {
    await this.tagHandler.revalidateTag(tags, durations);
  }

  /**
   * expireTags is Next 15's name for updateTags without durations: the tags
   * expire now.
   * @param {...string} tags
   */
  async expireTags(...tags) {
    await this.tagHandler.revalidateTag(tags);
  }

  /**
   * receiveExpiredTags is Next 15's older hook for tags expired elsewhere.
   * Every get reads the tags from Redis, so there is nothing to do.
   */
  async receiveExpiredTags() {
    // Intentionally empty.
  }
}

/**
 * serverBuildId is the build id of the standalone server this file sits in
 * (server.js and .next/ are its neighbours).
 * @returns {string}
 */
function serverBuildId() {
  return readBuildId(path.join(__dirname, '.next', 'server'));
}

/**
 * install registers the handler as Next's global FetchCache, unless
 * NEXTDEPLOY_REDIS_URL is unset (then Next keeps its per-server cache) or
 * something else already registered one. It returns whether it registered.
 * @param {{ namespace?: string }} [options]
 * @returns {boolean}
 */
function install(options) {
  const url = process.env[REDIS_URL_ENV] ?? '';
  if (url === '') {
    console.warn(
      `${LOG_PREFIX} ${REDIS_URL_ENV} is not set: this server keeps its own cache. ` +
        `Run \`nextdeploy secrets set --all ${REDIS_URL_ENV}=redis://<private-ip>:6379\`.`,
    );

    return false;
  }

  try {
    parseRedisURL(url);
  } catch (err) {
    console.error(`${LOG_PREFIX} ${errorMessage(err)}; this server keeps its own cache.`);

    return false;
  }

  settings.namespace = options?.namespace ?? '';
  /** @type {unknown} */
  const existing = Reflect.get(globalThis, CACHE_HANDLERS);
  let handlers = asRecord(existing);
  if (handlers === null) {
    handlers = {};
    Reflect.set(globalThis, CACHE_HANDLERS, handlers);
  }

  // "use cache" (cacheHandlers): one instance serves the default and remote
  // kinds. Next 15 reads the same keys and calls expireTags instead of
  // updateTags; the handler has both.
  if (handlers['DefaultCache'] === undefined || handlers['RemoteCache'] === undefined) {
    const useCache = new NextDeployUseCacheHandler(undefined, settings.namespace, serverBuildId());
    handlers['DefaultCache'] ??= useCache;
    handlers['RemoteCache'] ??= useCache;
  }

  if (handlers['FetchCache'] !== undefined) {
    return false;
  }

  handlers['FetchCache'] = NextDeployCacheHandler;

  return true;
}

module.exports = {
  NextDeployCacheHandler,
  NextDeployUseCacheHandler,
  RedisClient,
  install,
  encode,
  decode,
  tagState,
  parseRedisURL,
  parseReply,
  encodeCommand,
  REDIS_URL_ENV,
};
