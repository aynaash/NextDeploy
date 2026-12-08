// @ts-check
'use strict';

// Integration tests for bridge.js's AWS interactions against kumo, a local AWS
// emulator (github.com/sivchari/kumo). `npm run test:aws` starts kumo and sets
// KUMO_ENDPOINT (e.g. http://localhost:4566); without it every test skips.
//
// - Revalidation: the real @aws-sdk/client-sqs client sends to a kumo FIFO
//   queue, and the test receives the message bridge.js produced.
// - Secrets: kumo does not emulate the AWS Parameters and Secrets Lambda
//   Extension, so a small fake extension here serves
//   GET /secretsmanager/get?secretId=... by calling kumo's GetSecretValue.
//   Like the real one it requires X-Aws-Parameters-Secrets-Token (the
//   function's AWS_SESSION_TOKEN). The status it uses for a bad token (401)
//   is this fake's choice; bridge.js treats every non-200 the same way.
// - Every case checks that no secret bytes reach the logs.

const nodeTest = require('node:test');
const assert = require('node:assert/strict');
const http = require('node:http');
const { SQSClient, CreateQueueCommand, ReceiveMessageCommand, SendMessageCommand } = require('@aws-sdk/client-sqs');

process.env['ND_BRIDGE_NO_WARMUP'] = '1';

const bridge = require('./bridge.js');

const { fetchSecrets, handleRevalidate, startServer, SecretsError } = bridge.__test__;

const ENDPOINT = process.env['KUMO_ENDPOINT'] ?? '';
const SKIP = ENDPOINT === '' ? 'KUMO_ENDPOINT is unset: run via `npm run test:aws`, which starts kumo' : false;

/** @param {string} name @param {import('node:test').TestFn} fn */
const test = (name, fn) => { void nodeTest.test(name, { skip: SKIP }, fn); };

const RUN = crypto.randomUUID().slice(0, 8);
const SECRET_VALUE = `pg://admin:hunter2-${RUN}-pässwörd@db/app`;
const TOKEN = `session-token-${RUN}`;
const REVAL_SECRET = `reval-secret-${RUN}-0123456789`;

/**
 * Calls a kumo JSON-protocol API. kumo needs no SigV4 signature.
 * @param {string} target e.g. "secretsmanager.GetSecretValue"
 * @param {Record<string, unknown>} body
 * @returns {Promise<{ status: number, text: string }>}
 */
const kumoJson = async (target, body) => {
    const res = await fetch(ENDPOINT, {
        method: 'POST',
        headers: { 'content-type': 'application/x-amz-json-1.1', 'x-amz-target': target },
        body: JSON.stringify(body),
    });
    return { status: res.status, text: await res.text() };
};

/**
 * Fake Parameters and Secrets extension backed by kumo's Secrets Manager.
 * @returns {Promise<{ port: number, close: () => Promise<void> }>}
 */
const startFakeExtension = () => new Promise((resolve) => {
    const server = http.createServer((req, res) => {
        void (async () => {
            const url = new URL(req.url ?? '/', 'http://localhost');
            if (req.method !== 'GET' || url.pathname !== '/secretsmanager/get') {
                res.writeHead(404).end();
                return;
            }
            if (req.headers['x-aws-parameters-secrets-token'] !== TOKEN) {
                res.writeHead(401, { 'content-type': 'text/plain' }).end('unauthorized');
                return;
            }
            const secretId = url.searchParams.get('secretId') ?? '';
            const upstream = await kumoJson('secretsmanager.GetSecretValue', { SecretId: secretId });
            res.writeHead(upstream.status, { 'content-type': 'application/json' }).end(upstream.text);
        })().catch(() => { res.writeHead(500).end(); });
    });
    server.listen(0, '127.0.0.1', () => {
        const addr = server.address();
        assert.ok(addr !== null && typeof addr === 'object');
        resolve({
            port: addr.port,
            close: () => new Promise((done) => { server.closeAllConnections(); server.close(() => { done(); }); }),
        });
    });
});

/**
 * Creates a secret in kumo and returns its name.
 * @param {string} suffix
 * @param {{ SecretString?: string, SecretBinary?: string }} value
 */
