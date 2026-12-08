---
title: Incremental Static Regeneration (ISR) on AWS
lede: How NextDeploy runs ISR on AWS. Revalidation happens in the background through SQS, and CloudFront is invalidated when the new page is ready.
status: ready
sourceRef: shared/nextcore/routes.go, cli/internal/serverless/aws/sqs.go
related:
  - title: AWS Lambda Compute
    href: /docs/aws/lambda
  - title: CloudFront Edge CDN
    href: /docs/aws/cloudfront
  - title: Build Metadata
    href: /docs/concepts/metadata
---

## Overview

Incremental Static Regeneration (ISR) lets a Next.js app update static pages in the background without rebuilding the whole app.

In many serverless setups, when a user's request triggers revalidation of a stale page, that user waits while the page re-renders. NextDeploy moves the re-render off the request path with Amazon SQS:

```mermaid
sequenceDiagram
    autonumber
    actor User
    participant CF as CloudFront CDN
    participant SSR as Next.js SSR Lambda
    participant SQS as Revalidation SQS Queue
    participant Reval as Revalidation Worker Lambda
    participant S3 as S3 Static Storage

    User->>CF: GET /blog/post-1
    CF-->>User: Return Stale Cached HTML (Instant)
    Note over CF,SSR: Cache TTL Expired (e.g. revalidate: 60)
    CF->>SSR: Trigger Background Revalidate Notification
    SSR->>SQS: Push Revalidation Job { path: "/blog/post-1", tags: [...] }
    SQS->>Reval: Event Driven Trigger
    Reval->>Reval: Render Fresh Prerendered HTML & JSON
    Reval->>S3: Upload Fresh Assets to S3
    Reval->>CF: Invalidate CloudFront Path /blog/post-1
```

---

## How the pieces fit

When you set `serverless.isr_revalidation: true` in `nextdeploy.yml`, NextDeploy creates:

1. **An SQS queue (`nextdeploy-<app>-<env>-revalidation.fifo`)**:
   - Holds revalidation requests until a worker picks them up.
   - Has a Dead-Letter Queue (DLQ) that catches failed render jobs. User requests are not affected.
2. **A revalidation worker Lambda (`<app>-revalidation-worker`)**:
   - Runs on each SQS message.
   - Calls the Next.js page renderer to produce fresh HTML and the RSC payload (`page.rsc`).
   - Writes the output to your app's S3 bucket.
3. **CloudFront invalidation**:
   - After the S3 write succeeds, the worker asks CloudFront to invalidate that path, so the edge caches serve the new page.

---

## What persists, and where

The prerendered pages from `next build` ship in the Lambda zip, so they are served (and `x-nextjs-cache: HIT`) from the first request. A page Next regenerates at runtime is kept in that execution environment's memory cache; Lambda's code directory is read-only, so Next cannot write it back to disk (it logs that and carries on). Each execution environment therefore regenerates on its own, and a fresh one starts from the build output. The data cache and image cache live in `/tmp/nextdeploy-next-cache`, also per environment.

The queue is per app and environment: `nextdeploy-<app>-<env>-revalidation.fifo`. Earlier versions used one queue per app, shared by every environment, so staging could revalidate production; the next deploy moves the worker to the new queue and removes its old trigger.

## Configuration

Enable ISR in `nextdeploy.yml`:

```yaml


serverless:
  provider: aws
  region: us-east-1
  isr_revalidation: true # Provisions SQS + Revalidation Worker
```

In your Next.js application routes:

```typescript
// app/blog/[slug]/page.tsx
export const revalidate = 60; // Revalidate at most once every 60 seconds

export default async function BlogPost({ params }: { params: { slug: string } }) {
  const post = await fetchPost(params.slug);
  return <article>{post.content}</article>;
}
```

### On-demand tag revalidation (`revalidateTag`)

On-demand revalidation from Server Actions or API routes works too:

```typescript
// app/api/revalidate/route.ts
import { revalidateTag } from 'next/cache';
import { NextRequest, NextResponse } from 'next/server';

export async function POST(request: NextRequest) {
  const { tag, secret } = await request.json();
  if (secret !== process.env.REVALIDATION_SECRET) {
    return NextResponse.json({ message: 'Invalid token' }, { status: 401 });
  }

  // NextDeploy maps this tag to the SQS revalidation pipeline
  revalidateTag(tag);
  return NextResponse.json({ revalidated: true, now: Date.now() });
}
```

---

## Seeing your ISR routes

`nextdeploy inspect` and `nextdeploy plan` read your build manifests and list every ISR route with its revalidation interval:

```
┌─ ISR ROUTE INVENTORY ──────────────────────────────────
│  /products/[id]   : revalidate=300s (tags: ['product'])
│  /blog/[slug]     : revalidate=60s
│  /leaderboard     : revalidate=10s
└────────────────────────────────────────────────────────
```
