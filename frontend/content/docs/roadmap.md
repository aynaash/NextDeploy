---
title: Roadmap
lede: "What works today on VPS, AWS, Cloudflare Workers, and Agent Trace, and what I am building next."
status: ready
sourceRef: TODOS.md, CHANGELOG.md, CLOUDFLARE_PARITY.md
related:
  - title: Agent-First Infrastructure
    href: /docs/agent-trace/agent-first-infra
  - title: Running Next.js 16 Turbopack on Cloudflare
    href: /docs/advanced/nextjs-16-turbopack-on-cloudflare
  - title: VPS Zero-Downtime Cutover
    href: /docs/vps/atomic-cutover
---

## Milestones

| Milestone | Subsystem Focus | Status | Target |
| :--- | :--- | :--- | :--- |
| **v1.0.0** | Core Engine (VPS, Cloudflare Workers, AWS Serverless, Next.js 16 Turbopack), Agent Trace, Takeover UI (`:4044`), Native MCP Server, CI/CD & PR Previews | **SHIPPED** | Production |
| **v1.1.x** | Autonomous Data Plane, Selective Route-Level CDN Invalidation, Deployment Dashboard | **IN ACTIVE DEV** | Q1 2027 |
| **v1.2.x** | Multi-Region VPS Clusters, Cloudflare Partial Prerendering (PPR), `"use cache"` | **PLANNED** | Q2 2027 |

---

## 1. Agent-first infrastructure and handoff (P0)

The goal: make NextDeploy the deploy tool AI coding agents (Antigravity IDE, Claude Code, Cursor, Windsurf, Kiro) work best with.

- [x] **Native Agent Trace Engine (`shared/agenttrace`)**:
  - [x] Schema models for checkpoints (`checkpoint.json`), lifecycle events (`events.json`), and takeover briefs (`takeover.md`).
  - [x] Automatic session detection in `nextdeploy ship` and pre-flight intent logging.
  - [x] Automatic failure and success event capture across VPS and Cloudflare targets.
- [x] **CLI Takeover Suite (`cli/cmd/trace.go`)**:
  - [x] `nextdeploy takeover` and `nextdeploy takeover -o` (launches `$EDITOR` on modified files).
  - [x] `nextdeploy trace checkpoint` with intent, agent, and model tracking.
  - [x] `nextdeploy trace status` and `nextdeploy trace resume --agent <name>`.
- [x] **Embedded Web UI on Port 4044 (`shared/agenttrace/webui.go`)**:
  - [x] Embedded single-page dashboard with real-time session status, modified files diff viewer, and deployment cards.
  - [x] REST endpoints: `/api/status`, `/api/diff`.
- [x] **Native Model Context Protocol (MCP) Server**:
  - [x] Implement `nextdeploy mcp` over stdio JSON-RPC 2.0 (`cli/cmd/mcp.go`).
  - [x] Expose tools: `nextdeploy_inspect`, `nextdeploy_plan`, `nextdeploy_ship`, `nextdeploy_status`, `nextdeploy_logs`, `nextdeploy_trace`, `nextdeploy_takeover`, `nextdeploy_rollback`, `nextdeploy_traffic`, `nextdeploy_security_check`, `nextdeploy_ingress_status`, `nextdeploy_ingress_apply`, `nextdeploy_drain`, `nextdeploy_undrain`, `nextdeploy_report_issue`. Deploy tools run the real CLI as a child process.
  - [x] Require `confirm_production` before an agent ships or rolls back production.
  - [x] Agents report NextDeploy's own bugs (`nextdeploy_report_issue`): draft first, filed only after the user approves through elicitation, redacted, one issue per bug per project.
  - [x] Auto-scaffold MCP server configuration for Claude Code, Cursor, Antigravity IDE, and Claude Desktop (`nextdeploy mcp init`).
  - [x] Claude Code skill for the deploy workflow (`skills/nextjs-deploy`).
