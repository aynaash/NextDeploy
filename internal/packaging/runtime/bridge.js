// @ts-check
'use strict';

// bridge.js is the AWS Lambda entry point (handler "bridge.handler", runtime
// nodejs26.x). It starts Next's standalone server.js as a child process and
// proxies every Function URL invocation to it over loopback HTTP.
//
// Source of truth for the copy embedded in the Go binary
// (internal/packaging/serverless_packager.go). What is tested here ships as-is.

const fs = require('node:fs');
const http = require('node:http');
const net = require('node:net');
const path = require('node:path');
const nodeCrypto = require('node:crypto');
const { spawn } = require('node:child_process');
const { setTimeout: sleep } = require('node:timers/promises');

/**
 * @typedef {object} LambdaHttpEvent
 * One Lambda HTTP invocation. Function URLs and API Gateway HTTP APIs send
 * payload format 2.0; API Gateway REST APIs send 1.0. NextDeploy deploys a
 * Function URL behind CloudFront, so 2.0 is the production shape.
 * @property {string} [version] "2.0" for payload format 2.0.
 * @property {string} [rawPath] 2.0: the request path.
 * @property {string} [rawQueryString] 2.0: the query string without "?".
 * @property {string[] | null} [cookies] 2.0: request cookies. 2.0 moves the Cookie header here.
 * @property {Record<string, string | undefined> | null} [headers]
 * @property {Record<string, string[] | undefined> | null} [multiValueHeaders] 1.0 only.
 * @property {string} [httpMethod] 1.0 only.
 * @property {string} [path] 1.0 only.
 * @property {Record<string, string | undefined> | null} [queryStringParameters] 1.0 (decoded values).
 * @property {Record<string, string[] | undefined> | null} [multiValueQueryStringParameters] 1.0 (decoded values).
 * @property {{ http?: { method?: string }, authorizer?: { iam?: object | null } | null }} [requestContext]
 * @property {string | null} [body]
 * @property {boolean} [isBase64Encoded]
 */

/**
 * @typedef {object} LambdaHttpResult
 * @property {number} statusCode
 * @property {Record<string, string>} headers
 * @property {Record<string, string[]>} [multiValueHeaders] 1.0 responses: Set-Cookie lives here.
 * @property {string[]} [cookies] 2.0 responses: Set-Cookie lives here.
 * @property {string} body
 * @property {boolean} isBase64Encoded
 */

/** @typedef {Record<string, string>} SecretMap */

/** @typedef {Pick<import('@aws-sdk/client-sqs').SQSClient, 'send'>} SqsSender */

const SERVER_HOST = '127.0.0.1';
const SERVER_PORT = 3000;
const SERVER_PATH = path.join(__dirname, 'server.js');
const DEFAULT_EXTENSION_PORT = 2773;
const EXTENSION_TIMEOUT_MS = 1000;
const SERVER_READY_DEADLINE_MS = 10_000;
const SERVER_PROBE_INTERVAL_MS = 100;
const SERVER_PROBE_TIMEOUT_MS = 500;
const REVALIDATE_PATH = '/_nextdeploy/revalidate';
const REVALIDATION_SECRET_KEY = 'ND_REVALIDATION_SECRET';
const MIN_REVALIDATION_SECRET_LENGTH = 16;
const MAX_REVALIDATE_FIELD_LENGTH = 1024;
// CloudFront adds this header (value ND_ORIGIN_SECRET, per app and
// environment) to every request it sends to the Function URL, whose auth type
// is NONE. Requests without it did not come through CloudFront and are
// refused, so the CDN, its cache policy and its security headers cannot be
// bypassed. The header is removed before Next sees the request.
const ORIGIN_SECRET_HEADER = 'x-nextdeploy-origin-secret';
const ORIGIN_SECRET_ENV = 'ND_ORIGIN_SECRET';
// CloudFront sets this to the visitor's "ip:port" (the Managed-
// AllViewerExceptHostHeader origin request policy forwards it with the other
// viewer location headers). X-Forwarded-For is rebuilt from it alone: a
// client can pre-fill X-Forwarded-For and X-Real-IP, and CloudFront only
// appends to them.
const VIEWER_ADDRESS_HEADER = 'cloudfront-viewer-address';
const CLIENT_IP_HEADERS = new Set(['x-forwarded-for', 'x-real-ip']);
// Next writes its image and fetch caches under .next/cache. The code
// directory is read-only on Lambda, so the zip links .next/cache to this
// directory (internal/packaging/serverless_packager.go), which the bridge
// creates before server.js starts.
const NEXT_CACHE_DIR = '/tmp/nextdeploy-next-cache';
// A BUFFERED Function URL response (headers plus base64 body, as JSON) is
// capped at 6 MB. Past it Lambda fails the invocation and CloudFront answers
// an opaque 502; the bridge answers a 502 that names the cause instead.
const MAX_RESPONSE_BYTES = 6 * 1024 * 1024;
// The revalidation queue is FIFO (cli/internal/serverless/aws/sqs.go). SQS
// rejects a FIFO SendMessage without a MessageGroupId. Content-based
// deduplication is on, so no deduplication id is needed.
const REVALIDATE_MESSAGE_GROUP = 'nextdeploy-revalidate';

