// @ts-check
'use strict';

// Unit tests for bridge.js with local fakes (no AWS). Run with Node 26.14.0:
//   node --test internal/packaging/runtime/bridge.test.js
// bridge.js starts server.js on load; ND_BRIDGE_NO_WARMUP=1 skips that.
// The kumo-backed integration suite is bridge.kumo.test.js.

const nodeTest = require('node:test');
const assert = require('node:assert/strict');
const http = require('node:http');
const net = require('node:net');
const { EventEmitter } = require('node:events');
const { SendMessageCommand } = require('@aws-sdk/client-sqs');

process.env['ND_BRIDGE_NO_WARMUP'] = '1';

// node:test's test() and describe() return promises that the runner itself
// awaits; these wrappers mark that once instead of at every call site.
/** @param {string} name @param {import('node:test').TestFn} fn */
const test = (name, fn) => { void nodeTest.test(name, fn); };
/** @param {string} name @param {import('node:test').SuiteFn} fn */
const describe = (name, fn) => { void nodeTest.describe(name, fn); };

const bridge = require('./bridge.js');

const {
    SecretsError, ServerStartError, fetchSecrets, waitForServer, startServer,
    handleRevalidate, proxyToServer, publicHost, requestHeaders, requestTarget,
    toLambdaResult, REVALIDATE_MESSAGE_GROUP,
} = bridge.__test__;

/** @typedef {Parameters<typeof handleRevalidate>[0]} LambdaHttpEvent */

const SECRET_VALUE = 'sk_live_hunter2-pässwörd-✓';
const TOKEN = 'session-token-abc';

/**
 * Starts a local HTTP server on a random port.
 * @param {http.RequestListener} listener
 * @returns {Promise<{ port: number, close: () => Promise<void> }>}
 */
const listen = (listener) => new Promise((resolve) => {
    const server = http.createServer(listener);
    server.listen(0, '127.0.0.1', () => {
        const addr = server.address();
        assert.ok(addr !== null && typeof addr === 'object');
        resolve({
            port: addr.port,
            close: () => new Promise((done) => {
                server.closeAllConnections();
                server.close(() => { done(); });
            }),
        });
    });
});

/**
 * A port that nothing listens on.
 * @returns {Promise<number>}
 */
const closedPort = () => new Promise((resolve) => {
    const srv = net.createServer();
    srv.listen(0, '127.0.0.1', () => {
        const addr = srv.address();
        assert.ok(addr !== null && typeof addr === 'object');
        const { port } = addr;
        srv.close(() => { resolve(port); });
    });
});

/**
 * Fake Parameters and Secrets extension that answers with `reply`.
 * @param {(req: http.IncomingMessage, res: http.ServerResponse) => void} reply
 */
const fakeExtension = async (reply) => {
    /** @type {http.IncomingMessage[]} */
    const seen = [];
    const srv = await listen((req, res) => { seen.push(req); reply(req, res); });
    /** @type {NodeJS.ProcessEnv} */
    const env = {
        ND_SECRET_NAME: 'nextdeploy/app/prod',
        AWS_SESSION_TOKEN: TOKEN,
        PARAMETERS_SECRETS_EXTENSION_HTTP_PORT: String(srv.port),
    };
    return { ...srv, env, seen };
};

/**
 * @param {unknown} secretString
 * @returns {string}
 */
const envelope = (secretString) => JSON.stringify({ Name: 'nextdeploy/app/prod', SecretString: secretString });

/**
 * Runs fetchSecrets and returns the outcome plus every log line.
 * @param {NodeJS.ProcessEnv} env
 */
const runFetch = async (env) => {
    /** @type {string[]} */
    const logs = [];
    try {
        const secrets = await fetchSecrets({ env, log: (m) => { logs.push(m); } });
        return { secrets, error: undefined, logs };
    } catch (error) {
        return { secrets: undefined, error, logs };
    }
};

/**
 * @param {unknown} error
 * @param {string} code
 */
const assertSecretsError = (error, code) => {
    assert.ok(error instanceof SecretsError, `expected SecretsError, got ${String(error)}`);
    assert.equal(error.code, code);
    assert.ok(!error.message.includes('hunter2'), 'error message must not carry secret bytes');
};

