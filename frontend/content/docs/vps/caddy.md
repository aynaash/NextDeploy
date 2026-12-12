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

`nextdeploy prepare` installs Caddy from the distribution's package, then replaces its binary with a build that adds the Coraza WAF and the Cloudflare DNS module. That build comes from the NextDeploy release matching the server's `nextdeployd` (`caddy-coraza_<version>_linux_<arch>.tar.gz`): the release workflow compiles it with xcaddy at pinned Caddy and module versions, and it is listed in the release's signed `checksums.txt`. Prepare checks the signature and the archive's hash before installing it. A `nextdeployd` from before v2.2.0 has no such build, and prepare stops with `no verified Caddy build with the Coraza WAF for this nextdeployd`; run `nextdeploy upgrade-daemon` and prepare again.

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

An `output: 'export'` site is served straight from the export directory, and Caddy does what Next's server would:

- **Clean URLs.** `/about` serves `about.html` (or `about/index.html` with `trailingSlash: true`). Caddy tries the path, then `.html`, then `/index.html`.
- **Your 404 page.** A path that doesn't exist gets your export's `404.html` (or `404/index.html`) with status 404, and the same security headers as every other page. If the export has no 404 page, it's a plain 404.

---

## The generated Caddyfile

For an app called `my-app` on `app.example.com` with a `proxy.ts`, NextDeploy writes a block like this (the Coraza WAF and log blocks are left out; see [The WAF](#the-waf) below):

```caddy
app.example.com, www.app.example.com {
    encode zstd gzip
    header {
        ?Strict-Transport-Security "max-age=31536000"
        ?X-Content-Type-Options "nosniff"
        ?X-Frame-Options "SAMEORIGIN"
        ?Referrer-Policy "strict-origin-when-cross-origin"
        ?Content-Security-Policy-Report-Only "default-src 'self'; ..."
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

## Certificates

By default each site gets its certificate from Let's Encrypt with an HTTP challenge, which needs the domain pointing at this server and port 80 reachable. Two other ways, for when that doesn't hold:

- **DNS-01 with Cloudflare DNS.** Set `ssl_config.dns_provider: cloudflare` and the app secret `NEXTDEPLOY_DNS_API_TOKEN`. `nextdeploy prepare` installs Caddy with the Cloudflare DNS module, and on each ship the daemon writes the token to `/etc/caddy/nextdeploy-dns/<app>.token` (root:caddy, 0640) and adds `tls { dns cloudflare {file.…} }` to the site, so the Caddyfile never holds the token. Without the secret, Caddy keeps the HTTP challenge. Use it when several servers share a domain. See [TLS certificates](/docs/vps/several-servers#tls-certificates).
- **Cloudflare Origin CA.** Behind a Cloudflare load balancer with `ingress.tls_challenge: origin_ca`, `nextdeploy ingress apply` installs one certificate on every server and Caddy serves it. See [Load balancer](/docs/vps/load-balancer#certificates-tlschallenge).

If a deploy fails, the daemon puts the main Caddyfile and the app's token file back the way they were, so the release that keeps serving keeps its settings.

---

## Content-Security-Policy

Caddy builds a Content-Security-Policy from what it can see in your app: the `next/image` hosts in next.config, plus YouTube, Google Fonts, Google Analytics, Stripe and Cloudinary when one of those hosts shows up there. A script tag, an iframe or an API call your code makes is not in that list, so an enforced policy would block it.

That's why the policy is sent as `Content-Security-Policy-Report-Only` by default: browsers report what it would block in the console, and block nothing. `ship` says so until you choose a mode:

```
CSP is report-only by default: browsers report what it would block and block nothing. Add any missing sources under app.csp.allow, then set app.csp.mode: enforce to enforce it.
```

Open your site with the browser console open and go through the main pages. Every `[Report Only]` violation names a directive and a source. Add those under `app.csp.allow`, ship, and once the console is clean, enforce:

```yaml
app:
  csp:
    mode: enforce             # report-only (default) | enforce
    allow:
      script-src: [https://plausible.io]
      frame-src: [https://player.vimeo.com]
      connect-src: [https://plausible.io, wss://realtime.example.com]
```

`allow` takes `default-src`, `script-src`, `style-src`, `img-src`, `frame-src`, `connect-src`, `font-src` and `media-src`, one source per list item. Any other directive, or a source with a space, `;`, `,` or `"`, stops `nextdeploy.yml` from loading. A CSP your next.config `headers()` sets still wins: Caddy then adds none, in either mode. `nextdeploy ship --json` carries the mode as `csp_mode`.

The report-only policy leaves out `upgrade-insecure-requests`, which browsers ignore there and warn about on every page.

AWS (CloudFront) and Cloudflare don't use this policy: CloudFront sends its own fixed default CSP (see [CloudFront](/docs/aws/cloudfront)), and Cloudflare Workers add none.

---

## The WAF

Every site runs the Coraza WAF with the OWASP Core Rule Set that ships inside the Coraza plugin. The rules catch requests that look like XSS, SQL injection, path traversal or shell commands. What happens to such a request depends on `app.waf.mode`:

```yaml
app:
  waf:
    mode: detect   # detect (default) | block | off
```

| Mode | Coraza runs | A request that trips the rules | fail2ban `caddy-waf` jail |
|---|---|---|---|
| `detect` (default) | `SecRuleEngine DetectionOnly` | Answered as usual, and written to `/var/log/caddy/audit.log` | Never bans |
| `block` | `SecRuleEngine On` | `403`, and written to `audit.log` | Bans an IP after 3 blocked requests |
| `off` | nothing: no `coraza_waf` block | Answered as usual, nothing logged | Never bans |

Sites shipped before this version ran Coraza with no rules at all, so the WAF never looked at anything. Turning real blocking on for all of them at once would break any app whose normal traffic trips a rule, so for now the rules ship in `detect`. `ship` says so every time:

```
WAF is in detection-only mode: attacks are logged to /var/log/caddy/audit.log, not blocked. Set waf.mode: block to enforce.
```

To move to `block`, ship in `detect` and use the app for a while, then read `audit.log`. Each flagged request is one entry, with one `Coraza: Warning.` line per rule that matched and its rule `id`. If the only entries are attacks, set `mode: block` and ship again. If your own traffic shows up there (a rich-text editor posting HTML is the usual one), fix that first. `block` becomes the default in a later release.

In `detect` the `caddy-waf` jail sees the warnings but bans no one. It matches only the `Coraza: Access denied` line, which Coraza writes only when it blocks. The `caddy` jail (repeated 401/403 in `access.log`) works the same in every mode.

`nextdeploy security check` reports each app's mode: medium for `detect`, high for `off` and for a site still running Coraza with no rules, and `--json` lists them under `waf`. `nextdeploy ship --json` carries the mode as `waf_mode`. An unknown mode (`mode: enforce`) stops `nextdeploy.yml` from loading.

---

## Behind Cloudflare

If your domain is proxied by Cloudflare (the orange cloud), tell NextDeploy:

```yaml
app:
  behind_cloudflare: true
```

Caddy then takes the visitor IP from `CF-Connecting-IP` on requests that come from Cloudflare's ranges. Without it, no proxy header is trusted and the visitor IP is the connecting address. `X-Forwarded-For` is never trusted. See [Behind Cloudflare, or not](/docs/operations/monitoring) for how existing servers are migrated.

`nextdeploy prepare` reads the same setting and locks the server down to Cloudflare:

- **Firewall.** Ports 80 and 443 (and 443/udp for HTTP/3) accept connections from Cloudflare's IP ranges only. Without this, anyone who finds the server's IP can skip Cloudflare's WAF and DDoS protection by connecting to it directly. SSH is not affected. Every hostname of the app, the `www` twin included, must be proxied (orange cloud): a grey-cloud hostname pointing at the server can no longer reach it. If `sshd` listens on 80 or 443, prepare refuses the lockdown, because it would restrict SSH too: move SSH to another port first. On a ufw that doesn't manage IPv6 (`IPV6=no` in `/etc/default/ufw`) the lockdown covers IPv4 only, so prepare and `security check` warn when the server has a public IPv6 address.
- **fail2ban.** A firewall ban matches the address a packet comes from, and behind Cloudflare that is always a Cloudflare edge, so it never stops the visitor fail2ban meant to ban. Behind Cloudflare the `caddy` and `caddy-waf` jails ban in Caddy instead: fail2ban runs `nextdeployd caddy-ban`, which writes the IP to `/etc/caddy/nextdeploy-bans.caddy`, and Caddy answers that visitor with `403`. Every site NextDeploy generates imports that file, so a ban covers every app on the server. Sites shipped before this version get the import on their next ship. Caddy reloads once the bans stop coming for 2 seconds (30 seconds at most), not once per ban, so a fail2ban restart that puts back hundreds of bans costs one reload. The reload runs as its own systemd unit, and its errors are in `journalctl`.

Behind a load balancer (several servers on one hostname), see [Load balancer](/docs/vps/load-balancer): a Cloudflare load balancer keeps this setting, and a provider load balancer uses `ingress.trusted_proxies` instead.

Run `nextdeploy prepare` again after you turn `behind_cloudflare` on or off: it adds the new firewall rules before it removes the old ones, so 80 and 443 are never closed in between. When it locks a server to Cloudflare, prepare prints every hostname on the server that must be proxied. A `nextdeploy` older than this version doesn't send the setting at all, and then the server keeps the mode it is in, so an old CLI can't reopen a locked server.

Bans carry over when you switch. Prepare restarts fail2ban with the new jails, and fail2ban puts every ban that hasn't expired back: in the firewall when you leave Cloudflare, in Caddy's ban file when you go behind it. On Debian and Ubuntu fail2ban's firewall bans run `nft`, which isn't always installed, so prepare installs `nftables` along with fail2ban.

The allowlist decides who can connect, not who is allowed in. Anyone can put a domain on their own Cloudflare account and point it at your server's IP, and their requests then come from Cloudflare's ranges too. To make sure requests come through your own zone, turn on [Authenticated Origin Pulls](https://developers.cloudflare.com/ssl/origin-configuration/authenticated-origin-pull/), so Cloudflare presents a client certificate that your origin checks.

The rules cover the whole server, so don't put an app that isn't behind Cloudflare on the same server. If you do, `nextdeploy status` and `nextdeploy security check` name it: it answers only if its DNS records are proxied anyway. `nextdeploy security check` also flags a server behind Cloudflare whose firewall still lets anyone reach 80 or 443.

---

## Why serving from disk matters
When Node.js serves a 500KB JavaScript bundle, it spends V8 memory on it and holds up the single-threaded event loop. With Caddy serving it instead:
- No JavaScript runs at all.
- Throughput goes past 85,000 requests per second on a standard $4/month VPS.
- Time to first byte for static chunks is under 2 milliseconds.