// Hop-by-hop headers describe one connection, not the message (RFC 9110
// section 7.6.1). They must not be copied across the proxy in either direction.
const HOP_BY_HOP = new Set([
    'connection', 'keep-alive', 'proxy-connection', 'te', 'trailer',
    'transfer-encoding', 'upgrade',
]);

/** Thrown when secrets mode needs secrets and they could not be loaded. */
class SecretsError extends Error {
    /**
     * @param {string} code machine-readable reason
     * @param {string} message fixed remedy text. Never secret bytes.
     */
    constructor(code, message) {
        super(message);
        this.name = 'SecretsError';
        this.code = code;
    }
}

/** Thrown when server.js exits or never starts listening. */
class ServerStartError extends Error {
    /** @param {string} message */
    constructor(message) {
        super(message);
        this.name = 'ServerStartError';
    }
}

/**
 * Reads an env var, treating the empty string as unset.
 * @param {NodeJS.ProcessEnv} env
 * @param {string} key
 * @returns {string | undefined}
 */
const envValue = (env, key) => {
    const value = env[key];
    return value === undefined || value === '' ? undefined : value;
};

/**
 * Port of the AWS Parameters and Secrets Lambda Extension. The extension reads
 * PARAMETERS_SECRETS_EXTENSION_HTTP_PORT too, so honouring it keeps both sides
 * on the same port when a user changes it.
 * @param {NodeJS.ProcessEnv} env
 * @returns {number}
 */
const extensionPort = (env) => {
    const raw = envValue(env, 'PARAMETERS_SECRETS_EXTENSION_HTTP_PORT');
    if (raw === undefined) return DEFAULT_EXTENSION_PORT;
    const port = Number(raw);
    return Number.isInteger(port) && port > 0 && port < 65536 ? port : DEFAULT_EXTENSION_PORT;
};

/**
 * Validates the parsed SecretString and turns it into env entries.
 * Error messages name keys (env var names) but never values.
 * @param {unknown} parsed
 * @returns {SecretMap}
 */
const toSecretMap = (parsed) => {
    if (typeof parsed !== 'object' || parsed === null || Array.isArray(parsed)) {
        throw new SecretsError('not-object', 'SecretString must be a JSON object of key/value pairs.');
    }
    /** @type {SecretMap} */
    const secrets = {};
    for (const [key, value] of Object.entries(parsed)) {
        if (key === '' || key.includes('=') || key.includes('\0')) {
            throw new SecretsError('bad-key', 'A secret key is empty or contains "=" or a NUL byte; it cannot be an environment variable name.');
        }
        let text;
        if (typeof value === 'string') text = value;
        else if (typeof value === 'number' || typeof value === 'boolean') text = String(value);
        else throw new SecretsError('bad-value', `Secret "${key}" must be a string, number or boolean, not an object, array or null.`);
        if (text.includes('\0')) {
            throw new SecretsError('bad-value', `Secret "${key}" contains a NUL byte, which an environment variable cannot hold.`);
        }
        secrets[key] = text;
    }
    if (Object.keys(secrets).length === 0) {
        throw new SecretsError('empty', 'The secret blob is an empty JSON object.');
    }
    return secrets;
};

/**
 * Loads the app's secrets from the AWS Parameters and Secrets Lambda Extension.
 *
 * Mode signal from the Go deploy side (cli/internal/serverless/aws/lambda.go):
 * - ND_SECRET_NAME unset: the app has no secrets; resolves {}.
 * - ND_SECRETS_MODE=env: secrets were baked into Lambda env vars (insecure
 *   opt-in fallback) and are already in process.env; resolves {}.
 * - otherwise: secrets live in Secrets Manager behind the extension on
 *   localhost. Any failure rejects with SecretsError so the caller can refuse
 *   to start the app (fail hard).
 *
 * Nothing logged or thrown here contains response bytes: a JSON.parse message
 * can echo the secret blob, so those messages are dropped.
 * @param {{ env?: NodeJS.ProcessEnv, log?: (msg: string) => void }} [opts]
 * @returns {Promise<SecretMap>}
 */
