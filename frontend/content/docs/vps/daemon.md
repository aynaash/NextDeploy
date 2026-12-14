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
- Renders the app's secrets into a root-only file for that release, `/opt/nextdeploy/secrets/rendered/<app>/<release-id>.env`, which systemd loads with `EnvironmentFile=`. `ship` has already written your local secrets to the store (see [Secrets on a VPS ship](/docs/secrets/overview#secrets-on-a-vps-ship)).
- Sets `PORT` and `HOSTNAME=127.0.0.1` in the release's systemd unit, so Node listens only on loopback, behind Caddy.

A secret named `PORT` or `HOSTNAME` is left out of the app's environment file. systemd lets the environment file override the unit's own settings, so a `HOSTNAME=0.0.0.0` secret would make Node listen on every interface and skip Caddy (and its TLS, WAF and headers), and a `PORT` secret would move Node off the port Caddy sends traffic to. The secret stays stored; the daemon just doesn't hand it to the app, and its log says so:

```text
[secrets] Ignoring my-app's secret HOSTNAME: the daemon sets it, and it keeps Node on loopback behind Caddy
```

If your code reads `PORT` or `HOSTNAME` to build URLs, use a different name for that value.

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

## The control socket

On the server, commands reach the daemon over a Unix socket. Every command is signed, but the daemon has to read a command before it can check the signature, and the app's own user can reach the socket. So the daemon limits what an unsigned peer can make it do:

- A command can be at most 1 MiB and must arrive within 30 seconds. Commands carry paths, names and at most one secret value, never files, so a real one is far smaller. A larger one is dropped and logged:
  ```text
  [socket] Dropped a command from <peer>: unreadable or over 1048576 bytes
  ```
- At most 32 connections are handled at once. One more is closed straight away rather than queued:
  ```text
  [socket] Refused a connection: 32 already open
  ```

Normal use never gets near either limit. If you see these lines, look at what else on the server is talking to the socket.

## Starting it by hand

systemd runs the daemon with `--foreground=true`. Run without it, `nextdeployd` starts a detached copy of itself and writes its log to `/var/log/nextdeployd/nextdeployd.log` (as root). It prints `Daemon started with PID <pid>` only once that copy has written its PID and answers on the socket. If the copy exits first, for example because another daemon holds the lock or the config doesn't load, you get the reason instead:

```text
Error: the daemon (PID <pid>) exited during startup: daemon exited: <reason>
See /var/log/nextdeployd/nextdeployd.log
```

If it's still starting after about 10 seconds, it's reported as started with a note: `It is not answering on <socket> yet; check the log if commands fail.`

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
