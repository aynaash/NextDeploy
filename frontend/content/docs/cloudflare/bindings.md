---
title: Bindings
lede: Declare any of the 18 Cloudflare Worker bindings (R2, KV, D1, Hyperdrive, Queues, Durable Objects, Workflows, Vectorize, Workers AI, Images, Services, Browser, Analytics Engine, Dispatch Namespaces, mTLS, Rate Limiters, Secrets Store, Version Metadata) in nextdeploy.yml and read them with generated TypeScript types.
status: ready
sourceRef: cli/internal/serverless/cloudflare/bindings.go, cli/internal/serverless/cloudflare/typegen.go, shared/config/
related:
  - title: R2 Storage
    href: /docs/cloudflare/r2
  - title: Hyperdrive & D1
    href: /docs/cloudflare/hyperdrive
  - title: Queues
    href: /docs/cloudflare/queues
  - title: KV / Vectorize / AI
    href: /docs/cloudflare/kv-vectorize-ai
---

## Declaring bindings in `nextdeploy.yml`

You declare Cloudflare resources once, in `nextdeploy.yml`. Add the `binding:` shorthand under `resources.*` and NextDeploy provisions the resource and wires the matching Worker binding. You can also declare explicit `bindings.*` entries with `ref:` or IDs:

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
    engine: auto
    compatibility_date: "2026-12-01"
    resources:
      kv:
        - name: rate-limit-kv
          binding: RATE_LIMIT
      d1:
        - name: app-prod-db
          binding: DB
          migrations_dir: ./migrations
          protect: true
      r2:
        - name: uploads-bucket
          binding: UPLOADS
          location_hint: weur
      queues:
        - name: jobs-queue
          binding: JOBS
      hyperdrive:
        - name: pg-primary
          binding: HYPERDRIVE
          origin_env: DATABASE_URL
    bindings:
      ai:
        - name: AI
      images:
        - name: IMAGES
      services:
        - name: AUTH_SVC
          service: auth-worker
          entrypoint: AuthRPC
      analytics_engine:
        - name: METRICS
          dataset: app_metrics
      version_metadata:
        name: CF_VERSION_METADATA
```

Credentials come from the `CLOUDFLARE_API_TOKEN` / `CLOUDFLARE_ACCOUNT_ID` environment variables, `nextdeploy creds set --provider cloudflare`, or `doppler run --`. They never go in `nextdeploy.yml`.

## Bindings NextDeploy adds for you

- **`ASSETS` (R2):** created and bound for your static assets, prerendered `.html`/`.rsc` pages, and `CloudflareCacheHandler` L2 storage, unless you declare your own `ASSETS` binding. It is created in `workers_assets` mode too, because the Worker reads pages from it.
- **`secret_text` bindings:** runtime secrets from Doppler, `secrets.files`, the managed store, or a root `.env` when it is the only source ([details](/docs/secrets/overview#where-ship-gets-the-secrets-it-pushes)) are folded into the Worker upload and copied onto `process.env`. If two bindings share a name (say an `.env` key collides with `ASSETS` or `DB`), the deploy fails before upload.

## Reading bindings with generated TypeScript types (`nextdeploy types`)

Run `nextdeploy types` to generate `nextdeploy-env.d.ts` from `nextdeploy.yml`:

```bash
nextdeploy types
```

Then read any binding in Route Handlers, Server Components, or Server Actions through `globalThis.__nextdeployEnv`. Don't use `process.env` for this: it only holds string secrets and plain-text vars.

```ts
// lib/env.ts
export function getEnv(): CloudflareEnv {
  return (globalThis.__nextdeployEnv ?? {}) as CloudflareEnv
}

// app/api/health/route.ts
import { NextResponse } from 'next/server'
import { getEnv } from '@/lib/env'

export async function GET() {
  const { DB, CF_VERSION_METADATA } = getEnv()
  const row = await DB.prepare('SELECT 1 AS ok').first()
  return NextResponse.json({ ok: row?.ok === 1, version: CF_VERSION_METADATA?.id })
}
```
