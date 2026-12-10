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

### 5. Cleans up old releases
- Keeps the 5 most recent releases as a ring buffer.
- Deletes older ones so the disk doesn't fill up. `shared_static` chunks are kept.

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

To bring `nextdeployd` on the server up to your local CLI version without restarting your running apps:

```bash
nextdeploy upgrade-daemon
```

### What happens
1. The CLI uploads the new binary to `/usr/local/bin/nextdeployd.new`.
2. It checks the binary's signature and file permissions.
3. It swaps the file atomically: `mv /usr/local/bin/nextdeployd.new /usr/local/bin/nextdeployd`.
4. It runs `systemctl restart nextdeployd`.
5. Your Next.js processes and Caddy keep serving the whole time.
