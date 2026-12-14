---
title: VPS Quickstart
lede: Deploy a Next.js app to your own Linux VPS, with TLS from Caddy, hardened systemd units, zero-downtime cutover, and an optional Go sidecar.
status: ready
sourceRef: cli/cmd/prepare.go, cli/cmd/ship.go, daemon/internal/prepare/, daemon/internal/daemon/process_manager.go, daemon/internal/daemon/caddy_manager.go, daemon/internal/daemon/command_handler.go
related:
  - title: Requirements
    href: /docs/getting-started/requirements
  - title: VPS Overview
    href: /docs/vps/overview
  - title: Go Sidecar
    href: /docs/vps/go-sidecar
  - title: Zero-Downtime Cutover
    href: /docs/vps/atomic-cutover
  - title: Rollback
    href: /docs/vps/rollback
  - title: From one server to several
    href: /docs/vps/multi-server
---

## Before you start

You need:

- **A Linux VPS:** Ubuntu or Debian, with a public IPv4 address and ports `22` (SSH), `80` (HTTP), and `443` (HTTPS) open.
- **A non-root `sudo` user:** for example `deploy` or `ubuntu`. `nextdeploy prepare` refuses `root` SSH logins by default. There is an `--allow-root` override, but I don't recommend it.
- **An SSH private key:** a local key such as `~/.ssh/id_ed25519` (`chmod 600`) whose public key is in the VPS user's `~/.ssh/authorized_keys`. The CLI reads its path from `key_path` in `nextdeploy.yml`.
- **A domain:** a domain or subdomain with an `A` record pointing at the VPS's IPv4 address, so Caddy can get a Let's Encrypt certificate.
- **A way to handle secrets (full-stack apps):** Doppler (recommended) or a `.env` file synced with `nextdeploy secrets`.

If you need to create a non-root `deploy` user or check your DNS, see the [Requirements guide](/docs/getting-started/requirements).

## 1. Check SSH access

Make sure you can log in to the VPS as your non-root `sudo` user with your key:

```bash
ssh -i ~/.ssh/id_ed25519 deploy@203.0.113.10
```

## 2. Create `nextdeploy.yml`

From the root of your Next.js project:

```bash
nextdeploy init
```

Pick **VPS (SSH)** and fill in the app name, domain, server host, SSH user, and private key path. Or write `nextdeploy.yml` yourself:

```yaml
version: "1.0"
target_type: vps

app:
  name: my-app
  environment: production
  domain: app.example.com
  port: 3000
  gosidecar:
    enabled: true
    image_optimization: true
    isr_cache: true
    max_image_workers: 4

servers:
  - name: prod-01
    host: 203.0.113.10
    username: deploy
    key_path: ~/.ssh/id_ed25519
    port: 22
```

## 3. Set up the server (`prepare`)

Run this once per VPS. It installs Caddy, `nextdeployd`, the systemd units and the security hardening, and creates `/opt/nextdeploy/apps`. Each app gets its own folder in there on its first `ship`:

```bash
nextdeploy prepare
```

