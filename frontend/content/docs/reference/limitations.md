---
title: Limitations
lede: "What each target can't do: timeouts, payload and bundle limits, and other constraints on VPS, Cloudflare Workers and AWS Lambda."
status: ready
sourceRef: README.md
related:
  - title: FAQ
    href: /docs/reference/faq
  - title: Troubleshooting
    href: /docs/reference/troubleshooting
  - title: Architecture Concepts
    href: /docs/concepts/architecture
---

## Comparing targets

Check these limits before you pick a target:

| Feature / Limit | Linux VPS Bare-Metal | Cloudflare Workers | AWS Lambda Serverless |
| :--- | :--- | :--- | :--- |
| Max payload size (request / response) | Unlimited (Configurable in Caddy) | 100MB (Request) / Unlimited streaming | 6MB (Sync Invoke) / Unlimited streaming |
| Execution timeout | Unlimited (Long-running processes allowed) | 30s CPU time (Unlimited I/O wait on Paid) | 15 minutes (Default: 30s) |
| Bundle size limit | Unlimited (Constrained only by disk) | 10MB compressed (3MB on Free plan) | 250MB uncompressed / 50MB zipped |
| WebSockets | Full bidirectional persistent WebSockets | Supported via WebSocket Hibernation API | Supported via API Gateway WebSockets |
| Node.js native C++ addons (`.node`) | Full support (compiled on host Linux) | Not supported (`workerd` / Wasm only) | Supported (compiled for `amzn2` / `al2023`) |
| Persistent disk storage | Local NVMe SSD / `/opt/nextdeploy` | None (Ephemeral memory; use R2/KV) | 512MB to 10GB ephemeral `/tmp` or EFS mount |
| Zero-downtime rollbacks | Instant (POSIX symlink swap in <10ms) | Instant (Worker script alias flip) | Instant (Lambda function alias routing) |
| Cold starts | 0ms (Always-on hot process) | <5ms global edge cold start | 150ms to 400ms (Reduced with ARM64 + provisioned) |

---

## Constraints by target

### 1. Cloudflare Workers target

NextDeploy compiles your app into a standard Cloudflare Worker that uses the `nextserver` runtime and Cloudflare's `nodejs_compat_v2` compatibility flag:

- Script size (10MB): Cloudflare caps the compressed bundle at 10MB.
  - NextDeploy pulls out the static assets (`.next/static/*` and `public/*`) and uploads them to Cloudflare R2 before compiling the Worker, so only server code goes into the script.
  - If heavy server dependencies (headless browsers, PDF generators) still push you over 10MB, move them out, or deploy that piece as its own service on a VPS or AWS Lambda.
- Native C++ modules: Cloudflare's `workerd` runtime runs V8 JavaScript and WebAssembly. It can't load compiled `.node` modules (such as non-Wasm `sharp` or native `bcrypt`). NextDeploy shims crypto and standard APIs with Web Crypto and pure-JS implementations.
- Dynamic code: `eval()` and `new Function()` with dynamic strings are restricted in standard worker mode, for security.

---

## 2. AWS serverless target

NextDeploy packages the Next.js standalone server as an AWS Lambda function behind a CloudFront distribution:

- 250MB uncompressed package: Lambda won't take a deployment artifact larger than 250MB uncompressed. NextDeploy puts static chunks in S3 behind CloudFront Origin Access Control (OAC), which keeps the Lambda package between 18MB and 35MB.
- 6MB synchronous payload: API Gateway and synchronous Lambda calls return `413 Request Entity Too Large` if the request or response body is over 6MB.
  - For uploads, use S3 presigned URLs so the browser uploads straight to S3.
  - For large downloads, NextDeploy turns on Lambda Response Streaming, which gets around the 6MB response limit.
- Temporary storage only: the root filesystem is read-only. The only writable space is `/tmp` (512MB up to 10GB). Don't keep user uploads there.

---

## 3. Bare-metal VPS target

A VPS has none of the serverless limits, but you take on a few things yourself:

- One server per command, unless you say `--all`. You can list several servers in `nextdeploy.yml`, but with more than one every VPS command needs `--server <name>` or refuses (see [Choosing a server](/docs/cli/reference#choosing-a-server-vps)). `ship`, `rollback`, `status`, `secrets`, `prepare` and `upgrade-daemon` take `--all`; `logs`, `logs traffic`, `security check` and `destroy` act on one server at a time. `ship --all` stages one release everywhere, then switches servers in health-gated batches, so for a moment servers serve different releases: keep consecutive releases compatible (APIs, database schema). Next.js keeps its cache per server, so an app that revalidates needs a Redis you run (`nextdeploy cache init`). NextDeploy configures DNS-01 certificates for Cloudflare DNS only (`ssl_config.dns_provider: cloudflare`); another provider needs its Caddy plugin set up by hand. It manages a Cloudflare load balancer (`ingress.type: cloudflare_lb`) with one pool per app; with your provider's load balancer (`external`) you point it at the servers and take a server out yourself if `ship --all --allow-partial` skipped it. See [Several servers](/docs/vps/several-servers) and [Load balancer](/docs/vps/load-balancer).
- Static chunks pile up. Cumulative static chunk pooling (`shared_static`) keeps old hashed JavaScript chunks across releases on purpose, so clients don't hit `ChunkLoadError` 404s. The daemon keeps the last 5 releases that were live (always including the previous one) and the chunks they use, and deletes the rest.
- You patch the server. On serverless the provider patches the OS. On a VPS, kernel updates and security patches (`apt update && apt upgrade`) are your job.
