---
title: Cloudflare Quickstart
lede: Deploy an unmodified Next.js 14, 15, or 16 (Turbopack) app to Cloudflare Workers and R2. NextDeploy provisions the resources and attaches your custom domain.
status: ready
sourceRef: cli/internal/serverless/cloudflare/, shared/nextcompile/, cli/internal/serverless/cloudflare/provider.go
related:
  - title: Cloudflare Overview
    href: /docs/cloudflare/overview
  - title: Workers Runtime
    href: /docs/cloudflare/workers
  - title: Bindings
    href: /docs/cloudflare/bindings
  - title: Running Next.js 16 Turbopack on Cloudflare
    href: /docs/advanced/nextjs-16-turbopack-on-cloudflare
---

## Prerequisites

1. A Next.js app with `output: 'standalone'` in `next.config.mjs`.
2. A Cloudflare account ID and an API token with these permissions (the [Cloudflare API Token Permissions](/docs/cloudflare/tokens) page has the details):
   - **Account → Workers Scripts: Edit**
   - **Account → Workers R2 Storage: Edit**
   - **Account → Workers KV Storage / D1 / Queues / Hyperdrive: Edit** *(for any bindings you declare)*
   - **Zone → DNS: Edit** & **Zone → Zone: Read** *(for custom domains)*
   - **Zone → Cache Purge: Purge** *(required for automatic edge cache purge)*

> [!TIP]
> Create a **User API Token** (`My Profile → API Tokens`), not an Account API Token. An Account token gets `401 Unauthorized` during cache purge. [API Token Permissions](/docs/cloudflare/tokens) walks through the setup.

## 1. Export credentials

```bash
export CLOUDFLARE_ACCOUNT_ID="your-account-id"
export CLOUDFLARE_API_TOKEN="your-api-token"
```

## 2. Configure `nextdeploy.yml`

```yaml
version: "1.0"
target_type: serverless

app:
  name: my-edge-app
  domain: app.example.com
  environment: production

serverless:
  provider: cloudflare
  cloudflare:
    engine: auto # auto selects nextserver for Turbopack & Next.js 16+
    compatibility_date: "2026-05-01"
    compatibility_flags:
      - nodejs_compat
```

## 3. Plan and ship

```bash
nextdeploy plan   # Preview resources, bindings, and drift
nextdeploy ship   # Build, compile worker.mjs (~1.60 MB gzipped), sync R2, deploy, smoke verify
```

Deployment reports go to `.nextdeploy/reports/` (gitignored). Tail live logs with `nextdeploy logs`.
