---
title: NextCompile (Cloudflare Runtime)
lede: NextDeploy's Go compiler and NextServer Worker engine. It runs unmodified Next.js 14/15/16 + Turbopack apps inside Cloudflare Workers (workerd) using a build-time Virtual FS, a static chunk registry, a zero-buffering streaming HTTP bridge, and an R2 + KV CacheHandler.
status: ready
sourceRef: shared/nextcompile/, shared/nextcompile/runtime_src/nextserver/, cli/internal/serverless/cloudflare/adapter/
related:
  - title: Running Next.js 16 Turbopack on Cloudflare (Deep Dive)
    href: /docs/advanced/nextjs-16-turbopack-on-cloudflare
  - title: Workers Runtime
    href: /docs/cloudflare/workers
  - title: Cloudflare Overview
    href: /docs/cloudflare/overview
  - title: Auto-Provisioning
    href: /docs/advanced/auto-provisioning
---

## Why NextCompile runs `NextNodeServer` inside `workerd`

Cloudflare Workers run in V8 isolates (`workerd`), not a Linux container. They can't spawn a child `node` process or read from a local disk.

Early Cloudflare adapters worked around this by rewriting Next.js's router, RSC Flight serializer, metadata merger, middleware executor, and Server Action dispatcher from scratch. Every Next.js release breaks rewrites like that, and Next.js 16 making Turbopack the default bundler broke them badly.

NextCompile has two engines instead, picked by `serverless.cloudflare.engine`:

| Engine | When Used | How It Works |
| :--- | :--- | :--- |
| **`nextserver`** | Default for Turbopack & Next.js 16+ (`engine: auto`), or explicit `engine: nextserver` | Runs Next.js's own `NextNodeServer` inside `workerd` (`nodejs_compat_v2`) via a Virtual FS, static chunk registry, streaming HTTP bridge, and R2+KV `CacheHandler`. |
| **`legacy`** | Default for classic Webpack trees (`engine: auto`), or explicit `engine: legacy` | Lightweight custom Worker dispatcher with vendored React edge runtimes. |

Override per deploy with `NEXTDEPLOY_CF_ENGINE=nextserver|legacy|auto` or in `nextdeploy.yml`:

```yaml
serverless:
  provider: cloudflare
  cloudflare:
    engine: auto # auto | nextserver | legacy
    compatibility_date: "2026-12-01"  # validated YYYY-MM-DD; older dates warn on deploy
```

## Request lifecycle (`nextserver` engine)

Cloudflare-native fast paths run before `NextNodeServer`, so static assets, edge auth, and pre-rendered HTML never pay the cost of the Node runtime:

```
Incoming Fetch Request (Cloudflare Edge)
  │
  ├─ 1. Edge Protection Guard (guard.mjs)
  │     IP allow/deny CIDR rules, KV rate limiting, HMAC session auth
  │
  ├─ 2. Image Optimization (/_next/image)
  │     R2 origin + Cloudflare Images / cf.image / Wasm
  │
  ├─ 3. Static Assets (/_next/static/*, /public/*)
  │     Served directly from R2 (env.ASSETS)
  │
  ├─ 3b. Pre-rendered SSG / Fresh ISR HTML Fast Path
  │      Non-RSC GET hits R2 directly (_nextdeploy/releases/<ver>/<route>.html)
  │
  ├─ 4. Next.js router layer (router-server, as in standalone server.js)
  │     next.config headers, redirects and rewrites, including the Next-Url
  │     rewrites behind intercepting routes, then hands off to:
  │
  ├─ 5. Next.js NextNodeServer (Streaming HTTP Bridge)
  │     • App Router & Pages Router SSR (Turbopack & Webpack)
  │     • Progressive Suspense & loading.tsx streaming
  │     • Client-side RSC Flight navigations (rsc: 1)
  │     • API Route Handlers, Server Actions, Middleware & proxy.ts
  │     • ISR & revalidateTag via CloudflareCacheHandler (R2 + KV)
  │     • Custom not-found.tsx (true HTTP 404) & error.tsx boundaries
  │
  └─ 6. Root Public Fallback (on 404 GET)
        Checks R2 for /robots.txt, /favicon.ico, /sitemap.xml, etc.
```

