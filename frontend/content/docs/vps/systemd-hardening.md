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
Environment=HOSTNAME=127.0.0.1
EnvironmentFile=-/opt/nextdeploy/secrets/rendered/<app>/<release-id>.env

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

### 5. Node listens on loopback only

`Environment=HOSTNAME=127.0.0.1` makes a standalone `server.js` bind `127.0.0.1`. `next start` ignores `HOSTNAME`, so for the `default` output mode the start command passes the flag through the package manager:

| Package manager | `ExecStart` |
|---|---|
| npm (and bun, unknown) | `npm start -- --hostname 127.0.0.1` |
| pnpm | `pnpm start --hostname 127.0.0.1` |
| yarn | `yarn start --hostname 127.0.0.1` |

Before this, `next start` listened on `0.0.0.0:<port>`, so anyone who could reach the port skipped Caddy (its headers, TLS and logs). If your `start` script is not `next start`, it now receives `--hostname 127.0.0.1` as extra arguments; make sure your custom server binds loopback.

### 6. Secrets live outside the app's tree

The app can write its own release directory (`ReadWritePaths=<release-dir>`). The rendered secrets file is therefore not in it anymore. The daemon writes it to `/opt/nextdeploy/secrets/rendered/<app>/<release-id>.env` (directory `0700`, file `0600`, owner `root`). systemd reads `EnvironmentFile=` as root before it drops to `nextdeploy`, so the app gets the variables in its environment but cannot read or replace the file.

The file is written as a new temp file and renamed into place, so nothing at that path is ever written through. Older daemons wrote `<release-dir>/.env.nextdeploy` with `WriteFile` + `chown`, which follow symlinks: the app could plant a link there and have root write secrets into any file and give it to `nextdeploy`.

**Existing servers:** the next ship or rollback writes units with the new path and deletes any `.env.nextdeploy` it finds in that release (unlink, never followed). `nextdeploy secrets set/unset` also moves the live unit's `EnvironmentFile=` to the new path, reloads systemd and restarts the app. Releases you never re-activate keep their old `.env.nextdeploy` until they are pruned.

### 7. What the daemon does as root in your release

The daemon runs as root and the app runs as `nextdeploy`, so every root step that touches a release avoids following links the app could have planted:

- **Fresh release:** extraction refuses entries and link names that pass through a symlink (`a/../b` after a symlinked `a` is refused). Then only that release is given to `nextdeploy` with `lchown`, walking through an `os.Root`. Directories become `0750`. Files become `0640`, or `0750` if they had any execute bit, so `node_modules/.bin/next`, esbuild and Prisma engines keep working. Older releases, which the app could write while they were live, are never walked again.
- **App directory:** `/opt/nextdeploy/apps/<app>` and its `releases/` are `root:nextdeploy 0750`. The app can read its releases but cannot rename them or swap `current`.
- **`shared_static`:** files are copied in Go. Symlinks in the release's `.next/static` are skipped, a static dir that resolves outside the release is refused, and every file lands as a fresh temp file renamed into place. The directory stays root-owned and world-readable, because Caddy serves it.
- **`.nextdeploy/node.port`:** written through an `os.Root` on the release.

**Existing servers:** the first ship after upgrading makes the app dir and `releases/` root-owned. Files in older releases keep their `0644` modes and owners; they are not walked again.

## The daemon's command socket

Any process in the `nextdeploy` group can connect to the daemon's Unix socket, and that includes your app. Every command must carry a valid HMAC signature. Unsigned or wrongly signed commands are refused before they count against the socket's rate limit, so an app flooding junk cannot lock you out of a signed `rollback`. Seen nonces are saved to `/var/lib/nextdeployd/replay-nonces.json` (`0600`), so a captured command can't be replayed after a daemon restart within its 5-minute window.

## The daemon itself

`nextdeployd` is different. It has to write to `/etc/caddy`, `/etc/systemd/system` and `/opt/nextdeploy`, so it runs as `root`, with `NoNewPrivileges=yes` and its capabilities cut down to `CAP_DAC_OVERRIDE`, `CAP_NET_BIND_SERVICE`, `CAP_CHOWN` and `CAP_FOWNER`. Your app never runs inside the daemon's process.
