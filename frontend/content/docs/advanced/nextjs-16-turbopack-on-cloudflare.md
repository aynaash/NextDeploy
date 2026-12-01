---
title: Running Next.js 16 Turbopack on Cloudflare Workers
lede: How I built NextDeploy's Go NextServer engine to run unmodified Next.js 16.0.10 Turbopack + React 19 inside Cloudflare Workers, with no third-party adapters and a 1.60 MB gzipped bundle, plus 10 workerd lessons from taking nextdeploy.org live.
status: ready
sourceRef: shared/nextcompile/nextserver.go, shared/nextcompile/runtime_src/nextserver/, cli/internal/serverless/cloudflare/adapter/
related:
  - title: NextCompile (full reference)
    href: /docs/advanced/nextcompile
  - title: Workers Runtime
    href: /docs/cloudflare/workers
  - title: Cloudflare Overview
    href: /docs/cloudflare/overview
---

## The problem: reimplementing Next.js always loses

Most serverless adapters for Next.js start from the same tempting idea:

> *"Let's parse `.next/routes-manifest.json`, import each compiled `page.js` directly, and write our own tiny Worker dispatcher + React SSR renderer."*

That works on a toy app with 3 static pages. In production it falls apart fast, and it got much worse once Next.js 16 made Turbopack the default production bundler:

1. **Turbopack's chunk graph is not Webpack's.** Turbopack emits `[turbopack]_runtime.js` and `[root-of-the-server]__<hash>._.js` with runtime `require()` calls into `/server/chunks/ssr/...`. A custom dispatcher that only understands Webpack's `__webpack_require__` crashes or misses chunks.
2. **React 19 dual-condition imports.** App Router RSC encoding requires the `react-server` build of React, while HTML streaming requires the client/edge build of `react-dom/server`. Keeping vendored copies in sync across React 19.x releases produces hydration bugs over and over.
3. **Feature whack-a-mole.** Next.js ships `proxy.ts`, nested `generateMetadata`, `not-found.tsx` boundaries, `Suspense` streaming, `generateStaticParams` + RSC Flight navigations, `revalidateTag`, `after()`, and new manifest shapes every few months. If you reimplement them, you are chasing upstream forever.

So I asked a simpler question:

> **Cloudflare Workers (`workerd` + `nodejs_compat_v2`) now ships native `node:async_hooks`, `node:stream`, `node:buffer`, `node:crypto`, `node:zlib`, `node:events`, `node:url`, and `node:util`. What happens if I run Next.js's *actual* `NextNodeServer` inside the Worker?**

The answer: **unmodified Next.js 16.0.10 Turbopack + React 19.2.0** running on `https://nextdeploy.org` in a **6.43 MB raw / 1.60 MB gzipped** bundle (small enough for the Cloudflare Workers 3 MB free tier), with no third-party npm adapters.

Below is the architecture, the real code, and the 10 things that broke on the way to production.

---

## Architecture

The `nextserver` engine doesn't replace Next.js. It puts Cloudflare-native fast paths in front, and underneath it provides the runtime pieces `NextNodeServer` expects:

```
Request → Edge Guard (IP / KV rate limit / HMAC auth)
        → /_next/image (R2 + Cloudflare Images)
        → /_next/static/* & /public/* (direct from R2)
        → Pre-rendered SSG / fresh ISR HTML (direct from R2 on non-RSC GET)
        → NextNodeServer via Streaming HTTP Bridge
            ├── Virtual FS shim (node:fs → in-memory build-time manifests)
            ├── Static Chunk Registry (dynamic require() → esbuild-bundled thunks)
            └── CloudflareCacheHandler (L1 Map + L2 R2 + KV tags + R2 release fallback)
        → Root public/* fallback on 404 (/robots.txt, /favicon.ico)
```

In `nextdeploy.yml`, `engine: auto` detects Turbopack output (`[turbopack]*` or `[root-of-the-server]*` in `.next/server/chunks`) and picks `nextserver`:

```go
// shared/nextcompile/nextserver.go
func IsTurbopackTree(standaloneDir, distDir string) bool {
	if distDir == "" {
		distDir = ".next"
	}
	candidates := []string{
		filepath.Join(standaloneDir, distDir, "server", "chunks"),
		filepath.Join(standaloneDir, distDir, "server", "chunks", "ssr"),
	}
	return slices.ContainsFunc(candidates, dirHasTurbopackChunk)
}
```

---

## The 4 runtime pieces

### 1. Build-time virtual filesystem (`vfs.mjs` + `vfs_fs_shim.mjs`)

