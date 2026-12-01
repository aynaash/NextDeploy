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

- **Retention:** `nextdeployd` keeps the last 5 successful release directories.
- **Pruning:** older releases are deleted from disk. Their static JS chunks stay in `shared_static`, so browsers still on an old version keep working.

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

---

## What happens during a rollback

When you run `nextdeploy rollback`:
1. **Find the target:** the CLI asks `nextdeployd` for the release history.
2. **Health check:** before any traffic moves, the target release is started on its own port and probed (`GET /api/health`).
3. **Swap the symlink:** `nextdeployd` creates a temporary symlink (`current.tmp`) pointing at the target release and renames it over `current` with the atomic POSIX `rename()` syscall.
4. **No dropped requests:** Caddy lets in-flight requests on the old process finish before it sends new connections to the rolled-back version.
