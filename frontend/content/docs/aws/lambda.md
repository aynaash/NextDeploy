---
title: AWS Lambda Compute Engine
lede: How NextDeploy packages Next.js standalone for AWS Lambda, how to size memory, and how it deals with cold starts.
status: ready
sourceRef: cli/internal/serverless/aws/lambda.go, shared/config/types.go
related:
  - title: Lambda Bridge Adapter
    href: /docs/aws/lambda-bridge
  - title: Secrets & Lambda Extension
    href: /docs/secrets/lambda-extension
  - title: CloudFront Edge CDN
    href: /docs/aws/cloudfront
---

## Packaging Next.js standalone

For AWS Lambda, NextDeploy packages the output of `output: 'standalone'` in your `next.config.mjs`:

1. **Only what the server needs.** The zip holds `.next/standalone`, the server files it needs, and the minimum node_modules to run.
2. **Hashed build assets go to S3.** Only `.next/static/` is left out of the zip and uploaded to S3, where CloudFront serves it. `public/` and the prerendered pages (`.html`, `.rsc`) stay in the zip, so Next serves them with your middleware in front, exactly as under `next start`. Dotenv files (`.env*`), source maps and the build cache are never shipped.
3. **A writable cache.** Lambda's code directory is read-only, so the zip links `.next/cache` to `/tmp/nextdeploy-next-cache`, which the bridge creates at startup. Next's image and fetch caches work, per execution environment.
4. **arm64 by default.** It builds for `arm64` (AWS Graviton2/3), which gives up to 34% better price-performance than `x86_64`.

---

## Configuration reference

Set Lambda runtime parameters in `nextdeploy.yml`:

```yaml


serverless:
  provider: aws
  region: us-east-1
  memory_size: 1536       # Megabytes (default: 1024, recommended: 1536)
  timeout: 30             # Execution timeout in seconds (default: 30)
  runtime: nodejs26.x     # Node.js runtime version (default; older versions warn on deploy)
  handler: server.handler # Exported bridge handler
  warmer: true            # Enables EventBridge warmer ping every 5 minutes
```

---

## IAM: one role per app and environment

Each app and environment gets its own execution role, `nextdeploy-<app>-<env>`. Its inline policy grants exactly:

- `s3:GetObject` on the assets bucket's `/_next/static/*` and `isr-tag-map.json`;
- the app's own secret, `nextdeploy/apps/<app>/<env>`;
- its own revalidation queue;
- `cloudfront:CreateInvalidation` on its own distribution.

Earlier versions shared `nextdeploy-serverless-role` across every app in the account, with access to every NextDeploy secret, bucket and queue. Deploys move their functions to the new role; the shared role is left in place for apps not redeployed yet, so delete it once none use it. If you set `serverless.iam_role`, the main function keeps that role.

## Deploy zips and rollback

Deploy zips and their history live in a private bucket of their own, `nextdeploy-<app>-<env>-deploys-<account>`, which CloudFront cannot read. The first deploy after upgrading carries the old history over from the assets bucket, so `nextdeploy rollback` still reaches older zips there.

---

## Memory and CPU

On Lambda, the CPU you get depends on the memory you configure:

| Memory (MB) | vCPU Equivalent | Cold Start | Typical SSR Latency | Cost Impact |
| :--- | :--- | :--- | :--- | :--- |
| **512 MB** | 0.3 vCPU | ~1200ms | 85ms | Lowest baseline |
| **1024 MB** | 0.6 vCPU | ~650ms | 38ms | Good balance |
| **1536 MB (Recommended)** | 1.0 Full vCPU | ~380ms | 18ms | Optimal execution speed |
| **3008 MB** | 2.0 vCPU | ~250ms | 14ms | High-concurrency heavy compute |

---

## Reducing cold starts

NextDeploy has two ways to cut cold start time:

### 1. Lambda warmer (`warmer: true`)
With this on, NextDeploy creates an Amazon EventBridge rule that pings the function every 5 minutes with `{ "source": "nextdeploy-warmer" }`. The bridge sees the ping and returns right away without touching Next.js routing, which keeps execution environments warm around the clock.

### 2. AWS Secrets Manager extension
Rather than fetch secrets over HTTPS from inside the handler, NextDeploy adds the official AWS Secrets Manager Extension layer. It caches secrets in memory in a local HTTP daemon.