const fetchSecrets = async (opts = {}) => {
    const env = opts.env ?? process.env;
    const log = opts.log ?? ((msg) => { console.log(msg); });
    const secretName = envValue(env, 'ND_SECRET_NAME');
    if (secretName === undefined) return {};
    if (env['ND_SECRETS_MODE'] === 'env') {
        log('[bridge] ND_SECRETS_MODE=env: secrets are already in process.env, skipping the extension fetch');
        return {};
    }

    log('[bridge] Fetching secrets from the AWS Parameters and Secrets Lambda Extension...');
    const body = await new Promise(/** @param {(body: string) => void} resolve @param {(err: SecretsError) => void} reject */ (resolve, reject) => {
        const req = http.get({
            hostname: 'localhost',
            port: extensionPort(env),
            path: '/secretsmanager/get?secretId=' + encodeURIComponent(secretName),
            headers: { 'X-Aws-Parameters-Secrets-Token': env['AWS_SESSION_TOKEN'] ?? '' },
            timeout: EXTENSION_TIMEOUT_MS,
        }, (res) => {
            if (res.statusCode !== 200) {
                res.resume();
                reject(new SecretsError('http-status', `The extension answered HTTP ${String(res.statusCode)}. Check IAM (secretsmanager:GetSecretValue) and that the secret exists.`));
                return;
            }
            /** @type {Buffer[]} */
            const chunks = [];
            res.on('data', (/** @type {Buffer} */ chunk) => { chunks.push(chunk); });
            res.on('end', () => { resolve(Buffer.concat(chunks).toString('utf8')); });
            res.on('error', () => { reject(new SecretsError('unreachable', 'The extension response was cut off.')); });
        });
        req.on('error', (err) => {
            const code = 'code' in err && typeof err.code === 'string' ? err.code : err.name;
            reject(new SecretsError('unreachable', `The Secrets Extension is unreachable (${code}). Check that the extension layer is attached.`));
        });
        req.on('timeout', () => {
            reject(new SecretsError('timeout', 'The Secrets Extension request timed out.'));
            req.destroy();
        });
    });

    /** @type {unknown} */
    let envelope;
    try {
        envelope = JSON.parse(body);
    } catch {
        throw new SecretsError('bad-envelope', 'The extension response was not valid JSON. Check the Secrets Extension layer.');
    }
    const secretString = typeof envelope === 'object' && envelope !== null && 'SecretString' in envelope ? envelope.SecretString : undefined;
    if (typeof secretString !== 'string' || secretString === '') {
        throw new SecretsError('bad-envelope', 'The extension returned an envelope without SecretString. Check the Secrets Extension layer.');
    }
    /** @type {unknown} */
    let parsed;
    try {
        parsed = JSON.parse(secretString);
    } catch {
        throw new SecretsError('bad-json', 'SecretString is not valid JSON. The blob in Secrets Manager must be a JSON object of key/value pairs.');
    }
    const secrets = toSecretMap(parsed);
    log(`[bridge] Fetched ${String(Object.keys(secrets).length)} secrets from the extension`);
    return secrets;
};

/**
 * One TCP connect attempt. Resolves true when something accepts on the port.
 * @param {string} host
 * @param {number} port
 * @param {number} timeoutMs
 * @returns {Promise<boolean>}
 */
const probeOnce = (host, port, timeoutMs) => new Promise((resolve) => {
    const socket = net.connect({ host, port });
    const done = (/** @type {boolean} */ ok) => {
        socket.destroy();
        resolve(ok);
    };
    socket.setTimeout(timeoutMs, () => { done(false); });
    socket.once('connect', () => { done(true); });
    socket.once('error', () => { done(false); });
});

/**
 * Waits until server.js accepts TCP connections. A TCP accept is enough: Next's
 * standalone server queues requests that arrive while it finishes booting, and
 * a connect probe does not render a page on every cold start.
 *
 * Rejects with ServerStartError as soon as isAlive() turns false (server.js
 * crashed or exited) or after deadlineMs, so a broken start never hangs an
 * invocation until the Lambda timeout.
 *
 * opts.now replaces the clock (tests pass a fake one, so the number of polls
 * doesn't depend on how fast the machine is).
 * @param {{ host?: string, port?: number, deadlineMs?: number, intervalMs?: number, probeTimeoutMs?: number, isAlive?: () => boolean, now?: () => number }} [opts]
 * @returns {Promise<void>}
 */
const waitForServer = async (opts = {}) => {
    const host = opts.host ?? SERVER_HOST;
    const port = opts.port ?? SERVER_PORT;
    const now = opts.now ?? Date.now;
    const deadline = now() + (opts.deadlineMs ?? SERVER_READY_DEADLINE_MS);
    const intervalMs = opts.intervalMs ?? SERVER_PROBE_INTERVAL_MS;
    const probeTimeoutMs = opts.probeTimeoutMs ?? SERVER_PROBE_TIMEOUT_MS;
    const isAlive = opts.isAlive ?? (() => true);
    for (;;) {
        if (!isAlive()) throw new ServerStartError('server.js exited before it started listening');
        const remaining = deadline - now();
        if (await probeOnce(host, port, Math.max(1, Math.min(probeTimeoutMs, remaining)))) return;
        if (!isAlive()) throw new ServerStartError('server.js exited before it started listening');
        if (now() + intervalMs >= deadline) {
            throw new ServerStartError(`server.js did not accept connections on ${host}:${String(port)} in time`);
        }
        await sleep(intervalMs);
    }
};

/** @type {SecretMap} */
let startupSecrets = {};

