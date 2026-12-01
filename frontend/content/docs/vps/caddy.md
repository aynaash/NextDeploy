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
2. **Static files skip Node.js:** Caddy serves `.next/static/*` and `public/*` from disk with the kernel's `sendfile(2)`, so those requests never touch the Node.js event loop.
3. **HTTP/3 and QUIC:** on by default.

---

## The generated Caddyfile

For an app called `my-app` on `app.example.com`, NextDeploy writes a block like this:

```caddy
app.example.com {
    encode zstd gzip

    # ─── 1. Cumulative Static Chunk Pool (Fast Path) ───
    handle_path /_next/static/* {
        root * /opt/nextdeploy/apps/my-app/shared_static
        file_server {
            hide .*
        }
        header Cache-Control "public, max-age=31536000, immutable"
    }

    # ─── 2. Public Static Assets ───
    handle_path /static/* {
        root * /opt/nextdeploy/apps/my-app/current/public
        file_server
        header Cache-Control "public, max-age=86400"
    }

    # ─── 3. Dynamic SSR & API Reverse Proxy ───
    handle {
        reverse_proxy 127.0.0.1:3000 {
            header_up Host {host}
            header_up X-Real-IP {remote_host}
            header_up X-Forwarded-For {remote_host}
            header_up X-Forwarded-Proto {scheme}

            # Zero-downtime cutover circuit breaking
            fail_duration 5s
            max_fails 3
        }
    }

    # Security Headers
    header {
        X-Content-Type-Options "nosniff"
        X-Frame-Options "DENY"
        Referrer-Policy "strict-origin-when-cross-origin"
        Strict-Transport-Security "max-age=63072000; includeSubDomains; preload"
    }
}
```

---

## Why serving from disk matters

When Node.js serves a 500KB JavaScript bundle, it spends V8 memory on it and holds up the single-threaded event loop. With Caddy serving it instead:
- No JavaScript runs at all.
- Throughput goes past 85,000 requests per second on a standard $4/month VPS.
- Time to first byte for static chunks is under 2 milliseconds.
