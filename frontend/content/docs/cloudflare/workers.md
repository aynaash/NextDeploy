---
title: Workers Runtime
lede: How NextDeploy compiles and runs Next.js 14, 15, and 16 (including native Turbopack) inside Cloudflare Workers (workerd), with nodejs_compat_v2, assets served from R2, and a 1.60 MB gzipped Worker bundle.
status: ready
sourceRef: shared/nextcompile/, shared/nextcompile/runtime_src/nextserver/, cli/internal/serverless/cloudflare/adapter/, cli/internal/serverless/cloudflare/bindings.go
related:
  - title: NextCompile (full reference)
    href: /docs/advanced/nextcompile
  - title: Running Next.js 16 Turbopack on Cloudflare (Deep Dive)
    href: /docs/advanced/nextjs-16-turbopack-on-cloudflare
  - title: Bindings
    href: /docs/cloudflare/bindings
  - title: Lambda Bridge (AWS counterpart)
    href: /docs/aws/lambda-bridge
---

## Why a compiler instead of a Node process bridge

On AWS Lambda or a VPS, NextDeploy can run Next.js inside a Node.js process. Cloudflare Workers run on V8 isolates (`workerd`). There are no OS processes and no local filesystem.

So instead of shipping third-party adapter npm packages or forcing `--webpack`, NextDeploy compiles `.next/standalone` in Go (`nextcompile`) plus in-process `esbuild` into one self-contained `worker.mjs`. That means:

- Your app's `package.json` gets no extra npm dependencies.
- Turbopack and Webpack builds are detected for you (`engine: auto` picks `nextserver` for Turbopack builds and `legacy` for classic Webpack builds).
- The real `NextNodeServer` runs, backed by a build-time Virtual Filesystem, a static server chunk registry, a streaming Web↔Node HTTP bridge, and an R2+KV `CacheHandler`.

## Compatibility date and flags

Recommended configuration for Next.js 15/16 apps:

```yaml
serverless:
  provider: cloudflare
  cloudflare:
    engine: auto # auto | nextserver | legacy
    compatibility_date: "2026-12-01"  # validated YYYY-MM-DD; older dates warn on deploy
```

Before uploading, NextDeploy checks that `compatibility_date` is a valid `YYYY-MM-DD`. From `2026-08-04` workerd turns Node.js compatibility on by default, so no flag is needed; for older dates `nodejs_compat` or `nodejs_compat_v2` must be set. A date older than the one NextDeploy is tested on (`2026-12-01`) prints an `OUTDATED` warning on every deploy. With Node.js compatibility on a recent `workerd`, Cloudflare provides `node:async_hooks` (`AsyncLocalStorage`), `node:buffer`, `node:constants`, `node:crypto`, `node:diagnostics_channel`, `node:events`, `node:path`, `node:perf_hooks`, `node:process`, `node:querystring`, `node:stream` (`stream/promises`, `stream/consumers`), `node:string_decoder`, `node:timers` (`timers/promises`), `node:url`, `node:util`, `node:zlib`, `node:assert`, and partial implementations of `node:net`, `node:tls`, `node:dns` (`dns/promises`), and `node:module`.

For Node APIs that `workerd` does not implement (or leaves as throwing `[unenv]` stubs):

- `fs` / `node:fs` / `node:fs/promises` → backed by NextDeploy's build-time Virtual Filesystem (`vfs_fs_shim.mjs`, reporting UTF-8 byte lengths in `statSync`).
- `process.listeners`, `process.on`/`off`/`emit`, `process.cwd`, `process.uptime`, `process.hrtime.bigint`, `process.stdout`/`stderr` → polyfilled before boot by `ensureProcessCompat()`.
- `vm.runInNewContext` (`evalManifest`) → replaced with static chunk-registry execution (100% CSP-compliant).
- `http`, `https`, `os`, `console`, `punycode`, `perf_hooks` → native when your `compatibility_date` turns them on (`http`/`https` from `2025-08-15`, `os` and `fs` from `2025-09-15`, `console` from `2025-09-21`, `punycode` from `2025-12-04`, `perf_hooks` from `2026-03-17`; an `enable_nodejs_<module>_module` flag turns one on earlier). With an older date they get the stubs below, so `nextdeploy doctor --fix` (which sets the tested date) removes those warnings.
- `tty`, `child_process`, `worker_threads`, `readline`, `vm`, `http2` and the other built-ins `workerd` only ships as throwing placeholders → safe CJS stubs (`isatty: () => false`, real `globalThis.performance`). If code outside the framework imports a stubbed built-in, the build logs a warning that names the routes loading it (`child_process stubbed. Used by: /api/agent/webhook, /admin/agent. Test these routes after deploy.`) and records the files and routes in `compat-report.json`. NextDeploy finds the routes through each route's Turbopack entry (`.next/server/app/<route>/page.js` or `route.js` lists the chunks it loads) and `app-paths-manifest.json`; code that only a dynamic `import()` loads has no route and is listed by file. After the deploy, the smoke check also requests up to 5 of those routes that are pages without dynamic segments. API routes and route handlers are listed, never requested.
- Native `.node` binary addons → rejected at bundle time with an error that tells you what to do, instead of copying binaries that can't run.
- Optional packages Next loads only behind an opt-in → left out of the bundle, so Next's own fallback runs: `critters` (`experimental.optimizeCss`), the AMP optimizer, and `@next/safe-image-optimization` (Next 16.5+, `experimental.imgOptSafeMode`). The last one is native or WASM image code that can't run in a Worker. If your `next.config` turns `imgOptSafeMode` on, the build warns: on Cloudflare, `/_next/image` goes through Cloudflare Images instead.

