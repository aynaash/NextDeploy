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

## How it decides, like Next

The image Lambda takes the `images` block of your `next.config` from the build and enforces it the way Next's own optimizer does, with the same error messages:

1. **Widths and qualities.** `w` must be one of your `deviceSizes` or `imageSizes`, and `q` one of `qualities` (Next 16's default is `[75]`). Anything else is `400`.
2. **Remote images.** Only URLs matching `remotePatterns` (protocol, hostname, port, pathname and search, with Next's glob rules) or `domains` are fetched. Private and link-local addresses are refused even when a pattern matches.
3. **Local images.** `localPatterns` apply when you declare them. A local URL is fetched through your app's Function URL, so middleware runs for it exactly as it would for the browser: a redirect or a `401` there means the image is not served. Only `/_next/static/*` is read straight from S3.
4. **Formats.** JPEG, PNG, WebP and GIF are resized (never upscaled) and served as WebP when the browser accepts it. AVIF, animated GIFs and formats it cannot decode are passed through unchanged. SVG is refused unless `dangerouslyAllowSVG` is set.
5. **Origin secret.** Like the app function, it answers `403` to requests without CloudFront's origin header.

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