describe('fetchSecrets', () => {
    test('returns {} without a network call when ND_SECRET_NAME is unset', async () => {
        const { secrets, error } = await runFetch({ PARAMETERS_SECRETS_EXTENSION_HTTP_PORT: String(await closedPort()) });
        assert.equal(error, undefined);
        assert.deepEqual(secrets, {});
    });

    test('returns {} without a network call in ND_SECRETS_MODE=env', async () => {
        const ext = await fakeExtension((_req, res) => { res.end(envelope('{}')); });
        try {
            const { secrets } = await runFetch({ ...ext.env, ND_SECRETS_MODE: 'env' });
            assert.deepEqual(secrets, {});
            assert.equal(ext.seen.length, 0);
        } finally { await ext.close(); }
    });

    test('loads the secret map, sends the session token and logs no secret bytes', async () => {
        const ext = await fakeExtension((_req, res) => {
            res.end(envelope(JSON.stringify({ DATABASE_URL: SECRET_VALUE, PORT_N: 5432, FLAG: true })));
        });
        try {
            const { secrets, logs } = await runFetch(ext.env);
            assert.deepEqual(secrets, { DATABASE_URL: SECRET_VALUE, PORT_N: '5432', FLAG: 'true' });
            const req = ext.seen[0];
            assert.ok(req);
            assert.equal(req.headers['x-aws-parameters-secrets-token'], TOKEN);
            assert.equal(req.url, '/secretsmanager/get?secretId=nextdeploy%2Fapp%2Fprod');
            assert.ok(logs.every((l) => !l.includes('hunter2')));
        } finally { await ext.close(); }
    });

    test('decodes UTF-8 correctly when a multi-byte character spans two chunks', async () => {
        const body = Buffer.from(envelope(JSON.stringify({ K: SECRET_VALUE })), 'utf8');
        // Split inside the 2-byte "ä".
        const cut = body.indexOf(Buffer.from('ä', 'utf8')) + 1;
        const ext = await fakeExtension((_req, res) => {
            res.writeHead(200, { 'content-type': 'application/json' });
            res.write(body.subarray(0, cut));
            setImmediate(() => { res.end(body.subarray(cut)); });
        });
        try {
            const { secrets } = await runFetch(ext.env);
            assert.deepEqual(secrets, { K: SECRET_VALUE });
        } finally { await ext.close(); }
    });

    /** @type {[string, (res: http.ServerResponse) => void, string][]} */
    const failures = [
        ['non-200 status', (res) => { res.statusCode = 400; res.end(JSON.stringify({ __type: 'AccessDeniedException', message: SECRET_VALUE })); }, 'http-status'],
        ['envelope is not JSON', (res) => { res.end(`not json ${SECRET_VALUE}`); }, 'bad-envelope'],
        ['envelope without SecretString', (res) => { res.end(JSON.stringify({ Name: 'x' })); }, 'bad-envelope'],
        ['SecretString is not JSON', (res) => { res.end(envelope(`{${SECRET_VALUE}`)); }, 'bad-json'],
        ['SecretString is an array', (res) => { res.end(envelope(JSON.stringify([SECRET_VALUE]))); }, 'not-object'],
        ['SecretString is null', (res) => { res.end(envelope('null')); }, 'not-object'],
        ['SecretString is a string', (res) => { res.end(envelope(JSON.stringify(SECRET_VALUE))); }, 'not-object'],
        ['SecretString is {}', (res) => { res.end(envelope('{}')); }, 'empty'],
        ['a value is an object', (res) => { res.end(envelope(JSON.stringify({ K: { v: SECRET_VALUE } }))); }, 'bad-value'],
        ['a value has a NUL byte', (res) => { res.end(envelope(JSON.stringify({ K: `${SECRET_VALUE}\0` }))); }, 'bad-value'],
        ['a key has "="', (res) => { res.end(envelope(JSON.stringify({ 'A=B': SECRET_VALUE }))); }, 'bad-key'],
    ];
    for (const [name, reply, code] of failures) {
        test(`rejects with SecretsError(${code}) when ${name}`, async () => {
            const ext = await fakeExtension((_req, res) => { reply(res); });
            try {
                const { error, logs } = await runFetch(ext.env);
                assertSecretsError(error, code);
                assert.ok(logs.every((l) => !l.includes('hunter2')));
            } finally { await ext.close(); }
        });
    }

    test('rejects with SecretsError(unreachable) when nothing listens', async () => {
        const { error } = await runFetch({ ND_SECRET_NAME: 'n', PARAMETERS_SECRETS_EXTENSION_HTTP_PORT: String(await closedPort()) });
        assertSecretsError(error, 'unreachable');
    });

    test('rejects with SecretsError(timeout) when the extension never answers', async () => {
        const ext = await fakeExtension(() => { /* never answer */ });
        try {
            const { error } = await runFetch(ext.env);
            assertSecretsError(error, 'timeout');
        } finally { await ext.close(); }
    });
});