## Bundle size, compatibility report, and build guarantees

Cloudflare limits the gzipped Worker script to **3 MiB on the Free plan** and **10 MiB on the Paid plan**.

NextDeploy builds into an isolated staging directory (`.nextdeploy-cf-staging-*`) and only promotes it to `.nextdeploy-cf` after bundling and validation succeed. If the build fails, your last good build stays in place. On every build it trims dev, experimental, and alternate-bundler runtimes, logs the biggest contributors to bundle size, and writes `.nextdeploy-cf/_nextdeploy/compat-report.json` with:

- Engine, Next.js/React versions, `min_compatibility_date` vs configured date, and `bundle_sha256`
- Raw and gzipped byte counts, with warnings against the Free (`3 MiB`) and Paid (`10 MiB`) limits
- The full list of `native_builtins`, `partial_builtins`, `stubbed_app_modules` (each with its `importers` and `routes`), `stubbed_framework_modules`, `trimmed_packages`, `stub_route_smoke_paths` (the pages the smoke check requests), and detected Next.js features

## Worker exports and bindings

Every compiled Worker exports:

- `fetch(request, env, ctx)`: runs the edge protection guard, `/_next/image`, the R2 static/SSG fast paths, and `NextNodeServer`.
- `scheduled(event, env, ctx)`: sends Cron Triggers to `POST /api/cron`.
- `queue(batch, env, ctx)`: sends Cloudflare Queue batches to `POST /api/queue/[name]`.

String secrets and env vars in the Worker upload are copied into `process.env` at request time. Cloudflare bindings (`env.DB`, `env.ASSETS`, `env.KV`, `env.HYPERDRIVE`, `env.AI`) are on `globalThis.__nextdeployEnv`.

## Observability and logs

Stream live logs from your deployed Worker:

```bash
nextdeploy logs
```

### Finding a Server Component error from its digest

When a Server Component throws, the visitor gets your error boundary (`error.tsx`), not the error. Next keeps the message off the browser because it can hold anything: a SQL query, a file path, a token. What the boundary gets instead is `error.digest`, a short id:

```tsx
// app/error.tsx
'use client'

export default function Error({ error }: { error: Error & { digest?: string } }) {
  return <p>Something went wrong. Reference: {error.digest}</p>
}
```

The same digest is in the Worker's log, next to the full error and its stack. So when someone sends you a reference, search the live log for it:

```bash
nextdeploy logs          # or: wrangler tail <worker-name>
```

On the `legacy` engine (Webpack builds) the line has this shape, with the digest the boundary showed:

```text
[nextcompile RSC render] digest <digest>: Error: <message>
    at <stack>
```

An error in a Server Action reply is logged the same way, as `[nextcompile server action] digest ...`. The digest is the one the error already carries, or else a hash of its message and stack, the way Next computes it, so the same error gives the same digest. `notFound()`, `redirect()` and Next's other control-flow signals aren't errors and aren't logged, and a visitor closing the connection is ignored.

The `nextserver` engine (Turbopack builds) runs Next's own renderer, which logs the error with its digest and sends only the digest to the browser in the same way.

Live tails only show requests made while they run. Start the tail, then reproduce the error.

After a deploy, `SmokeVerify` probes your custom domain root and up to 3 public static routes (it skips the Next.js internal `/_not-found` and `/_global-error` routes) and reports the status code and latency for each.
