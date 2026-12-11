---
title: Static chunk pooling
lede: "How shared_static keeps Next.js ChunkLoadError 404s away from people who still have the old version of your site open when you deploy."
status: ready
sourceRef: cli/internal/buildflow/, daemon/internal/daemon/, shared/config/
related:
  - title: Caddy & TLS
    href: /docs/vps/caddy
  - title: Atomic Cutover
    href: /docs/vps/atomic-cutover
  - title: VPS Overview
    href: /docs/vps/overview
---

## The `ChunkLoadError` problem

Next.js splits code aggressively. Every page, component, and dynamic import becomes a JavaScript chunk whose filename includes a hash of its contents:
- `_next/static/chunks/app/dashboard-8f92a1.js`
- `_next/static/chunks/684-2a1d9e.js`

With a typical deploy pipeline (or a plain Docker container swap), this happens:
1. User A opens your app at `v1.0`. Their browser has the HTML shell, which references `dashboard-8f92a1.js`.
2. While they're reading, you deploy `v1.1`. The deploy deletes or replaces the old `.next/static` directory with new chunks (`dashboard-3c4b5e.js`).
3. User A clicks "Dashboard". Their browser asks for the old chunk:
   ```text
   GET /_next/static/chunks/app/dashboard-8f92a1.js HTTP/2
   ```
4. The file is gone, so the server returns HTTP 404 Not Found.
5. The app breaks in User A's browser with:
   ```text
   ChunkLoadError: Loading chunk app/dashboard-8f92a1 failed.
   (missing: https://example.com/_next/static/chunks/app/dashboard-8f92a1.js)
   ```

```mermaid
sequenceDiagram
    autonumber
    actor User as Active User Browser
    participant Server as Web Server (Legacy)
    User->>Server: 1. Load HTML v1.0 (references chunk-A.js)
    Server-->>User: Returns HTML v1.0
    Note over Server: Deploy v1.1 wipes old chunks!
    User->>Server: 2. Navigate to /dashboard (requests chunk-A.js)
    Server-->>User: 3. HTTP 404 Not Found!
    Note over User: ChunkLoadError: Crash!
```

---

## The fix: `shared_static`

On a VPS, NextDeploy keeps one static chunk pool that only ever grows:

```text
/opt/nextdeploy/apps/<app>/
├── current -> releases/v1.1/
├── releases/
│   ├── v1.0/
│   └── v1.1/
└── shared_static/               <── Cumulative Static Chunk Pool
    ├── chunks/
    │   ├── app/dashboard-8f92a1.js   (Retained from v1.0)
    │   └── app/dashboard-3c4b5e.js   (Added in v1.1)
    ├── media/
    └── css/
```

---

## How the pool is kept in sync

1. **Build:** Next.js compiles the app and writes hashed assets to `.next/static/`.
2. **Transfer:** the release archive is unpacked into `/opt/nextdeploy/apps/<app>/releases/<new-id>/`.
3. **Pooling (`nextdeployd`):** the daemon copies everything from `.next/static/` into `/opt/nextdeploy/apps/<app>/shared_static/`, adding files only (the same idea as `rsync --ignore-existing`):
   - Existing chunks are never deleted or overwritten.
   - Chunks are named by content hash, so an unchanged file keeps its name and a changed component gets a new one.
4. **Caddy:** every request for `/_next/static/*` is served from `/opt/nextdeploy/apps/<app>/shared_static/` with the kernel's `sendfile`.
5. **No 404s:** people who opened the site before the deploy keep clicking around without errors.

```mermaid
flowchart TD
    Build["Next.js Build Output: .next/static"] --> Sync["Additive Sync Engine"]
    Sync --> Pool[("Cumulative Pool: /shared_static")]
    Caddy["Caddy Reverse Proxy"] -->|"/_next/static/*"| Pool
    Pool -->|"Retains v1.0 Chunks"| UserOld["Active Users on v1.0"]
    Pool -->|"Serves v1.1 Chunks"| UserNew["New Users on v1.1"]
```

---

## How many releases are kept

To keep disk usage bounded, `nextdeployd` keeps the last 5 releases that were live in `/opt/nextdeploy/apps/<app>/releases/`, and never deletes the live release or the one before it. Older release directories are removed during cutover. Files in `shared_static` stay as long as any kept release uses them, so a tab opened on any of those releases never gets a missing-chunk 404. A file only a deleted release used is removed with it.

## Server Actions after a deploy

Old chunks are one half of version skew. The other is Server Actions: a form rendered by the old release posts the old action ID. `next build` derives those IDs from `NEXT_SERVER_ACTIONS_ENCRYPTION_KEY` and makes up a new key on every clean build, so without a fixed key every deploy renames every action and the old form gets `Failed to find Server Action "…". This request might be from an older or newer deployment.`

Every VPS `ship` pins that key for you: it's generated once, stored in the app's secrets on the server, and used for every build. The IDs then stay the same as long as the code does. See [The Server Actions key](/docs/vps/several-servers#the-server-actions-key).
