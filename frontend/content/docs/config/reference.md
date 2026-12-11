---
title: YAML configuration reference
lede: Every nextdeploy.yml field for the VPS, Cloudflare Workers, and AWS targets, plus ${ENV_VAR} interpolation.
status: ready
sourceRef: shared/config/, sample.nextdeploy.yml, shared/config/types.go
related:
  - title: Configuration Examples
    href: /docs/config/examples
  - title: CLI Reference
    href: /docs/cli/reference
  - title: Cloudflare Bindings
    href: /docs/cloudflare/bindings
---

## Root and app fields

| Field | Type | Description |
| :--- | :--- | :--- |
| `version` | string | Schema version (`"1.0"`). |
| `target_type` | string | `"vps"` or `"serverless"`. |
| `app.name` | string | Lowercase slug (`^[a-z0-9-]+$`, 3 to 63 chars). |
| `app.environment` | string | `"production"`, `"staging"`, or `"development"`. |
| `app.domain` | string | Primary custom domain (e.g. `nextdeploy.org`). |
| `app.port` | integer | Internal Node.js port for VPS targets (default: `3000`). |
| `app.gosidecar.enabled` | boolean | Enable the Go sidecar on VPS targets. |
| `app.gosidecar.image_optimization` | boolean | Offload `/_next/image` transcoding to the Go sidecar. |
| `app.gosidecar.isr_cache` | boolean | Serve prerendered HTML/RSC directly from Go sidecar memory. |
| `app.gosidecar.max_image_workers` | integer | Concurrent Go image worker pool size (default: `4`). |

## VPS target (`servers` and `app.resources`)

| Field | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `servers[].name` | string | none | Identifier for the VPS server. |
| `servers[].host` | string | none | VPS IPv4 address or hostname. |
| `servers[].username` | string | none | SSH username (e.g. `ubuntu`, `deploy`). |
| `servers[].key_path` | string | none | Local path to SSH private key (`~/.ssh/id_ed25519`). |
| `servers[].port` | integer | `22` | SSH port. |
| `app.resources.memory_max` | string | none | Linux `cgroup v2` memory cap (e.g. `1024M`). |
| `app.resources.memory_high` | string | none | systemd `MemoryHigh` soft throttle (e.g. `800M`). |
| `app.resources.cpu_quota` | string | none | systemd `CPUQuota` limit (e.g. `150%`). |

## Cloudflare target (`serverless.cloudflare.*`)

Credentials come from the `CLOUDFLARE_API_TOKEN` and `CLOUDFLARE_ACCOUNT_ID` environment variables, from `nextdeploy creds set --provider cloudflare`, or from `doppler run --`. The full JSON Schema lives at `/schemas/nextdeploy.schema.json`.

