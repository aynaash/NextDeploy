---
title: VPS Quickstart
lede: Deploy a Next.js app to your own Linux VPS, with TLS from Caddy, hardened systemd units, zero-downtime cutover, and an optional Go sidecar.
status: ready
sourceRef: cli/cmd/prepare.go, cli/cmd/ship.go, daemon/internal/prepare/, daemon/internal/daemon/process_manager.go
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

Run this once per VPS. It installs Caddy, `nextdeployd`, the systemd units, the security hardening, and creates `/opt/nextdeploy/apps/<app-name>`:

```bash
nextdeploy prepare
```

## 4. Point DNS at the VPS

Create an `A` record for `@` (or your subdomain) pointing at the VPS's IPv4 address, and a `CNAME` for `www` if you want one. Caddy gets the Let's Encrypt certificate on the first HTTPS visit.

## 5. Sync secrets (full-stack apps)

If your app reads environment variables or secrets (`DATABASE_URL`, `AUTH_SECRET`, API keys), sync them before you ship:

- **Doppler (recommended):**
  ```bash
  doppler run -- nextdeploy secrets sync
  ```
- **Or from a `.env` file:**
  ```bash
  nextdeploy secrets load .env.production
  nextdeploy secrets sync
  ```

## 6. Preview and ship

```bash
nextdeploy plan
nextdeploy ship
```

With Doppler, run `doppler run -- nextdeploy plan` and `doppler run -- nextdeploy ship` instead.

NextDeploy builds `.next/standalone`, syncs content-hashed assets into the cumulative `shared_static` pool (so old clients don't hit `ChunkLoadError`), uploads the release, probes TCP and `/api/health`, and then flips the `current` symlink in one atomic step.

## 7. Check status and tail logs

```bash
nextdeploy status
nextdeploy logs
```

If something looks wrong, go back to the previous release in milliseconds, without rebuilding:

```bash
nextdeploy rollback
```