const createSecret = async (suffix, value) => {
    const name = `nextdeploy/${RUN}/${suffix}`;
    const res = await kumoJson('secretsmanager.CreateSecret', { Name: name, ...value });
    assert.equal(res.status, 200, res.text);
    return name;
};

/**
 * Captures console output for the duration of a test.
 * @param {import('node:test').TestContext} t
 * @returns {() => string} everything logged so far
 */
const captureLogs = (t) => {
    /** @type {unknown[][]} */
    const lines = [];
    t.mock.method(console, 'log', (/** @type {unknown[]} */ ...a) => { lines.push(a); });
    t.mock.method(console, 'error', (/** @type {unknown[]} */ ...a) => { lines.push(a); });
    return () => JSON.stringify(lines);
};

/** @param {string} logs */
const assertNoSecretBytes = (logs) => {
    assert.ok(!logs.includes('hunter2'), 'secret bytes reached the logs');
    assert.ok(!logs.includes(TOKEN), 'the session token reached the logs');
};

/**
 * @param {number} port
 * @param {string} secretName
 * @returns {NodeJS.ProcessEnv}
 */
const lambdaEnv = (port, secretName) => ({
    ND_SECRET_NAME: secretName,
    AWS_SESSION_TOKEN: TOKEN,
    PARAMETERS_SECRETS_EXTENSION_HTTP_PORT: String(port),
});

test('secrets: present secret loads end to end through the extension contract', async (t) => {
    const logs = captureLogs(t);
    const ext = await startFakeExtension();
    try {
        const name = await createSecret('ok', { SecretString: JSON.stringify({ DATABASE_URL: SECRET_VALUE, POOL: 5 }) });
        const secrets = await fetchSecrets({ env: lambdaEnv(ext.port, name) });
        assert.deepEqual(secrets, { DATABASE_URL: SECRET_VALUE, POOL: '5' });
        assertNoSecretBytes(logs());
    } finally { await ext.close(); }
});

test('secrets: missing secret rejects with SecretsError and startServer refuses to boot', async (t) => {
    const logs = captureLogs(t);
    const ext = await startFakeExtension();
    try {
        const env = lambdaEnv(ext.port, `nextdeploy/${RUN}/does-not-exist`);
        await assert.rejects(fetchSecrets({ env }), SecretsError);
        /** @type {number[]} */
        const exits = [];
        let spawned = false;
        await startServer({
            fetchSecrets: () => fetchSecrets({ env }),
            spawnServer: () => { spawned = true; throw new Error('must not spawn'); },
            waitForServer: () => Promise.resolve(),
            exit: (code) => { exits.push(code); },
            makeCacheDir: () => undefined,
            env,
        });
        assert.deepEqual(exits, [1]);
        assert.equal(spawned, false);
        assertNoSecretBytes(logs());
    } finally { await ext.close(); }
});

test('secrets: a wrong session token is refused like the real extension', async (t) => {
    const logs = captureLogs(t);
    const ext = await startFakeExtension();
    try {
        const name = await createSecret('token', { SecretString: JSON.stringify({ K: SECRET_VALUE }) });
        await assert.rejects(fetchSecrets({ env: { ...lambdaEnv(ext.port, name), AWS_SESSION_TOKEN: 'wrong' } }), SecretsError);
        assertNoSecretBytes(logs());
    } finally { await ext.close(); }
});

test('secrets: an envelope without SecretString (binary secret) rejects', async (t) => {
    const logs = captureLogs(t);
    const ext = await startFakeExtension();
    try {
        const name = await createSecret('binary', { SecretBinary: Buffer.from(SECRET_VALUE).toString('base64') });
        await assert.rejects(fetchSecrets({ env: lambdaEnv(ext.port, name) }), (err) => err instanceof SecretsError && err.code === 'bad-envelope');
        assertNoSecretBytes(logs());
    } finally { await ext.close(); }
});

test('secrets: a SecretString that is not JSON rejects without echoing it', async (t) => {
    const logs = captureLogs(t);
    const ext = await startFakeExtension();
    try {
        const name = await createSecret('notjson', { SecretString: `DATABASE_URL=${SECRET_VALUE}` });
        await assert.rejects(fetchSecrets({ env: lambdaEnv(ext.port, name) }), (err) => {
            assert.ok(err instanceof SecretsError);
            assert.equal(err.code, 'bad-json');
            assert.ok(!err.message.includes('hunter2'));
            return true;
        });
        assertNoSecretBytes(logs());
    } finally { await ext.close(); }
});

