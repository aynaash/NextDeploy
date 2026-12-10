---
title: System architecture
lede: "How NextDeploy is put together across its targets: a Linux VPS (Caddy, Go sidecar, systemd), Cloudflare Workers (nextcompile and R2), AWS (Lambda, S3, CloudFront), and the Agent Trace layer that records what agents did."
status: ready
sourceRef: ARCHITECTURE.md, shared/nextcompile/, daemon/, shared/agenttrace/, cli/cmd/
related:
  - title: Agent-First Infrastructure
    href: /docs/agent-trace/agent-first-infra
  - title: VPS Overview
    href: /docs/vps/overview
  - title: Cloudflare Overview
    href: /docs/cloudflare/overview
  - title: AWS Lambda
    href: /docs/aws/lambda
  - title: NextCompile (Cloudflare Runtime)
    href: /docs/advanced/nextcompile
---

## One control plane, three runtimes

NextDeploy deploys Next.js apps to more than one kind of target, and it is built so AI coding agents can drive it as easily as people can. One config file, `nextdeploy.yml`, controls the app's lifecycle whether it runs on a Linux VPS, Cloudflare Workers, or AWS.

```mermaid
flowchart TD
    subgraph Agentic ["AI Coding Agents & Developers"]
        Agent["Cursor / Claude Code / Antigravity / Windsurf"]
        Human["Human Software Engineer"]
        MCP["NextDeploy MCP Server"]
    end

    subgraph CoreEngine ["NextDeploy Go CLI & Control Plane"]
        CLI["nextdeploy CLI"]
        Trace["Agent Trace Engine (.nextdeploy/trace/)"]
        Config["Config & AST Parser (shared/config + shared/nextcore)"]
        Secrets["Vault & Secrets Manager (shared/secrets)"]
        Reconcile["Declarative Reconciler (cli/cmd/plan.go)"]
    end

    subgraph Targets ["Deployment Runtime Targets"]
        VPS["1. Linux VPS Bare Metal: Caddy + nextdeployd + shared_static"]
        CF["2. Cloudflare Workers: nextcompile + workerd + R2 + Hyperdrive"]
        AWS["3. AWS Serverless: CloudFront + Lambda Graviton + S3 + ACM"]
    end

    Agent -->|"JSON-RPC Tools"| MCP
    Human -->|"Shell Commands"| CLI
    MCP --> CLI
    CLI --> Trace
    CLI --> Config
    CLI --> Secrets
    CLI --> Reconcile
    Reconcile -->|"SSH / SFTP + HMAC"| VPS
    Reconcile -->|"v4 REST API"| CF
    Reconcile -->|"AWS SDK v2"| AWS
```

---

## The four parts

### 1. Linux VPS
- **Reverse proxy:** Caddy handles Let's Encrypt TLS, HTTP/2, HTTP/3, and serves static chunks from disk with kernel `sendfile`.
- **`nextdeployd`:** a static Go binary that runs under systemd as `root`, with `NoNewPrivileges=yes` and a cut-down capability set. Your app runs separately as the unprivileged `nextdeploy` user, sandboxed with `ProtectSystem=strict` and optional `cgroup v2` memory and CPU limits.
- **Two-stage health check:** the new release gets a loopback port (`3001`, `3002`), and NextDeploy checks that the port is listening over TCP and that `GET /` (or `deployment.health_path`) answers below 500 before cutting over.
- **Zero-downtime cutover:** a POSIX `renameat()` swaps the symlink (`current.tmp` → `current`), Caddy reloads through its live API (`localhost:2019/load`), and old connections get 30 seconds to drain.
- **Static chunk pool (`shared_static`):** every content-hashed `/_next/static/*` chunk from past releases is kept, so browsers still running an old build never get a `ChunkLoadError` 404 mid-deploy.
- **Optional Go sidecar (`gosidecar`):** sits between Caddy and Node.js. It serves prerendered HTML and RSC payloads from memory without waking Node.js, and resizes `/_next/image` requests in Go when the answer is a JPEG; WebP and AVIF still go to Node.js. See [Go sidecar](/docs/vps/go-sidecar).

### 2. Cloudflare Workers (`nextcompile` + `nextserver`)
- **No adapter for Next.js 14/15/16:** a compiler written in Go bundles the standalone Next.js build for Cloudflare's `workerd` (`nodejs_compat_v2`).
- **Static assets go to R2:** `.next/static/*` and `public/*` are uploaded to R2 with one-year immutable cache headers (`Cache-Control: public, max-age=31536000, immutable`).
- **Edge guard:** IP CIDR allowlists, KV-based rate limiting, and HMAC signature checks run before your app is invoked.
- **Cloudflare bindings:** D1, Hyperdrive, Queues, KV, and Durable Objects.
- **Custom domains:** DNS cutover with `AAAA 100::` and Cloudflare-managed edge certificates.

### 3. AWS
- **Lambda:** the standalone Next.js server is packaged as a Lambda function on Node.js 20.x, ARM64 Graviton, behind a custom streaming HTTP bridge.
- **CloudFront and S3:** CloudFront sends dynamic requests to Lambda and static assets to a private S3 bucket locked down with Origin Access Control (OAC).
- **ACM certificates:** free TLS certificates, with the DNS validation CNAME records generated for you.
- **ISR on SQS:** an SQS queue handles Incremental Static Regeneration invalidation asynchronously.
- **Image optimizer:** a separate ARM64 Lambda runs Sharp to resize images and convert them to WebP.

### 4. Agent Trace and handoff
- **Agent session context**, stored in `.nextdeploy/trace/`:
  - `checkpoint.json`: what the agent was trying to do, its tasks, and file diffs.
  - `events.json`: a record of CLI calls, errors, and cutovers.
  - `takeover.md`: a 20-line brief for the human picking up the work.
- **Local dashboard:** `nextdeploy trace ui` starts an HTTP server on `:4044` that shows agent status, a diff viewer, and rollback buttons.
- **Human takeover:** `nextdeploy takeover -o` prints the brief and opens every modified file in `$EDITOR`.
- **MCP server:** `nextdeploy mcp` exposes 14 tools (`nextdeploy_plan`, `nextdeploy_ship`, `nextdeploy_trace`, `nextdeploy_takeover` and more) to Cursor, Claude Code, and Antigravity IDE.

---

## Repository layout

```text
NextDeploy/
├── cli/                   # NextDeploy CLI entrypoint & subcommands (Cobra)
│   ├── cmd/               # plan, ship, trace, takeover, status, rollback
│   └── internal/          # Serverless, VPS, and DNS orchestrators
├── daemon/                # nextdeployd Linux systems daemon
│   └── cmd/nextdeployd/   # Standalone Go daemon binary for Linux VPS
├── shared/                # Core shared Go packages
│   ├── agenttrace/        # Native Agent Trace engine & Web UI (:4044)
│   ├── config/            # nextdeploy.yml parser & validator
│   ├── nextcompile/       # Cloudflare NextServer bundler & runtime JS shims
│   └── secrets/           # AES-256-GCM encryption & Doppler bridge
├── frontend/              # Next.js 16 (Turbopack) documentation & web app
│   ├── content/docs/      # 65+ technical guides and references
│   └── public/            # llms.txt and llms-full.txt specification files
└── magefile.go            # Cross-platform Mage build script
```
