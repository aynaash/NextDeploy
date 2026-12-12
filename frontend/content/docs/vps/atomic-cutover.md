---
title: Zero-downtime cutover
lede: "How a VPS release goes live without dropping requests: a spare port for the new release, TCP and HTTP health checks, an atomic renameat() symlink swap, and connection draining."
status: ready
sourceRef: daemon/internal/daemon/command_handler.go, daemon/
related:
  - title: Chunk Pooling
    href: /docs/vps/chunk-pooling
  - title: Rollback
    href: /docs/vps/rollback
  - title: Daemon (nextdeployd)
    href: /docs/vps/daemon
---

## A new directory and a spare port for every release

Every `nextdeploy ship` goes into a new release directory that is never modified afterwards:

```text
/opt/nextdeploy/apps/my-app/releases/2026-11-23_14-20-00/
```

1. `nextdeployd` looks at which ports are in use and gives the new release a free loopback port (for example `127.0.0.1:3002` while the current release runs on `:3001`).
2. The new release starts in its own systemd scope, under its `cgroup v2` memory limit.
3. A temporary symlink, `current.tmp`, is created pointing at the new release directory.

---

## Two health checks

No live traffic moves until both checks pass.

### Stage 1: TCP check
Checks that the Node.js HTTP server has bound its port and accepts connections. This catches startup crashes, missing env vars, and syntax errors right away.

### Stage 2: HTTP check
Sends `GET` requests to the new release's `/`, or to `deployment.health_path` when you set one:

```http
GET / HTTP/1.1
Host: 127.0.0.1:3002
```

Any answer below 500 passes. A redirect is followed only while it stays on the new release's own address (`/` to `/en`, say). A redirect anywhere else fails the check, because the address it points at, such as your public URL, is answered by the release that's live now. If `/` redirects to your domain, set `health_path` to a path that answers directly. Each request times out after 3 seconds, and the daemon keeps retrying with backoff for up to 5 minutes. A release that binds its port but answers 500 never passes, so the old release stays live.

To check another path, for example one that is cheap or doesn't need a login, set it in `nextdeploy.yml`:

```yaml
deployment:
  health_path: /api/health
```

It must start with `/` (no spaces, `#` or host). The path is stored with each release, so a rollback checks the path that release was built with.

---

## Swapping the symlink and draining connections

```mermaid
flowchart TD
    Client["Incoming Client Requests (:443)"] --> Caddy["Caddy Reverse Proxy + Coraza WAF"]
    Caddy -.->|"1. In-flight requests drain"| OldNode["Old Release on 127.0.0.1:3001"]
    Caddy ==>|"2. New requests cut over"| NewNode["New Release on 127.0.0.1:3002"]
    Daemon["nextdeployd"] -->|"current.tmp -> current rename()"| Link["current -> releases/1763890000-a1b2c3d"]
    Daemon -->|"Sandbox validate & reload Caddy"| Caddy
    Daemon -->|"SIGTERM (TimeoutStopSec=10s)"| OldNode
```

### The cutover, step by step
1. `nextdeployd` validates and reloads the app's Caddy fragment (`/etc/caddy/nextdeploy.d/<app>.caddy`), now pointing at the healthy new port.
2. It swaps `current` to the new release directory with an atomic POSIX `os.Rename("current.tmp", "current")`.
3. Caddy sends every new request to the new release on `:3002`.
4. The daemon stops the old systemd unit (`SIGTERM`, `TimeoutStopSec=10s`, `KillMode=control-group`). Requests already in flight get to finish first.

If a health check fails at any point, the current release is left alone and no user sees an error.