test('secrets: ND_SECRETS_MODE=env never calls the extension', async (t) => {
    const logs = captureLogs(t);
    // No extension is running on this port; a call would reject.
    const secrets = await fetchSecrets({ env: { ...lambdaEnv(1, 'nextdeploy/any'), ND_SECRETS_MODE: 'env' } });
    assert.deepEqual(secrets, {});
    assertNoSecretBytes(logs());
});

/** @returns {Promise<{ client: SQSClient, queueUrl: string }>} */
const kumoQueue = async () => {
    const client = new SQSClient({
        endpoint: ENDPOINT,
        region: 'us-east-1',
        credentials: { accessKeyId: 'test', secretAccessKey: 'test' },
        // kumo's QueueUrl names its default port; send to ENDPOINT instead.
        useQueueUrlAsEndpoint: false,
    });
    // Same shape as cli/internal/serverless/aws/sqs.go creates.
    const out = await client.send(new CreateQueueCommand({
        QueueName: `nextdeploy-${RUN}-revalidation.fifo`,
        Attributes: { FifoQueue: 'true', ContentBasedDeduplication: 'true' },
    }));
    assert.ok(out.QueueUrl !== undefined);
    return { client, queueUrl: out.QueueUrl };
};

test('revalidation: bridge.js enqueues to a FIFO queue and the message arrives', async (t) => {
    const logs = captureLogs(t);
    const { client, queueUrl } = await kumoQueue();
    try {
        const res = await handleRevalidate({
            version: '2.0',
            requestContext: { http: { method: 'POST' } },
            rawPath: '/_nextdeploy/revalidate',
            headers: { authorization: `Bearer ${REVAL_SECRET}`, 'content-type': 'application/json' },
            body: JSON.stringify({ tag: 'posts', path: '/blog', ignored: true }),
        }, { secret: REVAL_SECRET, queueUrl, sqs: () => client });
        assert.equal(res.statusCode, 202, res.body);

        const got = await client.send(new ReceiveMessageCommand({
            QueueUrl: queueUrl, MaxNumberOfMessages: 10, WaitTimeSeconds: 1,
        }));
        const msgs = got.Messages ?? [];
        assert.equal(msgs.length, 1);
        const msg = msgs[0];
        assert.ok(msg);
        assert.deepEqual(JSON.parse(msg.Body ?? ''), { tag: 'posts', path: '/blog' });
        // kumo v0.33.1 does not return the MessageGroupId system attribute. The
        // FIFO queue refuses sends without one (last test in this file), so a
        // delivered message proves bridge.js set it; the unit test checks the
        // value (REVALIDATE_MESSAGE_GROUP).
        assert.ok(!logs().includes(REVAL_SECRET));
    } finally { client.destroy(); }
});

test('revalidation: a forged token never reaches the queue', async (t) => {
    captureLogs(t);
    const { client, queueUrl } = await kumoQueue();
    try {
        const res = await handleRevalidate({
            version: '2.0',
            requestContext: { http: { method: 'POST' } },
            rawPath: '/_nextdeploy/revalidate',
            headers: { authorization: 'Bearer forged-forged-forged-forged' },
            body: JSON.stringify({ path: '/forged' }),
        }, { secret: REVAL_SECRET, queueUrl, sqs: () => client });
        assert.equal(res.statusCode, 401);
        const got = await client.send(new ReceiveMessageCommand({ QueueUrl: queueUrl, MaxNumberOfMessages: 10, WaitTimeSeconds: 1 }));
        for (const m of got.Messages ?? []) assert.ok(!(m.Body ?? '').includes('/forged'));
    } finally { client.destroy(); }
});

test('revalidation: the queue rejects a FIFO send without MessageGroupId (the pre-fix request)', async () => {
    const { client, queueUrl } = await kumoQueue();
    try {
        await assert.rejects(client.send(new SendMessageCommand({ QueueUrl: queueUrl, MessageBody: '{"tag":"posts"}' })), Error);
    } finally { client.destroy(); }
});
