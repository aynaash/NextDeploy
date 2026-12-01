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
    compatibility_date: "2026-05-01"
    compatibility_flags:
      - nodejs_compat
    resources:
      kv:
        - name: rate-limit-kv
          binding: RATE_LIMIT
        - name: nextcompile-cache-kv
          binding: NEXTCOMPILE_CACHE
```

When `NEXTCOMPILE_CACHE` is bound, NextDeploy's `CloudflareCacheHandler` shares `revalidateTag()` timestamps with every Cloudflare edge isolate, so a revalidation in one place applies everywhere.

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
    compatibility_date: "2026-05-01"
    compatibility_flags:
      - nodejs_compat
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
