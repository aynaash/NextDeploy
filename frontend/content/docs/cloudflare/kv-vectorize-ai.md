---
title: KV / Vectorize / AI
lede: Provision and bind Cloudflare KV namespaces, Vectorize indexes (with metadata indexes), D1 databases, and Workers AI + AI Gateway from nextdeploy.yml.
status: ready
sourceRef: cli/internal/serverless/cloudflare/bindings.go, cli/internal/serverless/cloudflare/vectorize.go, cli/internal/serverless/cloudflare/aigateway.go
related:
  - title: Bindings
    href: /docs/cloudflare/bindings
  - title: Workers Runtime
    href: /docs/cloudflare/workers
---

## Cloudflare KV

Use KV for edge rate limiting, session metadata, and cross-isolate `revalidateTag()` invalidation (`NEXTCOMPILE_CACHE`):

```yaml
version: "1.0"
target_type: serverless

app:
  name: my-app
  domain: app.example.com
  environment: production

serverless:
  provider: cloudflare
  cloudflare:
    compatibility_date: "2026-12-01"
    resources:
      kv:
        - name: rate-limit-kv
          binding: RATE_LIMIT
        - name: nextcompile-cache-kv
          binding: NEXTCOMPILE_CACHE
```

When `NEXTCOMPILE_CACHE` is bound, NextDeploy's `CloudflareCacheHandler` shares `revalidateTag()` timestamps with every Cloudflare edge isolate, so a revalidation in one place applies everywhere.

### What the cache handler keeps in `NEXTCOMPILE_CACHE`

| Key | Written by | Expires | Growth |
| --- | --- | --- | --- |
| `tag:<tag>` | `revalidateTag()` / `revalidatePath()` | never | one key per tag your app ever revalidates. Every deploy shares these keys, so a rollback still sees revalidations made while the newer deploy was live. |
| `rv:<assetVersion>:<path>` | Pages Router `res.revalidate()` | 30 days after the last write, and reads refresh it at 15 days | one key per page revalidated per deploy. Keys for old deploys expire on their own. |

Each isolate remembers a marker read for 5 seconds, so a busy page doesn't cost a KV read on every request. If KV reads fail (an outage, or the daily read quota is used up), the handler logs `KV marker read FAILED` and does the following:

- Static pages skip the R2 fast path and go through Next.
- A cached entry younger than 5 minutes is still served. An older one is re-rendered once and is then young again.

A KV outage costs at most one re-render per entry every 5 minutes, not one per request.

> [!NOTE]
> **KV write limits and rate limiting:** Cloudflare KV allows **1 `PUT` per second per key** (and 1,000 writes/day on Free plans). To stay under that, NextDeploy's edge guard (`guard.mjs`) batches rate-limit `kv.put` calls to at most once per `1,100ms` per key per isolate via `ctx.waitUntil(...)`, and it catches KV `429` contention errors. For high-traffic endpoints, use a native Cloudflare `ratelimit` binding (`protection.rate_limit.binding`) instead.

## Workers AI, AI Gateway, and Vectorize

Provision a Vectorize index (with filterable metadata indexes) and an AI Gateway, and bind Workers AI and Vectorize in `nextdeploy.yml`:

```yaml
version: "1.0"
target_type: serverless

app:
  name: my-ai-app
  domain: ai.example.com
  environment: production

serverless:
  provider: cloudflare
  cloudflare:
    compatibility_date: "2026-12-01"
    resources:
      vectorize:
        - name: docs-embeddings
          binding: DOCS_INDEX
          dimensions: 768
          metric: cosine
          metadata_indexes:
            - property_name: category
              type: string
      ai_gateway:
        - slug: main-gateway
          cache_ttl: 300
          collect_logs: true
    bindings:
      ai:
        - name: AI
          gateway:
            id: main-gateway
```

Read `AI` and `DOCS_INDEX` from `globalThis.__nextdeployEnv`:

```ts
const env = (globalThis as { __nextdeployEnv?: CloudflareEnv }).__nextdeployEnv
const result = await env?.AI.run('@cf/meta/llama-3.1-8b-instruct', {
  prompt: 'Summarize NextDeploy in one sentence.',
})
```