/**
 * @typedef {object} StartDeps
 * @property {() => Promise<SecretMap>} fetchSecrets
 * @property {(env: NodeJS.ProcessEnv) => import('node:child_process').ChildProcess} spawnServer
 * @property {(opts: { isAlive: () => boolean }) => Promise<void>} waitForServer
 * @property {(code: number) => void} exit
 * @property {() => void} makeCacheDir
 * @property {NodeJS.ProcessEnv} env
 */

/** @type {StartDeps} */
const defaultStartDeps = {
    fetchSecrets: () => fetchSecrets(),
    // process.execPath is the Node that runs this bridge, so server.js runs on
    // the same version instead of whatever "node" is first on PATH.
    spawnServer: (env) => spawn(process.execPath, [SERVER_PATH], { env, stdio: 'inherit' }),
    waitForServer: (opts) => waitForServer(opts),
    exit: (code) => { process.exit(code); },
    makeCacheDir: () => { fs.mkdirSync(NEXT_CACHE_DIR, { recursive: true }); },
    env: process.env,
};

/**
 * Loads secrets, starts server.js and waits for it to listen.
 *
 * Any start failure exits the process: Lambda reports an init error and the
 * next invocation gets a fresh sandbox, instead of a sandbox that fails or
 * hangs on every request. Once running, if server.js exits the bridge exits
 * too, for the same reason.
 * @param {StartDeps} [deps]
 * @returns {Promise<void>}
 */
const startServer = async (deps = defaultStartDeps) => {
    /** @type {SecretMap} */
    let secrets;
    try {
        secrets = await deps.fetchSecrets();
    } catch (err) {
        const reason = err instanceof SecretsError ? err.message : 'unexpected error while loading secrets';
        // In extension mode the app MUST receive secrets. Booting Next.js with
        // an empty secret map guarantees a 500 on the first DB/API call with a
        // stack trace that does not point at the root cause.
        console.error(`[bridge] FATAL: ND_SECRET_NAME is set but secrets could not be loaded: ${reason} Refusing to start server.js.`);
        deps.exit(1);
        return;
    }
    startupSecrets = secrets;

    // The origin secret authenticates CloudFront to the bridge; the app has
    // no use for it.
    const appEnv = Object.fromEntries(Object.entries(deps.env).filter(([key]) => key !== ORIGIN_SECRET_ENV));
    /** @type {NodeJS.ProcessEnv} */
    const env = { ...appEnv, ...secrets, PORT: String(SERVER_PORT), HOSTNAME: SERVER_HOST, NODE_ENV: 'production' };
    try {
        deps.makeCacheDir();
    } catch (err) {
        // Not fatal: Next logs its own cache write failures and keeps
        // serving from memory.
        console.error(`[bridge] could not create ${NEXT_CACHE_DIR} (${err instanceof Error ? err.name : 'error'}).`);
    }
    // An object, not two lets: the child callbacks mutate it, which
    // control-flow narrowing cannot see.
    const state = { alive: true, ready: false };
    /** @type {import('node:child_process').ChildProcess} */
    let child;
    try {
        child = deps.spawnServer(env);
    } catch (err) {
        // spawn() error messages quote env values, which include secrets.
        const name = err instanceof Error ? err.name : 'error';
        console.error(`[bridge] FATAL: could not spawn server.js (${name}).`);
        deps.exit(1);
        return;
    }
    child.on('error', (err) => {
        state.alive = false;
        console.error(`[bridge] server.js process error (${'code' in err && typeof err.code === 'string' ? err.code : err.name}).`);
        if (state.ready) deps.exit(1);
    });
    child.on('exit', (code, signal) => {
        state.alive = false;
        console.error(`[bridge] server.js exited (code ${String(code)}, signal ${String(signal)}).`);
        // After a successful start, exit so Lambda replaces this sandbox.
        // Before it, waitForServer sees alive === false and fails the start.
        if (state.ready) deps.exit(1);
    });

    try {
        await deps.waitForServer({ isAlive: () => state.alive });
    } catch (err) {
        const reason = err instanceof Error ? err.message : 'unknown error';
        console.error(`[bridge] FATAL: ${reason}.`);
        if (state.alive) child.kill();
        deps.exit(1);
        return;
    }
    state.ready = true;
};

// ND_BRIDGE_NO_WARMUP=1 skips the server start so the module can be required
// in unit tests without starting Next.js. Lambda never sets this: bridge.js is
// the runtime entry point there.
const warmup = process.env['ND_BRIDGE_NO_WARMUP'] === '1' ? Promise.resolve() : startServer();

// Lazy SQS client: built on the first revalidation request, so request-path
// invocations never load the SDK. The nodejs26.x runtime ships AWS SDK v3.
/** @type {import('@aws-sdk/client-sqs').SQSClient | undefined} */
let sqsClient;
/** @returns {SqsSender} */
const getSQS = () => {
    if (sqsClient) return sqsClient;
    /** @type {typeof import('@aws-sdk/client-sqs')} */
    const sdk = require('@aws-sdk/client-sqs');
    sqsClient = new sdk.SQSClient({});
    return sqsClient;
};

