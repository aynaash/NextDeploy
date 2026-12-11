---
title: Configuration examples
lede: nextdeploy.yml files you can copy for Cloudflare Workers (Next.js 16 Turbopack with the edge guard, D1, KV and R2), a Linux VPS with the Go sidecar, two VPS servers behind a load balancer, and AWS.
status: ready
sourceRef: sample.nextdeploy.yml, shared/config/types.go
related:
  - title: YAML Reference
    href: /docs/config/reference
  - title: Cloudflare Quickstart
    href: /docs/getting-started/cloudflare-quickstart
  - title: VPS Quickstart
    href: /docs/getting-started/vps-quickstart
---

## 1. Cloudflare Workers (Next.js 16 Turbopack, D1, KV, edge auth)

```yaml
version: "1.0"
target_type: serverless

app:
  name: nextdeploy-frontend
  environment: production
  domain: nextdeploy.org

serverless:
  provider: cloudflare
  cloudflare:
    engine: auto
    compatibility_date: "2026-12-01"
    placement:
      mode: smart
    resources:
      d1:
        - name: app_prod_db
          binding: DB
          protect: true
      kv:
        - name: rate_limit_kv
          binding: RATE_LIMIT
        - name: cache_tags_kv
          binding: NEXTCOMPILE_CACHE
    protection:
      enabled: true
      public_paths:
        - /
        - /docs/*
        - /login
        - /api/health
      rate_limit:
        kv_binding: RATE_LIMIT
        requests_per_minute: 120
      auth:
        secret_env: AUTH_SECRET
        cookie_name: nd_session
        protected_paths:
          - /app/*
        login_path: /login
```

## 2. Linux VPS with the Go sidecar and cgroup v2 limits

```yaml
version: "1.0"
target_type: vps

app:
  name: my-store
  environment: production
  domain: store.example.com
  port: 3000
  gosidecar:
    enabled: true
    image_optimization: true
    isr_cache: true
    max_image_workers: 4

  resources:
    memory_max: 1024M
    cpu_quota: 150%

servers:
  - name: primary
    host: 203.0.113.10
    username: ubuntu
    key_path: ~/.ssh/id_ed25519
    port: 22
```

## 3. Two VPS servers behind a Cloudflare load balancer

One app on two servers, a shared Redis cache, and a Cloudflare load balancer that `nextdeploy ingress apply` manages. Deploy with `nextdeploy ship --all`; every other VPS command takes `--server <name>` or `--all`.

```yaml
version: "1.0"
target_type: vps

app:
  name: shop
  environment: production
  domain: shop.example.com
  behind_cloudflare: true     # required by cloudflare_lb; prepare locks 80/443 to Cloudflare
  waf:
    mode: block               # detect (default) | block | off

servers:
  - name: web-01
    host: 203.0.113.11
    username: deploy
    key_path: ~/.ssh/id_ed25519
  - name: web-02
    host: 203.0.113.12
    username: deploy
    key_path: ~/.ssh/id_ed25519

deployment:
  batch_size: 1               # servers switched at a time
  on_failure: rollback_fleet  # or halt
  shared_cache: redis         # NEXTDEPLOY_REDIS_URL secret on every server
  health_path: /api/health    # what the daemon checks before switching traffic

ingress:
  type: cloudflare_lb
  health_path: /api/health    # what Cloudflare probes on each server
  drain_seconds: 10
  tls_challenge: origin_ca    # one Origin CA certificate on every server, no ACME challenge
```

Without a load balancer (DNS pointing at both servers), drop `ingress:` and get certificates with a DNS-01 challenge instead:

```yaml
ssl_config:
  dns_provider: cloudflare    # token in the NEXTDEPLOY_DNS_API_TOKEN secret
```

See [Several servers](/docs/vps/several-servers) and [Load balancer](/docs/vps/load-balancer).

## 4. AWS (Lambda, S3, CloudFront)

```yaml
version: "1.0"
target_type: serverless

app:
  name: cloud-store
  environment: production
  domain: store.example.com

serverless:
  provider: aws
  region: us-east-1
  memory_size: 1024
  timeout: 30
  cloudfront_id: ${CLOUDFRONT_DISTRIBUTION_ID}
  isr_revalidation: true
  image_optimization: true
  warmer: true
```