describe('waitForServer', () => {
    test('resolves once something accepts connections', async () => {
        const srv = await listen((_req, res) => { res.end(); });
        try {
            await waitForServer({ port: srv.port, deadlineMs: 2000 });
        } finally { await srv.close(); }
    });

    test('rejects with ServerStartError at once when the child is dead', async () => {
        await assert.rejects(waitForServer({ port: await closedPort(), deadlineMs: 60_000, isAlive: () => false }), ServerStartError);
    });

    test('rejects with ServerStartError when the child dies while polling', async () => {
        let polls = 0;
        await assert.rejects(waitForServer({
            port: await closedPort(), deadlineMs: 60_000, intervalMs: 1,
            isAlive: () => { polls += 1; return polls < 4; },
        }), ServerStartError);
    });

    test('rejects with ServerStartError after the deadline', async () => {
        // A fake clock that moves 10ms per read: the poll count is fixed, not
        // a function of machine speed (it used to change the coverage data).
        let t = 0;
        let checks = 0;
        await assert.rejects(waitForServer({
            port: await closedPort(), deadlineMs: 150, intervalMs: 1,
            isAlive: () => { checks += 1; return true; },
            now: () => (t += 10),
        }), ServerStartError);
        assert.equal(checks, 16, "8 polls, two liveness checks each");
    });
});

describe('startServer', () => {
    /**
     * @param {Partial<Parameters<typeof startServer>[0] & object>} overrides
     */
    const harness = (overrides) => {
        /** @type {number[]} */
        const exits = [];
        /** @type {NodeJS.ProcessEnv[]} */
        const spawned = [];
        const child = Object.assign(new EventEmitter(), { kill: () => true });
        /** @type {NonNullable<Parameters<typeof startServer>[0]>} */
        const deps = {
            fetchSecrets: () => Promise.resolve({ DATABASE_URL: SECRET_VALUE }),
            spawnServer: (env) => {
                spawned.push(env);
                // The fake child stands in for ChildProcess; only on()/kill() are used.
                return /** @type {import('node:child_process').ChildProcess} */ (/** @type {unknown} */ (child));
            },
            waitForServer: () => Promise.resolve(),
            exit: (code) => { exits.push(code); },
            makeCacheDir: () => undefined,
            env: { PATH: '/usr/bin', ND_SECRET_NAME: 'n' },
            ...overrides,
        };
        return { deps, exits, spawned, child };
    };

    test('passes secrets and the loopback address to server.js', async (t) => {
        t.mock.method(console, 'error', () => undefined);
        const h = harness({});
        await startServer(h.deps);
        assert.deepEqual(h.exits, []);
        const env = h.spawned[0];
        assert.ok(env);
        assert.equal(env['DATABASE_URL'], SECRET_VALUE);
        assert.equal(env['PORT'], '3000');
        assert.equal(env['HOSTNAME'], '127.0.0.1');
        assert.equal(env['NODE_ENV'], 'production');
        assert.equal(env['PATH'], '/usr/bin');
    });

    test('exits 1 and never spawns when secrets cannot be loaded', async (t) => {
        const errors = t.mock.method(console, 'error', () => undefined);
        const h = harness({ fetchSecrets: () => Promise.reject(new SecretsError('empty', 'The secret blob is an empty JSON object.')) });
        await startServer(h.deps);
        assert.deepEqual(h.exits, [1]);
        assert.equal(h.spawned.length, 0);
        assert.equal(errors.mock.callCount(), 1);
    });

    test('exits 1 without logging env values when spawn throws', async (t) => {
        const errors = t.mock.method(console, 'error', () => undefined);
        const h = harness({ spawnServer: () => { throw new TypeError(`options.env['K'] must not contain NUL. Received '${SECRET_VALUE}'`); } });
        await startServer(h.deps);
        assert.deepEqual(h.exits, [1]);
        for (const call of errors.mock.calls) assert.ok(!JSON.stringify(call.arguments).includes('hunter2'));
    });

    test('exits 1 when server.js exits before it listens', async (t) => {
        t.mock.method(console, 'error', () => undefined);
        const h = harness({});
        h.deps.waitForServer = async ({ isAlive }) => {
            h.child.emit('exit', 1, null);
            await Promise.resolve();
            if (!isAlive()) throw new ServerStartError('server.js exited before it started listening');
        };
        await startServer(h.deps);
        assert.deepEqual(h.exits, [1]);
    });

    test('exits 1 when waiting times out', async (t) => {
        t.mock.method(console, 'error', () => undefined);
        const h = harness({ waitForServer: () => Promise.reject(new ServerStartError('did not accept connections in time')) });
        await startServer(h.deps);
        assert.deepEqual(h.exits, [1]);
    });

    test('exits 1 when server.js dies after a successful start', async (t) => {
        t.mock.method(console, 'error', () => undefined);
        const h = harness({});
        await startServer(h.deps);
        assert.deepEqual(h.exits, []);
        h.child.emit('exit', null, 'SIGKILL');
        assert.deepEqual(h.exits, [1]);
    });
});

