# NextDeploy Architecture & Technical Blueprint

NextDeploy is an open-source, multi-target deployment engine and agent continuity platform designed specifically for modern Next.js applications (Next.js 14, 15, and 16 with Turbopack or Webpack).

It enables developers and autonomous AI coding agents to package, provision, deploy, trace, and monitor Next.js applications across bare-metal Linux VPS, Cloudflare Workers, and AWS Serverless from a single configuration file (`nextdeploy.yml`) and unified CLI.

---

## 1. The Big Picture

One binary, one config file, three places to run. Everything on the left happens on
your laptop or in CI; everything on the right is what ends up running in production.

```mermaid
flowchart LR
    you(["👤 Developer"]):::actor
    agent(["🤖 AI agent<br/><small>--json · skill · MCP</small>"]):::actor

    subgraph local["Your laptop or CI"]
        direction TB
        cli["<b>nextdeploy</b><br/><small>one Go binary</small>"]:::cli
        yml[/"nextdeploy.yml"/]:::file
        nextcore["<b>Introspect</b><br/><small>shared/nextcore</small>"]:::engine
        nextbuild["<b>Build</b><br/><small>shared/nextbuild</small>"]:::engine
        yml --> cli --> nextcore --> nextbuild
    end

    subgraph targets["Production"]
        direction TB
        vps["🖥️ <b>Linux VPS</b><br/><small>nextdeployd + Caddy + systemd<br/><i>over SSH + SFTP</i></small>"]:::target
        cf["🟠 <b>Cloudflare</b><br/><small>Worker + R2 + bindings<br/><i>over the Cloudflare API</i></small>"]:::target
        aws["🟡 <b>AWS</b><br/><small>Lambda + S3 + CloudFront<br/><i>over the AWS SDK</i></small>"]:::target
    end

    you --> cli
    agent --> cli
    nextbuild --> vps
    nextbuild --> cf
    nextbuild --> aws

    classDef actor fill:#f8fafc,stroke:#64748b,color:#0f172a
    classDef cli fill:#f59e0b,stroke:#b45309,color:#1c1917,stroke-width:2px
    classDef engine fill:#334155,stroke:#1e293b,color:#f8fafc
    classDef file fill:#fef3c7,stroke:#b45309,color:#1c1917
    classDef target fill:#ffffff,stroke:#334155,color:#0f172a,stroke-width:2px
```

### Every deploy follows the same five steps

Whatever the target, `nextdeploy ship` runs the same steps in order. Only step 4 depends on the target.

```mermaid
flowchart LR
    A["1 · <b>Load</b><br/><small>read and validate<br/>nextdeploy.yml</small>"]:::step
    B["2 · <b>Introspect</b><br/><small>classify every route,<br/>find missing secrets</small>"]:::step
    C["3 · <b>Build</b><br/><small>next build, then<br/>package for the target</small>"]:::step
    D["4 · <b>Ship</b><br/><small>upload and start<br/>the new release</small>"]:::target
    E["5 · <b>Verify and switch</b><br/><small>health check, then<br/>move traffic</small>"]:::ok
    A --> B --> C --> D --> E
    E -.->|"health check fails"| R["↩ old release<br/>keeps serving"]:::bad

    classDef step fill:#334155,stroke:#1e293b,color:#f8fafc
    classDef target fill:#f59e0b,stroke:#b45309,color:#1c1917
    classDef ok fill:#dcfce7,stroke:#15803d,color:#14532d
    classDef bad fill:#fee2e2,stroke:#b91c1c,color:#7f1d1d
```

`nextdeploy plan` stops after step 2 and prints what would change. `nextdeploy rollback` jumps straight
to step 5 with an earlier release, with no rebuild.

---

## 2. What Runs Where, Per Target

### Linux VPS

The CLI copies one tarball to the server over SFTP, then runs `nextdeployd ship` over SSH. That
command passes the request to the long-running daemon through its local Unix socket
(`/run/nextdeployd/nextdeployd.sock`). The daemon starts the new release next to the old one and only
moves traffic once the new release answers.