/**
 * Lowercases header names and folds the 1.0 / 2.0 header shapes into one map.
 * 2.0 delivers cookies in event.cookies and no Cookie header, so they are put
 * back here; without this the app never sees request cookies.
 * @param {LambdaHttpEvent} event
 * @returns {Record<string, string>}
 */
const requestHeaders = (event) => {
    /** @type {Record<string, string>} */
    const out = {};
    const multi = event.multiValueHeaders;
    if (multi) {
        for (const [name, values] of Object.entries(multi)) {
            if (!values || values.length === 0) continue;
            const key = name.toLowerCase();
            out[key] = values.join(key === 'cookie' ? '; ' : ', ');
        }
    }
    for (const [name, value] of Object.entries(event.headers ?? {})) {
        const key = name.toLowerCase();
        if (value === undefined || key in out) continue;
        out[key] = value;
    }
    if (Array.isArray(event.cookies) && event.cookies.length > 0) {
        out['cookie'] = event.cookies.join('; ');
    }
    return out;
};

/**
 * @param {LambdaHttpEvent} event
 * @returns {string}
 */
const requestMethod = (event) => (event.requestContext?.http?.method ?? event.httpMethod ?? 'GET').toUpperCase();

/**
 * Path plus query string for the loopback request. 1.0 events carry decoded
 * query parameters, which are re-encoded here.
 * @param {LambdaHttpEvent} event
 * @returns {string}
 */
const requestTarget = (event) => {
    let rawPath = event.rawPath ?? event.path ?? '/';
    if (!rawPath.startsWith('/')) rawPath = '/' + rawPath;
    let query = event.rawQueryString ?? '';
    if (query === '' && event.rawQueryString === undefined) {
        /** @type {string[]} */
        const parts = [];
        const enc = encodeURIComponent;
        if (event.multiValueQueryStringParameters) {
            for (const [k, values] of Object.entries(event.multiValueQueryStringParameters)) {
                for (const v of values ?? []) parts.push(`${enc(k)}=${enc(v)}`);
            }
        } else if (event.queryStringParameters) {
            for (const [k, v] of Object.entries(event.queryStringParameters)) {
                if (v !== undefined) parts.push(`${enc(k)}=${enc(v)}`);
            }
        }
        query = parts.join('&');
    }
    return rawPath + (query ? '?' + query : '');
};

/**
 * Decodes the event body.
 * @param {LambdaHttpEvent} event
 * @returns {Buffer}
 */
const requestBody = (event) => {
    if (typeof event.body !== 'string' || event.body === '') return Buffer.alloc(0);
    return event.isBase64Encoded === true ? Buffer.from(event.body, 'base64') : Buffer.from(event.body, 'utf8');
};

const SAFE_METHODS = new Set(['GET', 'HEAD', 'OPTIONS']);

/**
 * The public host the app should see in Host / X-Forwarded-Host.
 *
 * Behind CloudFront the Host header is the Function URL's own domain
 * (Managed-AllViewerExceptHostHeader drops the viewer's Host), and any
 * X-Forwarded-Host or Origin header was written by the client, so neither can
 * be trusted on its own. In order:
 * 1. ND_CUSTOM_DOMAIN, then ND_CF_DOMAIN: deploy configuration.
 * 2. For a state-changing request that the browser marks same-origin
 *    (Sec-Fetch-Site: same-origin, a header page scripts cannot set), the
 *    Origin's host: the browser has just told us it equals the request's own
 *    origin. This keeps Server Actions working without configuration while a
 *    cross-site POST (Sec-Fetch-Site: cross-site) keeps the Function URL host,
 *    so Next's Origin vs Host CSRF check rejects it.
 * 3. The Host header.
 * GET/HEAD never take the Origin, because CloudFront caches them and the
 * cache key does not include Origin.
 * @param {Record<string, string>} headers lowercased request headers
 * @param {string} method uppercase method
 * @param {NodeJS.ProcessEnv} env
 * @returns {string}
 */
const publicHost = (headers, method, env) => {
    const configured = envValue(env, 'ND_CUSTOM_DOMAIN') ?? envValue(env, 'ND_CF_DOMAIN');
    if (configured !== undefined) return configured;
    const origin = headers['origin'];
    if (origin !== undefined && !SAFE_METHODS.has(method) && headers['sec-fetch-site'] === 'same-origin') {
        try {
            const url = new URL(origin);
            if ((url.protocol === 'https:' || url.protocol === 'http:') && url.host !== '') return url.host;
        } catch {
            // Not a URL (e.g. "null"): fall through to the Host header.
        }
    }
    return headers['host'] ?? 'localhost';
};

/**
 * Converts the child's response into the Lambda result for the event's
 * payload format. Set-Cookie goes to `cookies` (2.0) or `multiValueHeaders`
 * (1.0): a single header string cannot carry several cookies.
 * @param {number | undefined} statusCode
 * @param {import('node:http').IncomingHttpHeaders} rawHeaders
 * @param {Buffer} body
 * @param {boolean} v2 payload format 2.0
 * @returns {LambdaHttpResult}
 */