describe('request conversion', () => {
    test('2.0 cookies array becomes one Cookie header', () => {
        const h = requestHeaders({ version: '2.0', headers: { Accept: 'text/html' }, cookies: ['a=1', 'b=2'] });
        assert.equal(h['cookie'], 'a=1; b=2');
        assert.equal(h['accept'], 'text/html');
    });

    test('1.0 multiValueHeaders are joined and win over headers', () => {
        const h = requestHeaders({
            headers: { Cookie: 'a=1', 'X-A': 'one' },
            multiValueHeaders: { Cookie: ['a=1', 'b=2'], 'X-A': ['one', 'two'] },
        });
        assert.equal(h['cookie'], 'a=1; b=2');
        assert.equal(h['x-a'], 'one, two');
    });

    test('2.0 keeps the raw query string', () => {
        assert.equal(requestTarget({ version: '2.0', rawPath: '/a b', rawQueryString: 'x=%20&y=1' }), '/a b?x=%20&y=1');
        assert.equal(requestTarget({ version: '2.0', rawPath: '/p', rawQueryString: '' }), '/p');
    });

    test('1.0 re-encodes decoded query parameters', () => {
        assert.equal(requestTarget({ path: '/s', multiValueQueryStringParameters: { q: ['a b', 'c&d'], e: ['é'] } }), '/s?q=a%20b&q=c%26d&e=%C3%A9');
        assert.equal(requestTarget({ path: '/s', queryStringParameters: { q: 'x/y' } }), '/s?q=x%2Fy');
        assert.equal(requestTarget({}), '/');
    });
});

describe('publicHost', () => {
    const lambdaHost = 'abc.lambda-url.us-east-1.on.aws';
    test('configured domain wins over every header', () => {
        const h = { host: lambdaHost, origin: 'https://evil.example', 'sec-fetch-site': 'same-origin' };
        assert.equal(publicHost(h, 'POST', { ND_CUSTOM_DOMAIN: 'app.example', ND_CF_DOMAIN: 'd1.cloudfront.net' }), 'app.example');
        assert.equal(publicHost(h, 'POST', { ND_CF_DOMAIN: 'd1.cloudfront.net' }), 'd1.cloudfront.net');
    });

    test('same-origin POST takes the Origin host (Server Actions)', () => {
        assert.equal(publicHost({ host: lambdaHost, origin: 'https://app.example', 'sec-fetch-site': 'same-origin' }, 'POST', {}), 'app.example');
    });

    test('cross-site POST keeps the Function URL host so Next rejects the CSRF', () => {
        assert.equal(publicHost({ host: lambdaHost, origin: 'https://evil.example', 'sec-fetch-site': 'cross-site' }, 'POST', {}), lambdaHost);
        assert.equal(publicHost({ host: lambdaHost, origin: 'https://evil.example' }, 'POST', {}), lambdaHost);
    });

    test('GET never takes Origin or a client X-Forwarded-Host', () => {
        assert.equal(publicHost({ host: lambdaHost, origin: 'https://evil.example', 'sec-fetch-site': 'same-origin', 'x-forwarded-host': 'evil.example' }, 'GET', {}), lambdaHost);
    });

    test('an unparsable Origin falls back to Host', () => {
        assert.equal(publicHost({ host: lambdaHost, origin: 'null', 'sec-fetch-site': 'same-origin' }, 'POST', {}), lambdaHost);
        assert.equal(publicHost({}, 'GET', {}), 'localhost');
    });
});

describe('toLambdaResult', () => {
    test('2.0: Set-Cookie goes to cookies, hop-by-hop headers are dropped', () => {
        const r = toLambdaResult(200, { 'set-cookie': ['a=1; Expires=Wed, 01 Jan 2031 00:00:00 GMT', 'b=2'], 'content-type': 'text/html', connection: 'keep-alive', 'transfer-encoding': 'chunked' }, Buffer.from('hi'), true);
        assert.deepEqual(r.cookies, ['a=1; Expires=Wed, 01 Jan 2031 00:00:00 GMT', 'b=2']);
        assert.deepEqual(r.headers, { 'content-type': 'text/html' });
        assert.equal(r.multiValueHeaders, undefined);
        assert.equal(Buffer.from(r.body, 'base64').toString(), 'hi');
        assert.equal(r.isBase64Encoded, true);
    });

    test('1.0: Set-Cookie goes to multiValueHeaders', () => {
        const r = toLambdaResult(201, { 'set-cookie': ['a=1', 'b=2'] }, Buffer.alloc(0), false);
        assert.deepEqual(r.multiValueHeaders, { 'set-cookie': ['a=1', 'b=2'] });
        assert.equal(r.cookies, undefined);
        assert.equal(r.statusCode, 201);
    });

    test('a missing status code becomes 502', () => {
        assert.equal(toLambdaResult(undefined, {}, Buffer.alloc(0), true).statusCode, 502);
    });
});