- [x] **Structured build diagnostics (`ship --json`)**:
  - [x] Parse Next.js 14/15/16 build failures (Turbopack and webpack) into `{ kind, file, line, column, route, message, hint }`: type errors, missing modules, syntax errors, Server/Client Component boundary errors, dynamic server usage, missing Suspense boundaries, prerender errors, out of memory.
  - [x] Report them in `ship --json`, over MCP, and in the agent trace.
- [ ] **Agent eval suite**: sample apps and broken builds that measure how often an agent gets from code to a live URL.
- [ ] **Autonomous Data Plane Binding**:
  - [ ] Add `nextdeploy db bind [d1 | postgres | sqlite | neon]`.
  - [ ] Auto-provision database instances and inject encrypted connection strings without human console intervention.

---

## 2. Cloudflare Workers target (`shared/nextcompile`) (P1)

Compiling Next.js for Workers and managing the Cloudflare resources it uses.

- [x] **Next.js 16 Turbopack & Webpack Parity**:
  - [x] Custom `nextserver` pure-Go compiler running `NextNodeServer` inside `workerd`.
  - [x] Build-time VFS shims and streaming HTTP bridge (`Suspense` / React 19 RSC).
  - [x] Static asset offloading to Cloudflare R2 with immutable 1-year cache headers.
- [x] **Resource Binding Declarations in YAML**:
  - [x] Declarative D1 SQL, Hyperdrive connection pooling, R2 buckets, Queues, KV, and Durable Objects.
- [ ] **Next.js 16 Partial Prerendering (PPR)**:
  - [ ] Support hybrid static shell + dynamic streaming RSC on Cloudflare Workers.
- [ ] **Remote Cache Handler (`"use cache"`)**:
  - [ ] Implement `@next/cache-handlers` specification backed by R2 (large objects) and KV (metadata/tags).
- [ ] **Multi-Worker Micro-Routing**:
  - [ ] Option to split heavy background queues or isolated API routes into dedicated satellite workers.
- [ ] **Automated Ephemeral PR Preview Teardown**:
  - [ ] Add preview cleanup command to purge old preview workers and orphaned R2 folders.

---

## 3. Linux VPS and the daemon (`nextdeployd`) (P1)

Deploying to your own servers without containers.

- [x] **Zero-Downtime Atomic Cutover**:
  - [x] Dual-stage TCP listener probing and HTTP GET verification of `/` or `deployment.health_path`.
  - [x] Atomic POSIX symlink replacement (`current.tmp` ➔ `current`).
  - [x] 5-release ring buffer with sub-second rollbacks (`nextdeploy rollback`).
- [x] **Cumulative Static Chunk Pooling (`shared_static`)**:
  - [x] Keeps old content-hashed JS chunks so clients don't get `ChunkLoadError` 404s.
- [x] **Caddy & systemd Hardening**:
  - [x] Automated Let's Encrypt TLS issuance and direct NVMe byte delivery.
  - [x] Apps run as the unprivileged `nextdeploy` user with `ProtectSystem=strict`, plus opt-in `cgroup v2` memory and CPU limits (`app.resources`).
  - [x] Coraza WAF with the OWASP Core Rule Set (`app.waf.mode`: `detect`, `block`, `off`).
  - [x] Firewall locked to Cloudflare's ranges with `app.behind_cloudflare`, and fail2ban bans in Caddy by visitor IP.
- [x] **Stable Server Actions across deploys**:
  - [x] `NEXT_SERVER_ACTIONS_ENCRYPTION_KEY` generated once, stored on the servers and pinned into every VPS build.
- [x] **Multi-Server VPS Clustering**:
  - [x] Deploy one release to several VPS nodes with `ship --all`: stage everywhere, switch in health-gated batches, roll the fleet back on failure.
  - [x] Traffic draining with a Cloudflare load balancer (`ingress apply`, `drain`, `undrain`), Origin CA certificates, and provider load balancers with PROXY protocol.
  - [x] One shared Next.js cache (Redis) and readiness checks before `ship --all` (cache, Server Actions key, TLS).
  - [x] DNS-01 certificates with Cloudflare DNS.
  - [ ] Draining servers behind a provider load balancer (`ingress.type: external`) during `ship --all`.
  - [ ] DNS-01 for DNS providers other than Cloudflare.