const toLambdaResult = (statusCode, rawHeaders, body, v2) => {
    /** @type {Record<string, string>} */
    const headers = {};
    /** @type {string[]} */
    let setCookies = [];
    for (const [name, value] of Object.entries(rawHeaders)) {
        if (value === undefined || HOP_BY_HOP.has(name)) continue;
        if (name === 'set-cookie') {
            setCookies = Array.isArray(value) ? value : [value];
            continue;
        }
        headers[name] = Array.isArray(value) ? value.join(', ') : value;
    }
    /** @type {LambdaHttpResult} */
    const result = {
        statusCode: statusCode ?? 502,
        headers,
        body: body.toString('base64'),
        isBase64Encoded: true,
    };
    if (setCookies.length > 0) {
        if (v2) result.cookies = setCookies;
        else result.multiValueHeaders = { 'set-cookie': setCookies };
    }
    return result;
};

/**
 * The visitor IP in a CloudFront-Viewer-Address value: "198.51.100.10:46532",
 * "2001:db8::1:46532" (the port follows the last colon) or "[2001:db8::1]:46532".
 * Returns undefined for anything that is not an IP address.
 * @param {string | undefined} value
 * @returns {string | undefined}
 */
const viewerIP = (value) => {
    const raw = (value ?? '').trim();
    if (raw.startsWith('[')) {
        const end = raw.indexOf(']');
        const host = end > 0 ? raw.slice(1, end) : '';
        return net.isIP(host) !== 0 ? host : undefined;
    }
    // CloudFront always appends the port, so strip it before reading the
    // address: "2001:db8::1:443" is itself a valid IPv6 address.
    const colon = raw.lastIndexOf(':');
    if (colon > 0 && /^\d+$/.test(raw.slice(colon + 1)) && net.isIP(raw.slice(0, colon)) !== 0) {
        return raw.slice(0, colon);
    }
    return net.isIP(raw) !== 0 ? raw : undefined;
};

/**
 * Proxies one invocation to server.js.
 * @param {LambdaHttpEvent} event
 * @param {{ port?: number, env?: NodeJS.ProcessEnv }} [opts]
 * @returns {Promise<LambdaHttpResult>}
 */
const proxyToServer = (event, opts = {}) => new Promise((resolve, reject) => {
    const env = opts.env ?? process.env;
    const method = requestMethod(event);
    const incoming = requestHeaders(event);
    const host = publicHost(incoming, method, env);
    const body = requestBody(event);

    /** @type {Record<string, string>} */
    const headers = {};
    for (const [name, value] of Object.entries(incoming)) {
        if (HOP_BY_HOP.has(name) || name === 'content-length' || name === ORIGIN_SECRET_HEADER) continue;
        if (CLIENT_IP_HEADERS.has(name)) continue;
        headers[name] = value;
    }
    const visitor = viewerIP(incoming[VIEWER_ADDRESS_HEADER]);
    if (visitor !== undefined) {
        headers['x-forwarded-for'] = visitor;
        headers['x-real-ip'] = visitor;
    }
    // Function URLs are HTTPS-only on port 443, and so is the CloudFront
    // viewer side; client-sent values would only let a client lie about it.
    headers['x-forwarded-proto'] = 'https';
    headers['x-forwarded-port'] = '443';
    headers['x-forwarded-host'] = host;
    headers['host'] = host;
    if (body.length > 0 || !SAFE_METHODS.has(method)) headers['content-length'] = String(body.length);

    const v2 = event.version === '2.0' || event.requestContext?.http !== undefined;
    const req = http.request({
        hostname: SERVER_HOST,
        port: opts.port ?? SERVER_PORT,
        path: requestTarget(event),
        method,
        headers,
    }, (res) => {
        /** @type {Buffer[]} */
        const chunks = [];
        res.on('data', (/** @type {Buffer} */ chunk) => { chunks.push(chunk); });
        res.on('end', () => { resolve(toLambdaResult(res.statusCode, res.headers, Buffer.concat(chunks), v2)); });
        res.on('error', reject);
        // A response cut off mid-body emits 'close' without 'end' and without
        // 'error'. Without this the invocation would hang until the timeout.
        res.on('close', () => {
            if (!res.complete) reject(new Error('server.js closed the connection before the response finished'));
        });
    });
    req.on('error', reject);
    req.end(body);
});

/**
 * The shared secret that authenticates /_nextdeploy/revalidate. It comes from
 * the Secrets Manager blob (key ND_REVALIDATION_SECRET) or, in env mode, from
 * the Lambda environment.
 * @returns {string | undefined}
 */
const revalidationSecret = () => startupSecrets[REVALIDATION_SECRET_KEY] ?? envValue(process.env, REVALIDATION_SECRET_KEY);