describe('proxyToServer', () => {
    test('forwards method, target, headers, cookies and a base64 body; returns binary intact', async () => {
        /** @type {{ method: string | undefined, url: string | undefined, headers: http.IncomingHttpHeaders, body: Buffer }[]} */
        const got = [];
        const binary = Buffer.from([0, 255, 1, 254, 0x80]);
        const srv = await listen((req, res) => {
            /** @type {Buffer[]} */
            const chunks = [];
            req.on('data', (/** @type {Buffer} */ c) => { chunks.push(c); });
            req.on('end', () => {
                got.push({ method: req.method, url: req.url, headers: req.headers, body: Buffer.concat(chunks) });
                res.setHeader('set-cookie', ['s=1; HttpOnly', 't=2']);
                res.setHeader('content-type', 'application/octet-stream');
                res.end(binary);
            });
        });
        try {
            const result = await proxyToServer({
                version: '2.0',
                requestContext: { http: { method: 'POST' } },
                rawPath: '/api/x',
                rawQueryString: 'a=1',
                headers: { host: 'abc.lambda-url.us-east-1.on.aws', 'x-forwarded-proto': 'http', 'transfer-encoding': 'chunked', 'content-length': '999' },
                cookies: ['sid=abc'],
                body: Buffer.from('payload').toString('base64'),
                isBase64Encoded: true,
            }, { port: srv.port, env: {} });
            const req = got[0];
            assert.ok(req);
            assert.equal(req.method, 'POST');
            assert.equal(req.url, '/api/x?a=1');
            assert.equal(req.body.toString(), 'payload');
            assert.equal(req.headers.cookie, 'sid=abc');
            assert.equal(req.headers['x-forwarded-proto'], 'https');
            assert.equal(req.headers['x-forwarded-port'], '443');
            assert.equal(req.headers['content-length'], '7');
            assert.equal(req.headers['transfer-encoding'], undefined);
            assert.equal(req.headers.host, 'abc.lambda-url.us-east-1.on.aws');
            assert.equal(result.statusCode, 200);
            assert.deepEqual(result.cookies, ['s=1; HttpOnly', 't=2']);
            assert.deepEqual(Buffer.from(result.body, 'base64'), binary);
        } finally { await srv.close(); }
    });

    test('rejects instead of hanging when server.js cuts the response off', async () => {
        const srv = await listen((_req, res) => {
            res.writeHead(200, { 'content-length': '100' });
            res.write('partial');
            setImmediate(() => { res.socket?.destroy(); });
        });
        try {
            await assert.rejects(proxyToServer({ version: '2.0', rawPath: '/' }, { port: srv.port, env: {} }), Error);
        } finally { await srv.close(); }
    });

    test('rejects when server.js is not listening', async () => {
        await assert.rejects(proxyToServer({ rawPath: '/' }, { port: await closedPort(), env: {} }), Error);
    });
});

