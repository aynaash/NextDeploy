---
title: AWS Lambda Bridge Adapter
lede: The streaming HTTP adapter that turns API Gateway and Lambda Function URL events into requests the Next.js standalone server understands.
status: ready
sourceRef: cli/internal/serverless/aws/lambda.go, shared/nextcore/
related:
  - title: AWS Lambda Compute
    href: /docs/aws/lambda
  - title: CloudFront Distribution
    href: /docs/aws/cloudfront
---

## Why you need a bridge

AWS Lambda doesn't speak plain HTTP. It receives JSON events (API Gateway v2 HTTP API format or Lambda Function URL format) and expects a JSON response with `statusCode`, `headers`, and a base64-encoded `body`.

The Next.js standalone server is an ordinary Node.js `http.Server`. It expects Node `http.IncomingMessage` and `http.ServerResponse` streams.

So NextDeploy puts a small Lambda bridge, with no dependencies, into the server package to translate between the two.

---

## From event to stream and back

```mermaid
flowchart LR
    Event["Lambda JSON Event Payload v2.0"] --> Bridge["NextDeploy Lambda Bridge"]
    Bridge -->|"Transform Headers, Cookies, Query"| Req["Mock http.IncomingMessage Stream"]
    Req --> NextServer["Next.js Standalone Server"]
    NextServer -->|"Render Stream / Server Actions"| Res["Mock http.ServerResponse Stream"]
    Res --> Bridge
    Bridge -->|"Collect Buffers & Headers"| JSON["Lambda Response Envelope / Streaming Response"]
```

---

## What the bridge handles

### 1. Buffered responses and the 6 MB limit
The bridge buffers each response and returns it to the Function URL in one piece (it does not use Lambda response streaming). AWS caps a buffered Function URL response at 6 MB after base64 encoding. When a response would be larger, the bridge answers `502` with `{"error":"response too large for AWS Lambda (6 MB buffered limit)"}` and logs the path and size, instead of the opaque failure Lambda gives. Serve large files from `public/` or object storage, or paginate.

### 1b. The origin secret
Every request must carry the `x-nextdeploy-origin-secret` header CloudFront adds. The bridge compares it in constant time against `ND_ORIGIN_SECRET`, answers `403` without it (logging the path, never the value), removes the header before Next sees it, and does not pass `ND_ORIGIN_SECRET` to `server.js`.

### 2. Multi-value headers and Set-Cookie
Serverless adapters are known for dropping all but one `Set-Cookie` header. The NextDeploy bridge puts every `Set-Cookie` header into the API Gateway `cookies` array:
```json
{
  "cookies": [
    "session_id=abc; Path=/; Secure; HttpOnly",
    "theme=dark; Path=/; Max-Age=31536000"
  ]
}
```

### 3. Binary and base64 detection
The bridge looks at the outgoing `Content-Type`. For binary types (`image/*`, `application/octet-stream`, `font/*`, `application/pdf`) it base64-encodes the body and sets `isBase64Encoded: true`. Text and JSON go out unencoded, which saves the encoding work.

### 4. Cold starts
The bridge sets up the Next.js request handler outside the Lambda handler function. On a cold start:
1. Environment variables and secrets from AWS Secrets Manager are loaded.
2. The Next.js routing tree and compiled server files are parsed into memory once.
3. Later invocations reuse that handler, so warm invocations take under **15ms**.