```mermaid
sequenceDiagram
    autonumber
    participant CLI as nextdeploy (laptop/CI)
    participant D as nextdeployd (daemon)
    participant S as systemd
    participant C as Caddy
    participant U as Users

    U->>C: requests
    C->>U: served by release N

    CLI->>D: SFTP tarball, then `nextdeployd ship` over SSH
    D->>D: unpack to releases/{timestamp}-{sha}
    D->>S: start release N+1 on a free port
    loop until healthy or timeout
        D->>D: GET 127.0.0.1:{port}{health_path} on N+1
    end
    alt healthy
        D->>C: point the route at N+1 (admin API)
        D->>D: rename current.tmp → current (atomic)
        D->>S: stop release N
        C->>U: served by release N+1, no dropped requests
    else unhealthy
        D->>S: stop N+1, undo every step
        C->>U: still served by release N
    end
```

| Piece | Job | Code |
| --- | --- | --- |
| `nextdeployd` | Receives deploys, runs releases, owns cutover and rollback | `daemon/internal/daemon/` |
| Caddy | TLS, reverse proxy, the route that cutover flips | `shared/caddy/` |
| systemd | One unit per release, unprivileged user, cgroup v2 limits | `daemon/internal/daemon/` |
| `shared_static` sidecar | Keeps old hashed chunks so open tabs never hit `ChunkLoadError` | `daemon/internal/daemon/sidecar.go` |

#### Several apps on one server

One daemon and one Caddy serve every app on the server. Each app is its own project with its own
`nextdeploy.yml`, a unique `app.name` and its own `app.domain`.

```mermaid
flowchart LR
    U(["Users"]):::actor --> C["<b>Caddy</b><br/><small>one per server · :443</small>"]:::cli
    C -->|"shop.example.com"| A["<b>shop</b> release<br/><small>127.0.0.1:{free port}</small>"]:::app
    C -->|"blog.example.com"| B["<b>blog</b> release<br/><small>127.0.0.1:{free port}</small>"]:::app

    D["<b>nextdeployd</b><br/><small>one per server</small>"]:::engine
    D -.->|"writes one site block per app"| C
    D -.->|"starts and stops"| A
    D -.->|"starts and stops"| B

    subgraph disk["/opt/nextdeploy/apps/"]
        direction TB
        FA["shop/<br/><small>releases · current · shared_static</small>"]:::file
        FB["blog/<br/><small>releases · current · shared_static</small>"]:::file
    end
    A --- FA
    B --- FB

    classDef actor fill:#f8fafc,stroke:#64748b,color:#0f172a
    classDef cli fill:#f59e0b,stroke:#b45309,color:#1c1917,stroke-width:2px
    classDef engine fill:#334155,stroke:#1e293b,color:#f8fafc
    classDef app fill:#ffffff,stroke:#334155,color:#0f172a,stroke-width:2px
    classDef file fill:#fef3c7,stroke:#b45309,color:#1c1917
```

| Shared on the server | Kept per app |
| --- | --- |
| `nextdeployd`, Caddy, the main Caddyfile | Folder `/opt/nextdeploy/apps/<app.name>`: releases, `current`, `shared_static` |
| A host-wide Caddy lock, so two deploys never edit the config at once | A Caddy site block (fragment) and certificate for its `app.domain` |
| | A port on `127.0.0.1` chosen by the daemon, so every app can keep `port: 3000` |
| | Secrets, and a lock so `ship`, `rollback` and `destroy` on one app run one at a time |

Two apps can deploy at the same time; they only wait for each other during the short Caddy
switch. If a new app claims a domain another app already serves, its site block replaces the old one,
and the old one comes back if the deploy fails (`daemon/internal/daemon/caddy_manager.go`).
User guide: `frontend/content/docs/getting-started/vps-quickstart.md` ("More than one app on one server").

#### One app on several servers (fleet)

