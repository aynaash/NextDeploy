---
title: How NextDeploy works
lede: NextDeploy reads your Next.js build output once, then uses what it learned to deploy without downtime to a VPS, Cloudflare, or AWS.
status: ready
sourceRef: shared/nextcore/, cli/internal/buildflow/, ARCHITECTURE.md
related:
  - title: Build Metadata
    href: /docs/concepts/metadata
  - title: Architecture
    href: /docs/concepts/architecture
  - title: Security Model
    href: /docs/concepts/security
---

## Read the build, don't just copy files

Most self-hosting setups and Docker scripts treat Next.js as a black box. They copy the whole repository into a container, run `npm install`, build on the production server, and restart the process.

That causes real problems:
- Compilers and devDependencies push production images past 1.5GB.
- The memory spike during `next build` can take down a $4/month VPS.
- Server code for unused routes stays in the bundle.
- People with the site open get `ChunkLoadError` 404s during a deploy.

NextDeploy works differently. It reads your Next.js build output once, on your machine or in CI, pulls out every route, dependency, and static asset, and uses that information to drive a zero-downtime deploy.

---

## The five phases of a deploy

```mermaid
flowchart TD
    subgraph Phase1 ["Phase 1: Pre-Flight & Config"]
        A["nextdeploy ship"] --> Config["Load & Validate nextdeploy.yml"]
        Config --> Creds["Validate Cloud Credentials / SSH"]
        Creds --> GitCheck["Inspect Git Working Directory & Commit Hash"]
    end

    subgraph Phase2 ["Phase 2: Build & NextCore Introspection"]
        GitCheck --> LockCheck{"Check .nextdeploy/build.lock"}
        LockCheck -->|"Inputs Unchanged"| CacheHit["Reuse Cached Compile"]
        LockCheck -->|"Inputs Changed / --force"| Build["Run next build"]
        Build --> Core["NextCore AST & Manifest Evaluation"]
        CacheHit --> Core
        Core --> Meta["Emit .nextdeploy/metadata.json"]
    end

    subgraph Phase3 ["Phase 3: Asset Segregation & Pool Sync"]
        Meta --> Split["Extract .next/static & public/"]
        Split --> VPS_Pool["Sync to shared_static on VPS"]
        Split --> R2_S3["Upload to Cloudflare R2 / AWS S3 with Immutable Headers"]
    end

    subgraph Phase4 ["Phase 4: Target Provisioning"]
        Meta --> Prov{"Target Provider"}
        Prov -->|"VPS"| VPS_Stage["Deploy Standalone to Isolated Port"]
        Prov -->|"Cloudflare"| CF_Stage["Compile nextserver & Upload Worker"]
        Prov -->|"AWS"| AWS_Stage["Package Lambda Bridge & Update Function"]
    end

    subgraph Phase5 ["Phase 5: Verification & Cutover"]
        VPS_Stage --> Probe{"Dual-Stage Health Verification"}
        CF_Stage --> Probe
        AWS_Stage --> Probe
        Probe -->|"HTTP < 500"| Cutover["Atomic Traffic Pointer Flip"]
        Probe -->|"Failed"| Rollback["Automatic Instant Rollback"]
        Cutover --> Report["Generate HTML Report & DNS Guide"]
    end
```

---

## Phase 1: pre-flight checks

NextDeploy loads `nextdeploy.yml` and fills in environment variable references such as `${DATABASE_URL}` and `${CLOUDFLARE_API_TOKEN}`.

Before it builds anything:
1. **Target check:** it validates credentials for the target. That means SSH connectivity for a VPS, token permissions for Cloudflare, and IAM policies for AWS.
2. **Git provenance:** it records the current commit hash, branch, author, and whether the tree is dirty. If you have uncommitted changes, NextDeploy warns you and notes the dirty state in the deployment audit trail.

---

## Phase 2: build reuse and NextCore

NextDeploy tracks the inputs to the build in `.nextdeploy/build.lock`:
- The git commit.
- Whether the tree was dirty, and a hash of the uncommitted changes (the diff against `HEAD` plus every untracked file that isn't ignored). Build output in `.next/` and `.nextdeploy/` doesn't count.
- A hash of the `nextdeploy.yml` fields that end up in the build (app name, domain, environment, port, target, CDN and Go sidecar settings).

If none of these changed since the last build, NextDeploy skips `next build` completely. That saves 1 to 3 minutes per deploy. Editing a file again on a tree that was already dirty counts as a change, so the second `ship` rebuilds. The lock is removed when a build starts and written last, so a build that fails part-way is never reused.

### NextCore
The `shared/nextcore` package reads the `.next/` directory:
- **Route manifests:** it reads `pages-manifest.json` and `app-paths-manifest.json` and sorts every route into one of these:
  - `Static`: prerendered HTML (`/about`, `/pricing`).
  - `SSG / ISR`: prerendered pages with a revalidation interval (`revalidate: 60`).
  - `SSR`: pages rendered on the server per request (`/dashboard`, `/profile`).
  - `Server Actions`: action IDs (`__next_action_id`) used for RPC routing.
  - `Middleware & Proxies`: route matchers, `has`/`missing` conditions, and headers.
- **Integration detection:** it scans the compiled server chunks for Stripe, Prisma, Supabase, Cloudinary, and analytics SDKs, so it can check that the secrets they need exist before you deploy.

---

## Phase 3: static assets

Framework assets (`.next/static/*`) and static media (`public/*`) are split off from the server code:
- **VPS:** assets are copied into `/opt/nextdeploy/apps/<app>/shared_static/`. Chunks from older releases are kept forever, so people with an old version of the page open don't get `ChunkLoadError` 404s.
- **Cloudflare and AWS:** assets are uploaded in parallel to R2 or S3 with one-year immutable cache headers (`Cache-Control: public, max-age=31536000, immutable`). That keeps the serverless bundle small, usually under 25MB.

---

## Phase 4: compute for each target

- **VPS:** the `nextdeployd` daemon unpacks the standalone app into a new directory (`releases/<timestamp>`), picks a free internal port (for example `3002`), and starts the service under systemd with a `cgroup v2` memory cap.
- **Cloudflare Workers:** `nextcompile` bundles the standalone server with virtual file system (VFS) shims, binds the D1, Hyperdrive, Queues, and R2 resources you declared, and uploads the Worker script through the Cloudflare API.
- **AWS:** NextDeploy packages the server as an ARM64 Lambda function, attaches the AWS Secrets Manager extension, updates CloudFront routing, and creates the SQS queues for ISR.

---

## Phase 5: verify, cut over, or roll back

NextDeploy never sends production traffic to a deployment it hasn't checked:
1. **Two-stage health check:**
   - **Stage 1, TCP:** the app process has bound its assigned port and accepts TCP connections.
   - **Stage 2, HTTP:** on a VPS, `GET` requests to `/` (or `deployment.health_path`) get an answer below 500 within 5 minutes.
2. **Cutover:**
   - **VPS:** the `current` symlink is replaced atomically with the POSIX `rename()` syscall. Caddy reloads its config without dropping connections. With `ship --all`, the release is staged on every server first, then servers switch in health-gated batches (see [Several servers](/docs/vps/several-servers)).
   - **Cloudflare:** the custom domain or route is pointed at the new Worker, which takes 3 to 5 seconds worldwide.
   - **AWS:** a new Lambda alias is published and CloudFront traffic shifts to it.
3. **Rollback on failure:** if the health checks fail or the app throws on boot, NextDeploy stops the cutover, leaves the previous version running, captures the stack trace, and rolls back right away.