| Field | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `serverless.provider` | string | none | `"cloudflare"` or `"aws"`. |
| `serverless.cloudflare.engine` | string | `"auto"` | `"auto"` (`nextserver` for Turbopack, `legacy` for Webpack), `"nextserver"`, or `"legacy"`. |
| `serverless.cloudflare.compatibility_date` | string | `"2026-12-01"` | Cloudflare `workerd` compatibility date (`YYYY-MM-DD`). |
| `serverless.cloudflare.compatibility_flags` | list | `[]` | Cloudflare Worker runtime flags. From `2026-08-04` workerd turns Node.js compatibility on by default; for older dates the list must include `nodejs_compat` or `nodejs_compat_v2` (NextDeploy adds `nodejs_compat` when unset). |
| `serverless.cloudflare.extensions` | list | none | Local TS/JS files re-exported from `worker.mjs` for self-hosted Durable Objects & Workflows. |
| `serverless.cloudflare.bundle` | object | none | Bundler controls: `external`, `vfs_include`, `wasm_modules`, `max_gzip_mb` (default `10`). |
| `serverless.cloudflare.placement` | object | none | Smart Placement (`mode: "smart" \| "off"`). |
| `serverless.cloudflare.limits` | object | none | Worker CPU time limit (`cpu_ms`, `10..300000`). |
| `serverless.cloudflare.workers_dev` / `preview_urls` | boolean | none | Toggle `*.workers.dev` and Cloudflare Preview URLs post-upload. |
| `serverless.cloudflare.tail_consumers` / `logpush` | list / bool | none | Attach Tail Workers or enable Workers Logpush. |
| `serverless.cloudflare.static_assets` | object | `mode: "r2"` | `"r2"` or native `"workers_assets"` (`binding`, `run_worker_first`, `not_found_handling`). `workers_assets` only offloads `_next/static` and public files no guard or middleware rule could touch. `not_found_handling` accepts only `"none"`: `404-page` and `single-page-application` run before the Worker and would skip the guard. |
| `serverless.cloudflare.cache_purge` | object | `strategy: "everything"` | Scoped cache purge (`everything`, `hosts`, `prefixes`, `tags`, `none`). |
| `serverless.cloudflare.bindings` | object | none | All 18 Worker binding kinds (`r2`, `d1`, `kv`, `hyperdrive`, `queues`, `vectorize`, `ai`, `durable_objects`, `workflows`, `images`, `services`, `browser`, `analytics_engine`, `dispatch_namespaces`, `mtls_certificates`, `ratelimit`, `secrets_store`, `version_metadata`, `plain_text`). |
| `serverless.cloudflare.resources` | object | none | Declarative IaC: `r2`, `d1`, `kv`, `hyperdrive`, `queues`, `vectorize`, `ai_gateway`, `secrets_store`, `dispatch_namespaces`, `dns`, `zone_settings` (supporting `binding:`, `shared:`, `protect:`). |
| `serverless.cloudflare.environments` | map | none | Per-environment overrides (`staging`, `preview`, etc.) for `domain`, `custom_domains`, `routes`, `workers_dev`, `resource_scoping`, `placement`, `limits`. |
| `serverless.cloudflare.protection` | object | none | Edge guard: IPv4/IPv6 CIDR allow/deny, KV or native `ratelimit` binding, HMAC cookie auth. |

## AWS target (`serverless.*`)

| Field | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `serverless.provider` | string | none | Set to `"aws"`. |
| `serverless.region` | string | `"us-east-1"` | AWS deployment region. |
| `serverless.memory_size` | integer | `1024` | Lambda memory allocation in MB. |
| `serverless.timeout` | integer | `30` | Lambda timeout in seconds. |
| `serverless.cloudfront_id` | string | none | CloudFront distribution ID for cache invalidation. |
| `serverless.isr_revalidation` | boolean | `false` | Enable ISR revalidation SQS and worker Lambda. |
| `serverless.image_optimization` | boolean | `false` | Enable image optimization Lambda. |
| `serverless.warmer` | boolean | `false` | Deploy EventBridge warmer cron. |

## Secrets (`secrets.*`)

| Field | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `secrets.files` | list | none | Extra dotenv files merged into the runtime secrets (`- path: .env.production`). |
| `secrets.doppler.inject_env` | boolean | `false` | Harvest Doppler keys from the process environment outside `doppler run` (on automatically under `doppler run`). |
| `secrets.doppler.include` | list | none | Exact key names (no `*`) to push even though the default deploy-credential excludes drop them. Adds to the default set; every other Doppler key is pushed already. |
| `secrets.doppler.exclude` | list | none | Globs for Doppler keys never pushed to the runtime. Wins over `include`. |
| `secrets.doppler.only` | list | none | Globs (case-sensitive, `*` only). When set, only matching Doppler keys are pushed: an allowlist. `include` and `exclude` still apply to the keys it lets through. |

Deploy credentials (`CLOUDFLARE_API_TOKEN`, AWS keys, `GITHUB_TOKEN`, ...) and `NEXT_PUBLIC_*` are never pushed from Doppler by default. See [Doppler integration](/docs/secrets/doppler#what-gets-pushed) for the full list.

## Environment variable interpolation

Any string value in `nextdeploy.yml` can use `${VARIABLE_NAME}`. The value comes from your shell, `.env`, or `doppler run --`.
