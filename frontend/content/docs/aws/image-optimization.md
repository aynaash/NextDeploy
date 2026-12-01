---
title: AWS Image Optimization
lede: On-demand image resizing and AVIF/WebP conversion on AWS, using a separate Lambda with Sharp, S3 as the source, and CloudFront for caching.
status: ready
sourceRef: shared/nextcore/nextconfig.go, cli/internal/serverless/aws/cloudfront.go
related:
  - title: CloudFront Distribution
    href: /docs/aws/cloudfront
  - title: AWS Lambda Compute
    href: /docs/aws/lambda
  - title: Go Sidecar (VPS counterpart)
    href: /docs/vps/go-sidecar
---

## Overview

In Next.js, the `<Image />` component serves resized images in WebP/AVIF through `/_next/image?url=...&w=...&q=...`.

On AWS, if you do that image work inside the main SSR Lambda, it fights your pages for CPU and memory and slows them down. So NextDeploy gives images their own Lambda:

```mermaid
flowchart LR
    Browser["Browser Request"] --> CF["CloudFront Edge CDN"]
    CF -->|"Cache Hit"| EdgeCache["Return WebP / AVIF Cache"]
    CF -->|"Cache Miss /_next/image"| ImgLambda["Dedicated Image Lambda (ARM64 / Sharp)"]
    ImgLambda -->|"Fetch Source Asset"| S3["Private S3 Bucket (OAC)"]
    ImgLambda -->|"Fetch External Allowed Origin"| Ext["Remote Allowed Domain"]
    ImgLambda -->|"Optimized Bytes"| CF
```

---

## The image Lambda

When you set `serverless.image_optimization: true` in `nextdeploy.yml`:

1. **A separate Lambda function.** NextDeploy creates `<app>-image-optimizer`, set up for CPU-heavy resizing:
   - **Architecture**: `arm64` (AWS Graviton) for 20% lower cost and higher Sharp SIMD throughput.
   - **Memory**: 1536 MB (a good balance between vCPU allocation and Lambda cost).
   - **Binaries**: precompiled Linux ARM64 libvips and Sharp are bundled in.
2. **Its own CloudFront cache behavior**:
   - Path Pattern: `/_next/image*`
   - Cache Policy: Keys on `url`, `w` (width), and `q` (quality) query parameters.
   - Origin Request Policy: Forwards `Accept` headers (`image/avif`, `image/webp`) so CloudFront caches format variants separately.
   - TTL: Default 30 days (`Cache-Control: public, max-age=2592000, immutable`).

---

## Configuration

Enable image optimization in `nextdeploy.yml`:

```yaml
serverless:
  provider: aws
  region: us-east-1
  image_optimization: true # Deploys dedicated image optimizer Lambda
```

NextDeploy reads your image settings from `next.config.{js,mjs,ts}` at build time:

```javascript
// next.config.mjs
export default {
  images: {
    formats: ['image/avif', 'image/webp'],
    deviceSizes: [640, 750, 828, 1080, 1200, 1920, 2048],
    imageSizes: [16, 32, 48, 64, 96, 128, 256, 384],
    remotePatterns: [
      {
        protocol: 'https',
        hostname: 'images.unsplash.com',
      },
      {
        protocol: 'https',
        hostname: 'cdn.sanity.io',
      },
    ],
  },
};
```

---

## Security and SSRF protection

An image endpoint that fetches URLs is an easy target for Server-Side Request Forgery (SSRF), so NextDeploy locks it down:
1. **Allowlisted remote hosts.** Only hostnames in `remotePatterns` or `domains` can be processed. Any other external URL gets `400 Bad Request`.
2. **Private S3 fetches.** Relative images (`/hero.png`) are fetched from your private S3 bucket with SigV4 credentials. The bucket needs no public read access.
3. **Clamped widths.** Width parameters are clamped to your `deviceSizes` and `imageSizes`, so nobody can take the Lambda down by asking for arbitrary sizes.

---

## Turning optimization off

If your images are static banners, or you already use an image CDN (Cloudinary, Imgix), you can skip all of this:
```javascript
// next.config.mjs
export default {
  images: {
    unoptimized: true,
  },
};
```
With `unoptimized: true`, CloudFront serves the original files from S3 and the image Lambda is neither deployed nor invoked.