List the servers under `servers:` and run `nextdeploy ship --all`. The CLI builds **once**, then
splits the daemon's `ship` into its two halves: **stage** on every server, then **activate** in
batches. No server switches until every server holds the new release.

```mermaid
flowchart LR
    U(["Users"]):::actor --> LB{{"<b>Front door</b><br/><small>ingress.type:<br/>caddy (DNS) · cloudflare_lb · external</small>"}}:::cli
    LB --> W1["<b>web-01</b><br/><small>Caddy + nextdeployd</small>"]:::app
    LB --> W2["<b>web-02</b><br/><small>Caddy + nextdeployd</small>"]:::app
    LB --> W3["<b>web-03</b><br/><small>Caddy + nextdeployd</small>"]:::app
    W1 & W2 & W3 --> R[("<b>Redis</b><br/><small>shared Next.js cache<br/>deployment.shared_cache: redis</small>")]:::store

    classDef actor fill:#f8fafc,stroke:#64748b,color:#0f172a
    classDef cli fill:#f59e0b,stroke:#b45309,color:#1c1917,stroke-width:2px
    classDef app fill:#ffffff,stroke:#334155,color:#0f172a,stroke-width:2px
    classDef store fill:#ffffff,stroke:#334155,color:#0f172a
```

```mermaid
sequenceDiagram
    autonumber
    participant CLI as nextdeploy ship --all
    participant LB as Load balancer
    participant W1 as web-01
    participant W2 as web-02

    CLI->>W1: inspect: record the live release
    CLI->>W2: inspect: record the live release
    Note over CLI: next build, once
    par stage on every server
        CLI->>W1: upload + stage (nothing starts)
    and
        CLI->>W2: upload + stage (nothing starts)
    end
    Note over CLI,W2: batch_size: 1, in config order
    CLI->>LB: drain web-01 (cloudflare_lb only)
    CLI->>W1: activate: start, health gate, switch
    CLI->>LB: undrain web-01
    CLI->>LB: drain web-02
    CLI->>W2: activate: start, health gate, switch
    alt web-02 fails its health gate
        W2->>W2: daemon restores its old release
        CLI->>W1: on_failure: rollback_fleet → back to old release
    else healthy
        CLI->>LB: undrain web-02
    end
```

What keeps the servers consistent:

- **Build once, ship the same tarball:** every server runs the same release ID (`{timestamp}-{sha}`).
- **Stage before switch:** if staging fails on any server, nothing has switched, so there is nothing to undo.
- **Shared cache:** `deployment.shared_cache: redis` points every server at one Redis for ISR and
  `revalidateTag`. Without it, `ship --all` refuses an app that needs a shared cache.
- **Same Server Actions key everywhere:** `NEXT_SERVER_ACTIONS_ENCRYPTION_KEY` is read from the
  servers and copied to any that lack it. If two servers disagree, the ship stops.
- **Failure policy:** `on_failure: rollback_fleet` (default) puts every switched server back;
  `halt` leaves them for you to look at.

Code: `cli/internal/fleet/` (orchestrator, written against a `Node` interface so every failure path is
tested with fakes), `cli/cmd/ship_fleet.go`, `daemon/internal/daemon/release_stage.go`.
User guides: `frontend/content/docs/vps/multi-server.md`, `several-servers.md`, `load-balancer.md`.

### Cloudflare Workers

```mermaid
flowchart LR
    U(["Users"]):::actor --> W["<b>Worker</b><br/><small>Next.js SSR via the<br/>nextserver engine</small>"]:::cf
    W --> R2[("<b>R2</b><br/><small>_next/static, public/<br/>1-year immutable cache</small>")]:::store
    W --> B["<b>Bindings</b><br/><small>D1 · KV · Hyperdrive · Queues<br/>Vectorize · Workflows · AI</small>"]:::store
    W --> I["<b>Images</b><br/><small>/_next/image</small>"]:::store

    classDef actor fill:#f8fafc,stroke:#64748b,color:#0f172a
    classDef cf fill:#f59e0b,stroke:#b45309,color:#1c1917,stroke-width:2px
    classDef store fill:#ffffff,stroke:#334155,color:#0f172a
```