`NextNodeServer` calls `fs.readFileSync`, `fs.existsSync`, `fs.statSync`, and `fs.readdirSync` synchronously during boot and on every request to read `BUILD_ID`, `routes-manifest.json`, `prerender-manifest.json`, `app-paths-manifest.json`, and `package.json`.

At compile time, `EmitVirtualFS` walks `.next/standalone` (skipping static assets, source maps, `.nft.json`, and files > 2 MB) and writes all manifests plus a directory index into `vfs.mjs`. At bundle time, esbuild aliases `fs` and `node:fs` to `vfs_fs_shim.mjs`:

```js
// shared/nextcompile/runtime_src/nextserver/vfs_fs_shim.mjs
export function normalizeVFSPath(rawPath) {
  const joined = cleanSegments(rawPath);
  const vfs = getVFS();
  if (hasOwn(vfs.files, joined) || hasOwn(vfs.dirs, joined)) return joined;
  const nextIdx = joined.indexOf(".next/");
  if (nextIdx > 0) {
    const sub = joined.slice(nextIdx);
    if (hasOwn(vfs.files, sub) || hasOwn(vfs.dirs, sub)) return sub;
  }
  return joined;
}
```

The shim has to throw real `ENOENT` errors (`err.code = "ENOENT"`) on misses. Next.js uses `try { readFileSync(...) } catch (e) { if (e.code === 'ENOENT') ... }` all over the place to probe for optional manifests.

### 2. Static server chunk registry (`chunks.mjs`)

Webpack and Turbopack both load route modules and SSR chunks with a runtime `require(chunkPath)`. At compile time, `EmitServerChunkRegistry` walks `.next/server` and writes a frozen map of static `() => require(...)` thunks, so esbuild bundles every chunk into the one Worker file:

```js
// Generated _nextdeploy/chunks.mjs
export const serverModules = Object.freeze({
  ".next/server/app/api/health/route.js": () => require("../.next/server/app/api/health/route.js"),
  ".next/server/chunks/ssr/[root-of-the-server]__6e1ea091._.js": () => require("../.next/server/chunks/ssr/[root-of-the-server]__6e1ea091._.js"),
});
```

An esbuild `OnLoad` plugin patches dynamic `require(expr)` calls in `/next/dist/server/` and `/[turbopack]` files to call `__ndDynRequire(expr)` against `serverModules` (falling back to VFS JSON files).

### 3. Zero-buffering Web ↔ Node streaming HTTP bridge (`http_bridge.mjs`)

`NextNodeServer.getRequestHandler()` speaks Node's `(req: IncomingMessage, res: ServerResponse)`. Cloudflare Workers speak Web Fetch `(request: Request) => Promise<Response>`.

The bridge turns `request.body` into a Node `Readable` and creates a `ServerResponse`-compatible EventEmitter backed by a Web `ReadableStream`. As soon as Next.js commits headers (`writeHead`, `flushHeaders`, or the first `write`), `responsePromise` resolves, and `ctx.waitUntil(handlerPromise)` keeps the isolate alive until `res.end()` closes the stream:

```js
// shared/nextcompile/runtime_src/nextserver/http_bridge.mjs
const handlerPromise = Promise.resolve()
  .then(() => handler(req, res))
  .then(() => { if (!res.writableEnded) res.end(); })
  .catch((err) => { /* ... */ });

if (typeof ctx?.waitUntil === "function") {
  ctx.waitUntil(handlerPromise);
}
return await responsePromise;
```

So React `Suspense` and `loading.tsx` stream to the browser as they resolve, with nothing buffered.

### 4. R2 + KV `CloudflareCacheHandler` (`cf_cache_handler.mjs`)

It stacks an in-isolate L1 `Map`, an R2 L2 (`_nextdeploy/cache/<assetVersion>/<key>.json` with `ctx.waitUntil` writes and `Buffer` revival for `rscData`), a fallback to the build-time R2 release (`_nextdeploy/releases/<assetVersion>/<route>.{html,rsc}`), and KV tag invalidation (`tag:<name>`).

---

## 10 lessons from production

Passing tests against unit fixtures was easy. Running a real **Next.js 16.0.10 + Turbopack + React 19.2.0** app on live Cloudflare `workerd` turned up 10 problems:

### 1. Turbopack omits `.next/` in server chunk paths
Turbopack's runtime requests `/server/chunks/ssr/[root-of-the-server]__*.js` without `.next/`. Normalizing `DIST_PREFIX` (`.next/`) and `SERVER_PREFIX` (`.next/server/`) inside `chunks.mjs` made every Turbopack chunk resolve.

