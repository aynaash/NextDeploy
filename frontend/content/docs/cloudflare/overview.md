---
title: Cloudflare Workers
lede: Deploy unmodified Next.js 14, 15, and 16 (including native Turbopack) to Workers in your own Cloudflare account. Workers, R2, D1, KV, Hyperdrive, Queues, Vectorize, AI, and Durable Objects are all configured from one nextdeploy.yml.
status: ready
sourceRef: cli/internal/serverless/cloudflare/, shared/nextcompile/
related:
  - title: Cloudflare Quickstart
    href: /docs/getting-started/cloudflare-quickstart
  - title: Workers Runtime
    href: /docs/cloudflare/workers
  - title: NextCompile (runtime)
    href: /docs/advanced/nextcompile
  - title: Running Next.js 16 Turbopack on Cloudflare (Deep Dive)
    href: /docs/advanced/nextjs-16-turbopack-on-cloudflare
  - title: Auto-Provisioning
    href: /docs/advanced/auto-provisioning
---

## Why Cloudflare Workers with NextDeploy

> **New Next.js releases work on day one.**
> Adapters like OpenNext shim Next.js into Workers by wrapping the webpack build output, and they break when Next.js internals change (React vendoring in Next.js 16.4 is one example). NextDeploy skips that layer. It takes the Turbopack standalone output directly and bundles its own Worker with a Go adapter (`nextserver` / `nextcompile`). There is no JS shim, no webpack dependency, and no React version conflict.

You deploy into your own Cloudflare account. There is no per-seat markup, your code runs at the edge, there are no cold-starting Node containers, and you get native bindings to R2, D1, KV, Hyperdrive, Queues, Vectorize, Workers AI, and Durable Objects. You declare all of it in `nextdeploy.yml`, and `nextdeploy plan` / `nextdeploy ship` provision it.

This documentation site (`https://nextdeploy.org`) runs **Next.js 16.4.6 + Turbopack + React 19.2.0** on Cloudflare Workers through NextDeploy's `nextserver` engine.

## What works in production

| Capability | Status | Notes |
| :--- | :--- | :--- |
| **Next.js 14 / 15 / 16 & Native Turbopack** | ✅ **Ready** | Auto-selects the `nextserver` engine for Turbopack builds (no `--webpack` workaround needed). |
| **App Router & Pages Router SSR (`ƒ`)** | ✅ **Ready** | Executed by Next.js's own `NextNodeServer` inside `workerd` (`nodejs_compat_v2`). |
| **Static & SSG (`○`, `●`, `generateStaticParams`)** | ✅ **Ready** | Served from R2 (`env.ASSETS`) for both HTML and client-side RSC Flight navigations (`rsc: 1`). |
| **Progressive RSC Streaming (`Suspense`, `loading.tsx`)** | ✅ **Ready** | Zero-buffering Web `ReadableStream` ↔ Node `ServerResponse` HTTP bridge. |
| **ISR & On-Demand Revalidation (`"use cache"`)** | ✅ **Ready** | R2 + KV `CloudflareCacheHandler` (entry + 16 MiB byte-budget LRU) registered for `FetchCache`, `Default`, and `Remote` on `Symbol.for("@next/cache-handlers")`. |
| **API Routes & Server Actions** | ✅ **Ready** | Full App Router Route Handlers, mutations, `revalidatePath`, `revalidateTag`, cookies, and redirects. |
| **`next.config` headers, redirects & rewrites, intercepting routes** | ✅ **Ready** | Applied by Next.js's own router layer (`router-server`), booted the same way standalone `server.js` boots it. |
| **Middleware & Proxy (`proxy.ts`)** | ✅ **Ready** | Runs ahead of route rendering for auth, headers, redirects, and rewrites. |
| **Custom `not-found.tsx` & `error.tsx`** | ✅ **Ready** | Preserves true HTTP `404` / `500` status codes with custom error pages. |
| **Edge Protection Guard** | ✅ **Ready** | IPv4 & IPv6 CIDR allow/deny rules, KV or native Cloudflare `ratelimit` binding rate limiting, and HMAC session cookie auth ahead of Next.js. |
| **Cron Triggers, Queues & Workflows** | ✅ **Ready** | Protected internal triggers for `/api/cron` and `/api/queue/[name]` (granular `{ ack, retry }` + DLQ), plus self-hosted Durable Objects & Workflows via `extensions`. |
| **Multi-Environment Isolation & Canaries** | ✅ **Ready** | Per-environment resource auto-suffixing (`-e staging` / `-e pr-42`), `environments.*` overrides, `--canary <pct>` gradual rollouts, `nextdeploy promote`, `nextdeploy types`, and `nextdeploy dev`. |
| **Custom Domains, Static Assets & Atomic Releases** | ✅ **Ready** | Automatic custom domain attachment, versioned R2 releases with 5-build auto-GC, optional native `workers_assets` mode, and scoped edge cache purge. |

## Architecture at a glance

```
next build (Turbopack or Webpack, output: "standalone")
  │
  ▼
nextcompile (Go) + in-process esbuild (~170 ms)
  ├── Virtual FS (vfs.mjs): all .next/*.json manifests + BUILD_ID
  ├── Static Server Chunk Registry (chunks.mjs): Turbopack/Webpack thunks
  ├── Streaming HTTP Bridge + CloudflareCacheHandler (R2 + KV)
  └── Single ESM Worker bundle (worker.mjs, ~1.60 MB gzipped)
  │
  ▼
nextdeploy ship
  ├── Auto-provisions R2, D1, KV, Queues, Hyperdrive (drift-checked via plan)
  ├── Syncs static & prerendered .html/.rsc assets to R2 (versioned keys)
  ├── Uploads Worker + secret bindings + custom domains via Cloudflare API
  └── Runs post-deploy SmokeVerify on live routes
```

## How NextDeploy compares to Wrangler and OpenNext

- **No `wrangler.toml` and no Node adapter packages.** NextDeploy compiles `.next/standalone` in Go, bundles it with in-process `esbuild`, uploads straight to the Cloudflare API, and reconciles bindings, secrets, and custom domains from one `nextdeploy.yml`.
- **One CLI for every target.** You move between VPS, AWS Lambda, and Cloudflare Workers with the same commands (`init`, `plan`, `build`, `ship`, `status`, `logs`, `rollback`).

## Where to go next

- [Cloudflare Quickstart](/docs/getting-started/cloudflare-quickstart): deploy your first app in 5 minutes.
- [Workers Runtime](/docs/cloudflare/workers): compatibility flags, bundle sizes, and `workerd` shims.
- [NextCompile Reference](/docs/advanced/nextcompile): how the engine works inside.
- [Running Next.js 16 Turbopack on Cloudflare Workers](/docs/advanced/nextjs-16-turbopack-on-cloudflare): the engineering write-up, with code and 10 lessons learned.
