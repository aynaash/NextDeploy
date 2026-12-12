---
title: Load balancer in front of your servers
lede: Put several VPS servers behind one hostname with a Cloudflare load balancer that NextDeploy manages, or behind your provider's load balancer.
status: ready
sourceRef: shared/config/ingress.go, cli/internal/ingress/ingress.go, cli/cmd/ingress.go, cli/internal/fleet/drain.go, cli/cmd/mcp_ingress.go, cli/cmd/mcp_elicit.go
related:
  - title: Caddy & TLS
    href: /docs/vps/caddy
  - title: VPS rollbacks
    href: /docs/vps/rollback
  - title: CLI Reference
    href: /docs/cli/reference
---

## Overview

With one server, DNS points at it and its Caddy is the front door. With several, something has to spread visitors over them and stop sending traffic to a server that is down or mid-deploy. The `ingress:` block in `nextdeploy.yml` says what that is:

| `ingress.type` | What sits in front | Who manages it |
| :--- | :--- | :--- |
| `caddy` (default, or no block) | Nothing: DNS points at the servers | You |
| `cloudflare_lb` | A Cloudflare load balancer | NextDeploy (`nextdeploy ingress apply`) |
| `external` | Your provider's load balancer (Hetzner, DigitalOcean, AWS ALB...) | You |

A config without `ingress:` behaves exactly as before.

## Cloudflare load balancer (`cloudflare_lb`)

```yaml
app:
  name: shop
  domain: shop.example.com
  behind_cloudflare: true
servers:
  - name: web-01
    host: 203.0.113.11
  - name: web-02
    host: 203.0.113.12
ingress:
  type: cloudflare_lb
  health_path: /api/health   # what Cloudflare probes on each server (default /)
  session_affinity: none     # or cookie
  drain_seconds: 10          # ship --all waits this long after taking a server out
  tls_challenge: origin_ca   # or http (default)
  zone_id: ...               # optional: found from app.domain when unset
```

`app.behind_cloudflare: true` is required: the load balancer is proxied, so every request reaches the servers from Cloudflare, and the servers must be set up for that (see [Behind Cloudflare](/docs/vps/caddy)). Cloudflare's health probes come from the same Cloudflare ranges, so a server locked to Cloudflare by `nextdeploy prepare` already admits them.

Then:

```bash
nextdeploy ingress apply --dry-run   # what would change
nextdeploy ingress apply
nextdeploy ingress status
```

`ingress apply` creates, or updates when they differ:

- a health monitor: HTTPS `GET` of `health_path` with `app.domain` as the Host header, every 60 seconds, 2xx expected, a server counts as down after two failures in a row. It probes as the zone (Simulate Zone) and checks the certificate;
- a pool named `nextdeploy-<app>` with every server in `nextdeploy.yml` as an origin (its `name`, at its `host`);
- a proxied load balancer named `app.domain` with that pool as its only pool.

It finds them by name and only changes the fields it sets, so settings you change in the Cloudflare dashboard (notification emails, check regions) stay. Run it again after you add or remove a server. A server you added starts in rotation. A server you drained stays drained.

### Credentials

The API token and account id come from `CLOUDFLARE_API_TOKEN` and `CLOUDFLARE_ACCOUNT_ID`, then from `nextdeploy creds set --provider cloudflare`, then from `ingress.account_id`. The zone id comes from `CLOUDFLARE_ZONE_ID`, then `ingress.zone_id`. Without either, NextDeploy finds the zone through the API from `app.domain`: it looks for a zone named `shop.eu.example.com`, then `eu.example.com`, then `example.com`, and stops there. An explicit zone id always wins. The token needs edit rights on Load Balancing: Monitors and Pools (account) and Load Balancers (zone), plus SSL and Certificates (zone) for `origin_ca`, and Zone: Read to find the zone.

### Taking a server out

```bash
nextdeploy drain web-02     # Cloudflare sends it no new requests
nextdeploy undrain web-02   # back in rotation
```

`drain` refuses to take out the last server still in rotation. `nextdeploy ingress status` shows which servers are drained.

An agent can drain and undrain too, through the MCP tools `nextdeploy_drain` and `nextdeploy_undrain`. Both need `confirm_production: true`, but the agent sets that argument itself, so it doesn't prove a person agreed. The tools are therefore marked destructive (`destructiveHint: true`), and most clients ask you before running one. The server also asks you directly before it changes anything, if your client supports MCP elicitation. If it doesn't, the server refuses the change unless you started it with `--trust-client-approval`. The prompt looks like this:

```text
An agent wants to drain server web-02 in the PRODUCTION load balancer (project <dir>). Allow it?
```