If your domain is proxied by Cloudflare (orange cloud), set `app.behind_cloudflare: true` in `nextdeploy.yml` before you run it. Prepare then lets ports 80 and 443 accept Cloudflare's IP ranges only, so nobody can skip Cloudflare by connecting to the server's IP. See [Behind Cloudflare](/docs/vps/caddy#behind-cloudflare). Keep SSH off ports 80 and 443: prepare refuses the lockdown if `sshd` listens there.

## 4. Point DNS at the VPS

Create an `A` record for `@` (or your subdomain) pointing at the VPS's IPv4 address, and a `CNAME` for `www` if you want one. Caddy gets the Let's Encrypt certificate on the first HTTPS visit.

## 5. Secrets (full-stack apps)

If your app reads environment variables or secrets (`DATABASE_URL`, `AUTH_SECRET`, API keys), `ship` sends them to the server for you, before the new release starts. It reads them from:

- **a `.env` file** at the project root, when it is your only source (list it under `secrets.files` to use it alongside Doppler),
- **other files** you list under `secrets.files` in `nextdeploy.yml` (for example `.env.production`),
- **Doppler (recommended):** run `doppler run -- nextdeploy ship`, and your Doppler keys are synced. Deploy credentials and `NEXT_PUBLIC_*` stay out ([what gets pushed](/docs/secrets/doppler#what-gets-pushed)).

Your `.env` never goes into the release itself. Ship only adds or updates keys on the server; it never deletes one. Pass `--skip-secrets` to leave the server's secrets alone. See [Secrets on a VPS ship](/docs/secrets/overview#secrets-on-a-vps-ship).

To change secrets without a deploy, use `nextdeploy secrets set KEY=value`, `nextdeploy secrets load .env.production`, or `doppler run -- nextdeploy secrets sync`.

## 6. Preview and ship

```bash
nextdeploy plan
nextdeploy ship
```

With Doppler, run `doppler run -- nextdeploy plan` and `doppler run -- nextdeploy ship` instead.

NextDeploy builds `.next/standalone`, syncs content-hashed assets into the cumulative `shared_static` pool (so old clients don't hit `ChunkLoadError`), uploads the release, waits until the new release accepts TCP connections and answers `/` (or `deployment.health_path`) below 500, and then flips the `current` symlink in one atomic step.

On the first ship you'll also see:

- **Upload progress** every 5 seconds, with speed and time left:
  ```text
  Upload progress to prod-01: 41943040/83886080 bytes (50%), 12.4 MB/s, ETA 3s
  ```
  If the upload fails or you press Ctrl-C, the partial file is removed from the server. A finished upload is checked against the local size before the server unpacks it.
- **A Server Actions key.** Ship generates `NEXT_SERVER_ACTIONS_ENCRYPTION_KEY`, stores it as an app secret on the server, and builds with it, so Server Action IDs stay the same from one deploy to the next. See [The Server Actions key](/docs/vps/several-servers#the-server-actions-key).
- **A WAF note.** The Coraza WAF with the OWASP Core Rule Set runs in `detect` mode by default: attacks are logged, not blocked. See [The WAF](/docs/vps/caddy#the-waf) for moving to `block`.

## 7. Check status and tail logs

```bash
nextdeploy status
nextdeploy logs
```

If something looks wrong, go back to the previous release in milliseconds, without rebuilding:

```bash
nextdeploy rollback
```

## More than one app on one server

A second Next.js app can share the server. Each app is its own project with its own `nextdeploy.yml`, and NextDeploy keeps them apart:

- **Folders:** each app lives in `/opt/nextdeploy/apps/<app.name>`, with its own releases, `shared_static` pool and secrets.
- **Ports:** you don't pick them. Every release gets a free port on `127.0.0.1` from the daemon, so both apps can keep `port: 3000`.
- **Caddy:** each app has its own site block, for its own `app.domain`, with its own certificate.
- **Commands:** `status`, `logs`, `secrets`, `rollback` and `destroy` act on the app whose `nextdeploy.yml` you run them from.

In the second project, use a different `app.name` and `app.domain`, and the same `servers` entry:

```yaml
version: "1.0"
target_type: vps

app:
  name: blog              # unique on this server
  environment: production
  domain: blog.example.com
  port: 3000

servers:
  - name: prod-01         # the same server as the first app
    host: 203.0.113.10
    username: deploy
    key_path: ~/.ssh/id_ed25519
    port: 22
```

The server is already prepared, so skip `prepare`. Point the new domain's DNS at the server and ship from the second project. Ship sends this app's own secrets with it:

```bash
nextdeploy ship
```

Things to know:

- **Each domain belongs to one app.** If you ship an app with a domain another app already serves, the new app takes the domain over and the daemon logs a warning: `app "blog" now owns a domain previously served by app "my-app"`. The old app keeps running with no traffic until you remove it: run `nextdeploy destroy` from its project, or `sudo nextdeployd destroy --appName=my-app` on the server. That's useful when you rename an app, but check `app.domain` before you ship a copy of a project.
- **Some settings cover the whole server.** `app.behind_cloudflare` locks ports 80 and 443 to Cloudflare's IP ranges for every app on the server, so either every app on it is behind Cloudflare or none is. See [Behind Cloudflare](/docs/vps/caddy#behind-cloudflare).
- **The apps aren't isolated from each other.** Every app runs as the same `nextdeploy` Linux user, and each can read the other apps' release files. Each app's secrets file is readable by root only. Put apps on the same server only if you'd trust each one with the others' code and data, and give an app you don't trust its own server.
- **They share the server's CPU and memory.** A busy app slows the other one down. `nextdeploy status` shows each app's memory use.

## More than one server

To run one app on several servers behind a load balancer, list them all under `servers` and use `--all`:

```bash
nextdeploy prepare --all
nextdeploy ship --all
```

More than one server changes how the cache, the Server Actions key and TLS certificates work, and `ship --all` checks all of them before it changes anything. Follow [From one server to several](/docs/vps/multi-server) step by step. [Several servers](/docs/vps/several-servers) and [Load balancer](/docs/vps/load-balancer) explain each part in depth.

