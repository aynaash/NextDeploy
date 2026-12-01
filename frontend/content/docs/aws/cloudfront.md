---
title: Amazon CloudFront Edge Distribution
lede: How NextDeploy sets up CloudFront on AWS. Origin Access Control (OAC), ACM SSL certificates, cache behaviors, and custom domains.
status: ready
sourceRef: cli/internal/serverless/aws/cloudfront.go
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

The distribution has 4 cache behaviors, one per kind of request:

```mermaid
flowchart TD
    Req["Incoming Edge Request"] --> Route{"Path Pattern"}
    Route -->|"/_next/static/*"| S3_Static["Origin: S3 / Immutable Cache 1 Year"]
    Route -->|"/static/* or public assets"| S3_Public["Origin: S3 / Cache 1 Day"]
    Route -->|"/_next/image*"| Img_Lambda["Origin: Image Optimization Lambda"]
    Route -->|"Default * (SSR/API/Actions)"| SSR_Lambda["Origin: Lambda Function URL / No-Cache"]
```

### 1. Static assets (`/_next/static/*`)
- **Origin**: Private S3 bucket.
- **Cache Policy**: `Managed-CachingOptimized` (Query strings ignored, cookies stripped, Gzip and Brotli compression enabled).
- **TTL**: 31,536,000 seconds (1 year). All chunks are content-hashed by Next.js.

### 2. Public directory files (`/favicon.ico`, `/robots.txt`, `/images/*`)
- **Origin**: Private S3 bucket.
- **TTL**: Default 86,400 seconds (24 hours).

### 3. Image optimization (`/_next/image*`)
- **Origin**: Image optimization Lambda function URL.
- **Cache Policy**: Keys on `url`, `w`, and `q` query parameters; forwards `Accept` header.

### 4. Dynamic SSR and API routes (`*`)
- **Origin**: Next.js SSR Lambda function URL.
- **Cache Policy**: `Managed-CachingDisabled` (All query strings, cookies, and HTTP headers forwarded to Lambda).

---

## Origin Access Control (OAC)

NextDeploy uses Origin Access Control (OAC), not the older Origin Access Identity (OAI). That means:
- CloudFront signs its requests to S3 with SigV4.
- All public access to the S3 bucket is blocked (`BlockPublicAcls`, `BlockPublicPolicy`, `IgnorePublicAcls`, `RestrictPublicBuckets`).
- Server-side encryption (SSE-KMS and SSE-S3) works.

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