Nothing runs unless you tick `Yes, make this production change` and accept. If you decline, the agent gets `the user declined this production change in the confirmation prompt; nothing was run`. `nextdeploy_ingress_apply` works the same way. See [MCP server](/docs/mcp/server).

### Deploys

`nextdeploy ship --all` drains each server before it switches to the new release, waits `drain_seconds` for requests in flight, switches it, and puts it back. A server goes back even when its switch fails, because the daemon has already restored its previous release. Load balancer calls are made one at a time, because each one rewrites the whole pool.

- A server you drained by hand gets the new release but stays out of rotation. The deploy says so, and its node in `--json` has `"manually_drained": true`. Put it back with `nextdeploy undrain <server>`.
- `deployment.batch_size` must be smaller than the number of servers that are both reachable and in rotation, or every serving server would be out at once. A server you drained by hand doesn't count. `ship --all` refuses before the build.
- With a single reachable server there is nothing to drain to, and it deploys the way one server always does.
- If a server can't be put back, the deploy fails with the command that fixes it (`nextdeploy undrain <server>`), and with `on_failure: rollback_fleet` that server goes back to its previous release with the others.

### Certificates (`tls_challenge`)

With `http` (the default) each server's Caddy gets its own certificate from Let's Encrypt over HTTP. Behind a load balancer the challenge request can land on a different server than the one asking, so the first certificate can take several retries. Use `origin_ca` to avoid that.

With `origin_ca`, `ingress apply` gets one [Cloudflare Origin CA](https://developers.cloudflare.com/ssl/origin-configuration/origin-ca/) certificate for `app.domain` and its `www` twin and installs it on every server that has none: `/etc/nextdeploy/tls/<app>.crt` (mode 0644) and `/etc/nextdeploy/tls/<app>.key` (mode 0640, group `caddy`). The key is generated on your machine and only travels over SSH; Cloudflare gets the signing request. Caddy uses the certificate from the next `ship --all`. `ingress apply --rotate-cert` replaces it on every server.

Set the zone's SSL/TLS mode to **Full (strict)**. Browsers never see this certificate: they talk to Cloudflare, which trusts it. The health monitor checks certificates too (`allow_insecure` stays off): it probes as the load balancer's zone (**Simulate Zone**, `probe_zone`), which is what Cloudflare [documents](https://developers.cloudflare.com/load-balancing/monitors/create-monitor/) for monitors of origins with Origin CA certificates ([troubleshooting](https://developers.cloudflare.com/load-balancing/troubleshooting/load-balancing-faq/)).

## Your provider's load balancer (`external`)

```yaml
ingress:
  type: external
  trusted_proxies: [10.0.0.0/16]   # the load balancer's addresses (IPs or CIDRs)
  proxy_protocol: false            # true when it sends the PROXY protocol
  health_path: /api/health         # for your reference; set it on the load balancer
```

NextDeploy doesn't manage this load balancer: point it at the servers and its health check at `health_path` yourself. What NextDeploy does on each server:

- **Visitor IP.** Caddy takes the visitor IP from `X-Forwarded-For` only on requests from `trusted_proxies`, reading it from the right (the address the load balancer saw), so a visitor can't fake it by sending their own header. With `proxy_protocol: true`, Caddy reads the PROXY protocol header instead, and only from `trusted_proxies`.
- **Firewall.** `nextdeploy prepare` admits 80 and 443 from `trusted_proxies` only. Run it again after you change the list. The firewall covers the whole server, so every other app on it must be behind the load balancer too: `nextdeploy status` and `security check` (Medium) name any app on a locked server without `ingress.type: external`. On a ufw that doesn't manage IPv6 (`IPV6=no`), IPv6 entries are left out, as ufw leaves IPv6 alone then.
- **fail2ban.** The `caddy` and `caddy-waf` jails ban in Caddy (a firewall ban would block the load balancer and with it every visitor), and never ban `trusted_proxies` themselves.

`external` can't be combined with `app.behind_cloudflare`. `trusted_proxies` is required, and `0.0.0.0/0` or `::/0` is refused, because that would trust every address.

`ship --all` doesn't drain servers behind an external load balancer: it relies on the load balancer's own health check and the daemon's health gate.

## Limitations

- One server can serve apps behind Cloudflare or apps behind an external load balancer, not both: the visitor IP setting is global in Caddy, and the deploy that would mix them is refused before Caddy changes. Apps behind external load balancers on one server must agree on `proxy_protocol`.
- Two people draining servers of the same pool at the same moment can overwrite each other's change. NextDeploy serializes its own calls within one command.
- `cloudflare_lb` manages one pool and one hostname per app. Other routing (geo steering, several pools) is left to the dashboard.