`shared/nextcompile` turns the Next.js build into one Worker. Static files go to R2 by default, or to
Workers Static Assets with `static_assets.mode: workers_assets`. Only the Turbopack build path
(`nextserver`) is supported; older webpack builds get a notice asking you to upgrade.

### AWS Serverless

```mermaid
flowchart LR
    U(["Users"]):::actor --> CF["<b>CloudFront</b><br/><small>ACM cert · OAC</small>"]:::aws
    CF -->|"/_next/static/*"| S3[("<b>S3</b>")]:::store
    CF -->|"everything else,<br/>incl. public/"| L["<b>Lambda</b><br/><small>Next.js server<br/>via Function URL</small>"]:::store
    CF -->|"/_next/image"| IMG["<b>Image optimizer</b><br/><small>Lambda</small>"]:::store
    L -->|"revalidate"| Q[["<b>SQS</b>"]]:::store --> RV["<b>Revalidator</b><br/><small>Lambda</small>"]:::store
    SM[("<b>Secrets Manager</b>")]:::store -.->|"loaded at cold start"| L

    classDef actor fill:#f8fafc,stroke:#64748b,color:#0f172a
    classDef aws fill:#f59e0b,stroke:#b45309,color:#1c1917,stroke-width:2px
    classDef store fill:#ffffff,stroke:#334155,color:#0f172a
```

Only hashed build output comes from S3. `public/` and everything else goes through Next.js so middleware
always runs. CloudFront adds a secret origin header that the Lambda Function URLs check, so the
URLs can't be called directly. Lambda runs on the newest Node.js runtime AWS supports (`LatestLambdaNodeRuntime` in
`shared/config/versions.go`). Secrets come from the AWS Parameters and Secrets Lambda Extension, so
they never sit in plain environment variables.

---

## Architectural Decision: Purpose-Built, Next.js-Scoped IaC (Not Terraform)

> **Hard Rule:** NextDeploy builds and maintains its **own native Go IaC reconciliation layer** tailored specifically to Next.js applications — it does **not** wrap Terraform/OpenTofu for core deployments, and it is **not** a general-purpose cloud-everything IaC tool.

### Why we own the IaC layer