describe('handleRevalidate', () => {
    const QUEUE = 'https://sqs.us-east-1.amazonaws.com/123/nextdeploy-app-revalidation.fifo';
    const SECRET = 'not-a-real-secret';

    /**
     * @param {string} body
     * @param {{ auth?: string | null, base64?: boolean }} [o]
     * @returns {LambdaHttpEvent}
     */
    const event = (body, o = {}) => {
        /** @type {Record<string, string>} */
        const headers = { 'content-type': 'application/json' };
        if (o.auth !== null) headers['authorization'] = o.auth ?? `Bearer ${SECRET}`;
        return {
            version: '2.0',
            requestContext: { http: { method: 'POST' } },
            rawPath: '/_nextdeploy/revalidate',
            headers,
            body: o.base64 === true ? Buffer.from(body).toString('base64') : body,
            isBase64Encoded: o.base64 === true,
        };
    };

    /** @param {{ fail?: boolean, secret?: string | undefined, queueUrl?: string | undefined }} [o] */
    const deps = (o = {}) => {
        /** @type {SendMessageCommand[]} */
        const sent = [];
        return {
            sent,
            d: {
                secret: 'secret' in o ? o.secret : SECRET,
                queueUrl: 'queueUrl' in o ? o.queueUrl : QUEUE,
                sqs: () => ({
                    /** @param {SendMessageCommand} cmd */
                    send: (cmd) => {
                        sent.push(cmd);
                        return o.fail === true
                            ? Promise.reject(new Error('AccessDenied for arn:aws:sqs:us-east-1:123456789012:q'))
                            : Promise.resolve({ MessageId: 'm', $metadata: {} });
                    },
                }),
                SendMessageCommand,
            },
        };
    };

    /**
     * @param {{ body: string }} res
     * @returns {unknown}
     */
    const json = (res) => JSON.parse(res.body);

    test('403 when no secret is configured, and nothing is sent', async () => {
        const { d, sent } = deps({ secret: undefined });
        const res = await handleRevalidate(event('{"tag":"posts"}'), d);
        assert.equal(res.statusCode, 403);
        assert.equal(sent.length, 0);
    });

    test('403 when the configured secret is too short', async () => {
        const { d, sent } = deps({ secret: 'short' });
        const res = await handleRevalidate(event('{"tag":"posts"}', { auth: 'Bearer short' }), d);
        assert.equal(res.statusCode, 403);
        assert.equal(sent.length, 0);
    });

    /** @type {[string, string | null][]} */
    const badAuth = [
        ['no Authorization header', null],
        ['a forged token', 'Bearer reval-secret-0123456789abcdeX'],
        ['a token prefix', 'Bearer reval-secret'],
        ['the wrong scheme', `Basic ${SECRET}`],
        ['an empty bearer', 'Bearer '],
    ];
    for (const [name, auth] of badAuth) {
        test(`401 with ${name}, and nothing is sent`, async () => {
            const { d, sent } = deps();
            const res = await handleRevalidate(event('{"tag":"posts"}', { auth }), d);
            assert.equal(res.statusCode, 401);
            assert.equal(res.headers['www-authenticate'], 'Bearer');
            assert.equal(sent.length, 0);
        });
    }

    test('503 when the queue is not configured', async () => {
        const { d } = deps({ queueUrl: undefined });
        const res = await handleRevalidate(event('{"tag":"posts"}'), d);
        assert.equal(res.statusCode, 503);
    });

    /** @type {[string, string][]} */
    const badBodies = [
        ['invalid JSON', '{not-json'],
        ['neither tag nor path', '{"foo":"bar"}'],
        ['an array', '["posts"]'],
        ['a non-string tag', '{"tag":42}'],
        ['a path without a leading slash', '{"path":"blog"}'],
        ['an over-long tag', JSON.stringify({ tag: 'x'.repeat(1025) })],
    ];
    for (const [name, body] of badBodies) {
        test(`400 for ${name}, and nothing is sent`, async () => {
            const { d, sent } = deps();
            const res = await handleRevalidate(event(body), d);
            assert.equal(res.statusCode, 400);
            assert.equal(sent.length, 0);
        });
    }

    test('202 enqueues only {tag, path} with the FIFO message group', async () => {
        const { d, sent } = deps();
        const res = await handleRevalidate(event(JSON.stringify({ tag: 'posts', path: '/blog', extra: 'dropped' })), d);
        assert.equal(res.statusCode, 202);
        assert.deepEqual(json(res), { enqueued: true });
        const cmd = sent[0];
        assert.ok(cmd);
        assert.equal(cmd.input.QueueUrl, QUEUE);
        assert.equal(cmd.input.MessageGroupId, REVALIDATE_MESSAGE_GROUP);
        assert.deepEqual(JSON.parse(cmd.input.MessageBody ?? ''), { tag: 'posts', path: '/blog' });
    });

    test('decodes base64 bodies', async () => {
        const { d, sent } = deps();
        const res = await handleRevalidate(event(JSON.stringify({ path: '/blog' }), { base64: true }), d);
        assert.equal(res.statusCode, 202);
        assert.deepEqual(JSON.parse(sent[0]?.input.MessageBody ?? ''), { path: '/blog' });
    });

    test('502 without leaking the SQS error to the caller', async (t) => {
        const errors = t.mock.method(console, 'error', () => undefined);
        const { d } = deps({ fail: true });
        const res = await handleRevalidate(event('{"tag":"posts"}'), d);
        assert.equal(res.statusCode, 502);
        assert.ok(!res.body.includes('123456789012'));
        assert.equal(errors.mock.callCount(), 1);
    });
});

describe('handler', () => {
    test('routes POST /_nextdeploy/revalidate to the authenticated endpoint', async () => {
        const saved = process.env['ND_REVALIDATION_SECRET'];
        process.env['ND_REVALIDATION_SECRET'] = 'not-a-real-secret';
        try {
            const res = await bridge.handler({
                version: '2.0',
                // No origin secret here, so the request must be IAM-authenticated.
                requestContext: { http: { method: 'POST' }, authorizer: { iam: { accountId: '123' } } },
                rawPath: '/_nextdeploy/revalidate',
                headers: { authorization: 'Bearer forged-forged-forged-forged' },
                body: '{"path":"/*"}',
            });
            assert.equal(res.statusCode, 401);
        } finally {
            if (saved === undefined) delete process.env['ND_REVALIDATION_SECRET'];
            else process.env['ND_REVALIDATION_SECRET'] = saved;
        }
    });

    test('disables the endpoint when no secret is configured anywhere', async () => {
        const saved = process.env['ND_REVALIDATION_SECRET'];
        delete process.env['ND_REVALIDATION_SECRET'];
        try {
            const res = await bridge.handler({ httpMethod: 'POST', path: '/_nextdeploy/revalidate', body: '{"path":"/*"}' });
            assert.equal(res.statusCode, 403);
        } finally {
            if (saved !== undefined) process.env['ND_REVALIDATION_SECRET'] = saved;
        }
    });
});

