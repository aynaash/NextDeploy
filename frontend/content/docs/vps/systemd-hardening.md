---
title: systemd hardening and cgroup v2 limits
lede: How NextDeploy sandboxes your app on a VPS with an unprivileged system user, a read-only filesystem, and optional kernel memory and CPU caps.
status: ready
sourceRef: daemon/internal/daemon/process_manager.go, daemon/internal/prepare/plan.go
related:
  - title: nextdeployd Daemon
    href: /docs/vps/daemon
  - title: VPS Overview
    href: /docs/vps/overview
---

## Why it matters without Docker

Running Node.js straight on a Linux server, without containers, is a fair thing to worry about if the app runs as `root` or as a user with no limits.

NextDeploy gets you container-level isolation without the container, using what the Linux kernel and systemd already provide.

---

## The unit file

Every release gets its own unit at `/etc/systemd/system/nextdeploy-<app>-<release>.service`. This is what the daemon writes (from `daemon/internal/daemon/process_manager.go`):

```ini
[Unit]
Description=NextDeploy Next.js Application (<app>)
After=network.target

[Service]
Type=simple
User=nextdeploy
Group=nextdeploy
WorkingDirectory=<release-dir>
ExecStart=<node or package-manager start command>
Restart=on-failure
RestartSec=5s

TimeoutStopSec=10s
KillMode=control-group
KillSignal=SIGTERM
FinalKillSignal=SIGKILL
OOMPolicy=stop
Environment=NODE_ENV=production
Environment=PORT=<port>
EnvironmentFile=-<release-dir>/.env.nextdeploy

# Only present if you set app.resources in nextdeploy.yml
CPUAccounting=true
CPUQuota=150%
MemoryAccounting=true
MemoryMax=1024M
MemoryHigh=800M

# Security sandboxing
ProtectSystem=strict
ProtectHome=yes
PrivateTmp=yes
NoNewPrivileges=yes
ProtectControlGroups=yes
ProtectKernelModules=yes
ProtectKernelTunables=yes
RestrictAddressFamilies=AF_UNIX AF_INET AF_INET6
RestrictNamespaces=yes
RestrictRealtime=yes
LockPersonality=yes
ReadWritePaths=<release-dir>

[Install]
WantedBy=multi-user.target
```

---

## What the directives do

### 1. `User=nextdeploy`

`nextdeploy prepare` creates a `nextdeploy` system user and group (`useradd --system`). The account has no login shell, and every app runs as it, never as `root`. `NoNewPrivileges=yes` means the process can't gain more privileges later, for example through a setuid binary.

### 2. `ProtectSystem=strict` and `PrivateTmp=yes`

- The whole filesystem is read-only for the app, except `ReadWritePaths`, which is its own release directory.
- `ProtectHome=yes` hides `/home`, `/root` and `/run/user`.
- `/tmp` lives in a private namespace for the process, so apps can't read each other's temp files.

### 3. Kernel and network restrictions

- The app can't load kernel modules, change kernel tunables or touch the cgroup tree.
- It can only open Unix, IPv4 and IPv6 sockets, and can't create new namespaces.

### 4. `cgroup v2` memory and CPU limits (opt-in)

These lines only appear when you set `app.resources` in `nextdeploy.yml`:

```yaml
app:
  resources:
    memory_max: 1024M
    memory_high: 800M
    cpu_quota: 150%
```

- `memory_max`: if the app leaks memory, the kernel kills only that Node.js process instead of letting the whole VPS run out of memory. With `OOMPolicy=stop`, systemd then stops the unit cleanly and `Restart=on-failure` brings it back.
- `memory_high`: a soft limit. The kernel starts throttling the app before it hits `memory_max`.
- `cpu_quota`: `150%` means at most one and a half vCPUs, so Caddy and other apps on the box still get CPU time.

Without `app.resources`, the app has no memory or CPU cap.

## The daemon itself

`nextdeployd` is different. It has to write to `/etc/caddy`, `/etc/systemd/system` and `/opt/nextdeploy`, so it runs as `root`, with `NoNewPrivileges=yes` and its capabilities cut down to `CAP_DAC_OVERRIDE`, `CAP_NET_BIND_SERVICE`, `CAP_CHOWN` and `CAP_FOWNER`. Your app never runs inside the daemon's process.
