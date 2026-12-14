---
title: From one server to several
lede: "The steps, in order, to move a Next.js app from one VPS to several: servers, prepare, a shared cache, TLS, a load balancer, then ship, drain, status and rollback across all of them."
status: ready
sourceRef: shared/config/types.go, cli/internal/server/auth.go, shared/config/server_resolve.go, shared/config/deployment.go, shared/config/ingress.go, cli/cmd/prepare.go, cli/cmd/cache.go, cli/internal/fleet/readiness.go, cli/internal/fleet/drain.go, cli/internal/fleet/rollback.go, cli/cmd/status_fleet.go
related:
  - title: Several servers
    href: /docs/vps/several-servers
  - title: Load balancer
    href: /docs/vps/load-balancer
  - title: CLI reference
    href: /docs/cli/reference
---

## Before you start

One server keeps everything in one place: Next's cache, the Server Actions key, the TLS certificate. A second server running the same app needs each of those shared, or visitors get different answers depending on which server they hit. This page walks through the steps in the order you do them. [Several servers](/docs/vps/several-servers) and [Load balancer](/docs/vps/load-balancer) explain each part in depth.

You need a working one-server setup first. See the [VPS quickstart](/docs/getting-started/vps-quickstart).

## 1. Add the servers to nextdeploy.yml

List every server under `servers`. Each one needs a `name`, which every VPS command takes as `--server <name>`:

```yaml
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
  batch_size: 1              # servers switched to the new release at a time
  on_failure: rollback_fleet # or: halt
```

Both `deployment` keys are optional; these are the defaults. `on_failure: rollback_fleet` puts every server that already switched back on its previous release when one fails its health check. `halt` stops and leaves them on the new one, for when you'd rather look than revert.

From now on, a VPS command needs `--server <name>` or `--all`. You can't combine them.

## 2. Prepare every server

```bash
nextdeploy prepare --all
```

This prepares each server in turn, each over its own SSH connection. The Caddy it installs includes the Cloudflare DNS module, which step 4 needs.

## 3. Share the cache

Each server keeps its own copy of Next's cache. A `revalidateTag` on `web-01` leaves `web-02` serving the old page. One Redis that every server reaches fixes that:

```bash
nextdeploy cache init
```

```text
Set deployment.shared_cache: redis in nextdeploy.yml.

Next steps:
  1. Run Redis on a private network the servers share (not on the public internet)
  2. nextdeploy secrets set --all NEXTDEPLOY_REDIS_URL=redis://:<password>@<private-ip>:6379
  3. nextdeploy ship --all
```

If `next.config` doesn't set `output: 'standalone'`, there's one more step in the list: the shared cache needs it.

If your app has no ISR, no `revalidate` and no cache calls, you can skip this. If you want a separate cache per server on purpose, set `deployment.shared_cache: none`.

The Server Actions key needs nothing from you. `ship --all` gives every server the same `NEXT_SERVER_ACTIONS_ENCRYPTION_KEY`, generating one if no server has it, so a form rendered by one server still works when it's posted to another. It refuses if two servers already hold different keys. To choose the key yourself:

```bash
key="$(openssl rand -base64 32)"
nextdeploy secrets set --all NEXT_SERVER_ACTIONS_ENCRYPTION_KEY="$key"
```

Your app's own secrets need nothing extra either. `ship --all` writes your secrets (Doppler, `secrets.files`, the managed store, or the root `.env` when nothing else is set up) to every server before any of them is staged, so each one starts the release with the same values. The readiness checks run after that, so they see what the release will start with. See [Secrets on a VPS ship](/docs/secrets/overview#secrets-on-a-vps-ship).

## 4. TLS certificates

With DNS pointing at several servers, each Caddy asks Let's Encrypt for the same certificate over HTTP, and the check can land on a server that didn't ask. Use a DNS challenge instead:

```yaml
ssl_config:
  dns_provider: cloudflare
```

```bash
nextdeploy secrets set --all NEXTDEPLOY_DNS_API_TOKEN=<token>
```

The token is a Cloudflare API token with Zone / DNS / Edit on the domain's zone.

If you use a Cloudflare load balancer (next step), you can set `ingress.tls_challenge: origin_ca` instead. Then no ACME challenge is needed at all, and `ship --all` skips these TLS checks.

## 5. Put a load balancer in front

Something has to spread visitors over the servers and stop sending them to one that's down or mid-deploy. Pick one:

| | `cloudflare_lb` | `external` |
| :--- | :--- | :--- |
| What it is | A Cloudflare load balancer | Your provider's (Hetzner, DigitalOcean, AWS ALB...) |
| Who manages it | NextDeploy, with `nextdeploy ingress apply` | You |
| Needs | `app.behind_cloudflare: true` | `trusted_proxies` (the load balancer's addresses) |
| Drained during `ship --all` | Yes | No: its own health check and the daemon's health gate cover it |

```yaml
# Cloudflare
ingress:
  type: cloudflare_lb
  health_path: /api/health
  tls_challenge: origin_ca   # or http (default)
```

```bash
nextdeploy ingress apply --dry-run
nextdeploy ingress apply
```

```yaml
# Your provider's load balancer
ingress:
  type: external
  trusted_proxies: [10.0.0.0/16]
```

With `external`, run `nextdeploy prepare --all` again: it opens ports 80 and 443 to `trusted_proxies` only. Without an `ingress` block, DNS points at the servers and nothing is drained. [Load balancer](/docs/vps/load-balancer) covers both types.

## 6. Ship to every server

```bash
nextdeploy ship --all
```

It builds once and gives that build one release id on every server. Before it changes anything, it checks that the app can run on several servers. Each problem comes with a `fix:` line, and any error stops the deploy with nothing changed. The ones you'll meet first:

- `CACHE_NOT_SHARED`: the app caches pages or data and nothing shares the cache. Step 3.
- `REDIS_URL_MISSING` / `REDIS_URL_DIFFERS`: some servers have no `NEXTDEPLOY_REDIS_URL`, or they point at different Redis instances.
- `ACTIONS_KEY_PARTIAL` / `ACTIONS_KEY_DIFFERS`: the Server Actions key is on some servers only, or differs.
- `TLS_NEEDS_DNS01` / `DNS_TOKEN_MISSING`: step 4 isn't done, or a server has no token.

It also refuses if a server can't be reached, unless you pass `--allow-partial` (the skipped servers keep their old release, and the output lists them). The full list of checks is in the [CLI reference](/docs/cli/reference#shared-state-readiness).

Then it uploads to every server and unpacks the release next to the live one. Nothing switches until every server has it. Then it switches `batch_size` servers at a time, each behind the daemon's health check.

### The same deploy from your laptop and from your own CI

Every server can use the same SSH key, and the key can live in one place: Doppler, or a GitHub secret. `nextdeploy` picks its key in this order, for each server:

1. `key_path`, when the file exists. On your laptop, that's `~/.ssh/id_ed25519`.
2. The key's contents in `ssh_key`, `SSH_PRIVATE_KEY_<SERVER>` (`web-01` reads `SSH_PRIVATE_KEY_WEB_01`), then `SSH_PRIVATE_KEY`. The key is read in memory and never written to disk.
3. Any key loaded in `ssh-agent`.

So the `nextdeploy.yml` above works unchanged in CI, where `~/.ssh/id_ed25519` doesn't exist. Keep the key in Doppler and both places run the same command:

```bash
doppler run -- nextdeploy ship --all
```

On your laptop, `doppler run` fills `SSH_PRIVATE_KEY` from your Doppler config. In GitHub Actions, `nextdeploy generate-ci` writes a workflow that does the same with a `DOPPLER_TOKEN` secret, or reads `SSH_PRIVATE_KEY` from GitHub's own secrets if you don't use Doppler. Neither writes the key to a file.

To give one server its own key, set `SSH_PRIVATE_KEY_<SERVER>` next to the shared one. `key_path` can also name a public key (`~/.ssh/id_ed25519.pub`): `nextdeploy` then signs with the matching key in `ssh-agent` (a hardware key, 1Password), and the private key never has to be on disk. If `<key>-cert.pub` sits next to the key, `nextdeploy` offers that SSH certificate first.

These variables are deploy credentials, so `ship` never pushes them into your app's environment, even when they're in the same Doppler config as your app's secrets. [Doppler](/docs/secrets/doppler) lists everything it keeps out.

## 7. Rolling deploys, drain and undrain

With `cloudflare_lb`, `ship --all` takes each server out of the load balancer before it switches, waits `ingress.drain_seconds` for requests in flight, switches it, and puts it back. `batch_size` must be smaller than the number of servers in rotation, or it refuses before the build:

```text
batch would take every server out of the load balancer at once; use a smaller deployment.batch_size
```

To take a server out yourself, for maintenance:

```bash
nextdeploy drain web-02
nextdeploy undrain web-02
```

`drain` won't take out the last server in rotation (`refusing to drain the last server in rotation: the site would go down`). A server you drained by hand still gets new releases from `ship --all` but stays out until you run `undrain`.

## 8. Check every server

```bash
nextdeploy status --all
```

You get one row per server with its live release, and a `Fleet:` line at the end: `Online`, `Mixed releases (...)` when servers run different releases, or `Degraded (not every server is reachable and online)`. It exits 1 unless every server is reachable, online and on the same release, so CI can gate on it.

## 9. Roll back every server

```bash
nextdeploy rollback --all
```

It rolls the servers back one at a time and stops at the first failure: servers before it stay rolled back, servers after it are not touched. If the servers are on different releases, it refuses rather than guess:

```text
servers are on different releases (web-01 on <id>; web-02 on <id>); roll back one server at a time with --server, or send them all to one release with --release <id>; nothing was changed
```

`nextdeploy rollback --all --release <id>` sends every server to one release. `status --all` shows the ids.