- [ ] **Mesh Networking via WireGuard**:
  - [ ] Optional WireGuard tunnel between local developer machine / CI/CD and VPS daemon, eliminating the need for public SSH ports.
- [ ] **Daemon Observability & Metrics**:
  - [ ] Add native Prometheus metrics endpoint (`http://localhost:9100/metrics`) to `nextdeployd`.
  - [ ] Track CPU, memory consumption per application release, and request latency histograms.

---

## 4. AWS target (P2)

Serverless deploys that scale on AWS.

- [x] **Lambda Standalone Packaging**:
  - [x] Minimal bundle extraction (`output: standalone`) keeping packages under 35MB.
  - [x] Default ARM64 Graviton architecture.
- [x] **CloudFront Edge Distribution & OAC**:
  - [x] 4 edge routing cache behaviors (`/_next/static/*`, `/static/*`, `/_next/image*`, default `*`).
  - [x] Automated ACM SSL certificate issuance and DNS validation.
- [x] **Asynchronous Decoupled ISR**:
  - [x] SQS revalidation queue with Dead-Letter Queue (DLQ) support and CloudFront path invalidation.
- [ ] **Lambda Provisioned Concurrency Auto-Tuning**:
  - [ ] Optional auto-scaling schedule for provisioned concurrency during high-traffic business hours.
- [ ] **Automated S3 Lifecycle Cleanup**:
  - [ ] S3 lifecycle rules to expire pruned release tarballs and orphaned static assets after 90 days.
- [ ] **CloudFront KeyValueStore Integration**:
  - [ ] Sub-millisecond edge redirects and maintenance mode switches at CloudFront edge without invoking Lambda.

---

## 5. Secrets and security (`shared/secrets`) (P1)

- [x] **Authenticated Encryption (AEAD)**:
  - [x] ChaCha20-Poly1305 and AES-256-GCM authenticated encryption with Argon2id key derivation.
  - [x] Local encrypted binary vault format (`.secrets`).
  - [ ] Key rotation (planned).
- [x] **Cloud Provider Integrations**:
  - [x] Doppler dynamic secret synchronization.
  - [x] VPS ship syncs `.env`, `secrets.files` and Doppler to every server before the release starts (merge-only, over stdin).
  - [x] Doppler at runtime on a VPS (`secrets.doppler.runtime`), with service tokens only.
  - [x] AWS Secrets Manager Lambda Extension in-memory caching.
  - [x] Cloudflare Worker encrypted secret variables.
- [ ] **1Password CLI Integration**:
  - [ ] Direct secret resolution from 1Password vaults (`op://vault/item/field`).
- [ ] **Automated Secret Leak Detection**:
  - [ ] Pre-commit and pre-ship scanner to prevent accidental plaintexts in `nextdeploy.yml` or repo code.

---

## 6. Developer experience, tooling, and this website (P2)

- [x] **Next.js 16 Frontend Web App (`frontend/`)**:
  - [x] Next.js 16 Turbopack marketing and documentation platform with React 19 and Tailwind CSS v4.
  - [x] Custom markdown docs loader parsing 56+ technical guides.
- [x] **CLI Developer Experience**:
  - [x] `nextdeploy init` interactive wizard with automatic target detection.
  - [x] `nextdeploy plan --detailed-exitcode` for CI/CD gates.
  - [x] `nextdeploy generate-ci` for GitHub Actions and GitLab CI.
  - [x] `nextdeploy update` for GitHub Releases binary self-updates.
- [ ] **Interactive TUI Dashboard**:
  - [ ] Terminal dashboard (`nextdeploy tui`) built with Bubble Tea for live server and deployment monitoring.
- [ ] **Webhook Notifications**:
  - [ ] Webhook triggers (Slack, Discord, PagerDuty, custom webhook) on deployment success, probe failure, or rollback.
- [ ] **Offline Documentation Search**:
  - [ ] Pagefind / Algolia static search indexing integrated into `frontend/` documentation.
