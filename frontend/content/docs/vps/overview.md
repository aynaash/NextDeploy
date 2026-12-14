---
title: VPS overview
lede: "Run Next.js on any Linux VPS: Caddy for TLS, nextdeployd for atomic releases, cgroup v2 limits, a shared chunk pool, and an optional Go sidecar."
status: ready
sourceRef: daemon/internal/prepare/, daemon/internal/daemon/process_manager.go, cli/internal/server/, daemon/
related:
  - title: Requirements
    href: /docs/getting-started/requirements
  - title: VPS Quickstart
    href: /docs/getting-started/vps-quickstart
  - title: Daemon (nextdeployd)
    href: /docs/vps/daemon
  - title: Go Sidecar
    href: /docs/vps/go-sidecar
  - title: Zero-Downtime Cutover
    href: /docs/vps/atomic-cutover
  - title: Chunk Pooling
    href: /docs/vps/chunk-pooling
---

## Why a plain Linux VPS

This is the target I built NextDeploy for. I wanted deploying a Next.js app to feel like deploying a Rails app with Kamal: one command, my own server, done.

Running Next.js directly on a $4 to $20/month VPS (Hetzner, DigitalOcean, Linode, OVH, or AWS EC2) means no Docker daemon, no container networking, no cold starts, and no per-request serverless bill. What runs on the box:

1. **Caddy:** Let's Encrypt TLS, HTTP/2 and HTTP/3, and `/_next/static/*` and `public/*` served straight from disk with `sendfile`.
2. **`nextdeployd`:** a small Go daemon that manages release directories and systemd units, runs the TCP and HTTP health checks, swaps the symlink, and rolls back.
3. **Shared chunk pool (`shared_static`):** keeps old chunks around so open browser tabs don't hit `ChunkLoadError` 404s after a release.
4. **Optional Go sidecar (`gosidecar`):** sits in front of Node.js, serves prerendered HTML and RSC from memory, and resizes `/_next/image` requests in Go when the answer is a JPEG. WebP and AVIF still go to Node.js. See [Go sidecar](/docs/vps/go-sidecar).
5. **`cgroup v2` limits:** hard memory and CPU limits per app, so one app can't starve the others.

---

## What you need

Before you run `nextdeploy prepare` or `nextdeploy ship` against a VPS:

1. **An Ubuntu or Debian VPS:** a public IPv4 address with ports `22` (SSH), `80` (HTTP/ACME), and `443` (HTTPS) open.
2. **A non-root `sudo` user:** for example `deploy` or `ubuntu`. `nextdeploy prepare` refuses `root` by default.
3. **An SSH private key:** a local key (`~/.ssh/id_ed25519`, `chmod 600`) set as `key_path` in `nextdeploy.yml`, with its public key in the remote user's `~/.ssh/authorized_keys`.
4. **DNS:** an `A` record pointing your domain at the VPS's IPv4 address, so Caddy can get a Let's Encrypt certificate.
5. **Secrets:** `nextdeploy ship` sends your secrets (Doppler keys with `doppler run -- nextdeploy ship`, recommended; the files under `secrets.files`; or your root `.env` when nothing else is set up) to the server before the new release starts. See [Secrets on a VPS ship](/docs/secrets/overview#secrets-on-a-vps-ship).

The [Requirements guide](/docs/getting-started/requirements) has the setup commands.

---

## How the pieces fit

```mermaid
flowchart TD
    Client["Incoming Users (HTTPS :443)"] --> Caddy["Caddy Reverse Proxy + Coraza WAF"]
    Caddy -->|"/_next/static/* (immutable)"| Static["shared_static/ Chunk Pool"]
    Caddy -->|"public/* (must-revalidate)"| Public["Active Release public/"]
    Caddy -->|"HTTP (lb_policy first)"| Sidecar["Go Sidecar (Optional: HTML/RSC Cache & /_next/image)"]
    Sidecar -->|"Dynamic SSR / API / Actions"| Node["Next.js Release (127.0.0.1:port)"]
    Caddy -.->|"Direct / Health Failover"| Node
    Caddy -->|"audit.log & access.log"| Fail2Ban["Fail2Ban (caddy-waf jail)"]
    CLI["nextdeploy CLI"] -->|"SSH / SFTP + HMAC-SHA256"| Daemon["nextdeployd Daemon (systemd)"]
    Daemon -->|"Manages Embedded Sidecar"| Sidecar
    Daemon -->|"TCP + HTTP Health Probe & systemd"| Node
    Daemon -->|"Atomic current.tmp -> current"| Releases["/opt/nextdeploy/apps/app/releases/"]
    Daemon -->|"Sandbox Validate & Reload"| Caddy
```

---

## Directory layout on the server

Each app lives under `/opt/nextdeploy/apps/<app-name>/`:

```text
/opt/nextdeploy/apps/<app-name>/                 # root:nextdeploy 0750
├── current -> releases/1763890000-a1b2c3d/   # Atomically swapped POSIX symlink
├── port                                       # Persisted active loopback port
├── releases/
│   ├── 1763880000-9f8e7d6/                    # Previous live release, never pruned (instant rollback)
│   └── 1763890000-a1b2c3d/                    # Current active release ({unix-ts}-{shortSha})
│       ├── .next/standalone/server.js
│       └── .nextdeploy/
│           ├── metadata.json
│           └── node.port
└── shared_static/                             # Cumulative pool of content-hashed JS/CSS chunks (root-owned)
    └── chunks/
        ├── app/layout-1a2b3c.js
        └── pages/index-4d5e6f.js
```

Rendered secrets are not in the release: they live in `/opt/nextdeploy/secrets/rendered/<app-name>/<release-id>.env` (root-only), and systemd loads them with `EnvironmentFile=`. See [systemd hardening](./systemd-hardening.md#6-secrets-live-outside-the-apps-tree).

---

## Everyday commands

```bash
# 1. Bootstrap fresh server (installs Caddy, nextdeployd, configures systemd)
nextdeploy prepare

# 2. Dry run preview of planned changes and disk allocation
nextdeploy plan

# 3. Build locally, sync assets, execute health checks, and cut over
nextdeploy ship

# 4. View real-time service status, memory/CPU usage, active release
nextdeploy status

# 5. Tail live logs across application and reverse proxy
nextdeploy logs

# 6. Instant zero-downtime rollback to previous release (<10ms)
nextdeploy rollback

# 7. Upgrade the remote nextdeployd daemon to the latest release
nextdeploy upgrade-daemon
```

With more than one server in `nextdeploy.yml`, each of these except `plan` takes `--server <name>`, and `ship`, `status`, `rollback`, `secrets`, `prepare` and `upgrade-daemon` also take `--all`. [From one server to several](/docs/vps/multi-server) walks through the setup step by step; [Several servers](/docs/vps/several-servers) and [Load balancer](/docs/vps/load-balancer) go into depth.

---

## Sandboxing

On a VPS, NextDeploy runs your app as a systemd service with these kernel restrictions:
- `User=nextdeploy` / `Group=nextdeploy`: a dedicated unprivileged system account (`--shell /sbin/nologin`), with `ReadWritePaths` limited to the release directory.
- `ProtectSystem=strict`: the root filesystem is read-only for the app.
- `ProtectHome=yes`: the Node.js process can't see `/home` or `/root`.
- `PrivateTmp=yes` and `NoNewPrivileges=yes`: a private `/tmp` and no privilege escalation.
- Optional `cgroup v2` limits (`MemoryMax`, `MemoryHigh`, `CPUQuota`), set with `app.resources` in `nextdeploy.yml`.
