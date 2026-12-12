---
title: Go sidecar
lede: An optional Go proxy between Caddy and Next.js on a VPS. It serves prerendered HTML and RSC from memory and resizes JPEG answers to /_next/image in Go, so Node.js has less to do.
status: ready
sourceRef: daemon/internal/daemon/sidecar.go, daemon/internal/daemon/sidecar_image.go, daemon/internal/daemon/sidecar_image_source.go, daemon/internal/daemon/sidecar_isr_rules.go, shared/config/types.go
related:
  - title: VPS Overview
    href: /docs/vps/overview
  - title: VPS Quickstart
    href: /docs/getting-started/vps-quickstart
  - title: Zero-Downtime Cutover
    href: /docs/vps/atomic-cutover
---

## Why use it

On a normal Node.js VPS deploy, Node's single-threaded event loop does everything at once: dynamic SSR, serving prerendered HTML and RSC, and CPU-heavy `/_next/image` transcoding.

The Go sidecar sits between Caddy and your Next.js server and takes some of that work away:

```mermaid
flowchart LR
    Caddy["Caddy (:443)"] -->|"lb_policy first"| Sidecar["Go Sidecar"]
    Sidecar -->|"Prerendered HTML / RSC"| Cache["In-memory route table"]
    Sidecar -->|"/_next/image, JPEG out"| Img["Go JPEG resizer (worker pool)"]
    Sidecar -->|"SSR / API / middleware / WebP, AVIF"| Node["Next.js Standalone (Node)"]
    Caddy -.->|"Health Failover"| Node
```

It speeds Next.js up. It doesn't replace it. Any route that needs runtime rendering, middleware, or dynamic code goes straight through to Node.js over HTTP/1.1 keep-alive connections.

## What it does

- **Caches prerendered HTML and RSC in memory:** when a release starts, it reads the `.html` and `.rsc` files of your static and ISR routes into a Go map keyed by the route path. A `GET` or `HEAD` for exactly that path, with no query string (or, for an RSC navigation, only a matching `?_rsc=` hash), is answered from the map without waking Node.js.
- **Resizes some images in Go:** it handles `/_next/image?url=...&w=...&q=...` itself only when the answer is a JPEG. It decodes a JPEG or a simple PNG, resizes it, encodes JPEG, and keeps the result in a disk cache. It doesn't encode WebP or AVIF. Next's default `images.formats` is `["image/webp"]` and every current browser accepts WebP, so with the default config most image requests still go to Node.js. The Go path only answers when the browser accepts none of the non-JPEG formats you configured.
- **Falls back to Node.js:** routes it didn't load, requests with any other query string, Server Actions, preview mode, and any path your middleware matcher could cover go straight through.

## Same answers as `next start`

The sidecar only answers a request itself when it can give the response `next start` would. Anything it can't reproduce exactly goes to Node.js.

**Images (`/_next/image`)**

- The output is always JPEG. A JPEG source with EXIF or an ICC profile goes to Node.js, and so does a PNG with transparency (an alpha channel or `tRNS`), more than 8 bits per channel, animation, or a colour chunk (`iCCP`, `sRGB`, `gAMA`). GIF, WebP, AVIF and SVG sources go to Node.js too.
- The pool size is `max_image_workers` (default 4, at most 64), and a 256 MiB memory budget caps it further: with the current size limits that is 2 images at once. When every slot is busy the sidecar answers `503 image optimizer is busy` instead of queueing.
- The images config comes from the build: `.next/required-server-files.json` holds the config `next build` resolved, with your Next.js version's defaults filled in. On Next 16 that means `qualities: [75]`, `localPatterns: [{ pathname: "**", search: "" }]` and `imageSizes` from 32 to 384. If that file is missing, it falls back to your `next.config` and Next's default `deviceSizes` and `imageSizes`.
- `images.localPatterns` is enforced, `search` included. An unlisted local source gets `400 "url" parameter is not allowed`. Under Next 16's default, `?v=1` on a local source is refused the same way. With no `localPatterns` (Next 15), the query is allowed and the file is served without it.
- Next fetches a local source through its own router, so your `middleware.ts` or `proxy.ts` runs for the source path. If a matcher covers that path, the whole image request goes to Node.js and your auth check still applies.
- Static imports (`/_next/static/media/...`) are read from the build output and cached with `public, max-age=315360000, immutable`. Other optimized images get `public, max-age=<minimumCacheTTL>, must-revalidate`.
- Error bodies are fixed strings, the same ones Next uses. They never include a file path or a system error.

**Prerendered pages**

- The status and headers `next build` saved in each route's `.meta` file are sent with the page. A prerendered `notFound()` page is a 404, and a `redirect()` page is a 307 with its `Location`. `x-next-cache-tags` is dropped, the same as `next start` does. The RSC payload of a non-200 page is always served by Node.js.
- `Cache-Control` matches `next start`: `s-maxage=31536000` for a page that never revalidates, and `s-maxage=N, stale-while-revalidate=<expire − N>` for ISR. `Vary` lists Next's router headers.
- `next.config` `headers()` rules are applied to the page when they have no `has`/`missing` conditions and no `:param` values. A page that a conditional or parameterised header rule, a redirect, or a `beforeFiles` rewrite could match is left to Node.js. A non-canonical spelling, like `/about/` without `trailingSlash: true`, is also left to Node.js, so Next's redirect still happens.
- Partial Prerendering (`cacheComponents`) pages are left to Node.js. `next build` marks them `PARTIALLY_STATIC` in `prerender-manifest.json`, and their prerendered HTML is only the static shell: Node.js fills in the dynamic parts on each request. If `prerender-manifest.json` can't be read, every page goes to Node.js.
- Client-side navigations get the prerendered RSC payload from the sidecar. The router adds `?_rsc=<hash>` to every RSC request, and the sidecar answers only when that hash matches the request's router headers, as `next start` checks. A missing or wrong `_rsc`, any other query parameter, and router prefetches (`Next-Router-Prefetch`, `Next-Router-Segment-Prefetch`) go to Node.js. With a `deploymentId`, the payload is sent with `x-nextjs-deployment-id`, as `next start` does. A `/page.rsc` URL is not a payload: `next start` doesn't serve one, so it goes to Node.js too.

**Files the app can write**

The sidecar runs inside the root daemon, and your app can write to its release directory. Every file read goes through `os.Root` on the release directory, so a symlink can't reach outside it. A symlink at the file itself (`public/a.jpg -> anything`, or an ISR `.html` replaced by a link) is refused, and so is anything that isn't a regular file.

The sidecar's port is saved in `.nextdeploy/sidecar.port` inside the release, through `os.Root` too. A `.nextdeploy` symlink that points outside the release makes the sidecar fail to start rather than write there.

## Turning it on in `nextdeploy.yml`

The sidecar works with `target_type: vps`:

```yaml
target_type: vps

app:
  name: my-nextjs-app
  environment: production
  domain: app.example.com
  port: 3000
  gosidecar:
    enabled: true
    image_optimization: true
    isr_cache: true
    max_image_workers: 4
```

Then deploy as usual:

```bash
nextdeploy prepare   # first-time VPS setup
nextdeploy ship      # deploys Node + Go sidecar + Caddy routing
```
