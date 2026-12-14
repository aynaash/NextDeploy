---
title: Cloudflare Quickstart
lede: Deploy an unmodified Next.js 14, 15, or 16 (Turbopack) app to Cloudflare Workers and R2, without a third-party adapter.
status: ready
sourceRef: cli/internal/serverless/cloudflare/, shared/nextcompile/, cli/internal/serverless/cloudflare/provider.go
related:
  - title: Requirements
    href: /docs/getting-started/requirements
  - title: Cloudflare Overview
    href: /docs/cloudflare/overview
  - title: Workers Runtime
    href: /docs/cloudflare/workers
  - title: Bindings
    href: /docs/cloudflare/bindings
  - title: Running Next.js 16 Turbopack on Cloudflare
    href: /docs/advanced/nextjs-16-turbopack-on-cloudflare
---

## Before you start

- **Cloudflare account and API token:** `CLOUDFLARE_ACCOUNT_ID` and `CLOUDFLARE_API_TOKEN`, with Workers, R2, Account Settings, Zone, DNS, and Cache Purge permissions.
- **Standalone output:** `output: 'standalone'` in `next.config.mjs`.
- **Domain on Cloudflare DNS:** your custom domain has to be a zone in your Cloudflare account.
- **Secrets:** every `nextdeploy ship` pushes your secrets: Doppler keys (with `doppler run -- nextdeploy ship`, recommended), the files under `secrets.files`, or your root `.env` when nothing else is set up ([which sources](/docs/secrets/overview#where-ship-gets-the-secrets-it-pushes)), as Worker secrets, or use Cloudflare Secret Store bindings. `nextdeploy secrets sync` updates them without a deploy.

The [Requirements guide](/docs/getting-started/requirements) has the details.

## 1. Export Cloudflare credentials

Create a Cloudflare user API token with:
- Account → Workers Scripts (Edit)
- Account → Workers R2 Storage (Edit)
- Account → Account Settings (Read)
- Zone → DNS (Edit) and Zone → Zone (Read)
- Zone → Cache Purge (Purge), which NextDeploy needs to invalidate the edge cache after a deploy

For the full guide and troubleshooting, see [Cloudflare API Token Permissions](/docs/cloudflare/tokens).

```bash
export CLOUDFLARE_ACCOUNT_ID="your-account-id"
export CLOUDFLARE_API_TOKEN="your-api-token"
```

You can also inject these with Doppler: `doppler run -- nextdeploy ship`.

## 2. Configure `nextdeploy.yml`

Run `nextdeploy init` and pick **Serverless → Cloudflare**, or add `nextdeploy.yml` yourself:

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
    compatibility_date: "2026-12-01"
```

Make sure `output: 'standalone'` is set in `next.config.mjs`.

## 3. Preview changes (`plan`)

```bash
nextdeploy plan
```

`plan` asks the Cloudflare APIs what exists and shows which R2 buckets, KV/D1/Queue/Hyperdrive resources, bindings, and custom domains it would create or update. It does not touch production.

## 4. Build and deploy (`ship`)

```bash
nextdeploy ship
```

NextDeploy:

1. Runs `next build` (Turbopack or Webpack) and pulls out route, ISR, and asset metadata.
2. Compiles `.next/standalone` into a single `worker.mjs` with `nextcompile` and an in-process `esbuild`. For a full Next.js 16 Turbopack app that is about 1.60 MB gzipped.
3. Creates any R2, KV, D1, Queue, and Hyperdrive resources you declared.
4. Uploads static and prerendered `.html`/`.rsc` assets to R2 under versioned release prefixes.
5. Uploads the Worker and its secret bindings, attaches your custom domain, and runs `SmokeVerify` against the live URLs.

## 5. Tail live logs

```bash
nextdeploy logs
```
