---
title: Several servers
lede: "What changes when one Next.js app runs on more than one VPS: the cache, the Server Actions key and TLS certificates, and how `ship --all` checks them before it deploys."
status: ready
sourceRef: cli/internal/fleet/readiness.go, cli/internal/cachehandler/nextdeploy-cache-handler.cjs, cli/cmd/cache.go, daemon/internal/prepare/timesync.go, shared/hostsec/checks.go, cli/cmd/prepare_agent.go, daemon/internal/prepare/services.go
related:
  - title: Zero-Downtime Cutover
    href: /docs/vps/atomic-cutover
  - title: Rollback
    href: /docs/vps/rollback
  - title: CLI reference
    href: /docs/cli/reference
---

## The problem

On one server, Next.js keeps its cache in its own memory and on its own disk: ISR pages, `fetch` and `unstable_cache` data, and the tags that `revalidateTag` and `revalidatePath` clear. That's fine until a second server runs the same app.

Then each server has its own copy. Your CMS calls `/api/revalidate` after an editor publishes, the request lands on `web-01`, and `web-01` clears its cache. `web-02` never hears about it, so half your visitors see the new page and half see the old one, until `web-02`'s own timer runs out.

`ship --all` refuses that setup before it changes anything:

```text
[CACHE_NOT_SHARED] this app caches pages or data (revalidate or cache calls in app/api/revalidate/route.ts), and each of the 2 servers would keep its own copy: a revalidate on one server leaves the others serving old content.
    fix: run `nextdeploy cache init` and follow its steps (one Redis for every server), or set deployment.shared_cache: none to accept a separate cache per server
```

## A shared cache with Redis

```bash
nextdeploy cache init
nextdeploy secrets set --all NEXTDEPLOY_REDIS_URL=redis://:<password>@<private-ip>:6379
nextdeploy ship --all
```

`cache init` sets `deployment.shared_cache: redis` in `nextdeploy.yml`. From then on, the VPS build does two things to the standalone output:

1. It copies `nextdeploy-cache-handler.cjs` next to `server.js`.
2. It adds one line to `server.js`, just before Next loads, that registers the handler.

You don't install a package or change `next.config`. The build needs `output: 'standalone'`.

Redis is yours to run, on a private network every server can reach (not on the public internet). One small instance is enough for most apps. The handler:

- Keys pages by app and build id, so a new release never serves pages the old code rendered, and two apps can share one Redis.
- Keys tags by app only, so a `revalidateTag` during a rollout reaches both releases.
- Treats a Redis that is down or slow (500 ms, `NEXTDEPLOY_CACHE_TIMEOUT_MS`) as a cache miss. Pages still render; they just aren't shared until Redis is back.
- Keeps a `revalidateTag` or `revalidatePath` that can't reach Redis, and sends it with the next request on that server that can. Next 16 logs the failure on the server but still answers the request that revalidated with 200, so a CMS webhook can't tell; until Redis is back, the other servers keep serving the old page.
- Starts with its own cache and logs a warning when `NEXTDEPLOY_REDIS_URL` isn't set.
- Stores `"use cache"` entries too (Next's `cacheHandlers`), with the same tags, so `cacheTag` and `revalidateTag` reach every server whether the data came from `fetch`, `unstable_cache` or `"use cache"`.

If `next.config` sets its own `cacheHandler`, Next uses yours and `ship --all` warns (`CUSTOM_CACHE_HANDLER`) that it can't check it's shared.

To keep a separate cache per server on purpose, set `deployment.shared_cache: none`. `ship --all` then warns (`LOCAL_CACHE`) instead of refusing.

### Next.js versions

The handler works with Next 15 and 16, for ISR pages, `fetch`/`unstable_cache` data and `"use cache"`. It was tested on two servers with one Redis on Next 15.5 and 16.5: a page or `"use cache"` value rendered on one server is served by the other, and a `revalidateTag` on one server reaches both.

## The Server Actions key

`next build` names every Server Action after a key. Without `NEXT_SERVER_ACTIONS_ENCRYPTION_KEY` it makes up a new key on every clean build, so every deploy renames every action, and a form a visitor opened before the deploy gets "action not found" when they submit it. That happens on one server too.

So every VPS ship pins the key for you. Before the build, it reads the app's `NEXT_SERVER_ACTIONS_ENCRYPTION_KEY` secret on its servers. If no server has one, it generates a 32-byte key, stores it as that secret, and builds with it. Each later build, from any machine or CI runner, reads the same key back, so the action IDs stay the same as long as the code does. The key isn't written to your repository or printed.

- A key in the environment where you run `ship` wins, and NextDeploy leaves the servers' secret alone.
- With `ship --all`, every server gets the same key. If one server already has a key, it's copied to the others. If two servers have different keys, the ship stops and asks you to choose one (`nextdeploy secrets set --all NEXT_SERVER_ACTIONS_ENCRYPTION_KEY=<one value>`).
- With `--server <name>` on a config with several servers, the server's key is used, but a missing one isn't generated: the other servers would need the same value. Run `ship --all` once.
- If a server can't be read, the build goes ahead without a key and the ship warns that IDs will change.
- A build already on disk is reused only if it was made with the same key. Each build records a hash of its key (never the key) in `.next`, so a `.next` made without the key, or with another one, is rebuilt even when the code and config haven't changed.
- `nextdeploy build` on its own reads the key from the servers too, read-only: it never generates or stores one. If no server can be read, or the servers hold different keys, it builds without a key and warns that its action IDs won't match the deployed release.

The first ship that pins a key still changes the IDs once. It says so; pages opened before it need a reload. `--json` reports where the key came from in `actions_key`: `env`, `server`, `generated` or `none`. The ship says the build is pinned only after checking that the build it ships was made with that key; if not, it warns and reports `none`.

To choose the key yourself, set it before the next ship:

```bash
key="$(openssl rand -base64 32)"
nextdeploy secrets set --all NEXT_SERVER_ACTIONS_ENCRYPTION_KEY="$key"
```

`secrets set` refuses a value that isn't base64 of 16, 24 or 32 bytes, because Next would reject it and every Server Action would fail. `ship --all` also checks after the build that every server holds the same key (`ACTIONS_KEY_DIFFERS`, `ACTIONS_KEY_PARTIAL`), comparing a checksum the daemon computes. A daemon older than this check can't compute it, so its servers aren't compared; `nextdeploy upgrade-daemon --all` fixes that.

A stable key doesn't make an action you renamed or removed exist in the new code. Keep the switch between releases short (`ship --all` stages everywhere first, then switches), and keep consecutive releases compatible.

## TLS certificates

With the domain's DNS pointing at several servers, each server's Caddy asks Let's Encrypt for the same certificate with an HTTP challenge. Let's Encrypt's check can land on a server that didn't ask, so issuing and renewing fail at random. `ship --all` refuses a domain without `ssl_config.dns_provider` (`TLS_NEEDS_DNS01`).

A DNS-01 challenge proves you control the domain with a DNS record instead, so it doesn't matter which server answers. NextDeploy configures it in Caddy for Cloudflare DNS:

```yaml
ssl_config:
  dns_provider: cloudflare
```

```bash
nextdeploy prepare --all     # installs Caddy's Cloudflare DNS module
nextdeploy secrets set --all NEXTDEPLOY_DNS_API_TOKEN=<token>
nextdeploy ship --all
```

The token is a Cloudflare API token with Zone / DNS / Edit on the domain's zone. It's an app secret like any other, but the daemon keeps it out of the app's environment: on each ship it writes it to `/etc/caddy/nextdeploy-dns/<app>.token` (root:caddy, 0640) and the site block reads it from there (`dns cloudflare {file.…}`), so the Caddyfile never holds it. A new token takes effect on the next ship. `ship --all` refuses servers without it (`DNS_TOKEN_MISSING`), since their Caddy would fall back to the HTTP challenge.

For another DNS provider, NextDeploy doesn't configure Caddy: `ship --all` warns (`TLS_DNS01_MANUAL`) that each server's Caddy needs that provider's plugin and token set up by hand. The other option is to point the domain at one server only.

On one server, nothing changes unless you set the token secret: without it, Caddy keeps using the HTTP challenge.

Behind a Cloudflare load balancer with `ingress.tls_challenge: origin_ca`, no ACME challenge is needed: `ship --all` skips these checks, and a server with the Origin CA certificate installed serves it even when `dns_provider` is set. See [Load balancer](/docs/vps/load-balancer).

## Clocks

The shared cache compares times written by different servers. When `web-01` runs `revalidateTag`, it stores the time it did so in Redis. When `web-02` later reads a cached page, the handler compares that time with the time the page was stored, which may have been on `web-03`. If one server's clock runs ahead, the pages it stores look newer than the revalidation, and the old page keeps being served. If a clock runs behind, the pages it stores just after a revalidation look older than it, so they're treated as expired and rendered again.

So `nextdeploy prepare` keeps each server's clock synced. It enables `systemd-timesyncd` (chrony on RHEL-family), unless chrony, ntpd, ntpsec or openntpd is already running, in which case it leaves that one alone rather than start a second client to fight it. This runs even with `--skip-hardening`. Near the end, prepare warns if the clock still isn't synchronized:

```text
timedatectl reports the clock is not synchronized yet: check `timedatectl timesync-status` and that UDP 123 out is allowed
```

The warning doesn't stop prepare: the server still serves traffic. `nextdeploy security check` reports the same thing (Medium, `clock`): `The clock is not synchronized: cache timestamps, TLS checks and logs drift`. Run it on each server after `prepare --all`.

## What prepare installs on each server

`nextdeploy prepare --all` installs the same two binaries on every server, and checks both before it does:

- **nextdeployd.** The server looks up the release that matches your CLI (the latest one if your CLI is a development build) and sends its `checksums.txt` and `checksums.txt.minisig` back. Your CLI checks the signature with the release key built into it, then the server downloads the `nextdeployd` archive for its architecture and installs it only if its SHA-256 matches. A mismatch stops prepare on that server:
  ```text
  nextdeployd v2.2.0 does not match the sha256 in its verified checksums.txt; not installing it
  ```
- **Caddy.** The Caddy with the Coraza WAF and the Cloudflare DNS module comes from NextDeploy's own release, `caddy-coraza_<version>_linux_<arch>.tar.gz`, built at pinned versions and listed in the same signed `checksums.txt`. Prepare checks the signature and the hash before it replaces the distribution's Caddy binary. A `nextdeployd` older than v2.2.0 has no such build, and prepare stops with `no verified Caddy build with the Coraza WAF for this nextdeployd`: run `nextdeploy upgrade-daemon --all`, then `prepare --all` again.

So every server runs a daemon and a Caddy that came from the same signed release, not whatever a download happened to return on the day you added it.

## Every check

`ship --all` runs the checks twice: before the build, from `nextdeploy.yml`, `next.config` and your source, without connecting; and after the build, with the build's ISR routes and Server Actions and each server's secret names. The full list of codes is in the [CLI reference](/docs/cli/reference#shared-state-readiness). `ship --server <name>` on a config with several servers deploys one server and runs the same checks as warnings: it reads the other servers' secret names and checksums to compare, never changes them, and a server it can't read is reported, not fatal.

Upgrading servers that ran an earlier NextDeploy? See [Upgrading to this release](/docs/cli/self-update#upgrading-to-this-release).