## How it works

### 1. Build-time virtual filesystem (`vfs.mjs` + `vfs_fs_shim.mjs`)

`NextNodeServer` synchronously reads `BUILD_ID`, `package.json`, `routes-manifest.json`, `prerender-manifest.json`, and `app-paths-manifest.json` at startup and request time.

- **Compile time (`EmitVirtualFS`)**: walks `.next/standalone` (skipping `static/`, `cache/`, `trace/`, `.nft.json`, `.map`, and files over 2 MB) and emits all manifests plus a precomputed directory index into `vfs.mjs`.
- **Runtime (`vfs_fs_shim.mjs`)**: aliases `fs`, `node:fs`, `fs/promises`, and `node:fs/promises` to an in-memory shim. The shim supports `readFileSync`, `existsSync`, `statSync`, `realpathSync`, `readdirSync`, `createReadStream`, and the async/promises APIs. It normalizes mount prefixes (e.g. `/var/task/.next/...` → `.next/...`) and throws real `ENOENT` errors on misses.

### 2. Static server chunk registry (`chunks.mjs`)

Cloudflare Workers forbid `eval()`, `new Function()`, and dynamic filesystem `require(expr)`.

- **Compile time (`EmitServerChunkRegistry`)**: walks `.next/server` and generates a lookup table that maps every server chunk and manifest module to a static `() => require(...)` thunk, which esbuild then bundles.
- **Turbopack and percent-encoded paths**: Turbopack emits runtime chunk requests like `/server/chunks/ssr/[root-of-the-server]__*.js` (omitting `.next/`), and dynamic routes like `[...slug]` can arrive as percent-encoded `file://` URLs. `loadServerModule` strips query/hash fragments, decodes `file://` URLs via `decodeURIComponent`, and normalizes `DIST_PREFIX` (`.next/`) and `SERVER_PREFIX` (`.next/server/`).
- **Lexical dynamic-`require` scanner (`dynrequire.go`)**: an in-process esbuild `OnLoad` plugin runs a small JavaScript lexical scanner (no dependencies) over `/next/dist/server/` and `/[turbopack]` modules. It rewrites non-literal `require(expr)`, `require?.(expr)`, and `await dynamicImportEsmDefault(...)` calls into `__ndDynRequire(expr)` / `__ndDynImport(expr)` with VFS JSON fallback and explicit `MODULE_NOT_FOUND` errors. The scanner skips strings, comments, template literals (recursing into `${...}`), regex literals (including after control-flow parens and block closes), and scope-shadowed `require` identifiers, and fails fast on unbalanced delimiters.

### 3. Zero-buffering streaming HTTP bridge (`http_bridge.mjs`)

The bridge turns a Web Fetch `Request` into a Node `IncomingMessage`-compatible `Readable`, and pairs a Node `ServerResponse`-compatible EventEmitter with a Web `ReadableStream`.

- Headers are committed on the first `writeHead()`, `flushHeaders()`, or `write()`. That resolves the `Promise<Response>` right away, so React `Suspense` boundaries stream to the browser as they finish.
- `ctx.waitUntil(handlerPromise)` keeps the Worker isolate alive until `res.end()` closes the stream.

### 4. R2 + KV `CloudflareCacheHandler` (`cf_cache_handler.mjs`)

Implements Next.js's official `IncrementalCache` handler contract in layers:

- **L1**: a bounded LRU cache per isolate (`MAX_L1_ENTRIES = 256`). Warm hits take under a millisecond, and isolate memory can't grow without limit.
- **L2**: Cloudflare R2 (`env.ASSETS`) under `_nextdeploy/cache/<assetVersion>/<key>.json` with per-request `AsyncLocalStorage`-isolated `ctx.waitUntil` writes, guarded `JSON.stringify`, and automatic `Buffer` revival for serialized `rscData`.
- **Release asset fallback**: on a cache miss for non-`FETCH` keys, it loads the prerendered `.html` and `.rsc` files from `_nextdeploy/releases/<assetVersion>/<route>.{html,rsc}` (keeping `status: 404` for `/_not-found`). That lets `generateStaticParams` routes serve both full HTML and client-side RSC Flight payloads without `NoFallbackError`.
- **Global registration**: it is registered on `globalThis[Symbol.for("@next/cache-handlers")].FetchCache` inside `installNextServerGlobals()`, so every per-route `IncrementalCache` instance in Next.js 15/16 uses it directly, without falling back to `FileSystemCache` or calling dynamic `import()`.

### 5. `workerd` shims and bundle trimming

| Module / Surface | Treatment |
| :--- | :--- |
| `next/dist/server/require-hook.js` | Replaced with a no-op hook map (avoids `Module.prototype.require` crash in ESM). |
| `next/dist/server/load-manifest.external.js` | Replaced with a VFS + static chunk-registry shim (eliminates `vm.runInNewContext`). |
| `next/dist/server/node-environment.js` | Replaced with the `AsyncLocalStorage`-only baseline (eliminates `process.listeners` crash and `node:crypto` warnings). |
| `ensureProcessCompat()` & `node:process` | Routes `process` / `node:process` natively via `workerd` (plus a `node:*` fallback so unlisted built-ins never fall through to a crashing ESM `__require("node:...")`), and polyfills missing/throwing `[unenv]` properties (`listeners`, `on`/`off`/`emit`, `cwd`, `uptime`, `hrtime.bigint`, `stdout`, `stderr`, `versions`). |
| Dev / experimental / alternate-bundler runtimes | Trims `*.runtime.dev.js`, `*-experimental.runtime.*`, `edge-runtime`, `react-dom/static`, `caniuse-lite`, `@swc/helpers`, and redirects untraced alternate-bundler runtimes (`app-page.runtime.prod.js` ↔ `app-page-turbo.runtime.prod.js`) in isolated tarball builds so duplicate runtimes are never bundled. |
| Native `.node` binaries & build isolation | Rejects genuine `.node` native addons on disk (`Namespace: "file"`) at bundle time; anchors `node_modules` resolution strictly to the target standalone/project tree; stages into `.nextdeploy-cf-staging-*` and atomically promotes `.nextdeploy-cf` only after validation succeeds. |

### 6. Machine-readable compatibility report (`_nextdeploy/compat-report.json`)

Every build writes `<standalone>/.nextdeploy-cf/_nextdeploy/compat-report.json`, and a copy to `.nextdeploy/compat-report.json` in your project (`ship` builds from a temp copy of the standalone tree and deletes it afterwards, so that copy is the one to open). It contains the resolved engine, `min_compatibility_date` vs configured date, `bundle_sha256`, raw and gzipped byte counts, compile/esbuild timings, `native_builtins`, `partial_builtins` (`net`, `tls`, `dns`, `dns/promises`, `module`), `stubbed_app_modules` vs `stubbed_framework_modules`, `trimmed_packages`, detected Next.js features, and any size warnings against the Free (3 MiB) / Paid (10 MiB) limits or compatibility warnings.

## Local smoke testing and the compatibility lab

You can compile and run any real Next.js standalone build locally, or run the 7-scenario end-to-end Worker Compatibility Lab (`TestWorkerCompatibilityLab`):

```bash
NEXTDEPLOY_TEST_STANDALONE=/path/to/app/.next/standalone \
  go test -v -count=1 ./cli/internal/serverless/cloudflare/adapter -run TestBuildWorkerBundle_RealStandaloneSmoke

go test -race -v -count=1 ./cli/internal/serverless/cloudflare/adapter -run TestWorkerCompatibilityLab
```
