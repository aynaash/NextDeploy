---
title: Security and trust model
lede: "Who you have to trust when you deploy with NextDeploy (no SaaS in the middle), how secrets are encrypted with ChaCha20-Poly1305, how systemd sandboxes your app on a VPS, and what the edge guard does on Cloudflare."
status: ready
sourceRef: shared/secrets/, shared/protection/, daemon/, cli/internal/serverless/
related:
  - title: Secrets Overview
    href: /docs/secrets/overview
  - title: Secrets Encryption
    href: /docs/secrets/encryption
  - title: systemd Hardening
    href: /docs/vps/systemd-hardening
---

## 1. No SaaS in the middle

Managed platforms like Vercel, Render, and Railway run a control plane that sits between you and your app. NextDeploy doesn't have one:
- There are no NextDeploy servers holding your database passwords, API tokens, or source code.
- Builds, secret decryption, SSH commands, and cloud API calls run from your own machine or CI runner and go straight to your VPS, Cloudflare account, or AWS account.
- If NextDeploy's GitHub repository or website went down, your deployed apps would keep running. They don't depend on either.

```mermaid
flowchart LR
    subgraph Boundary ["Developer / CI Runner (Your Boundary)"]
        CLI["NextDeploy CLI"]
        Vault["Encrypted Vault .secrets"]
    end

    subgraph Targets ["Direct Cloud Targets (Your Accounts)"]
        VPS["Your Linux VPS (SSH / nextdeployd)"]
        CF["Your Cloudflare Account (Workers / R2)"]
        AWS["Your AWS Account (Lambda / CloudFront)"]
    end

    CLI -->|"Direct SSH / HMAC-SHA256"| VPS
    CLI -->|"Direct Cloudflare API"| CF
    CLI -->|"Direct AWS SDK / SigV4"| AWS
```

---

## 2. Secrets and encryption

- **Encrypted at rest:** secrets stored locally or in CI are encrypted with ChaCha20-Poly1305 or AES-256-GCM, with keys derived by Argon2id (64MB memory, 3 iterations, 4 parallelism).
- **A new nonce on every write:** each write gets a fresh 96-bit nonce from `crypto/rand`. Tampered ciphertext is rejected before decryption.
- **Injected into memory:** secrets go straight into process memory, or are mounted through the AWS Secrets Manager Extension, so plaintext never ends up in `/etc/environment` or shell history.

---

## 3. Sandboxing the app on a VPS

Running an app directly on a Linux server, without Docker, means the kernel has to do the sandboxing. NextDeploy configures systemd to give you container-level isolation:

- **`User=nextdeploy`:** every app runs as an unprivileged `nextdeploy` system user with no login shell, never as `root`. `NoNewPrivileges=yes` stops it from gaining more privileges later.
- **Read-only filesystem:** `ProtectSystem=strict` makes the whole filesystem read-only except the app's own release directory. `ProtectHome=yes` hides `/root` and `/home` completely.
- **Private temp and kernel limits:** `PrivateTmp=yes` gives the app its own temp directory. The app can't load kernel modules, change kernel tunables or create new namespaces.
- **`cgroup v2` memory limits (opt-in):** set `app.resources.memory_max` in `nextdeploy.yml` and the app's memory is capped. If Node.js leaks memory until it hits the cap, the kernel kills that process only and systemd restarts it. Caddy and the host OS are left alone. Without the setting there is no cap.

---

## 4. Cloudflare edge guard (`shared/protection/`)

On Cloudflare Workers, NextDeploy puts a guard in front of the Next.js router.

### A. IP allowlist and denylist
IPv4 and IPv6 CIDR ranges are both supported. Requests from a blocked range get `403 Forbidden` at Cloudflare's edge, before any Next.js server code runs.

### B. Fail-closed rate limiting on KV
Each IP gets fixed 60-second request windows (`rl:<ip>:<windowId>`), counted in Cloudflare KV. The client IP comes from the trusted `cf-connecting-ip` header. Untrusted `x-forwarded-for` headers are ignored by default. If the declared KV binding is missing, the guard fails closed with `503 Service Unavailable`.

#### Coalescing KV writes
Cloudflare Workers KV allows 1 write (`PUT`) per second per key, and 1,000 `PUT`s a day on the Free plan. A single visitor can easily break that: page navigations and background `<Link>` RSC prefetches from the same IP hit the same window key within a second, and KV answers with `Error: KV PUT failed: 429 Too Many Requests`.

