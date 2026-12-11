---
title: VPS rollbacks
lede: Go back to an earlier release in under a second, without rebuilding, by swapping a symlink to a release that is still on disk.
status: ready
sourceRef: cli/cmd/rollback.go, daemon/internal/daemon/command_handler.go
related:
  - title: Atomic Zero-Downtime Cutover
    href: /docs/vps/atomic-cutover
  - title: Cumulative Chunk Pooling
    href: /docs/vps/chunk-pooling
  - title: nextdeployd Daemon
    href: /docs/vps/daemon
---

## Overview

When a release breaks something in production, rebuilding and redeploying can take minutes. You want the old version back now.

On a VPS, NextDeploy rolls back in under 200 milliseconds. It keeps the last 5 releases on disk and swaps the `current` symlink atomically.

```mermaid
flowchart TD
    Current["current Symlink -> Release v12"]
    Buffer["Release Ring Buffer on Disk (keep = 5)"]
    Buffer --> Rel10["Release v10: /opt/nextdeploy/apps/app/releases/10"]
    Buffer --> Rel11["Release v11: /opt/nextdeploy/apps/app/releases/11"]
    Buffer --> Rel12["Release v12: /opt/nextdeploy/apps/app/releases/12 ACTIVE"]

    RollbackCmd["nextdeploy rollback"] --> Switch["Flip Symlink Atomically: current -> Release v11"]
    Switch --> Signal["Health Probe, Caddy Reload & Drain Old Unit"]
    Signal --> Complete["Traffic Serving Release v11 Zero-Downtime"]
```

---

## The release ring buffer

Every successful `nextdeploy ship` goes into its own timestamped release directory on the VPS:

```
/opt/nextdeploy/apps/<app>/
├── current -> releases/20261123_142010 (Active POSIX Symlink)
├── releases/
│   ├── 20261123_110500  (Release v10)
│   ├── 20261123_121530  (Release v11)
│   ├── 20261123_133045  (Release v12 - Previous Stable)
│   └── 20261123_142010  (Release v13 - Current Active)
└── shared_static/       (Cumulative pooled Next.js JS chunks)
```

- **Retention:** `nextdeployd` keeps the last 5 releases that were live. The live release and the one live just before it are never deleted, so `rollback` (and a fleet rollback after a failed `ship --all`) can always reach the previous release. Releases newer than the live one stay too: after a rollback, they're what you roll forward to.
- **Pruning:** older releases are deleted from disk after each cutover, and so are releases that were staged but never went live. `shared_static` keeps every chunk a kept release uses, so browsers still on a recent version keep working.

---

## Rolling back

### 1. To the previous release
```bash
nextdeploy rollback
```

### 2. Several releases back
```bash
# Roll back 2 releases back
nextdeploy rollback --steps 2
```

### 3. To a specific commit
Pass a full or short git SHA. It has to be one of the releases still kept on the server (the last 5):
```bash
nextdeploy rollback --to a1b2c3d
```

### 4. To an exact release
Each release has an id, `<unix seconds>-<commit>`. `nextdeploy status --all --json` lists the live one per server. Pass it with `--release`. NextDeploy then reads the live release back to check the rollback landed:
```bash
nextdeploy rollback --release 1765000000-a1b2c3d --server web-01
```

### 5. Every server at once
With several servers, `--all` sends every server to the same release, one server at a time, and stops at the first failure:
```bash
nextdeploy rollback --all
nextdeploy rollback --all --release 1765000000-a1b2c3d
```
The servers must all be on the same release first, because "one step back" means different builds on different servers. If they aren't, it refuses and changes nothing. Name the target with `--release` (allowed on a mixed fleet) or roll back one server with `--server`. The first server works out the target from `--steps` or `--to`. Every other server is sent to that exact release id.

A second `rollback` in a row now goes one release further back. The daemon used to assume the newest release directory was live, so the second rollback landed on the release you had just left.

---

## What happens during a rollback

When you run `nextdeploy rollback`:
1. **Find the target:** the CLI asks `nextdeployd` for the release history.
2. **Health check:** before any traffic moves, the target release is started on its own port and probed (`GET /`, or the `deployment.health_path` that release was built with).
3. **Swap the symlink:** `nextdeployd` creates a temporary symlink (`current.tmp`) pointing at the target release and renames it over `current` with the atomic POSIX `rename()` syscall.
4. **No dropped requests:** Caddy lets in-flight requests on the old process finish before it sends new connections to the rolled-back version.