### 2. `evalManifest` uses `vm.runInNewContext` (blocked in `workerd`)
Next.js loads `page_client-reference-manifest.js` via `load-manifest.external.js`'s `evalManifest()` / `evalManifestFromRelativePath()`, which run JS through `vm.runInNewContext`. At bundle time I replace `load-manifest.external.js` with a VFS + static chunk-registry shim that exports all 5 Next.js `16.4+` helpers (`loadManifest`, `evalManifest`, `evalManifestFromRelativePath`, `loadManifestFromRelativePath`, `clearManifestCache`) with `handleMissing` support. Manifest loading stays 100% CSP-compliant.

### 3. `next/dist/server/require-hook.js` crashes in ESM bundles
`require-hook.js` patches `Module.prototype.require`, which does not exist in ESM Worker bundles. Replacing it with a tiny no-op shim fixes startup.

### 4. CJS `node-stub` modules must export `module.exports = stub`
Using `export default stub` in an esbuild virtual stub module caused `require("tty").isatty(1)` to throw `TypeError: r2(...).isatty is not a function`. Switching to CJS `module.exports = stub` with explicit safe helpers (`isatty: () => false`, `os.cpus`, `performance: globalThis.performance`) fixed every CJS probe of a Node built-in.

### 5. Next.js 16 silently falls back to `FileSystemCache` across module boundaries
Even with `conf.cacheHandler` set, Next.js 16 created a second `IncrementalCache` inside its compiled route module without passing `CurCacheHandler`. It silently fell back to `FileSystemCache` and threw `NoFallbackError` on `generateStaticParams` routes like `/docs/advanced/nextcompile`.

The fix was to register `CloudflareCacheHandler` on Next.js 16's official cross-boundary symbol, and leave `conf.cacheHandler = undefined` so compiled runtimes never try a dynamic `import()` of a file path. That fixed it everywhere:

```js
// shared/nextcompile/runtime_src/nextserver/nextserver_driver.mjs
const cacheHandlersSym = Symbol.for("@next/cache-handlers");
globalThis[cacheHandlersSym] = { FetchCache: CloudflareCacheHandler };
```

### 6. Preserve HTTP `404` on cached `/_not-found` entries
When Next.js serves `/nonexistent-404`, it reads `/_not-found` from `IncrementalCache`. Hardcoding `status: 200` in the R2 release fallback made missing routes return `200 OK`. Setting `status: key === "/_not-found" ? 404 : undefined` gives a real HTTP `404` and keeps normal routes at `200`.

### 7. Node.js tests pass while live `workerd` crashes on `process.listeners`
My first live request to `https://nextdeploy.org/` threw:

```
TypeError: process.listeners is not a function
    at installUnhandledRejectionFilter (next/dist/server/node-environment-extensions/unhandled-rejection.js)
    at next/dist/server/node-environment.js
```

`workerd`'s `nodejs_compat_v2` ships a minimal `process` object without `listeners`, `on`/`off`/`emit`, `hrtime`, and with throwing `[unenv]` stubs for `cwd()` / `uptime()`.

**Fix:** Shim `next/dist/server/node-environment.js` down to just the `AsyncLocalStorage` baseline (saving 72 KB and silencing 7 `node:crypto` warnings) and run `ensureProcessCompat()` before importing `NextNodeServer`.

### 8. Trimming dev and experimental runtimes fits the 3 MB free tier
Trimming `*.runtime.dev.js`, `*-experimental.runtime.*`, `edge-runtime`, `react-dom/static`, `caniuse-lite`, and `@swc/helpers` dropped the full Next.js 16 Turbopack bundle from **8.1 MB** to **6.43 MB raw / 1.60 MB gzipped**. That is well under Cloudflare's 3 MB free tier and 10 MB paid tier.

### 9. Test RSC Flight navigations (`rsc: 1`), not just initial HTML
Client-side `<Link>` transitions send `rsc: 1` expecting `text/x-component`. Skipping the HTML fast path for RSC requests and loading `.rsc` payloads inside `CloudflareCacheHandler` kept all 50+ SSG doc pages working on both hard reloads and client-side navigations.

### 10. Exclude internal error routes from post-deploy smoke checks
Next.js lists `/_global-error` and `/_not-found` in `routes-manifest.json`'s `staticRoutes`. Post-deploy `SmokeVerify` now skips `/_*`, `/404`, and `/500`, so it probes routes real users hit (`/`, `/docs`, `/login`).

---

## Next.js 16.4+ compatibility and adapter hardening

Moving from Next.js `16.0.10` to `16.4.6`, and making the adapter work with production standalone tarballs, added six more requirements. `cli/internal/serverless/cloudflare/adapter/` handles all of them:

