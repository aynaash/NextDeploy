---
title: DNS configuration
lede: "DNS setup for each target: A and CNAME records for a VPS, CloudFront and ACM validation on AWS, and automatic custom domains on Cloudflare Workers. Also covers apex domains and the generated .nextdeploy/dns.md guide."
status: ready
sourceRef: cli/internal/dns/guide.go, cli/internal/serverless/cloudflare/dns.go, cli/internal/serverless/aws/acm.go
related:
  - title: Cloudflare DNS
    href: /docs/cloudflare/dns
  - title: Caddy & TLS
    href: /docs/vps/caddy
  - title: Amazon CloudFront
    href: /docs/aws/cloudfront
---

## The generated DNS guide (`.nextdeploy/dns.md`)

When you deploy a custom domain to a VPS or to AWS, NextDeploy works out the exact DNS records you need and writes them to `.nextdeploy/dns.md`.

`.nextdeploy/` is gitignored, so:
- Deploys never dirty your Git tree or cause merge conflicts.
- You and your team get records you can copy and paste, instead of digging through provider dashboards.
- AI coding agents can read `.nextdeploy/dns.md` directly and tell you what to do.

---

## DNS setup by target

### 1. Cloudflare Workers (automatic)

If your app targets Cloudflare Workers and the domain is in your Cloudflare account, you don't have to touch DNS. NextDeploy asks your account which zone serves the hostname, so a delegated subzone (`shop.example.com` as its own zone) is picked over `example.com`. You can also set it with `zone_id` or `zone_name` on each entry in `serverless.cloudflare.custom_domains`:

```yaml
serverless:
  cloudflare:
    custom_domains:
      - hostname: app.example.com
        zone_name: example.com
      - hostname: example.com
        zone_name: example.com
```

- NextDeploy calls the Cloudflare Custom Domains API.
- Cloudflare creates the internal `AAAA 100::` routing records.
- Cloudflare issues the edge TLS certificates and renews them.
- You add no DNS records yourself.

---

### 2. Linux VPS (Caddy TLS)

On a VPS, your domain has to resolve to the server's public IPv4/IPv6 addresses so Let's Encrypt can complete the HTTP-01 or TLS-ALPN-01 ACME challenge for Caddy.

Add these records at your DNS provider (Namecheap, GoDaddy, Porkbun, Cloudflare DNS, Route53):

| Record Type | Host / Name | Target / Value | TTL | Note |
| :--- | :--- | :--- | :--- | :--- |
| `A` | `@` (or apex) | `203.0.113.10` (Your VPS IPv4) | Auto / 300s | Directs root traffic to VPS |
| `AAAA` *(Optional)* | `@` (or apex) | `2001:db8::1` (Your VPS IPv6) | Auto / 300s | If IPv6 is enabled on server |
| `CNAME` | `www` | `example.com` | Auto / 300s | Subdomain alias |

Once the records propagate, Caddy gets a certificate on the first HTTPS connection. You don't need `certbot` or a cron job for renewals.

---

### 3. AWS (CloudFront and ACM)

On AWS, CloudFront handles edge caching and AWS Certificate Manager (ACM) provides free TLS certificates.

#### Step 1: validate the ACM certificate
NextDeploy requests an ACM certificate in `us-east-1`, because CloudFront requires it. AWS gives you a validation CNAME:

| Record Type | Host / Name | Target / Value | Cloudflare Proxy Status |
| :--- | :--- | :--- | :--- |
| `CNAME` | `_a7b8c9d0...example.com` | `_x1y2z3.acm-validations.aws.` | **DNS Only (Gray Cloud)** |

> [!WARNING]
> If your domain uses Cloudflare DNS in front of AWS, the ACM validation CNAME **must** be set to DNS only (grey cloud). If it is proxied (orange cloud), Cloudflare answers the DNS lookup itself and ACM validation hangs forever.

#### Step 2: point the domain at CloudFront
Once ACM has verified the certificate (usually 60-120 seconds), point your domain at the CloudFront distribution:

| Record Type | Host / Name | Target / Value |
| :--- | :--- | :--- |
| `ALIAS` or `ANAME` | `@` | `d12345678abcdef.cloudfront.net` |
| `CNAME` | `www` | `d12345678abcdef.cloudfront.net` |

---

## Apex domains and CNAME flattening

RFC 1034 (section 3.6.2) says a `CNAME` can't sit alongside other record types, such as `SOA` or `NS`, at the zone apex (`example.com`).

Here is how each DNS provider gets around that:

| DNS Provider | Apex Strategy | Instructions |
| :--- | :--- | :--- |
| **Cloudflare DNS** | CNAME Flattening | Create a `CNAME` on `@` pointing to your target. Cloudflare automatically resolves and flattens it to `A` records at runtime. |
| **AWS Route 53** | ALIAS Record | Create an `A` record on `@`, check "Alias", and select the CloudFront distribution. |
| **Namecheap** | ALIAS Record | Choose record type `ALIAS Record` on `@` pointing to the target domain. |
| **DNSimple / DNS Made Easy** | ANAME Record | Choose `ANAME` record on `@` to dynamically track the target IP. |
| **Traditional DNS (No Flattening)** | Direct `A` Record | Use an `A` record pointing to the direct IP (VPS only; not recommended for AWS CloudFront). |

---

## Checking propagation

Use `dig` or `nslookup` to check what different resolvers see:

```bash
# Check VPS A record
dig example.com A +short

# Check AWS CloudFront CNAME / ALIAS resolution
dig www.example.com CNAME +short

# Check Google Public DNS (8.8.8.8)
dig @8.8.8.8 example.com A +short

# Check Cloudflare DNS (1.1.1.1)
dig @1.1.1.1 example.com A +short

# Inspect full DNS trace
dig +trace example.com
```

When the records resolve correctly, run:
```bash
nextdeploy status
```
NextDeploy checks the HTTPS handshake end to end and reports whether the app is healthy.