describe('CloudFront origin secret', () => {
    const SECRET = 'origin-secret-0123456789abcdef';
    /** @param {Record<string, string>} headers @returns {LambdaHttpEvent} */
    const ev = (headers) => ({ version: '2.0', rawPath: '/', requestContext: { http: { method: 'GET' } }, headers });
    const okProxy = () => Promise.resolve({ statusCode: 200, headers: {}, body: '', isBase64Encoded: true });

    test('rejects a request without the header, 403, without logging the secret', async (t) => {
        const errors = t.mock.method(console, 'error', () => undefined);
        const res = await bridge.__test__.handle(ev({}), { env: { ND_ORIGIN_SECRET: SECRET }, proxy: okProxy });
        assert.equal(res.statusCode, 403);
        assert.equal(errors.mock.callCount(), 1);
        for (const call of errors.mock.calls) assert.ok(!JSON.stringify(call.arguments).includes(SECRET));
    });

    test('rejects a wrong secret and accepts the right one (header name in any case)', async (t) => {
        t.mock.method(console, 'error', () => undefined);
        const env = { ND_ORIGIN_SECRET: SECRET };
        const wrong = await bridge.__test__.handle(ev({ 'x-nextdeploy-origin-secret': SECRET + 'x' }), { env, proxy: okProxy });
        assert.equal(wrong.statusCode, 403);
        const right = await bridge.__test__.handle(ev({ 'X-Nextdeploy-Origin-Secret': SECRET }), { env, proxy: okProxy });
        assert.equal(right.statusCode, 200);
    });

    test('guards the revalidation endpoint too', async (t) => {
        t.mock.method(console, 'error', () => undefined);
        const res = await bridge.__test__.handle({ version: '2.0', rawPath: '/_nextdeploy/revalidate', requestContext: { http: { method: 'POST' } }, headers: {} },
            { env: { ND_ORIGIN_SECRET: SECRET }, proxy: okProxy });
        assert.equal(res.statusCode, 403);
    });

    test('without a secret, refuses a request the Function URL did not authenticate (public URL), warning once', async (t) => {
        bridge.__test__.resetOriginSecretWarning();
        const errors = t.mock.method(console, 'error', () => undefined);
        const res = await bridge.__test__.handle(ev({}), { env: {}, proxy: okProxy });
        assert.equal(res.statusCode, 403);
        await bridge.__test__.handle(ev({}), { env: {}, proxy: okProxy });
        // Each refusal is logged too; the missing-secret warning only once.
        const warnings = errors.mock.calls.filter((c) => String(c.arguments[0]).includes("ND_ORIGIN_SECRET is not set"));
        assert.equal(warnings.length, 1);
    });

    test('without a secret, lets an IAM-authenticated request through (AWS_IAM URL mid-migration)', async () => {
        const iamEvent = { ...ev({}), requestContext: { http: { method: 'GET' }, authorizer: { iam: { accountId: '123' } } } };
        const res = await bridge.__test__.handle(iamEvent, { env: {}, proxy: okProxy });
        assert.equal(res.statusCode, 200);
    });

    test('strips the header before Next sees it', async () => {
        /** @type {import('node:http').IncomingHttpHeaders[]} */
        const seen = [];
        const srv = await listen((req, res) => { seen.push(req.headers); res.end('ok'); });
        try {
            await proxyToServer(ev({ 'x-nextdeploy-origin-secret': SECRET, host: 'h' }), { port: srv.port, env: {} });
            assert.equal(seen[0]?.['x-nextdeploy-origin-secret'], undefined);
        } finally {
            await srv.close();
        }
    });
});