1. **`evalManifestFromRelativePath` + `handleMissing` (`load-manifest.external.js`)**: `NextNodeServer.loadManifests()` calls `evalManifestFromRelativePath` with `handleMissing: true` when probing optional manifests. Without this export you get `TypeError: l2 is not a function`. The shim exports all 5 manifest functions and returns `undefined` for missing optional manifests.
2. **Safe `fast-set-immediate.external.js` shim**: Next.js `16.4+` runs `install()` on import and assigns `require("node:timers").setImmediate = ...`, throwing `TypeError: Cannot set property setImmediate of #<Object> which has only a getter` against esbuild's read-only ESM namespace wrapper. NextDeploy shims `fast-set-immediate.external.js` (and `shared/nextcompile/runtime_src/next_shims/fast_set_immediate.mjs`) to export `DANGEROUSLY_runPendingImmediatesAfterCurrentTask`, `expectNoPendingImmediates`, `unpatchedSetImmediate`, `ImmediateTracker`, and `runWithNativeImmediateTracking` without mutating `node:timers`.
3. **Eliminating dev-only imports (`process.env.__NEXT_DEV_SERVER`)**: Next.js `16.4+` guards dev-only `require()` calls (such as `hot-reloader-app`) behind `process.env.__NEXT_DEV_SERVER`. Setting `process.env.__NEXT_DEV_SERVER: ""` in esbuild's `Define` drops those branches at bundle time.
4. **`node:process` native built-in and a `node:*` fallback**: Packages like `vfile` (used by `react-markdown` on `/docs/*` routes) issue static `require("node:process")` calls inside RSC `/_tree` segment prefetches. Routing `"process"` through `nativeNodeModules`, plus a `node-stub` fallback for any unlisted `require("node:...")`, stops esbuild from emitting ESM `__require("node:...")` calls that crash at runtime.
5. **Lexical dynamic-`require` scanner and percent-decoded `file://` keys**: `dynrequire.go` uses a JavaScript lexical scanner with no dependencies (handling strings, comments, template literals + `${...}`, regex literals, balanced parens, `require?.(expr)`, and scope-shadowed `require` identifiers) instead of regex replacement. `chunks.mjs` decodes percent-encoded `file://` URLs via `decodeURIComponent` so `[...slug]` dynamic route chunks always resolve.
6. **Isolated standalone tarball bundling and compatibility report**: During `nextdeploy ship`, the standalone tarball is extracted into an isolated temp directory without parent `node_modules`. `nativeAddonRejectPlugin` restricts `.node` binary rejection strictly to `Namespace: "file"`, and `nextServerTrimPlugin` redirects untraced alternate-bundler runtimes (`app-page.runtime.prod.js` → `app-page-turbo.runtime.prod.js`) so duplicate runtimes are never bundled. Every build writes `_nextdeploy/compat-report.json` and promotes `.nextdeploy-cf` atomically.

Verify any local standalone build before shipping:

```bash
NEXTDEPLOY_CF_ENGINE=nextserver NEXTDEPLOY_TEST_STANDALONE=/path/to/app/.next/standalone \
  go test -v ./cli/internal/serverless/cloudflare/adapter -run TestBuildWorkerBundle_RealStandaloneSmoke
```

---

## Production results (`https://nextdeploy.org`)

Deployed from `nextdeployfrontend` (Next.js 16.0.10, Turbopack, React 19.2.0, 52 routes, Tailwind v4, Geist fonts, edge auth guard, R2 assets) via `nextdeploy ship`:

- **Compile time (`nextcompile` + in-process esbuild):** ~170 ms
- **Worker bundle size:** **6,432.6 KB raw / 1.60 MB gzipped**

| Live URL | Status | Content-Type | Size |
| :--- | :--- | :--- | :--- |
| `https://nextdeploy.org/` | **200** | `text/html; charset=utf-8` | 37,910 B |
| `https://nextdeploy.org/api/health` | **200** | `application/json` | 166 B |
| `https://nextdeploy.org/docs` | **200** | `text/html; charset=utf-8` | 185,888 B |
| `https://nextdeploy.org/docs/advanced/nextcompile` | **200** | `text/html; charset=utf-8` | 41,539 B |
| `https://nextdeploy.org/docs/advanced/nextcompile` (`rsc: 1`) | **200** | `text/x-component` | 16,880 B |
| `https://nextdeploy.org/login` | **200** | `text/html; charset=utf-8` | 19,398 B |
| `https://nextdeploy.org/app` | **401** | `text/plain;charset=UTF-8` | 12 B *(edge auth guard)* |
| `https://nextdeploy.org/nonexistent-404` | **404** | `text/html; charset=utf-8` | 17,904 B *(real `not-found.tsx`)* |