/**
 * Constant-time check of "Authorization: Bearer <secret>".
 * @param {string | undefined} authorization
 * @param {string} secret
 * @returns {boolean}
 */
const bearerMatches = (authorization, secret) => {
    if (authorization?.startsWith('Bearer ') !== true) return false;
    const given = nodeCrypto.createHash('sha256').update(authorization.slice('Bearer '.length)).digest();
    const want = nodeCrypto.createHash('sha256').update(secret).digest();
    return nodeCrypto.timingSafeEqual(given, want);
};

/**
 * @param {number} statusCode
 * @param {Record<string, unknown>} payload
 * @returns {LambdaHttpResult}
 */
const jsonResult = (statusCode, payload) => ({
    statusCode,
    headers: { 'content-type': 'application/json' },
    body: JSON.stringify(payload),
    isBase64Encoded: false,
});

/**
 * Checks a revalidation request body and keeps only the fields the revalidator
 * reads (cmd/revalidator: {tag, path}).
 * @param {unknown} payload
 * @returns {{ tag?: string, path?: string } | string} the message, or an error text
 */
const revalidateMessage = (payload) => {
    if (typeof payload !== 'object' || payload === null || Array.isArray(payload)) return 'body must be a JSON object';
    /** @type {{ tag?: string, path?: string }} */
    const msg = {};
    const tag = 'tag' in payload ? payload.tag : undefined;
    const target = 'path' in payload ? payload.path : undefined;
    if (tag !== undefined && tag !== null && tag !== '') {
        if (typeof tag !== 'string' || tag.length > MAX_REVALIDATE_FIELD_LENGTH) return '"tag" must be a string of at most 1024 characters';
        msg.tag = tag;
    }
    if (target !== undefined && target !== null && target !== '') {
        if (typeof target !== 'string' || !target.startsWith('/') || target.length > MAX_REVALIDATE_FIELD_LENGTH) {
            return '"path" must be a string that starts with "/", at most 1024 characters';
        }
        msg.path = target;
    }
    if (msg.tag === undefined && msg.path === undefined) return 'body must include "tag" or "path"';
    return msg;
};

/**
 * @typedef {object} RevalidateDeps
 * @property {string | undefined} secret shared secret; unset disables the endpoint
 * @property {string | undefined} queueUrl ND_REVALIDATION_QUEUE
 * @property {() => SqsSender} sqs
 * @property {typeof import('@aws-sdk/client-sqs').SendMessageCommand} [SendMessageCommand]
 */

/**
 * handleRevalidate enqueues {tag?, path?} to the ISR revalidation queue. The
 * auxiliary revalidator Lambda consumes the queue and calls CloudFront
 * CreateInvalidation. Without this endpoint, Next.js revalidatePath and
 * revalidateTag only invalidate in-process caches, and the CDN keeps serving
 * stale HTML until the distribution's TTL expires.
 *
 * The endpoint is reachable from the internet through CloudFront, and every
 * accepted request costs a CloudFront invalidation, so it requires
 * "Authorization: Bearer <ND_REVALIDATION_SECRET>". With no secret configured
 * it is disabled.
 * @param {LambdaHttpEvent} event
 * @param {RevalidateDeps} [deps]
 * @returns {Promise<LambdaHttpResult>}
 */
const handleRevalidate = async (event, deps) => {
    const d = deps ?? { secret: revalidationSecret(), queueUrl: envValue(process.env, 'ND_REVALIDATION_QUEUE'), sqs: getSQS };
    if (d.secret === undefined || d.secret.length < MIN_REVALIDATION_SECRET_LENGTH) {
        return jsonResult(403, { error: `revalidation endpoint disabled: set ${REVALIDATION_SECRET_KEY} (at least ${String(MIN_REVALIDATION_SECRET_LENGTH)} characters) in the app secrets` });
    }
    if (!bearerMatches(requestHeaders(event)['authorization'], d.secret)) {
        return { ...jsonResult(401, { error: 'missing or invalid Authorization: Bearer token' }), headers: { 'content-type': 'application/json', 'www-authenticate': 'Bearer' } };
    }
    if (d.queueUrl === undefined) {
        return jsonResult(503, { error: 'revalidation queue not configured (ND_REVALIDATION_QUEUE unset)' });
    }

    /** @type {unknown} */
    let payload;
    try {
        const raw = requestBody(event).toString('utf8');
        payload = JSON.parse(raw === '' ? '{}' : raw);
    } catch {
        return jsonResult(400, { error: 'invalid JSON body' });
    }
    const msg = revalidateMessage(payload);
    if (typeof msg === 'string') return jsonResult(400, { error: msg });

    try {
        const Command = d.SendMessageCommand ?? require('@aws-sdk/client-sqs').SendMessageCommand;
        await d.sqs().send(new Command({
            QueueUrl: d.queueUrl,
            MessageBody: JSON.stringify(msg),
            MessageGroupId: REVALIDATE_MESSAGE_GROUP,
        }));
        return jsonResult(202, { enqueued: true });
    } catch (err) {
        // The SQS error goes to CloudWatch only: it can name the account and
        // queue, which the caller does not need.
        console.error('[bridge] SQS SendMessage failed:', err instanceof Error ? `${err.name}: ${err.message}` : 'unknown error');
        return jsonResult(502, { error: 'failed to enqueue revalidation' });
    }
};