describe('visitor IP', () => {
    /** @param {Record<string, string>} headers @returns {LambdaHttpEvent} */
    const ev = (headers) => ({ version: '2.0', rawPath: '/', requestContext: { http: { method: 'GET' } }, headers });
    /**
     * The headers server.js sees for one proxied request.
     * @param {Record<string, string>} headers
     * @returns {Promise<import('node:http').IncomingHttpHeaders>}
     */
    const seenBy = async (headers) => {
        /** @type {import('node:http').IncomingHttpHeaders[]} */
        const seen = [];
        const srv = await listen((req, res) => { seen.push(req.headers); res.end('ok'); });
        try {
            await proxyToServer(ev({ host: 'h', ...headers }), { port: srv.port, env: {} });
        } finally {
            await srv.close();
        }
        const first = seen[0];
        assert.ok(first, 'server.js saw no request');
        return first;
    };

    test('X-Forwarded-For is rebuilt from CloudFront-Viewer-Address; a client-sent value is ignored', async () => {
        const got = await seenBy({
            'x-forwarded-for': '6.6.6.6, 198.51.100.10',
            'x-real-ip': '6.6.6.6',
            'cloudfront-viewer-address': '198.51.100.10:46532',
        });
        assert.equal(got['x-forwarded-for'], '198.51.100.10');
        assert.equal(got['x-real-ip'], '198.51.100.10');
    });

    test('IPv6 viewer addresses keep every group', async () => {
        const got = await seenBy({ 'x-forwarded-for': '6.6.6.6', 'cloudfront-viewer-address': '2001:db8::1:443' });
        assert.equal(got['x-forwarded-for'], '2001:db8::1');
        const bracketed = await seenBy({ 'cloudfront-viewer-address': '[2001:db8::2]:443' });
        assert.equal(bracketed['x-forwarded-for'], '2001:db8::2');
    });

    test('without a usable viewer address, a client-sent X-Forwarded-For is dropped, not trusted', async () => {
        const missing = await seenBy({ 'x-forwarded-for': '6.6.6.6', 'x-real-ip': '6.6.6.6' });
        assert.equal(missing['x-forwarded-for'], undefined);
        assert.equal(missing['x-real-ip'], undefined);
        const garbage = await seenBy({ 'x-forwarded-for': '6.6.6.6', 'cloudfront-viewer-address': 'not-an-ip:1' });
        assert.equal(garbage['x-forwarded-for'], undefined);
    });
});

describe('startServer extras', () => {
    test('creates the Next cache dir and keeps ND_ORIGIN_SECRET from server.js', async (t) => {
        t.mock.method(console, 'error', () => undefined);
        /** @type {NodeJS.ProcessEnv[]} */
        const spawned = [];
        let made = 0;
        const child = Object.assign(new EventEmitter(), { kill: () => true });
        await startServer({
            fetchSecrets: () => Promise.resolve({}),
            spawnServer: (env) => { spawned.push(env); return /** @type {import('node:child_process').ChildProcess} */ (/** @type {unknown} */ (child)); },
            waitForServer: () => Promise.resolve(),
            exit: () => undefined,
            makeCacheDir: () => { made++; },
            env: { ND_ORIGIN_SECRET: 'x', PATH: '/bin' },
        });
        assert.equal(made, 1);
        assert.equal(spawned[0]?.['ND_ORIGIN_SECRET'], undefined);
        assert.equal(spawned[0]?.['PATH'], '/bin');
        assert.equal(bridge.__test__.NEXT_CACHE_DIR, '/tmp/nextdeploy-next-cache');
    });

    test('a cache dir failure is logged, not fatal', async (t) => {
        const errors = t.mock.method(console, 'error', () => undefined);
        /** @type {number[]} */
        const exits = [];
        const child = Object.assign(new EventEmitter(), { kill: () => true });
        await startServer({
            fetchSecrets: () => Promise.resolve({}),
            spawnServer: () => /** @type {import('node:child_process').ChildProcess} */ (/** @type {unknown} */ (child)),
            waitForServer: () => Promise.resolve(),
            exit: (code) => { exits.push(code); },
            makeCacheDir: () => { throw new Error('EROFS'); },
            env: {},
        });
        assert.deepEqual(exits, []);
        assert.equal(errors.mock.callCount(), 1);
    });
});

describe('6 MB response limit', () => {
    test('an oversized response becomes a 502 that names the limit, and is logged', async (t) => {
        const errors = t.mock.method(console, 'error', () => undefined);
        const big = { statusCode: 200, headers: {}, body: 'a'.repeat(bridge.__test__.MAX_RESPONSE_BYTES), isBase64Encoded: true };
        const res = await bridge.__test__.handle({ version: '2.0', rawPath: '/big',
            requestContext: { http: { method: 'GET' }, authorizer: { iam: { accountId: '123' } } } },
            { env: {}, proxy: () => Promise.resolve(big) });
        assert.equal(res.statusCode, 502);
        assert.match(res.body, /6 MB/);
        assert.equal(errors.mock.callCount(), 1);
        assert.match(String(errors.mock.calls[0]?.arguments[0]), /\/big/);
    });

    test('a response under the limit is returned as is', () => {
        const small = { statusCode: 200, headers: {}, body: 'abc', isBase64Encoded: true };
        assert.equal(bridge.__test__.fitResponse(small, '/'), small);
    });
});
