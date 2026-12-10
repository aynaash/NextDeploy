---
title: nextdeployd VPS daemon
lede: "The small Go daemon on your server that manages releases, systemd units, port assignment, and zero-downtime cutovers."
status: ready
sourceRef: daemon/cmd/nextdeployd/, daemon/internal/daemon/
related:
  - title: VPS Overview
    href: /docs/vps/overview
  - title: systemd Hardening
    href: /docs/vps/systemd-hardening
  - title: Atomic Cutover
    href: /docs/vps/atomic-cutover
---

## What `nextdeployd` is

`nextdeployd` is a statically linked Go binary with no C library dependencies. It runs as a long-lived systemd service on your server (`/usr/local/bin/nextdeployd`).

It is much smaller than an orchestrator like Kubernetes' kubelet, Nomad, or the Docker daemon. At idle it uses under 12 MB of RAM. The `nextdeploy` CLI talks to it over an encrypted SSH channel or an authenticated mTLS Unix socket.

```mermaid
flowchart TD
    CLI["nextdeploy CLI on Dev / CI"] -->|"SSH / SFTP + HMAC-SHA256"| Daemon["nextdeployd Go Daemon"]
    Daemon --> FS["Directory Layout Engine: /opt/nextdeploy/apps/app"]
    Daemon --> DBus["systemd Unit & Process Supervisor"]
    Daemon --> CaddyCtl["Caddy Sandbox Validate & Reload"]
    Daemon --> Prober["Dual-Stage TCP & HTTP Health Prober"]
    Daemon --> Audit["Redacted JSON Audit Log (0600)"]
```

---

## What the daemon does

### 1. Receives the release and checks it
When `nextdeploy ship` sends a new release archive, the daemon:
- Unpacks the tarball into `/opt/nextdeploy/apps/<app>/releases/<timestamp>/`.
- Checks the SHA256 checksums against the manifest.
- Copies new static JavaScript chunks into `/opt/nextdeploy/apps/<app>/shared_static/`.

### 2. Picks a port
- Looks at which ports are listening, starting from `3000`.
- Gives the new release a free loopback port (for example `3001` or `3002`).
- Writes a separate `.env.production` for it with `PORT=3002` and the runtime variables.

### 3. Runs the two health checks
Before any traffic moves:
- **Stage 1, TCP:** polls the assigned port until the Node.js server has bound it and accepts connections.
- **Stage 2, HTTP:** sends `GET` requests to `http://127.0.0.1:3002/` (or `deployment.health_path`) until one answers below 500, for up to 5 minutes.

### 4. Cuts over
- Swaps `/opt/nextdeploy/apps/<app>/current` to the new release with an atomic POSIX `rename()`.
- Sends the new upstream config as JSON to Caddy's admin API (`http://127.0.0.1:2019/load`).
- Caddy switches routing in under 2ms without dropping open TCP connections.

If the deploy fails before or during the switch, the daemon puts back the previous release, the main `/etc/caddy/Caddyfile` and the app's DNS token file as they were, so a failed ship leaves Caddy's global settings unchanged.

### 5. Cleans up old releases
- Keeps the last 5 releases that were live, and never deletes the live release or the one live just before it, so a rollback always has somewhere to go.
- Keeps releases newer than the live one (after a rollback, they're what you roll forward to; on a server in a `ship --all`, a release may be staged and waiting).
- Deletes releases that were staged but never went live once they're older than the live one.
- Removes `shared_static` files that no kept release uses.

---

## The systemd unit (`nextdeployd.service`)

systemd restarts the daemon if it fails:

```ini
[Unit]
Description=NextDeploy Systems Host Daemon
After=network.target caddy.service
Requires=caddy.service

[Service]
Type=simple
User=root
ExecStart=/usr/local/bin/nextdeployd --foreground=true
Restart=always
RestartSec=5s
LimitNOFILE=65536
StandardOutput=journal
StandardError=journal

[Install]
WantedBy=multi-user.target
```

---

## Upgrading the daemon (`nextdeploy upgrade-daemon`)

To bring `nextdeployd` on the server up to the latest release without restarting your running apps:

```bash
nextdeploy upgrade-daemon          # --server <name> or --all with several servers
```

### What happens
1. The CLI reads the server's architecture (`uname -m`: `x86_64` or `aarch64`), downloads the latest `nextdeployd` release built for it and checks it against the release's `checksums.txt`.
2. It uploads the binary and moves it to `/usr/local/bin/nextdeployd`.
3. It runs `nextdeployd restart`: the daemon refuses new commands, waits until no deploy, rollback or destroy is running, then restarts into the new binary. A deploy still running after 5 minutes fails the upgrade, nothing is restarted and commands are accepted again.
4. It runs `nextdeployd version` on the server and fails unless that reports the new release.
5. Your Next.js processes and Caddy keep serving the whole time.

The daemon also checks for updates on its own (5 minutes after it starts, every 6 hours, and on each ship). It installs a newer release, then refuses new commands and waits until no deploy or rollback is running before it restarts into it. See [Automatic daemon updates](/docs/cli/self-update#automatic-daemon-updates).

---

## After a reboot

Each release keeps its Node.js port, and the Go sidecar keeps its own. After a reboot another process can take one of those ports before the app starts again. The daemon checks for that when it starts and moves the app instead of leaving it down:

- **Node.js:** if the release's unit fails with `EADDRINUSE` on its port, the daemon points the unit at a free port, restarts it, saves the new port and updates Caddy. The daemon log says:
  ```text
  [restore] Node.js port 3002 for my-app is taken; moved release 1765000000-a1b2c3d to 3005
  ```
- **Go sidecar:** if its saved port is taken, it listens on a free one and Caddy follows it:
  ```text
  [gosidecar] persisted port 4001 for my-app is taken; moved to 4007
  ```

The same can happen during a deploy, between the daemon picking a port and Node binding it. The new release is then moved once before its health check:

```text
[activate] port 3002 for my-app was taken before Node bound it; moved release 1765000000-a1b2c3d to 3005
```

These lines are information, not errors. Read them with `nextdeploy logs --daemon`.