// Set once the missing-secret warning has been logged in this container.
let warnedNoOriginSecret = false;

/**
 * Constant-time check of the CloudFront origin header against ND_ORIGIN_SECRET.
 * With no secret configured (a deploy migrating from an AWS_IAM Function URL,
 * before the secret is set) only a request Lambda already authenticated with
 * IAM passes. Once the URL is public (auth type NONE) a missing secret must
 * not open it to everyone. The first such request logs a warning.
 * @param {LambdaHttpEvent} event
 * @param {NodeJS.ProcessEnv} env
 * @returns {boolean}
 */
const fromCloudFront = (event, env) => {
    const secret = envValue(env, ORIGIN_SECRET_ENV);
    if (secret === undefined) {
        if (!warnedNoOriginSecret) {
            warnedNoOriginSecret = true;
            console.error(`[bridge] WARNING: ${ORIGIN_SECRET_ENV} is not set, so only IAM-authenticated requests are served and the rest get 403. Redeploy with nextdeploy to set it.`);
        }
        return iamAuthorized(event);
    }
    const given = requestHeaders(event)[ORIGIN_SECRET_HEADER] ?? '';
    const a = nodeCrypto.createHash('sha256').update(given).digest();
    const b = nodeCrypto.createHash('sha256').update(secret).digest();
    return nodeCrypto.timingSafeEqual(a, b);
};

/**
 * Whether the Function URL authenticated the caller with IAM: auth type
 * AWS_IAM fills requestContext.authorizer.iam.
 * @param {LambdaHttpEvent} event
 * @returns {boolean}
 */
const iamAuthorized = (event) => event.requestContext?.authorizer?.iam != null;

/**
 * The size of the JSON Lambda sends for result, in bytes.
 * @param {LambdaHttpResult} result
 * @returns {number}
 */
const resultSize = (result) => Buffer.byteLength(JSON.stringify(result), 'utf8');

/**
 * Replaces a response that does not fit Lambda's 6 MB buffered limit with a
 * 502 that says so, and logs the path and size (never the body).
 * @param {LambdaHttpResult} result
 * @param {string} target request path
 * @returns {LambdaHttpResult}
 */
const fitResponse = (result, target) => {
    const size = resultSize(result);
    if (size <= MAX_RESPONSE_BYTES) return result;
    console.error(`[bridge] response for ${target} is ${String(size)} bytes encoded, over Lambda's ${String(MAX_RESPONSE_BYTES)}-byte buffered response limit; answering 502. Serve large files from public/ or object storage, or paginate.`);
    return jsonResult(502, { error: 'response too large for AWS Lambda (6 MB buffered limit)' });
};

/**
 * Serves one invocation: the origin check, the revalidation endpoint, then
 * Next. opts replaces the environment and the proxy in tests.
 * @param {LambdaHttpEvent} event
 * @param {{ env?: NodeJS.ProcessEnv, proxy?: (event: LambdaHttpEvent) => Promise<LambdaHttpResult> }} [opts]
 * @returns {Promise<LambdaHttpResult>}
 */
const handle = async (event, opts = {}) => {
    await warmup;
    const env = opts.env ?? process.env;
    const target = event.rawPath ?? event.path ?? '/';
    if (!fromCloudFront(event, env)) {
        // The header value is never logged.
        console.error(`[bridge] refused ${target}: request did not come through CloudFront (origin header missing or wrong)`);
        return jsonResult(403, { error: 'forbidden' });
    }
    if (target === REVALIDATE_PATH && requestMethod(event) === 'POST') {
        return handleRevalidate(event);
    }
    const proxy = opts.proxy ?? ((ev) => proxyToServer(ev));
    return fitResponse(await proxy(event), target);
};

/**
 * Lambda entry point. The second argument Lambda passes (the context) is not
 * used.
 * @param {LambdaHttpEvent} event
 * @returns {Promise<LambdaHttpResult>}
 */
const handler = (event) => handle(event);

exports.handler = handler;

// Internal surface for unit tests. Consumers outside the bridge tests must not
// rely on this shape: it's an implementation detail.
exports.__test__ = {
    SecretsError,
    ServerStartError,
    fetchSecrets,
    waitForServer,
    startServer,
    handleRevalidate,
    proxyToServer,
    publicHost,
    requestHeaders,
    requestTarget,
    toLambdaResult,
    fromCloudFront,
    viewerIP,
    resetOriginSecretWarning: () => { warnedNoOriginSecret = false; },
    fitResponse,
    handle,
    REVALIDATE_MESSAGE_GROUP,
    ORIGIN_SECRET_HEADER,
    NEXT_CACHE_DIR,
    MAX_RESPONSE_BYTES,
};
