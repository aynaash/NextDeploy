---
title: AWS Lambda Bridge Adapter
lede: The small Node.js entry point that starts the Next.js standalone server inside Lambda and forwards each Function URL event to it over loopback HTTP.
status: ready
sourceRef: internal/packaging/runtime/bridge.js, internal/packaging/serverless_packager.go, cli/internal/serverless/aws/lambda.go
related:
  - title: AWS Lambda Compute
    href: /docs/aws/lambda
  - title: CloudFront Distribution
    href: /docs/aws/cloudfront
---

## Why you need a bridge

AWS Lambda doesn't speak plain HTTP. It calls a handler function with a JSON event (payload format 2.0 for a Function URL, 1.0 for older API Gateway events) and expects a JSON result with `statusCode`, `headers`, and a `body`.

The Next.js standalone `server.js` is an ordinary Node.js HTTP server. It wants real HTTP requests on a port.

So NextDeploy puts `bridge.js` into the function zip as the handler (`bridge.handler`). It has no npm dependencies of its own. The only module it loads outside Node's standard library is the AWS SDK SQS client that the Lambda runtime already ships, and only for revalidation.

---

## From event to HTTP and back

The bridge doesn't fake Node's request and response objects. It runs the real `server.js` as a child process on `127.0.0.1:3000` and talks to it over HTTP, the way a reverse proxy would:

```mermaid
flowchart LR
    Event["Function URL event (JSON)"] --> Bridge["bridge.js handler"]
    Bridge -->|"HTTP on 127.0.0.1:3000"| Server["Next.js server.js (child process)"]
    Server -->|"HTTP response"| Bridge
    Bridge -->|"Whole body, base64"| Result["Lambda result (JSON)"]
```

For each invocation the bridge:

1. Rebuilds the request: method, path and query string, headers, the `cookies` array joined back into one `Cookie` header, and the body (decoded from base64 when the event says so).
2. Sets `Host` and `X-Forwarded-Host` to your public domain (`ND_CUSTOM_DOMAIN`, then `ND_CF_DOMAIN`), and `X-Forwarded-Proto: https`. Behind CloudFront the `Host` header is the Function URL's own domain, so without this Next would build wrong URLs and its Origin check would reject Server Actions.
3. Drops any `X-Forwarded-For` and `X-Real-IP` the visitor sent and sets both from `CloudFront-Viewer-Address`, so the IP your app sees can't be faked. See [The visitor's IP address](/docs/aws/cloudfront#the-visitors-ip-address).
4. Sends it to `server.js`, collects the whole response, and turns it into the Lambda result.

---

## What the bridge handles

### 1. Buffered responses and the 6 MB limit
The bridge buffers each response and returns it to the Function URL in one piece (it does not use Lambda response streaming). AWS caps a buffered Function URL response at 6 MB after base64 encoding. When a response would be larger, the bridge answers `502` with `{"error":"response too large for AWS Lambda (6 MB buffered limit)"}` and logs the path and size, instead of the opaque failure Lambda gives. Serve large files from `public/` or object storage, or paginate.

### 2. The origin secret
CloudFront adds an `x-nextdeploy-origin-secret` header to every request it sends. When `ND_ORIGIN_SECRET` is set, the bridge compares the header against it in constant time and answers `403` if it's missing or wrong (logging the path, never the value). It removes the header before Next sees the request, and doesn't pass `ND_ORIGIN_SECRET` to `server.js`. A function deployed before the secret existed has no `ND_ORIGIN_SECRET`, and then every request passes.

### 3. Multi-value headers and Set-Cookie
Serverless adapters are known for dropping all but one `Set-Cookie` header. The bridge puts every `Set-Cookie` header into the `cookies` array for payload 2.0 (and into `multiValueHeaders` for 1.0):
```json
{
  "cookies": [
    "session_id=abc; Path=/; Secure; HttpOnly",
    "theme=dark; Path=/; Max-Age=31536000"
  ]
}
```

### 4. Bodies are always base64
The bridge doesn't look at `Content-Type`. Every response body goes back base64-encoded with `isBase64Encoded: true`, so images, fonts and text all arrive byte for byte. That's why the 6 MB limit above is measured after base64.

### 5. Cold starts
The bridge starts `server.js` when Lambda loads the module, before the first event:
1. If `ND_SECRET_NAME` is set, it fetches your secrets from the AWS Parameters and Secrets Lambda Extension on localhost and passes them to `server.js` as environment variables. If that fails it refuses to start, so you get a clear init error instead of an app running without its secrets. With `ND_SECRETS_MODE=env` the secrets are already in the Lambda environment and the fetch is skipped.
2. It spawns `server.js` and waits up to 10 seconds for it to accept a TCP connection on port 3000.
3. Every invocation waits for that start, then reuses the running server. A warm invocation only adds the loopback HTTP hop.

If `server.js` exits at any point, the bridge exits too, so Lambda replaces the sandbox instead of keeping one that fails every request.

### 6. Revalidation
`POST /_nextdeploy/revalidate` with `Authorization: Bearer <ND_REVALIDATION_SECRET>` and a body like `{"path":"/blog"}` or `{"tag":"posts"}` never reaches Next. The bridge puts it on the revalidation SQS queue and answers `202`. The revalidator Lambda reads the queue and invalidates CloudFront. Without a secret of at least 16 characters in your app secrets, the endpoint answers `403`.
