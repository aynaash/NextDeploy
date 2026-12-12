---
title: Amazon CloudFront Edge Distribution
lede: How NextDeploy sets up CloudFront on AWS. Cache behaviors, the origin secret, security headers, ACM SSL certificates, and custom domains.
status: ready
sourceRef: cli/internal/serverless/aws/cloudfront.go, internal/packaging/runtime/bridge.js
related:
  - title: AWS Lambda Compute
    href: /docs/aws/lambda
  - title: Image Optimization
    href: /docs/aws/image-optimization
---

## Overview

Every NextDeploy serverless deployment on AWS sits behind Amazon CloudFront. It is the CDN and the front door for all requests.

`nextdeploy plan` and `nextdeploy ship` create and update the distribution. Running them again with no changes changes nothing.

---

## Cache behaviors

The distribution has at most 3 cache behaviors:

```mermaid
flowchart TD
    Req["Incoming Edge Request"] --> Route{"Path Pattern"}
    Route -->|"/_next/static/*"| S3_Static["Origin: S3 / Immutable Cache 1 Year"]
    Route -->|"/_next/image*"| Img_Lambda["Origin: Image Optimization Lambda"]
    Route -->|"Default * (pages, public/, API, Actions)"| SSR_Lambda["Origin: Lambda Function URL"]
```

### 1. Static assets (`/_next/static/*`)
- **Origin**: Private S3 bucket. This is the only path CloudFront reads from S3.
- **Cache Policy**: `Managed-CachingOptimized` (Query strings ignored, cookies stripped, Gzip and Brotli compression enabled).
- **TTL**: 31,536,000 seconds (1 year). All chunks are content-hashed by Next.js.

### 2. Image optimization (`/_next/image*`)
- **Origin**: Image optimization Lambda function URL (only when `image_optimization: true`).
- **Cache Policy**: Keys on `url`, `w`, and `q` query parameters; forwards `Accept` header.

### 3. Everything else (`*`)
- **Origin**: The Next.js Lambda function URL. Pages, `public/` files, `/_next/data`, API routes and Server Actions all go here, so middleware (`proxy.ts`) runs for every one of them, as it does under `next start`.
- **Cache Policy**: `NextDeploy-SSR-RespectOriginCC-v2`. It honors the `Cache-Control` your app sends, and its cache key holds every query string, every cookie, and the request headers Next varies a response on: `RSC`, `Next-Router-State-Tree`, `Next-Router-Prefetch`, `Next-Router-Segment-Prefetch`, `Next-Url`, plus `Accept-Language` and `Authorization`. CloudFront ignores `Vary`, so without these an RSC payload cached for a client navigation could be served as a page.

`public/` files ship inside the Lambda zip and Next serves them, with middleware in front. Earlier versions uploaded `public/` to the bucket root and served `/_next/*` and `/assets/*` from S3, which skipped middleware and could shadow app routes; the next deploy removes those behaviors.

---

## Security headers

CloudFront adds HSTS, `X-Content-Type-Options`, `Referrer-Policy` and `X-XSS-Protection`, plus a default Content-Security-Policy and `X-Frame-Options: DENY`, only when your app's response does not set them: every header your app sends wins. If your `next.config` sets its own `Content-Security-Policy`, CloudFront adds neither CSP nor `X-Frame-Options`, since your policy may allow framing that `DENY` would block.

---

## How CloudFront reaches your functions

- **S3**: Origin Access Control (OAC), not the older OAI. CloudFront signs its requests to S3 with SigV4, the bucket blocks all public access, and the bucket policy lets this distribution `s3:GetObject` on `/_next/static/*` only (every object for a static export). No `ListBucket`.
- **Lambda**: the Function URLs have auth type `NONE`, and CloudFront sends a per-app, per-environment origin secret in the `x-nextdeploy-origin-secret` header. The bridge and the image Lambda compare it in constant time and answer `403` to anything without it, so requests that skip CloudFront (and its cache, headers and WAF) are refused. The secret is generated on the first deploy, kept in the distribution's origin config and the functions' environment, and reused on later deploys; it is never logged.

Earlier versions signed Lambda requests with an OAC and `AWS_IAM` auth. That replaced the viewer's `Authorization` header and could not sign POST bodies, so Bearer auth and some POSTs failed. The first deploy with this version migrates in an order that never leaves a gap: CloudFront starts sending the secret (and NextDeploy waits until it is deployed), the new code that checks it goes live, the Function URLs switch to `NONE`, and finally the Lambda OAC is removed.

---

## The visitor's IP address

Next.js and your code usually read the visitor's IP from `X-Forwarded-For` (rate limits, audit logs, `request.headers`). Behind CloudFront that header can't be trusted as it arrives: a visitor can send their own `X-Forwarded-For: 1.2.3.4`, and CloudFront appends the real address after it instead of replacing it. Code that reads the first entry would then see `1.2.3.4`.

So the bridge drops any `X-Forwarded-For` and `X-Real-IP` the visitor sent, and sets both to the address from `CloudFront-Viewer-Address`. CloudFront sets that header itself, as `ip:port` (`198.51.100.10:46532`, or `2001:db8::1:46532` for IPv6), and the bridge keeps only the IP. The origin request policy, `Managed-AllViewerExceptHostHeader`, is what forwards it to the function.

In your app, the first (and only) entry of `X-Forwarded-For` is the visitor:

```ts
const ip = (await headers()).get('x-forwarded-for') // "198.51.100.10"
```

If the viewer address is missing or isn't an IP address, neither header is sent, so code that needs an IP should handle it being absent.

---

## Custom domains and ACM certificates

To bind your custom domain (e.g. `app.example.com`):

```yaml
app:
  domain:
    name: app.example.com
```

When you set a custom domain:
1. NextDeploy requests a public certificate from AWS Certificate Manager (ACM) in `us-east-1`, because CloudFront requires that region.
2. NextDeploy doesn't create DNS records for you, wherever your DNS lives (Route53, Cloudflare, GoDaddy, Namecheap). It prints the CNAME validation name and target in the terminal, and writes them to `.nextdeploy/dns.md`. If you use Route53, it also tells you which ALIAS record to add at the apex.
3. Once you've added the records and the certificate is issued, the next deploy attaches it to CloudFront.
