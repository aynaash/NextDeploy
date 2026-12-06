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
2. **Static assets go to S3.** `.next/static/` and `public/` are left out of the zip and uploaded to S3. That keeps the package well under the AWS 250MB unzipped limit (usually **18MB to 35MB**).
3. **arm64 by default.** It builds for `arm64` (AWS Graviton2/3), which gives up to 34% better price-performance than `x86_64`.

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