1. **Compiler ↔ Infrastructure Coupling:** `nextcompile` and `nextcore` know exact Next.js semantics (ISR routes → `NEXTCOMPILE_CACHE`, `/_next/image` → `IMAGES`, Durable Objects/Workflows → top-level `worker.mjs` class exports, two-phase immutable/mutable R2 asset versioning tied to Worker rollbacks, D1 `.sql` migrations bundled into `ship`, and `nextdeploy-env.d.ts` typegen). Generic IaC tools cannot express these invariants without fragile glue.
2. **Single-Binary, Single-Token UX:** One Go binary, one `nextdeploy.yml`, one `CLOUDFLARE_API_TOKEN` — zero HCL, zero 200 MB provider plugin downloads in CI, and fast incremental deploys.
3. **Strict Scope Boundary (What We Build vs. What We Don't):**
   - **In scope (owned natively in Go):** Only the cloud developer-platform primitives that Next.js apps directly bind to and depend on at build/runtime — Workers, R2, D1 (+ migrations), KV, Hyperdrive, Queues (+ DLQ), Vectorize, Workflows, Durable Objects, AI / AI Gateway, Images, Secrets Store, Service Bindings, Custom Domains, basic DNS, and AWS Lambda/S3/CloudFront/SQS/ACM.
   - **Out of scope:** Enterprise networking/org-wide resources unrelated to a Next.js app's runtime (WAF rule suites, Zero Trust Access policies, BGP/Magic Transit, Load Balancers, org IAM hierarchies, VPC peering). When teams manage those externally (e.g., via Terraform/OpenTofu), they pass explicit resource IDs (`id:`, `namespace_id:`, `store_id:`) or `${ENV_VAR}` references into `nextdeploy.yml` (or use an optional external IaC hook).

---

## 3. Core Subsystems

### A. CLI & Command Engine (`cli/`)

Built with Go and Cobra, the CLI provides idempotent commands with dual-mode output (ANSI-colored human output or structured machine JSON for CI/CD and AI agents):

- `init`: Interactively scaffold or detect Next.js framework configuration.
- `plan`: Terraform-style preflight calculation showing resource drift, missing secrets, and route changes without applying. Supports `--detailed-exitcode` for CI/CD gates.
- `build`: Runs `next build`, then packages the output for the target (a release tarball for VPS, a Lambda zip for AWS, a Worker bundle from `nextcompile` for Cloudflare).
- `ship` (alias `deploy`): Executes build, static chunk pooling, compute provisioning, health probing, and atomic cutover in one step.
- `rollback`: Reverts production traffic to previous active version in under 1 second without rebuilding.
- `trace`: Built-in agent trace subsystem (`checkpoint`, `status`, `takeover`, `ui`, `resume`).
- `takeover` (direct alias): 20-line Developer Takeover Brief + `-o` to launch touched files directly in `$EDITOR`.
- `secrets`: Local ChaCha20-Poly1305 / AES-256 encrypted secret management, Doppler, and AWS Secrets Manager integration.

---

### B. Next.js Static Introspection Engine (`shared/nextcore/`)

Rather than treating Next.js as a generic Node.js container, NextDeploy parses the `.next` compilation output before moving any bytes:

- **Route Classification**: Parses `.next/server/pages-manifest.json`, `app-paths-manifest.json`, and route manifests to classify every route as `static`, `SSR`, `ISR`, `Server Action`, or `API`.
- **Integration Detection**: Analyzes compiled client and server chunks to automatically detect external integrations (Stripe, Cloudinary, Google Analytics, Prisma, Supabase) and warn if corresponding secrets are missing.
- **ISR & Cache Awareness**: Extracts revalidation times (`revalidate: 60`) to wire selective CDN invalidation.
- **Git Provenance**: Statically embeds commit hash, author, branch, dirty flag, and build timestamp into deployment metadata (`metadata.json`).

---

### C. Universal Next.js Compiler for Edge (`shared/nextcompile/`)

Running full Next.js 14/15/16 App Router on Cloudflare Workers requires shimming Node.js built-ins and bridging worker requests to Next.js internals:

- **`nextserver` Engine**: Pure-Go compiler that bundles the Turbopack standalone server, virtual file system (VFS) shims, and `workerd` compatibility flags. Webpack builds get an upgrade notice instead.
- **Asset Separation**: Automatically strips `.next/static/` and `public/` assets from the worker bundle, pushing them directly to Cloudflare R2 with immutable 1-year cache headers (`Cache-Control: public, max-age=31536000, immutable`).
- **Resource Binding Orchestration**: Automatically reconciles D1 SQL databases, KV namespaces, Hyperdrive connection pools, Queues, and Vectorize indexes declared in `nextdeploy.yml`.

---

### D. VPS Bare-Metal Engine (`daemon/` & Caddy)

For developers deploying to $4/month Linux VPS instances (Hetzner, DigitalOcean, OVH):

- **`nextdeployd` Go Daemon**: Static Go binary running under systemd as root with `NoNewPrivileges=yes` and a narrow capability bounding set. Each app release runs in its own unit as the unprivileged `nextdeploy` user with `ProtectSystem=strict`, `PrivateTmp=yes` and `NoNewPrivileges=yes`. The CLI reaches it over SSH; on the server, requests go to the daemon through its local Unix socket (`/run/nextdeployd/nextdeployd.sock`).
- **Zero Docker Daemon Overhead**: Runs directly on bare metal, isolated using Linux kernel `cgroup v2` limits (`MemoryMax` and friends, set with `app.resources.memory_max` and related keys).
- **Zero-Downtime Cutover**: The new release starts on a free port and must answer `GET {health_path}` (default `/`). Only then does the daemon point Caddy at it and atomically rename `current.tmp` to `current`. If any step fails, it undoes the earlier steps and the old release keeps serving.
- **Cumulative Static Chunk Pooling (`shared_static`)**: Permanently eliminates Next.js `ChunkLoadError` 404s for active user sessions across updates by retaining previous hashed chunks.

---

### E. AWS Serverless Target Engine (`cli/internal/serverless/`)

For enterprise compliance and serverless autoscaling on AWS:

- **Compute**: Deploys the Next.js standalone server onto AWS Lambda (newest supported Node.js runtime, from `shared/config/versions.go`) behind a Function URL, with an HTTP bridge (`bridge.js`).
- **Edge Routing**: Amazon CloudFront distribution with Origin Access Control (OAC), automated ACM SSL certificate issuance, and custom DNS validation.
- **Cold-Start Secret Injection**: Leverages AWS Secrets Manager Lambda Extension to fetch secrets into memory cache at cold start, avoiding unencrypted environment variables.
- **ISR & Revalidation**: SQS queue and dedicated revalidation Lambda for non-blocking on-demand cache revalidation.

---

### F. Agent Trace Subsystem (`shared/agenttrace/`)

Native context continuity and observability layer for AI coding agents:

- **Trace Storage**: Maintained in `.nextdeploy/trace/` (`checkpoint.json`, `events.json`, `takeover.md`), interoperable with `.handoff/`.
- **Embedded Web UI (`:4044`)**: Real-time HTTP dashboard embedded in the Go binary displaying active agent session, model, modified files, diff viewer, and live deployment cards.
- **Human Takeover Protocol**: `nextdeploy takeover -o` reads the scannable 20-line brief and launches touched files straight into Neovim / VS Code / Cursor.

---

### G. Frontend Web App (`frontend/`)

The official user-facing documentation and marketing web application:

- Built with **Next.js 16 (Turbopack)**, **React 19**, and **Tailwind CSS v4**.
- Custom markdown loader (`lib/docs-loader.ts`) parsing 56+ documentation files with frontmatter and GitHub-flavored markdown.
- Fully prerendered as static HTML/JSON with 0 server-side bottlenecks.

---

## 4. Directory Layout

```text
NextDeploy/
├── cli/                         # Cobra CLI commands and target runners
│   ├── cmd/                     # CLI commands (ship, plan, trace, secrets, etc.)
│   └── internal/                # Buildflow, CI/CD generator, DNS, and serverless logic
├── daemon/                      # nextdeployd — Linux VPS daemon (Go)
├── shared/                      # Core packages shared between CLI and daemon
│   ├── agenttrace/              # Agent Trace engine, storage, and port 4044 Web UI
│   ├── config/                  # nextdeploy.yml loader, schema, and validation
│   ├── nextcompile/             # Cloudflare Workers runtime compiler & VFS shims
│   ├── nextcore/                # Next.js AST, route, and integration introspector
│   ├── nextbuild/               # Next.js build orchestrator & Turbopack detect
│   ├── secrets/                 # ChaCha20-Poly1305 encryption & secret providers
│   ├── health/                  # TCP and HTTP health probing sentinel
│   └── caddy/                   # Caddyfile generator & reverse-proxy configuration
├── frontend/                    # Next.js 16 (Turbopack) frontend web app & docs
│   ├── app/                     # App router pages, docs, login, and dashboard
│   ├── components/              # Radix UI and Tailwind v4 component library
│   ├── content/docs/            # Markdown documentation pages (56+ guides)
│   └── lib/                     # Docs loader, navigation config, and utilities
├── docs/content/                # Extra long-form notes (the docs site lives in frontend/content/docs)
├── magefile.go                  # Mage build targets for local development & release
└── sample.nextdeploy.yml        # Reference annotated configuration
```
