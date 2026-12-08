---
title: Caddy reverse proxy and TLS
lede: Caddy gets your TLS certificates, speaks HTTP/3, and serves static files from disk so Node.js never sees those requests.
status: ready
sourceRef: shared/caddy/caddy.go, daemon/internal/daemon/caddy_manager.go
related:
  - title: Zero-Downtime Cutover
    href: /docs/vps/atomic-cutover
  - title: Chunk Pooling
    href: /docs/vps/chunk-pooling
  - title: Go Sidecar
    href: /docs/vps/go-sidecar
---

## Why Caddy?

Every VPS target uses Caddy as its reverse proxy:
1. **TLS with no setup:** Caddy gets and renews certificates from Let's Encrypt and ZeroSSL, and staples OCSP responses.
2. **Static files skip Node.js when that's safe:** Caddy serves `/_next/static/*`, and `public/*` when nothing in your app could change those responses, from disk with the kernel's `sendfile(2)`.
3. **HTTP/3 and QUIC:** on by default.

---

## What Caddy serves and what goes to Next

Caddy only answers a request itself when Next would have answered it the same way. NextDeploy reads your build's manifests (`routes-manifest.json`, `server/middleware-manifest.json`, `server/functions-config-manifest.json`) on every ship and picks one of these:

| Your build has | `public/` files | `/_next/static/*` |
|---|---|---|
| No `proxy.ts`/`middleware.ts`, and no next.config `headers`, `redirects`, `rewrites`, `i18n` or `basePath` | Caddy, from disk | Caddy, from `shared_static` |
| Any of those | Next | Caddy, unless a proxy matcher covers `/_next/static` |
| A `proxy.ts`/middleware whose matcher covers `/_next/static` (including no matcher at all) | Next | Next first; an asset Next doesn't have (an older release's chunk) comes from `shared_static` |
| Manifests missing or unreadable | Next | Next first, then `shared_static` |

Why: before this, Caddy served any file in `public/` before Next ever saw the request. A `proxy.ts` that protected `/secret/*` returned 401 when you hit Node directly and 200 through Caddy, and next.config `headers()` never reached those files. If your proxy only guards pages, give it a matcher that leaves `/_next/static` out (`matcher: ['/((?!_next/static).*)']` works, but NextDeploy can't evaluate lookaheads, so a plain list like `matcher: ['/secret/:path*']` is what keeps static files on the fast path).

Dotfiles are never served from disk. Any path with a segment starting with a dot (`/.env`, `/%2e%65nv`, `/.git/config`) goes to Next, which refuses them, and `/.well-known/*` is served by Next as usual. For `output: 'export'` there is no Next, so Caddy answers dotfiles with 404 itself and still serves `/.well-known/*`.

---

## The generated Caddyfile

For an app called `my-app` on `app.example.com` with a `proxy.ts`, NextDeploy writes a block like this (the Coraza WAF and log blocks are left out):

```caddy
app.example.com, www.app.example.com {
    encode zstd gzip
    header {
        ?Strict-Transport-Security "max-age=31536000"
        ?X-Content-Type-Options "nosniff"
        ?X-Frame-Options "SAMEORIGIN"
        ?Referrer-Policy "strict-origin-when-cross-origin"
        ?Content-Security-Policy "default-src 'self'; ..."
    }

    # proxy.ts has no matcher, so it runs for /_next/static too
    handle /_next/static/* {
        reverse_proxy 127.0.0.1:3000 {
            @staleAsset status 404
            handle_response @staleAsset {
                root * /opt/nextdeploy/apps/my-app/shared_static
                uri strip_prefix /_next/static
                header Cache-Control "public, max-age=31536000, immutable"
                file_server
            }
        }
    }

    handle {
        reverse_proxy 127.0.0.1:3000 {
        }
    }
}
```

Without a proxy and router rules, the second `handle` serves `public/` first (`file_server @publicAsset` with `not path */.*` and `hide .*`) and proxies the rest.

---

## Security headers

Every header Caddy adds is a default (`?` in Caddy): it's only set when your app didn't send one. Your own `X-Frame-Options`, `Strict-Transport-Security` or CSP always wins, and you never get two CSP headers. If your next.config `headers()` sets a `Content-Security-Policy`, Caddy adds no CSP at all.

HSTS is `max-age=31536000` by default. `includeSubDomains` and `preload` commit every subdomain (and with preload, the browsers' built-in list) to HTTPS, so they're opt-in:

```yaml
app:
  hsts:
    include_subdomains: true
    preload: true   # also turns on include_subdomains
```

Submit the domain at hstspreload.org yourself if you want it on the list. Getting off it again takes months.

---

## Behind Cloudflare

If your domain is proxied by Cloudflare (the orange cloud), tell NextDeploy:

```yaml
app:
  behind_cloudflare: true
```

Caddy then takes the visitor IP from `CF-Connecting-IP` on requests that come from Cloudflare's ranges. Without it, no proxy header is trusted and the visitor IP is the connecting address. `X-Forwarded-For` is never trusted. See [Behind Cloudflare, or not](/docs/operations/monitoring) for how existing servers are migrated.

---

## Why serving from disk matters
When Node.js serves a 500KB JavaScript bundle, it spends V8 memory on it and holds up the single-threaded event loop. With Caddy serving it instead:
- No JavaScript runs at all.
- Throughput goes past 85,000 requests per second on a standard $4/month VPS.
- Time to first byte for static chunks is under 2 milliseconds.
