---
title: Frequently asked questions
lede: "Common questions about how NextDeploy works, what it costs to run, and how it fits with AI agents."
status: ready
sourceRef: README.md
related:
  - title: Limitations
    href: /docs/reference/limitations
  - title: Troubleshooting
    href: /docs/reference/troubleshooting
  - title: Agent-First Infrastructure
    href: /docs/agent-trace/agent-first-infra
---

## General

### 1. How does NextDeploy compare to Vercel?
You get Vercel's easy deploys and zero-downtime cutover, but the infrastructure is yours:
- No bandwidth markup. You pay the cloud provider's price (a $4/month Hetzner/DigitalOcean VPS, or Cloudflare's $5/month Workers plan with 10M requests included) instead of Vercel's egress and edge compute markups.
- No lock-in. Your code runs on a plain Linux VPS, Cloudflare Workers or AWS Lambda. To switch, change the `target` block in `nextdeploy.yml`.
- You control the server: memory limits, systemd processes, running the database on the same box, and Caddy reverse proxy rules.

---

### 2. Does NextDeploy support Next.js 15 and Next.js 16?
Yes. NextDeploy supports Next.js 13, 14, 15 and 16, including:
- React 19, Server Actions, React Server Components (RSC) and Turbopack builds (`next build --turbo`).
- On Cloudflare Workers, NextDeploy's `nextcompile` compiler bundles the `nextserver` engine with `nodejs_compat_v2` runtime flags.
- On VPS targets, the standalone Node.js server runs directly under a hardened systemd sandbox.

---

### 3. How does zero-downtime cutover work on a VPS without Docker?
Two health checks, then an atomic POSIX symlink swap:
1. The new release is extracted into `/opt/nextdeploy/apps/<app>/releases/<timestamp>/`.
2. A new Node.js process starts on a separate loopback port (e.g. `3002`).
3. The `nextdeployd` daemon waits for the TCP port to accept connections, then sends HTTP GET probes to `/` (or `deployment.health_path`) until one answers below 500.
4. Once both pass, the daemon atomically swaps the `/opt/nextdeploy/apps/<app>/current` symlink pointer using `rename()`.
5. Caddy hot-reloads its upstream target via its internal admin API (`http://127.0.0.1:2019/load`) in under 2ms.
6. Requests already in flight on the old version finish before the old process is stopped.

---

### 4. What is cumulative static chunk pooling?
Most deploy tools replace the old `.next/static` directory when a new version goes out. Someone who loaded the page before the deploy then clicks a link, their browser asks for an old chunk, gets an HTTP 404, and the app crashes with `ChunkLoadError`.

NextDeploy copies every hashed JavaScript chunk into `/opt/nextdeploy/apps/<app>/shared_static/` on each release and keeps every chunk that a kept release (the last 5 that were live) still uses. People already on the site keep navigating without 404s.

---

### 5. What is Agent Trace and handoff?
Agent Trace records what AI coding agents (Antigravity IDE, Claude Code, Cursor, Windsurf, Kiro) do in your project:
- Checkpoints, prompts, the model's reasoning and modified files go into `.nextdeploy/trace/`.
- Pre-flight build failures and cutover events are recorded during `nextdeploy ship`.

When you need to take over, `nextdeploy takeover -o` prints a 20-line brief and opens every modified file in `$EDITOR`.

---

## Databases and state

### 6. How do I run database migrations (Prisma / Drizzle / Kysely)?
On a VPS, NextDeploy does not run database migrations during `nextdeploy ship` or reverse schema changes on `nextdeploy rollback` — rollbacks revert only the app process, `current` symlink, and Caddy upstream.

Run migrations in your CI or deploy pipeline before `nextdeploy ship` (for example `npx prisma migrate deploy` or `npx drizzle-kit migrate`), and use backward-compatible expand-and-contract migrations so an earlier release can still run cleanly if you roll back. On Cloudflare Workers with D1, NextDeploy can apply forward-only `.sql` migrations declared via `migrations_dir`.

---

### 7. Can I run PostgreSQL or Redis directly on the same VPS?
Yes. NextDeploy runs on plain Linux with no containers, so you can install PostgreSQL or Redis on the server (`sudo apt install postgresql redis-server`) and point your app at `postgresql://user:pass@127.0.0.1:5432/dbname`. Queries go over a local Unix socket or loopback, in under a millisecond, with no network hop.

---

## Monorepos and CI/CD

### 8. Does NextDeploy support Turborepo, Nx, and pnpm workspaces?
Yes, with no extra config. Put `nextdeploy.yml` in the app's folder, next to `next.config`, and run `nextdeploy` from there:

```text
repo/
  pnpm-lock.yaml
  apps/web/
    nextdeploy.yml      ← run nextdeploy here
    next.config.mjs
```

The folder that holds `nextdeploy.yml` is the project root. NextDeploy builds there and reads the build from `apps/web/.next`.

Next.js traces files from the workspace root, the nearest folder above the app with a lockfile. When that's above the app, it nests the app inside the standalone output (`.next/standalone/apps/web/server.js`) and records the offset in `.next/required-server-files.json`. NextDeploy reads that record and deploys the nested app on every target:

- Cloudflare: the Worker is compiled from `standalone/apps/web`.
- AWS: `bridge.js` sits beside the nested `server.js`, and a root `bridge.js` loads it, so the handler stays `bridge.handler`.
- VPS: `public/` and `.next/static/` are copied next to the nested `server.js`, and a root `server.js` starts it.

The deploy log says when this happens. To keep the output flat instead, set `outputFileTracingRoot` in `next.config` to the app's folder.

---

### 9. Can I run multiple environments (staging and production)?
Yes. Name the environment when you ship. Leave it out for production:

```bash
nextdeploy ship --environment staging
nextdeploy ship
```

---

### 10. Do I need Docker installed on my server?
No. NextDeploy deliberately skips the Docker daemon, container network bridges and layered filesystems. It runs directly on the host, with Linux `cgroup v2` memory limits and systemd process isolation.

---

### 11. Can one app run on several servers?
Yes, on a VPS. List the servers under `servers:` and deploy with `nextdeploy ship --all`: it stages the release on every server, then switches them in health-gated batches and rolls them all back if one fails. Every other VPS command then needs `--server <name>` or `--all`. An app that revalidates needs a shared Redis cache (`nextdeploy cache init`), and certificates need a DNS-01 challenge or a Cloudflare load balancer with Origin CA. See [Several servers](/docs/vps/several-servers) and [Load balancer](/docs/vps/load-balancer).
