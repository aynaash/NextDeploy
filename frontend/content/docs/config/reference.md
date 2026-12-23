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

## JSON Schema

`nextdeploy.schema.json` in the repository root describes every key on this page. It is generated from the Go types that decode `nextdeploy.yml` (`shared/config`), so it always matches what the loader accepts: an unknown key is an error in both. Field descriptions come from the Go doc comments, and enums, patterns and defaults from the Go validators.

Point your editor at it with a comment on the first line of `nextdeploy.yml` (the YAML extension for VS Code and other editors built on yaml-language-server read it):

```text
# yaml-language-server: $schema=https://raw.githubusercontent.com/aynaash/nextdeploy/main/nextdeploy.schema.json
```

Contributors: after changing a config field, its comment, or `tools/schemagen/overrides.go`, run `go generate ./shared/config` (or `mage schema`) and commit the schema. A test fails until you do.

## Root and app fields

| Field | Type | Description |
| :--- | :--- | :--- |
| `version` | string | Schema version (`"1.0"`). |
| `target_type` | string | `"vps"` or `"serverless"` (case is ignored). Any other value is refused when the config loads. Empty: `serverless` when a `serverless:` block exists, else `vps`. |
| `app.name` | string | Lowercase slug (`^[a-z0-9]([a-z0-9-]*[a-z0-9])?$`, 3 to 63 chars, no leading or trailing hyphen). |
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
| `servers[].name` | string | none | Identifier for the VPS server. With more than one server, VPS commands take it (or `host`) as `--server <name>`. |
| `servers[].host` | string | none | VPS IPv4 address or hostname. |
| `servers[].username` | string | none | SSH username (e.g. `ubuntu`, `deploy`). |
| `servers[].key_path` | string | none | Local path to SSH private key (`~/.ssh/id_ed25519`). |
| `servers[].port` | integer | `22` | SSH port. |
| `deployment.batch_size` | integer | `1` | `ship --all`: how many servers switch to the new release at a time. Must be 1 or more. |
| `deployment.on_failure` | string | `rollback_fleet` | `ship --all`: what happens when a server fails its health check. `rollback_fleet` puts every server that already switched back on its previous release. `halt` stops and leaves them on the new one. |
| `deployment.shared_cache` | string | none set | `redis`: the VPS build registers a Redis cache handler in `server.js`, so every server shares ISR pages, `fetch`/`unstable_cache` data, `"use cache"` entries and revalidations (Next 15 and 16). The URL is the `NEXTDEPLOY_REDIS_URL` secret. Needs `output: 'standalone'`. `none`: each server keeps its own cache, on purpose; `ship --all` then warns instead of refusing an app that revalidates. Set it with `nextdeploy cache init`. |
| `deployment.health_path` | string | `/` | The path the daemon requests on a new release before moving traffic to it. Any answer below 500 passes; a redirect to another address (your public URL, say) fails. Must start with `/`; no spaces, `#` or host. Use it when `/` is slow or needs a login, e.g. `/api/health`. |
| `app.resources.memory_max` | string | none | Linux `cgroup v2` memory cap (e.g. `1024M`). |
| `app.resources.memory_high` | string | none | systemd `MemoryHigh` soft throttle (e.g. `800M`). |
| `app.resources.cpu_quota` | string | none | systemd `CPUQuota` limit (e.g. `150%`). |
| `app.behind_cloudflare` | boolean | `false` | The domain is proxied by Cloudflare (orange cloud). Caddy takes the visitor IP from `CF-Connecting-IP` on requests from Cloudflare's ranges, and `nextdeploy prepare` lets 80/443 accept Cloudflare's ranges only and makes fail2ban ban in Caddy. Re-run `prepare` after changing it. See [Behind Cloudflare](/docs/vps/caddy#behind-cloudflare). |
| `ssl_config.dns_provider` | string | none | Get certificates with a DNS-01 challenge instead of HTTP. `cloudflare` is configured in Caddy for you (`nextdeploy prepare` installs the module) and reads the token from the app's `NEXTDEPLOY_DNS_API_TOKEN` secret; without the secret Caddy keeps the HTTP challenge. Any other value has to be set up in Caddy by hand. `ship --all` needs it when `app.domain` is set. See [TLS certificates](/docs/vps/several-servers#tls-certificates). |
| `app.waf.mode` | string | `"detect"` | Coraza WAF with the OWASP Core Rule Set. `"detect"` logs matching requests to `/var/log/caddy/audit.log` and lets them through, `"block"` answers them with `403` (and fail2ban bans repeat offenders), `"off"` runs no WAF. Any other value fails config loading. `block` becomes the default in a later release. See [The WAF](/docs/vps/caddy#the-waf). |
| `app.csp.mode` | string | `"report-only"` | How Caddy sends the Content-Security-Policy it generates. `"report-only"` sends `Content-Security-Policy-Report-Only`: browsers report what the policy would block and block nothing, and `ship` prints a note while the mode is not set. `"enforce"` sends `Content-Security-Policy`. A CSP your next.config `headers()` sets wins in both modes. See [Content-Security-Policy](/docs/vps/caddy#content-security-policy). |
| `app.csp.allow` | map | none | Extra sources per directive, for what detection can't see (it only reads `next/image` hosts). Keys: `default-src`, `script-src`, `style-src`, `img-src`, `frame-src`, `connect-src`, `font-src`, `media-src`; each takes a list, one source per item (`https://plausible.io`, `wss://rt.example.com`, `'unsafe-eval'`). Any other key, or a source with a space, `;`, `,` or `"`, fails config loading. |

## Load balancer (`ingress.*`)

What sits in front of the servers. Without the block (or with `type: caddy`) DNS points at the servers, as with one server. See [Load balancer](/docs/vps/load-balancer).

| Field | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `ingress.type` | string | `caddy` | `caddy`, `cloudflare_lb` (a Cloudflare load balancer that `nextdeploy ingress apply` manages; needs `app.domain` and `app.behind_cloudflare: true`) or `external` (your provider's load balancer). |
| `ingress.health_path` | string | `/` | `cloudflare_lb`, `external`: the path the load balancer probes on each server. Must start with `/`. |
| `ingress.session_affinity` | string | `none` | `cloudflare_lb`: `none` or `cookie`. |
| `ingress.drain_seconds` | integer | `10` | `cloudflare_lb`: how long `ship --all` waits after taking a server out of rotation, 0 to 600. |
| `ingress.tls_challenge` | string | `http` | `cloudflare_lb`: `http` (each server's own Let's Encrypt certificate) or `origin_ca` (one Cloudflare Origin CA certificate on every server, installed by `ingress apply`). |
| `ingress.zone_id` | string | none | `cloudflare_lb`: the Cloudflare zone. `CLOUDFLARE_ZONE_ID` takes precedence. Without either, the zone is found from `app.domain` (walking up to the registrable domain). |
| `ingress.account_id` | string | none | `cloudflare_lb`: the Cloudflare account, used when neither `CLOUDFLARE_ACCOUNT_ID` nor the credential store has one. |
| `ingress.trusted_proxies` | list | none | `external`, required: the load balancer's IPs or CIDRs. Caddy takes the visitor IP from them only, the firewall admits 80/443 from them only, and fail2ban never bans them. |
| `ingress.proxy_protocol` | boolean | `false` | `external`: the load balancer sends the PROXY protocol, so Caddy reads the visitor IP from it. |

## Cloudflare target (`serverless.cloudflare.*`)

Credentials come from the `CLOUDFLARE_API_TOKEN` and `CLOUDFLARE_ACCOUNT_ID` environment variables, from `nextdeploy creds set --provider cloudflare`, or from `doppler run --`.

| Field | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `serverless.provider` | string | none | `"cloudflare"` or `"aws"` (case is ignored). Any other value is refused when the config loads. |
| `serverless.cloudflare.engine` | string | `"auto"` | `"auto"` (`nextserver` for Turbopack, `legacy` for Webpack), `"nextserver"`, or `"legacy"`. |
| `serverless.cloudflare.compatibility_date` | string | `"2026-12-01"` | Cloudflare `workerd` compatibility date (`YYYY-MM-DD`). An older date is flagged at deploy; `nextdeploy doctor --fix` updates it. |
| `serverless.cloudflare.compatibility_flags` | list | `[]` | Cloudflare Worker runtime flags. From `2026-08-04` workerd turns Node.js compatibility on by default; for older dates the list must include `nodejs_compat` or `nodejs_compat_v2` (NextDeploy adds `nodejs_compat` when unset). |
| `serverless.cloudflare.extensions` | list | none | Local TS/JS files re-exported from `worker.mjs` for self-hosted Durable Objects & Workflows. |
| `serverless.cloudflare.bundle` | object | none | Bundler controls: `external`, `vfs_include`, `wasm_modules`, `max_gzip_mb` (default `10`). |
| `serverless.cloudflare.placement` | object | none | Smart Placement (`mode: "smart" \| "off"`). |
| `serverless.cloudflare.limits` | object | none | Worker CPU time limit (`cpu_ms`, `10..300000`). |
| `serverless.cloudflare.workers_dev` / `preview_urls` | boolean | `workers_dev`: on, or off once a custom domain is attached; `preview_urls`: Cloudflare's default | Toggle `*.workers.dev` and Cloudflare Preview URLs post-upload. When `workers_dev` is unset, a deploy that attaches a custom domain switches `*.workers.dev` off, because your domain's WAF and rate rules don't cover it. It stays on for apps that only use `routes`. Set `true` or `false` to decide yourself. |
| `serverless.cloudflare.tail_consumers` / `logpush` | list / bool | none | Attach Tail Workers or enable Workers Logpush. |
| `serverless.cloudflare.static_assets` | object | `mode: "r2"` | `"r2"` or native `"workers_assets"` (`binding`, `run_worker_first`, `not_found_handling`). `workers_assets` only offloads `_next/static` and public files no guard or middleware rule could touch. `not_found_handling` accepts only `"none"`: `404-page` and `single-page-application` run before the Worker and would skip the guard. |
| `serverless.cloudflare.cache_purge` | object | `strategy: "everything"` | Scoped cache purge (`everything`, `hosts`, `prefixes`, `tags`, `none`). |
| `serverless.cloudflare.bindings` | object | none | All 18 Worker binding kinds (`r2`, `d1`, `kv`, `hyperdrive`, `queues`, `vectorize`, `ai`, `durable_objects`, `workflows`, `images`, `services`, `browser`, `analytics_engine`, `dispatch_namespaces`, `mtls_certificates`, `ratelimit`, `secrets_store`, `version_metadata`, `plain_text`). |
| `serverless.cloudflare.resources` | object | none | Declarative IaC: `r2`, `d1`, `kv`, `hyperdrive`, `queues`, `vectorize`, `ai_gateway`, `secrets_store`, `dispatch_namespaces`, `dns`, `zone_settings` (supporting `binding:`, `shared:`, `protect:`). |
| `serverless.cloudflare.environments` | map | none | Per-environment overrides (`staging`, `preview`, etc.) for `domain`, `custom_domains`, `routes`, `workers_dev`, `resource_scoping`, `placement`, `limits`. |
| `serverless.cloudflare.protection` | object | none | Edge guard: IPv4/IPv6 CIDR allow/deny, KV or native `ratelimit` binding, HMAC cookie auth. |
| `serverless.cloudflare.delete_stale_secrets` | boolean | `false` | Delete, after the upload, every live Worker secret this deploy doesn't push. Without it an upload keeps secrets it doesn't list and each ship names them as stale. Skipped during a canary. `allow_secret_wipe` is the old name and does the same. See [Secrets you stop pushing](/docs/secrets/doppler#secrets-you-stop-pushing). |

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
| `serverless.alarm_sns_topic_arn` | string | none | SNS topic ARN (`arn:aws:sns:<region>:<account>:<topic>`) the Lambda error-rate alarm (errors above 1% of invocations over 5 minutes) notifies when it fires and when it clears. Unset: the alarm still fires in CloudWatch but notifies no one, and `ship` says so. Removing the key clears the alarm's actions on the next `ship`. |

## Secrets (`secrets.*`)

| Field | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `secrets.files` | list | none | Extra dotenv files merged into the runtime secrets (`- path: .env.production`). |
| `secrets.doppler.inject_env` | boolean | `false` | Harvest Doppler keys from the process environment outside `doppler run` (on automatically under `doppler run`). |
| `secrets.doppler.include` | list | none | Exact key names (no `*`) to push even though the default deploy-credential excludes drop them. Adds to the default set; every other Doppler key is pushed already. |
| `secrets.doppler.exclude` | list | none | Globs for Doppler keys never pushed to the runtime. Wins over `include`. |
| `secrets.doppler.runtime` | boolean | `false` | VPS only. Also store the Doppler service token (`DOPPLER_TOKEN`, else `secrets.doppler.token`) on each server at ship time, so the app runs under `doppler run` and reads Doppler when it starts. Only a service token (`dp.st.`) is accepted. See [Doppler on a VPS](/docs/secrets/doppler#vps). |
| `secrets.doppler.only` | list | none | Globs (case-sensitive, `*` only). When set, only matching Doppler keys are pushed: an allowlist. `include` and `exclude` still apply to the keys it lets through. |

Deploy credentials (`CLOUDFLARE_API_TOKEN`, AWS keys, `GITHUB_TOKEN`, ...) and `NEXT_PUBLIC_*` are never pushed from Doppler by default. See [Doppler integration](/docs/secrets/doppler#what-gets-pushed) for the full list.

## Environment variable interpolation

Any string value in `nextdeploy.yml` can use `${VARIABLE_NAME}`. The value comes from your shell, `.env`, or `doppler run --`.
