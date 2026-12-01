---
title: Go sidecar
lede: An optional Go proxy between Caddy and Next.js on a VPS. It serves prerendered HTML and RSC in under a millisecond and takes image optimization off Node.js.
status: ready
sourceRef: daemon/internal/daemon/sidecar_image.go, shared/config/types.go
related:
  - title: VPS Overview
    href: /docs/vps/overview
  - title: VPS Quickstart
    href: /docs/getting-started/vps-quickstart
  - title: Zero-Downtime Cutover
    href: /docs/vps/atomic-cutover
---

## Why use it

On a normal Node.js VPS deploy, Node's single-threaded event loop does everything at once: dynamic SSR, serving prerendered HTML and RSC, and CPU-heavy `/_next/image` transcoding.

The Go sidecar sits between Caddy and your Next.js server and takes some of that work away:

```mermaid
flowchart LR
    Caddy["Caddy (:443)"] -->|"lb_policy first"| Sidecar["Go Sidecar"]
    Sidecar -->|"Prerendered HTML / RSC"| Cache["Sub-ms In-Memory Cache"]
    Sidecar -->|"/_next/image"| Img["Multi-Threaded Go Image Transcoder"]
    Sidecar -->|"Dynamic SSR / API / Middleware"| Node["Next.js Standalone (Node)"]
    Caddy -.->|"Health Failover"| Node
```

It speeds Next.js up. It doesn't replace it. Any route that needs runtime rendering, middleware, or dynamic code goes straight through to Node.js over HTTP/1.1 keep-alive connections.

## What it does

- **Caches prerendered HTML and RSC in memory:** it indexes the static build output in a radix tree and serves eligible HTML and `.rsc` payloads without waking Node.js.
- **Optimizes images on several threads:** it handles `/_next/image?url=...&w=...&q=...` on its own Go worker pool (resizing, WebP/AVIF/JPEG transcoding, and a local cache), so image work never blocks Node's event loop.
- **Falls back to Node.js:** unsupported routes, dynamic queries, Server Actions, and middleware pass straight through.

## Turning it on in `nextdeploy.yml`

The sidecar works with `target_type: vps`:

```yaml
target_type: vps

app:
  name: my-nextjs-app
  environment: production
  domain: app.example.com
  port: 3000
  gosidecar:
    enabled: true
    image_optimization: true
    isr_cache: true
    max_image_workers: 4
```

Then deploy as usual:

```bash
nextdeploy prepare   # first-time VPS setup
nextdeploy ship      # deploys Node + Go sidecar + Caddy routing
```