The edge guard (`shared/nextcompile/runtime_src/guard.mjs`) handles this for you:
- **Coalesced writes (`1,100ms` cooldown):** bursts keep incrementing a counter local to the isolate, but `kv.put` runs at most once every `1,100ms` per IP window key, through `ctx.waitUntil(...)`.
- **KV errors aren't fatal:** a KV `429` or a transient `get`/`put` failure is logged and swallowed instead of crashing the Worker with `500 Internal Server Error`. The isolate-local count still enforces your `requests_per_minute`.
- **Scope it to the routes that need it:** set `rate_limit.paths` and `public_paths` in `nextdeploy.yml` so static docs and RSC prefetches don't use up KV writes. Public paths skip the IP rules and the rate limit, so never list your login page there. The guard already lets visitors open `auth.login_path` without a session:

```yaml
    protection:
      enabled: true
      public_paths: ["/", "/docs", "/docs/*"]
      rate_limit:
        kv_binding: RATE_LIMIT
        requests_per_minute: 60
        paths: ["/api/*", "/app/*", "/login"]
```

### C. HMAC-signed session cookies
Protected routes (for example `/app/*` and `/admin/*`) require a session cookie signed with HMAC-SHA256, checked in constant time at the edge. Requests without a valid cookie get `401 Unauthorized` on API routes, or a `302 Redirect` to `/login` for browser page requests.

### D. SSRF and URL checks
The image optimizer and the asset dispatcher check URLs strictly:
- Protocol-relative URLs (`//evil.com`) and non-HTTP schemes (`file://`, `gopher://`) are rejected with `400 Bad Request`.
- Remote images are only fetched from hostnames listed in `images.remotePatterns` in `next.config.mjs`.
- Bare `.html` keys are blocked from root asset lookups, so nobody can bypass the app by requesting a prerendered page file directly.

---

## 5. The VPS front door

On a VPS, NextDeploy sets up what sits between the internet and your app.

### SSH from the CLI
- **Host keys are pinned.** The first connection to a server records its host key in `~/.ssh/known_hosts`. After that, a server that presents a different key is refused with `host key rejected`, and the error says how to check the new fingerprint on the server. `ship --all --allow-partial` never skips such a server, because a changed key can mean someone is in the middle. Set `NEXTDEPLOY_STRICT_HOST_KEY=1` (in CI, say) to refuse unknown hosts too instead of trusting them on first use.
- **AEAD ciphers only.** The CLI offers AES-128-GCM first (hardware-accelerated on most CPUs, so uploads cost less CPU), then AES-256-GCM, then ChaCha20-Poly1305.

### Firewall
`nextdeploy prepare` allows SSH on the port `sshd` uses, plus 80 and 443, and blocks everything else coming in. With `app.behind_cloudflare: true`, 80 and 443 accept Cloudflare's IP ranges only; with `ingress.type: external`, only `ingress.trusted_proxies`. See [Behind Cloudflare](/docs/vps/caddy#behind-cloudflare) and [What prepare hardens](/docs/operations/security-check#what-prepare-hardens).

### WAF
Every site runs the Coraza WAF with the OWASP Core Rule Set. `app.waf.mode` is `detect` by default (log, don't block), `block` (answer `403`) or `off`. See [The WAF](/docs/vps/caddy#the-waf).

### fail2ban
The `caddy` jail bans an IP after repeated 401/403 answers and the `caddy-waf` jail after 3 blocked requests (in `block` mode). Without a proxy in front they ban in the firewall. Behind Cloudflare or a load balancer the firewall only ever sees the proxy, so they ban in Caddy instead, by visitor IP.

### Keys NextDeploy keeps for you
- `NEXT_SERVER_ACTIONS_ENCRYPTION_KEY`: generated on the first ship and stored in the app's secrets on the server, so Server Action IDs stay stable. It's never written to your repository or printed.
- `NEXTDEPLOY_DNS_API_TOKEN`: your Cloudflare DNS token for DNS-01 certificates. The daemon keeps it out of the app's environment and gives it to Caddy in a file only root and the `caddy` group can read.

See [Secrets NextDeploy uses on a VPS](/docs/secrets/overview#secrets-nextdeploy-uses-on-a-vps).
