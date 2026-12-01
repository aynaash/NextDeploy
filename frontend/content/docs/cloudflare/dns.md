---
title: Cloudflare DNS & Custom Domains
lede: "How NextDeploy attaches custom domains to your Worker: apex and subdomain routing, edge certificates, DNS records, and how the cutover happens without downtime."
status: ready
sourceRef: cli/internal/serverless/cloudflare/provider.go, shared/config/types.go
related:
  - title: Cloudflare Quickstart
    href: /docs/cloudflare/quickstart
  - title: DNS Configuration
    href: /docs/dns
  - title: Cloudflare Workers
    href: /docs/cloudflare/workers
---

## Custom domains vs. legacy routes

Early Cloudflare Workers attached traffic with route patterns (e.g. `example.com/*`). Today's Workers use Custom Domains instead, which give you:

- **DNS records created for you.** Cloudflare sets up the internal `AAAA 100::` routing records.
- **Managed SSL/TLS.** Cloudflare issues, validates, and renews a dedicated edge certificate.
- **Apex and subdomains alike.** Root domains (`example.com`) and subdomains (`app.example.com`) both work.
- **No route pattern conflicts.** Custom domains work at the DNS routing layer, so path-based wildcard routes can't collide with them.

You declare custom domains in `nextdeploy.yml` and NextDeploy manages them.

---

## Configuration in `nextdeploy.yml`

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
    compatibility_date: "2026-05-01"
    compatibility_flags:
      - nodejs_compat
    custom_domains:
      - hostname: app.example.com
        zone_name: example.com
      - hostname: example.com
        zone_name: example.com
    resources:
      dns:
        - zone: example.com
          name: "@"
          type: MX
          content: mail.example.com
          priority: 10
          ttl: 300
```

NextDeploy reconciles `A`, `AAAA`, `CNAME`, `TXT`, `MX`, `NS`, `CAA`, and `SRV` records under `resources.dns`, and respects `cache_purge.strategy` (`everything`, `hosts`, `prefixes`, `tags`, or `none`).

---

## What happens during a deploy

When you run `nextdeploy ship`:

```mermaid
sequenceDiagram
    autonumber
    participant CLI as NextDeploy CLI
    participant R2 as Cloudflare R2
    participant API as Cloudflare Workers API
    participant Edge as Global Edge CDN
    
    CLI->>R2: 1. Upload static chunks & public media
    CLI->>API: 2. Upload compiled Worker script (NextServer engine)
    API-->>CLI: Script validated & saved
    CLI->>API: 3. Attach Custom Domains (app.example.com)
    API->>Edge: 4. Propagate worker script version to edge nodes
    Note over Edge: Traffic cuts over globally in 3 to 5s
    CLI->>Edge: 5. SmokeVerify probes root / and health endpoints
    Edge-->>CLI: HTTP 200 OK
```

### The five cutover steps
1. **Check permissions.** NextDeploy verifies that your API token has `Zone: Read`, `DNS: Edit`, and `Workers Scripts: Edit`.
2. **Upload assets first.** Static assets go to Cloudflare R2 before anything else, so they're already there when traffic arrives.
3. **Upload the Worker.** The compiled Next.js Worker bundle is uploaded and checked by Cloudflare's runtime validator.
4. **Attach domains.** NextDeploy binds your custom domains to the new Worker version.
5. **Propagate and verify.** Within 3 to 5 seconds, edge nodes route HTTPS traffic to the new script. NextDeploy runs its `SmokeVerify` probes before reporting success.

---

## Apex domains and CNAME flattening

When you route an apex domain (`example.com`) on Cloudflare:
- Cloudflare DNS flattens the CNAME at the root zone for you.
- You don't need third-party DNS workarounds or ALIAS records.
- If your root domain's DNS lives outside Cloudflare, you can delegate just a subdomain (`app.example.com`) to Workers Custom Domains with a normal `CNAME` record.

---

## Verifying propagation

```bash
# Verify worker custom domain resolution
dig app.example.com AAAA +short

# Test live response headers
curl -I https://app.example.com
```
If you see a `cf-ray` header and `server: cloudflare`, traffic is going through Cloudflare's edge.
