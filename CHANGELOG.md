# Changelog

## [3.2.0](https://github.com/aynaash/NextDeploy/compare/v3.1.0...v3.2.0) (2026-12-14)


### Features

* **cloudflare:** R2 sync manifest, stubbed built-ins mapped to routes, date-gated built-ins ([#186](https://github.com/aynaash/NextDeploy/issues/186)) ([987cdef](https://github.com/aynaash/NextDeploy/commit/987cdefb08a135202790db1635ae4ba7bd0bff52))
* **ship:** add `--dry-run` that diffs a ship against the live Worker, read-only by construction ([#188](https://github.com/aynaash/NextDeploy/issues/188)), closes [#178](https://github.com/aynaash/NextDeploy/issues/178)
* **ship:** one line per step by default, detail behind -v ([#185](https://github.com/aynaash/NextDeploy/issues/185)) ([f0d20dc](https://github.com/aynaash/NextDeploy/commit/f0d20dc1148bc85d1f293b4ebe70f7bf140786b3))


### Bug Fixes

* **cloudflare:** keep unlisted secrets, delete stale ones on request, check before the build ([#183](https://github.com/aynaash/NextDeploy/issues/183)) ([86bba3f](https://github.com/aynaash/NextDeploy/commit/86bba3f4ff98c3b30907eccdc5c48868b8df203c))
* **cloudflare:** real request body and public request.url in route handlers ([#182](https://github.com/aynaash/NextDeploy/issues/182)) ([e93e559](https://github.com/aynaash/NextDeploy/commit/e93e559afdd607d873818e55e4c82c6d3f415553)), refs [#164](https://github.com/aynaash/NextDeploy/issues/164)
* **nextserver:** stop a public file's stream when the client disconnects ([#155](https://github.com/aynaash/NextDeploy/issues/155)) ([ab3d760](https://github.com/aynaash/NextDeploy/commit/ab3d76084f53800860fc737168743d220c1c9321))
* **packaging:** follow pnpm symlinks in the Lambda zip, bounded to the build ([#184](https://github.com/aynaash/NextDeploy/issues/184)) ([9a0d708](https://github.com/aynaash/NextDeploy/commit/9a0d708906004389642daa25276338fd969fa107))

## [3.1.0](https://github.com/aynaash/NextDeploy/compare/v3.0.0...v3.1.0) (2026-12-13)


### Features

* **frontend:** test dashboard with Better Auth and a two-answer AI ([#150](https://github.com/aynaash/NextDeploy/issues/150)) ([400332c](https://github.com/aynaash/NextDeploy/commit/400332c350021bdd8aa86b31f00526a60c977bb8))
* **vps:** one origin for SSH keys on a laptop and in your own CI ([#151](https://github.com/aynaash/NextDeploy/issues/151)) ([2312324](https://github.com/aynaash/NextDeploy/commit/23123249feb4ab8148d78a96a06341eacecf2382))


### Bug Fixes

* **mcp:** refuse production changes when the client cannot ask the user ([#153](https://github.com/aynaash/NextDeploy/issues/153)) ([6a31a9d](https://github.com/aynaash/NextDeploy/commit/6a31a9d6486a5f0a3f623f9f47f8d9e39165b101))
* **smoke:** don't probe the cron and queue trigger routes ([#149](https://github.com/aynaash/NextDeploy/issues/149)) ([486bb30](https://github.com/aynaash/NextDeploy/commit/486bb30d8ccb7f3138b8f15a256e09aefe3847e0))

## [3.0.0](https://github.com/aynaash/NextDeploy/compare/v2.1.1...v3.0.0) (2026-12-12)


### Features

* **cli:** add `nextdeploy doctor` to find and fix outdated version pins ([#122](https://github.com/aynaash/NextDeploy/issues/122)) ([0bedb28](https://github.com/aynaash/NextDeploy/commit/0bedb28253bd81fa1e26e7c056316d22aae8d3ad))
* ship one app to several servers, and harden single-server VPS deploys ([#124](https://github.com/aynaash/NextDeploy/issues/124)) ([bc8d5e2](https://github.com/aynaash/NextDeploy/commit/bc8d5e2d7d2537090b4e4e43d490b486f56b7aba))
* **ship:** check credentials and secrets before the build ([#121](https://github.com/aynaash/NextDeploy/issues/121)) ([365ba53](https://github.com/aynaash/NextDeploy/commit/365ba53254f218cfd368d4cd3dc42c797b3ab382))
* **ship:** repeat the run's warnings at the end ([#120](https://github.com/aynaash/NextDeploy/issues/120)) ([4915b70](https://github.com/aynaash/NextDeploy/commit/4915b7085dc64dbe365e60fe564351ed3c731bef))


### Bug Fixes

* **cloudflare:** enable workers.dev when workers_dev is unset ([#127](https://github.com/aynaash/NextDeploy/issues/127)) ([7cedfad](https://github.com/aynaash/NextDeploy/commit/7cedfadb76ada9ae6c8e301aa35aeb3e6957e02e))
* **cloudflare:** skip the Lambda zip, group stub warnings, explain a denied cache purge ([#118](https://github.com/aynaash/NextDeploy/issues/118)) ([9e73f21](https://github.com/aynaash/NextDeploy/commit/9e73f21d658a0ccb47955649e321785dc3804c1b))
* **cloudflare:** warn when a Worker secret holds the deploy token ([#123](https://github.com/aynaash/NextDeploy/issues/123)) ([40bb50e](https://github.com/aynaash/NextDeploy/commit/40bb50e97e29dbf7f47a6c64d2dcfd0b18f25a49))
* concept-mining audit fixes (B-1 to B-17), benchmarks and fuzzing ([#126](https://github.com/aynaash/NextDeploy/issues/126)) ([093003d](https://github.com/aynaash/NextDeploy/commit/093003d9fa22fcfcd8d6e5ba6257c9f58c1587b4))
* **daemon:** stop commands for one app acting on another whose name extends it ([#141](https://github.com/aynaash/NextDeploy/issues/141)) ([75b7d5f](https://github.com/aynaash/NextDeploy/commit/75b7d5f1efc98c5e88b06d58e34d25a62f141503))
* first-run config, installer checksums, cross-app unit cleanup, Go 1.27.5 ([#129](https://github.com/aynaash/NextDeploy/issues/129)) ([c9b89ad](https://github.com/aynaash/NextDeploy/commit/c9b89ad67bc0f5d501cbe181c61202313a03a516))
* **hooks:** stop pre-commit exiting silently on untagged Go packages ([#128](https://github.com/aynaash/NextDeploy/issues/128)) ([10d1882](https://github.com/aynaash/NextDeploy/commit/10d1882f99c3b427e63a931a604c7604970453f2))
* **scaffold:** start new apps on Next.js 16 and Node 26 ([#117](https://github.com/aynaash/NextDeploy/issues/117)) ([d34ae75](https://github.com/aynaash/NextDeploy/commit/d34ae75be4daec963ba127766cdd077005884d0d))
* **secrets:** make secrets.doppler.include add to the default set ([#119](https://github.com/aynaash/NextDeploy/issues/119)) ([c7e5ded](https://github.com/aynaash/NextDeploy/commit/c7e5ded6f9a6110a03e588ddb87231ba333ac717))

## [2.1.1](https://github.com/aynaash/NextDeploy/compare/v2.1.0...v2.1.1) (2026-12-09)


### Bug Fixes

* clear open security alerts and record [#98](https://github.com/aynaash/NextDeploy/issues/98) in the changelog ([#114](https://github.com/aynaash/NextDeploy/issues/114)) ([124cc3c](https://github.com/aynaash/NextDeploy/commit/124cc3c4150802c89465a90eace149f21fded433))
* **daemon:** refresh every fail2ban file prepare owns on re-run ([#115](https://github.com/aynaash/NextDeploy/issues/115)) ([bdeb0ad](https://github.com/aynaash/NextDeploy/commit/bdeb0ad51b772c71bb3146e921ece4eda8e2a376))
* **deps:** apply open Renovate updates and enable gomodTidy ([#108](https://github.com/aynaash/NextDeploy/issues/108)) ([c9dd240](https://github.com/aynaash/NextDeploy/commit/c9dd2402e2eb5f1447af7b598193cbd3523bf371))

## [2.1.0](https://github.com/aynaash/NextDeploy/compare/v2.0.2...v2.1.0) (2026-12-08)


### Features

* **secrets:** keep deploy credentials out of the runtime by default; `secrets.doppler.include` / `exclude` choose which Doppler keys are pushed ([#98](https://github.com/aynaash/NextDeploy/issues/98)) ([fd52b89](https://github.com/aynaash/NextDeploy/commit/fd52b89))

### Bug Fixes

* harden the Cloudflare runtime and the VPS and AWS deploy targets: auth bypasses in the Worker guard, Turbopack middleware that never ran, public files and the Pages Router runtime on Workers, root escalation through symlinks on VPS, a CVE gate for VPS and AWS, scoped AWS IAM and a protected Lambda origin ([#98](https://github.com/aynaash/NextDeploy/issues/98)) ([fd52b89](https://github.com/aynaash/NextDeploy/commit/fd52b89))
* harden VPS Doppler upgrade, multi-app Caddy proxy scope, AWS imgopt SVG headers, and IAM secret ARN ([#104](https://github.com/aynaash/NextDeploy/issues/104)) ([37b5445](https://github.com/aynaash/NextDeploy/commit/37b5445d2d8f59350e1a37c01c1387e04f47112e))

### Behaviour changes in #98

* Next.js releases with a published remote code execution advisory (16.0.x among them) are refused on every target; upgrade to 16.4.1 or later.
* VPS: sites behind Cloudflare need `app.behind_cloudflare: true`; HSTS `includeSubDomains` and `preload` are opt-in through `app.hsts`.
* AWS: each app and environment gets its own IAM role, a private `-deploys-` bucket and its own revalidation queue; the old shared role and queue are left in place.
* Doppler: deploy credentials and `NEXT_PUBLIC_*` are no longer pushed as runtime secrets; list a key by its exact name in `secrets.doppler.include` if the app reads it at runtime.

## [2.0.2](https://github.com/aynaash/NextDeploy/compare/v2.0.1...v2.0.2) (2026-12-07)


### Bug Fixes

* **cloudflare:** router layer, monorepo standalone layout, cache revival; keep .env out of Lambda zip ([#95](https://github.com/aynaash/NextDeploy/issues/95)) ([9636e28](https://github.com/aynaash/NextDeploy/commit/9636e28f5c3b250702dfa3ba293aedeedff6deab))

## [2.0.1](https://github.com/aynaash/NextDeploy/compare/v2.0.0...v2.0.1) (2026-12-06)


### Bug Fixes

* **cicd:** golden workflow tests no longer break on every release ([#92](https://github.com/aynaash/NextDeploy/issues/92)) ([c066cff](https://github.com/aynaash/NextDeploy/commit/c066cffccdc312d91529f8528103c4aff4646ddb))

## [2.0.0](https://github.com/aynaash/NextDeploy/compare/v1.3.0...v2.0.0) (2026-12-06)


### Features

* **ci:** generate-ci makes a simpler GitLab pipeline for single-target projects ([692c8ad](https://github.com/aynaash/NextDeploy/commit/692c8addaee2b383509500aae921ff09fed8dd46))
* deploys print OUTDATED warnings for an older Lambda runtime or Worker compatibility_date, and DEPRECATED for unsupported runtimes ([a29187e](https://github.com/aynaash/NextDeploy/commit/a29187ea338953286e2f8e556bfa59ebdef2f42c))
* **frontend:** 3-minute intro in the hero, self-hosted clips on /videos ([692c8ad](https://github.com/aynaash/NextDeploy/commit/692c8addaee2b383509500aae921ff09fed8dd46))
* the Go module path is github.com/aynaash/nextdeploy/v2; install with go install github.com/aynaash/nextdeploy/v2/cli@latest ([692c8ad](https://github.com/aynaash/NextDeploy/commit/692c8addaee2b383509500aae921ff09fed8dd46))


### Bug Fixes

* **actions:** a form field like $ACTION_ARG_4294967294 no longer exhausts the isolate's memory; out-of-range bound args are a 400 ([a29187e](https://github.com/aynaash/NextDeploy/commit/a29187ea338953286e2f8e556bfa59ebdef2f42c))
* **actions:** a revalidated path with control or non-ASCII characters no longer turns a completed action into a 500 ([a29187e](https://github.com/aynaash/NextDeploy/commit/a29187ea338953286e2f8e556bfa59ebdef2f42c))
* **actions:** form field names and action ids that match Object.prototype members (constructor, __proto__, toString) are plain fields and unknown actions (404), not prototype lookups ([a29187e](https://github.com/aynaash/NextDeploy/commit/a29187ea338953286e2f8e556bfa59ebdef2f42c))
* **aws:** default Lambda runtime is nodejs26.x; nodejs20.x has been deprecated by AWS since 2026-04-30 ([a29187e](https://github.com/aynaash/NextDeploy/commit/a29187ea338953286e2f8e556bfa59ebdef2f42c))
* **aws:** destroying an app whose S3 bucket is already gone notes it as not found instead of warning that deletion failed ([692c8ad](https://github.com/aynaash/NextDeploy/commit/692c8addaee2b383509500aae921ff09fed8dd46))
* **aws:** pass the app's custom domain to the Lambda bridge, so Next builds absolute URLs on the public host, not the Function URL ([a29187e](https://github.com/aynaash/NextDeploy/commit/a29187ea338953286e2f8e556bfa59ebdef2f42c))
* **aws:** redeploys now apply serverless.runtime to existing Lambda functions (only creation set it before) ([a29187e](https://github.com/aynaash/NextDeploy/commit/a29187ea338953286e2f8e556bfa59ebdef2f42c))
* **bridge:** /_nextdeploy/revalidate now requires Authorization: Bearer &lt;ND_REVALIDATION_SECRET&gt; and is disabled (403) until that secret exists; it was open to anyone ([a29187e](https://github.com/aynaash/NextDeploy/commit/a29187ea338953286e2f8e556bfa59ebdef2f42c))
* **bridge:** Function URL request cookies reach the app (event.cookies became a Cookie header); Set-Cookie goes to cookies / multiValueHeaders ([a29187e](https://github.com/aynaash/NextDeploy/commit/a29187ea338953286e2f8e556bfa59ebdef2f42c))
* **bridge:** honours PARAMETERS_SECRETS_EXTENSION_HTTP_PORT; x-forwarded-port is 443 and x-forwarded-proto is https; API Gateway REST query strings are forwarded ([a29187e](https://github.com/aynaash/NextDeploy/commit/a29187ea338953286e2f8e556bfa59ebdef2f42c))
* **bridge:** Host comes from the configured domain, not the client's Origin or X-Forwarded-Host, closing a Server Action CSRF bypass and cache Host poisoning ([a29187e](https://github.com/aynaash/NextDeploy/commit/a29187ea338953286e2f8e556bfa59ebdef2f42c))
* **bridge:** if server.js crashes or fails to start, the sandbox exits so Lambda replaces it (every later request used to fail) ([a29187e](https://github.com/aynaash/NextDeploy/commit/a29187ea338953286e2f8e556bfa59ebdef2f42c))
* **bridge:** readiness probe has a hard 10s deadline, and a response cut off mid-body fails instead of hanging the invocation until timeout ([a29187e](https://github.com/aynaash/NextDeploy/commit/a29187ea338953286e2f8e556bfa59ebdef2f42c))
* **bridge:** revalidation messages include MessageGroupId, so the FIFO queue accepts them (every send failed before) ([a29187e](https://github.com/aynaash/NextDeploy/commit/a29187ea338953286e2f8e556bfa59ebdef2f42c))
* **bridge:** secret values never reach logs through spawn errors; non-object secret blobs are rejected; multi-byte UTF-8 secrets decode correctly; extension HTTP errors are reported by status ([a29187e](https://github.com/aynaash/NextDeploy/commit/a29187ea338953286e2f8e556bfa59ebdef2f42c))
* **build:** a static asset directory that cannot be read now fails the deploy instead of uploading only some assets ([692c8ad](https://github.com/aynaash/NextDeploy/commit/692c8addaee2b383509500aae921ff09fed8dd46))
* **build:** compiled Cloudflare outputs and .nextdeploy/trace files are written 0600 (directories 0750) ([692c8ad](https://github.com/aynaash/NextDeploy/commit/692c8addaee2b383509500aae921ff09fed8dd46))
* **cache:** per-isolate cache state is bounded; unstable_cache keys include the function (getUsers could return getPosts' data), hits are copies, long keys no longer break KV, non-serializable results are returned uncached ([a29187e](https://github.com/aynaash/NextDeploy/commit/a29187ea338953286e2f8e556bfa59ebdef2f42c))
* **cache:** tagged ISR routes no longer re-render on every request after any revalidateTag; tag invalidation no longer expires after 60 s ([a29187e](https://github.com/aynaash/NextDeploy/commit/a29187ea338953286e2f8e556bfa59ebdef2f42c))
* **cloudflare:** Ctrl-C and deploy timeouts cancel live Cloudflare lookups and the doppler secrets subprocess ([692c8ad](https://github.com/aynaash/NextDeploy/commit/692c8addaee2b383509500aae921ff09fed8dd46))
* **cloudflare:** default compatibility_date is 2026-12-01, and the nodejs_compat flag is no longer required from 2026-08-04 ([a29187e](https://github.com/aynaash/NextDeploy/commit/a29187ea338953286e2f8e556bfa59ebdef2f42c))
* **cloudflare:** nextdeploy init writes compatibility_date 2026-12-01; it wrote 2025-04-01, which has no node:fs or node:http ([a29187e](https://github.com/aynaash/NextDeploy/commit/a29187ea338953286e2f8e556bfa59ebdef2f42c))
* **cloudflare:** remote log queries return NDJSON write errors instead of dropping them ([692c8ad](https://github.com/aynaash/NextDeploy/commit/692c8addaee2b383509500aae921ff09fed8dd46))
* **cloudflare:** serve R2 media with byte ranges and correct content types ([692c8ad](https://github.com/aynaash/NextDeploy/commit/692c8addaee2b383509500aae921ff09fed8dd46))
* **config:** unknown keys under app.domain in nextdeploy.yml are now rejected with the key named, instead of silently ignored ([692c8ad](https://github.com/aynaash/NextDeploy/commit/692c8addaee2b383509500aae921ff09fed8dd46))
* **daemon:** a permission or I/O error no longer counts as "no release", so the sidecar restore and the shared-static sync that prevents ChunkLoadError are no longer skipped silently ([692c8ad](https://github.com/aynaash/NextDeploy/commit/692c8addaee2b383509500aae921ff09fed8dd46))
* **daemon:** restartDaemon on a systemd server no longer kills the daemon for good; it asks systemd to restart the unit ([692c8ad](https://github.com/aynaash/NextDeploy/commit/692c8addaee2b383509500aae921ff09fed8dd46))
* **daemon:** the client TLS dial no longer panics on a failed connection ([692c8ad](https://github.com/aynaash/NextDeploy/commit/692c8addaee2b383509500aae921ff09fed8dd46))
* **daemon:** the image sidecar SSRF check also refuses 0.0.0.0/8 and IPv4-mapped IPv6 addresses ([692c8ad](https://github.com/aynaash/NextDeploy/commit/692c8addaee2b383509500aae921ff09fed8dd46))
* **daemon:** the socket server counts each command once and stops accepting when closed; the daemon lock is held for the daemon's whole lifetime ([692c8ad](https://github.com/aynaash/NextDeploy/commit/692c8addaee2b383509500aae921ff09fed8dd46))
* **docs:** the docs page's go install command used the wrong letter case (github.com/aynaash/NextDeploy) and failed; it now uses the lowercase /v2 path ([692c8ad](https://github.com/aynaash/NextDeploy/commit/692c8addaee2b383509500aae921ff09fed8dd46))
* **guard:** a malformed CIDR such as "10.0.0.0/" no longer opens the allowlist to every IPv4 client ([a29187e](https://github.com/aynaash/NextDeploy/commit/a29187ea338953286e2f8e556bfa59ebdef2f42c))
* **guard:** a non-string auth secret fails closed instead of signing with "[object Object]"; IPv6 clients are rate-limited per /64 ([a29187e](https://github.com/aynaash/NextDeploy/commit/a29187ea338953286e2f8e556bfa59ebdef2f42c))
* **guard:** auth and rate limits apply to every route a request can resolve to: trailing slash, percent-encoded paths, /_next/data/&lt;build&gt;/&lt;page&gt;.json and local /_next/image targets bypassed protected paths ([a29187e](https://github.com/aynaash/NextDeploy/commit/a29187ea338953286e2f8e556bfa59ebdef2f42c))
* **guard:** IPv4-mapped IPv6 (::ffff:10.1.2.3) matches IPv4 rules; addresses are canonicalised before matching ([a29187e](https://github.com/aynaash/NextDeploy/commit/a29187ea338953286e2f8e556bfa59ebdef2f42c))
* **guard:** path patterns use a linear matcher; a crafted path could burn the whole CPU limit (about 27 s for one 200-segment path, measured on the old code) ([a29187e](https://github.com/aynaash/NextDeploy/commit/a29187ea338953286e2f8e556bfa59ebdef2f42c))
* **guard:** with trust_forwarded_for, the client IP is the right-most X-Forwarded-For entry (the left-most is client-controlled) ([a29187e](https://github.com/aynaash/NextDeploy/commit/a29187ea338953286e2f8e556bfa59ebdef2f42c))
* **image:** redirects are followed by hand and re-checked, closing an SSRF to 169.254.169.254 via an allowlisted host; IPv4-mapped, NAT64, link-local, ULA, CGNAT and other private forms are blocked ([a29187e](https://github.com/aynaash/NextDeploy/commit/a29187ea338953286e2f8e556bfa59ebdef2f42c))
* **image:** remotePatterns follow Next's matching; the output format is negotiated from Accept (browsers without AVIF got AVIF); the Images binding is called with valid options ([a29187e](https://github.com/aynaash/NextDeploy/commit/a29187ea338953286e2f8e556bfa59ebdef2f42c))
* **image:** same-origin images work when the app runs on localhost (nextdeploy dev); upstream 304s are 502 instead of a crash; Wasm-path bodies are capped at 50 MB ([a29187e](https://github.com/aynaash/NextDeploy/commit/a29187ea338953286e2f8e556bfa59ebdef2f42c))
* **image:** upstream HTML and SVG are refused, responses are sandboxed with only image headers, so an allowlisted host can no longer serve script on the app's origin ([a29187e](https://github.com/aynaash/NextDeploy/commit/a29187ea338953286e2f8e556bfa59ebdef2f42c))
* **imgopt:** the image optimizer refuses images on private, loopback, link-local and 0.0.0.0/8 addresses (SSRF); serve images from a public origin ([692c8ad](https://github.com/aynaash/NextDeploy/commit/692c8addaee2b383509500aae921ff09fed8dd46))
* **logs:** when the native Cloudflare tail can't connect (bad token, unknown worker, no tail permission), logs falls back to wrangler instead of retrying forever ([692c8ad](https://github.com/aynaash/NextDeploy/commit/692c8addaee2b383509500aae921ff09fed8dd46))
* **nextcore:** middleware and proxy matchers written as objects ({ source, has, missing }) are no longer silently dropped from the build metadata ([692c8ad](https://github.com/aynaash/NextDeploy/commit/692c8addaee2b383509500aae921ff09fed8dd46))
* **nextserver:** revalidateTag and revalidatePath invalidate APP_PAGE, APP_ROUTE and PAGES entries (their tags live in x-next-cache-tags), and an invalidated entry no longer rolls back to the build-time HTML ([a29187e](https://github.com/aynaash/NextDeploy/commit/a29187ea338953286e2f8e556bfa59ebdef2f42c))
* **nextserver:** streamed responses honour backpressure and emit drain in workerd, so a slow client no longer stalls them; an invalid header or status returns a 500 instead of hanging; res.destroyed is set ([a29187e](https://github.com/aynaash/NextDeploy/commit/a29187ea338953286e2f8e556bfa59ebdef2f42c))
* **nextserver:** the 16 MiB in-memory cache bound counts every entry kind, and the local tag map is capped ([a29187e](https://github.com/aynaash/NextDeploy/commit/a29187ea338953286e2f8e556bfa59ebdef2f42c))
* **nextserver:** the build-time fallback matches Next 16.4's /route-cache/ keys; APP_ROUTE and IMAGE bodies survive a cold-isolate read; Next 16's cacheControl is stored ([a29187e](https://github.com/aynaash/NextDeploy/commit/a29187ea338953286e2f8e556bfa59ebdef2f42c))
* **nextserver:** the VFS fs shim decodes base64/hex/latin1, resolves dependency package.json files, decodes file: URLs, and createReadStream behaves like Node (async ENOENT, byte stream, start/end/encoding) ([a29187e](https://github.com/aynaash/NextDeploy/commit/a29187ea338953286e2f8e556bfa59ebdef2f42c))
* **packaging:** the Lambda zip warning names the path that stopped the walk and why ([692c8ad](https://github.com/aynaash/NextDeploy/commit/692c8addaee2b383509500aae921ff09fed8dd46))
* **prepare:** server prepare steps time out (package installs after 30 minutes) and stop with SIGTERM and a 30s grace instead of hanging ([692c8ad](https://github.com/aynaash/NextDeploy/commit/692c8addaee2b383509500aae921ff09fed8dd46))
* **rsc:** redirect() with a status Response.redirect rejects falls back to 307 instead of a 500; script URLs and the nonce are HTML-escaped ([a29187e](https://github.com/aynaash/NextDeploy/commit/a29187ea338953286e2f8e556bfa59ebdef2f42c))
* **runtime:** a proxy block owns its matchers; cache-index init failures return a 500 instead of rejecting the request ([a29187e](https://github.com/aynaash/NextDeploy/commit/a29187ea338953286e2f8e556bfa59ebdef2f42c))
* **runtime:** a request's write to the __cloudflare-context__ global no longer leaks into other requests in the same isolate ([a29187e](https://github.com/aynaash/NextDeploy/commit/a29187ea338953286e2f8e556bfa59ebdef2f42c))
* **runtime:** after() accepts a promise and never throws into the request when waitUntil refuses ([a29187e](https://github.com/aynaash/NextDeploy/commit/a29187ea338953286e2f8e556bfa59ebdef2f42c))
* **runtime:** cookies() survives malformed %-escapes (it returned a 500), reads back this request's own set()/delete(), and accepts Next's object form set({name, value, ...}) with valid Expires and SameSite ([a29187e](https://github.com/aynaash/NextDeploy/commit/a29187ea338953286e2f8e556bfa59ebdef2f42c))
* **runtime:** metadata title templates insert titles containing $ verbatim, URL objects render, values with no text form are skipped ([a29187e](https://github.com/aynaash/NextDeploy/commit/a29187ea338953286e2f8e556bfa59ebdef2f42c))
* **runtime:** middleware matching no longer 500s on a malformed cookie escape, and a header condition without a key never matches ([a29187e](https://github.com/aynaash/NextDeploy/commit/a29187ea338953286e2f8e556bfa59ebdef2f42c))
* **runtime:** middleware returning NextResponse.next() continues to the page (it served an empty 200), and rewrite() is honoured ([a29187e](https://github.com/aynaash/NextDeploy/commit/a29187ea338953286e2f8e556bfa59ebdef2f42c))
* **runtime:** NextRequest.cookies keeps '=' in values (base64/JWT were truncated); NextResponse.redirect has mutable headers and honours init.status; the client IP is the first X-Forwarded-For entry ([a29187e](https://github.com/aynaash/NextDeploy/commit/a29187ea338953286e2f8e556bfa59ebdef2f42c))
* **runtime:** serverError returns the 500 even when the thrown value cannot be stringified ([a29187e](https://github.com/aynaash/NextDeploy/commit/a29187ea338953286e2f8e556bfa59ebdef2f42c))
* **runtime:** unpatchedSetImmediate schedules the callback, as Next calls it (it returned a function, so awaiting it never settled) ([a29187e](https://github.com/aynaash/NextDeploy/commit/a29187ea338953286e2f8e556bfa59ebdef2f42c))
* **secrets:** encrypting .env files works in project paths that contain glob characters such as app[1] ([692c8ad](https://github.com/aynaash/NextDeploy/commit/692c8addaee2b383509500aae921ff09fed8dd46))
* **security:** release extraction refuses tar entries that reach outside the destination through symlinks (affects the daemon, which extracts uploads as root) ([692c8ad](https://github.com/aynaash/NextDeploy/commit/692c8addaee2b383509500aae921ff09fed8dd46))
* **security:** the Hyperdrive change fingerprint, which covers the database password and is synced to R2, is now an argon2id hash instead of unsalted SHA-256; each Hyperdrive config is re-applied once on the first deploy after upgrading ([692c8ad](https://github.com/aynaash/NextDeploy/commit/692c8addaee2b383509500aae921ff09fed8dd46))
* **serve:** prerendered page HTML and RSC payloads of protected pages are not served through /public/ or as .rsc files, and _nextdeploy/ objects (incremental cache, deploy state) are never public ([a29187e](https://github.com/aynaash/NextDeploy/commit/a29187ea338953286e2f8e556bfa59ebdef2f42c))
* **server:** bracketed IPv6 server hosts work, SFTP downloads use the fast concurrent path again, and failed status probes show their cause ([692c8ad](https://github.com/aynaash/NextDeploy/commit/692c8addaee2b383509500aae921ff09fed8dd46))
* **serve:** traversal and dot segments never reach R2; a range on an object that shrank returns the full 200 instead of a mismatched 206 ([a29187e](https://github.com/aynaash/NextDeploy/commit/a29187ea338953286e2f8e556bfa59ebdef2f42c))
* **ssr:** a client disconnect or a failed render cancels both halves of the Flight stream instead of rendering and buffering for nobody ([a29187e](https://github.com/aynaash/NextDeploy/commit/a29187ea338953286e2f8e556bfa59ebdef2f42c))
* **ssr:** no NUL bytes after &lt;/html&gt; on pages with CSS or metadata, and no U+FFFD before the doctype when a multi-byte character is split ([a29187e](https://github.com/aynaash/NextDeploy/commit/a29187ea338953286e2f8e556bfa59ebdef2f42c))
* **traffic:** following a log surfaces permission errors instead of reading a stale handle forever, and report write errors are returned ([692c8ad](https://github.com/aynaash/NextDeploy/commit/692c8addaee2b383509500aae921ff09fed8dd46))


### Code Refactoring

* Go API cleanup for code importing nextdeploy/shared: shared/utils is now shared/releasepack, many functions take a context or a pointer, GenerateCaddyfile takes *SiteSpec, SetSecret is split into SetSecret/SetEncryptedSecret, CloudFrontId/KmsKeyId are now CloudFrontID/KMSKeyID (YAML keys unchanged) ([692c8ad](https://github.com/aynaash/NextDeploy/commit/692c8addaee2b383509500aae921ff09fed8dd46))

## [1.3.0](https://github.com/aynaash/NextDeploy/compare/v1.2.1...v1.3.0) (2026-12-01)


### Features

* **agent:** MCP server rework with nine real-CLI deploy tools and Claude Code init, ship --json report with build diagnostics and URLs, status --json live health probe, quiet MCP/--json output, and nextjs-deploy agent skill ([b3be336](https://github.com/aynaash/NextDeploy/commit/b3be3361e9631f59bfb6e8fa4b1a125eb3f342f8))
* **build:** structured Next.js build diagnostics (parsed BuildError with file/line/kind/fix for Turbopack and webpack) and agent evals, plus optional public/, no-git-commit error, ServerActions manifest marking, and stderr config messages ([77aa050](https://github.com/aynaash/NextDeploy/commit/77aa0508238e5ef1b87e31866c965396d65e3fb0))
* **ci:** generate target-specific workflows in generate-ci ([#80](https://github.com/aynaash/NextDeploy/issues/80)) ([0415f6d](https://github.com/aynaash/NextDeploy/commit/0415f6d449975c8dd340e3a93c6606c14ab44ceb)), closes [#77](https://github.com/aynaash/NextDeploy/issues/77)
* **cli:** add nextdeploy security command; mark pflag as a direct dependency ([41479e6](https://github.com/aynaash/NextDeploy/commit/41479e6760ec22ba49bee740ae2762a232e4d98e))
* **cli:** add shared brand palette replacing hard-coded ANSI across output, with logger stderr, logs route quoting fix, takeover aliases, and visible-width badge padding ([e2ff0a5](https://github.com/aynaash/NextDeploy/commit/e2ff0a5dc124d8d76e936a7bab0b7a27e97fcd46))
* **prepare:** print exact steps to set up a deploy user on root-only servers ([#82](https://github.com/aynaash/NextDeploy/issues/82)) ([5d7c370](https://github.com/aynaash/NextDeploy/commit/5d7c370204b4c823dee40e89499f67bfe185c7f7))
* **site:** brand refresh with Peek mascot, amber/graphite palette, and Inter, including regenerated logos/icons/OG image, landing and docs restyle, and em-dash-free copy ([0038c6d](https://github.com/aynaash/NextDeploy/commit/0038c6de6edea217d328e4cf56e033fada697945))
* **site:** full-stack Cloudflare lab behind /app exercising every binding (D1 auth/notes, R2 uploads, Queues, Workers AI, cron), with migrations, bindings config, and env types ([6dff662](https://github.com/aynaash/NextDeploy/commit/6dff662ca8f17d4f7e7b951e363e8c636ec342df))
* **traffic:** visitor traffic analysis from Caddy access logs (humans vs verified/fake bots, countries, top paths, Go vs Node share) with shared/traffic parser, traffic and geoip commands, monthly DB refresh, Cloudflare proxy trust, and client_ip fail2ban keying ([79dd313](https://github.com/aynaash/NextDeploy/commit/79dd3130907964e7cdf214a0bf9a8a005187b2b1))


### Bug Fixes

* **ci:** commit missing shared/hostsec package ([#79](https://github.com/aynaash/NextDeploy/issues/79)) ([cbfa752](https://github.com/aynaash/NextDeploy/commit/cbfa752f8758172f15adfc0e4d7c4d75a24dbdf7))
* **cloudflare:** idempotent queue consumers (11004 updates in place) and quieter packaging, with temp-dir stripping, SSG/ISR-only prerender warnings, git-based .env ignore check, and Lambda-free log wording ([aecdd33](https://github.com/aynaash/NextDeploy/commit/aecdd33dfad8700da283d0b274ae87771e2e3f74))
* **cloudflare:** state safety, safe canary/promote/rollback, DNS and R2 safety, Turbopack upgrade notice ([#83](https://github.com/aynaash/NextDeploy/issues/83)) ([910bef7](https://github.com/aynaash/NextDeploy/commit/910bef72494e52a7ea2190cfe3c0c3591f9b482a))
* **lint:** resolve new lint findings in MCP server and ship report ([9067fc5](https://github.com/aynaash/NextDeploy/commit/9067fc5283a87793806da9ce6aed1045b6dd4e28))

## [1.2.1](https://github.com/aynaash/NextDeploy/compare/v1.2.0...v1.2.1) (2026-11-26)

### Bug Fixes

* **cloudflare:** resolve `workerd` `node:*` built-ins and VFS `fs`/`fs/promises` shims in Turbopack `Context.externalRequire` (`__ndDynRequire` / `builtin_registry.mjs`)
* **cloudflare:** package Next.js 16 prerendered `.segments/**/*.segment.rsc` files to R2, load `.meta` `segmentPaths` in `CloudflareCacheHandler`, round-trip `segmentData` `Map` + `rscData` `Buffer` across R2 JSON cache, and guard stale legacy `{}` entries

## [1.2.0](https://github.com/aynaash/NextDeploy/compare/v1.1.1...v1.2.0) (2026-11-26)

### Features

* **logs:** add `[APP]`, `[NEXTDEPLOY]`, and `[PLATFORM]` fault-ownership classification with plain-English causes and fix hints across live Cloudflare tail, historical telemetry, and VPS logs
* **logs:** add constant-memory streaming triage (`nextdeploy logs analyze <file>` / `logs --file`) for large or truncated Cloudflare JSON/NDJSON exports, correlating multi-fragment events by `requestId` with optional deduplicated NDJSON export (`--out`)
* **logs:** add Cloudflare Workers Observability historical queries (`nextdeploy logs --since 1h`) and filtering flags (`--errors`, `--owner`, `--raw`, `--json`, `--top`)

## [1.1.1](https://github.com/aynaash/NextDeploy/compare/v1.1.0...v1.1.1) (2026-11-26)

### Bug Fixes

* **security:** upgrade `github.com/gorilla/websocket` to `v1.5.4-0.20240701034025-d67f41855da4` to resolve `GO-2026-6278`

## [1.1.0](https://github.com/aynaash/NextDeploy/compare/v1.0.0...v1.1.0) (2026-11-26)

### Features

* **cloudflare:** add Next.js 16.4+ Workers `nextserver` support (`evalManifestFromRelativePath` + `handleMissing`, safe `fast-set-immediate.external.js` shim with `ImmediateTracker`, and `process.env.__NEXT_DEV_SERVER` dead-code elimination)
* **serverless:** modularize serverless adapters into dedicated `aws/`, `cloudflare/`, and `core/` packages
* **config:** add unified multi-server resolution (`server_resolve`) and credential store tests
* **frontend:** redesign responsive landing page, add interactive Atomic Cutover Explorer, and complete Google/GitHub SEO overhaul
* **docs:** add full-stack deployment Requirements guide (VPS, non-root `sudo` user, SSH `key_path`, DNS, Doppler/`.env` secrets sync) and Next.js 16.4+ Cloudflare troubleshooting docs

### Bug Fixes

* **cloudflare:** fix `looksLikeCloudflareAccountID` hex range check so `'9'`, `'a'`, and `'f'` characters are accepted
* **cloudflare:** fix Next.js 16.4.6 Worker `500` errors on `loadManifests` (`TypeError: l2 is not a function`) and `node:timers.setImmediate` read-only ESM namespace assignment
* **guard:** coalesce Cloudflare KV rate-limit writes (1.1s per key/isolate) and degrade gracefully on KV `429` errors
* **frontend:** fix `gray-matter` + `js-yaml@4` docs prerendering compatibility and eliminate CRITICAL/HIGH JS dependency CVEs

## [1.0.0](https://github.com/aynaash/NextDeploy/compare/v0.20.2...v1.0.0) (2026-11-23)

### 🎉 Milestone: Production Parity for VPS and Cloudflare Workers

This v1.0.0 milestone marks production readiness across both standalone self-hosted infrastructure (VPS multi-server clusters with Go sidecar) and edge serverless (Cloudflare Workers + R2 + KV + D1/Hyperdrive).

### Features

* **infrasniff:** complete enterprise Cloudflare Wrangler config sniffer:
  * Automatically parse `durable_objects` (both bindings object and array formats)
  * Parse and emit `migrations` (`new_sqlite_classes`, `new_classes`, `deleted_classes`)
  * Parse queue consumers with `dead_letter_queue` and batch tuning parameters
  * Parse `triggers.crons` and custom domain routes
  * Preserve explicit `compatibility_date` and `compatibility_flags` from Wrangler
  * Walk up parent directories to auto-discover root Wrangler configs from monorepo subprojects (`apps/web`)
  * Traverse `env.production` / `env.prod` to adopt production custom domains, crons, and resource overrides
* **init:** zero-prompt auto-init for existing Cloudflare projects:
  * Automatically detects monorepo Next.js versions (`apps/web`, `web`, `frontend`)
  * Automatically selects Cloudflare target and sniff mode when `wrangler.json`/`wrangler.toml` is present, bypassing interactive prompts and questionnaires
* **cloudflare:** end-to-end edge verification:
  * Resolved zone cache purge authorization and Doppler API token scope handling
  * Automated custom domain attachment (`nextdeploy.org`, `www.nextdeploy.org`)
  * Dynamic route handlers for `robots.txt` and `sitemap.xml`
* **docs:** comprehensive documentation site overhaul, CLI references, and architecture guides

### Bug Fixes

* **infrasniff:** prevent `json.Unmarshal` failures on untyped Wrangler v3 queue and route variations
* **init:** prevent fall-through to starter app scaffolding quiz when Next.js is installed in monorepo subdirectories

## [0.20.2](https://github.com/aynaash/NextDeploy/compare/v0.20.1...v0.20.2) (2026-11-21)


### Bug Fixes

* **cloudflare:** preview zone_settings TTL overrides in nextdeploy plan ([934d5bc](https://github.com/aynaash/NextDeploy/commit/934d5bc942ebf4196288d40ac403b34cf25ab146))

## [0.20.1](https://github.com/aynaash/NextDeploy/compare/v0.20.0...v0.20.1) (2026-11-20)


### Documentation

* build VitePress documentation site and GitHub Pages deployment workflow ([#63](https://github.com/aynaash/NextDeploy/issues/63)) ([dfc76ec](https://github.com/aynaash/NextDeploy/commit/dfc76ec3d9d6490c683d2462f03825b2f43dc11b))

## [0.20.0](https://github.com/aynaash/NextDeploy/compare/v0.19.1...v0.20.0) (2026-11-11)


### Features

* enhance serverless deployment packaging and improve error handling ([377d6ca](https://github.com/aynaash/NextDeploy/commit/377d6ca50650439ceb58baf40b9c6381fd7edcb7))
* improve serverless support and CLI commands ([cdf2e1c](https://github.com/aynaash/NextDeploy/commit/cdf2e1c0aac644b4bcea5ec07d32dabd38ab3872))
* improve serverless support and CLI commands ([8be42d2](https://github.com/aynaash/NextDeploy/commit/8be42d2e60b33d39bbc3e2cfe9404650c33f15e0))

## [0.19.1](https://github.com/aynaash/NextDeploy/compare/v0.19.0...v0.19.1) (2026-11-07)


### Bug Fixes

* **cloudflare:** preserve ASSETS binding when user declares non-colliding R2 buckets ([60b82b4](https://github.com/aynaash/NextDeploy/commit/60b82b4468a035ed16bf3d927bd107dfec4b7d36))

## [0.19.0](https://github.com/aynaash/NextDeploy/compare/v0.18.0...v0.19.0) (2026-11-07)


### Features

* **scaffold:** fullstack Next.js template scaffolding on init for Cloudflare, VPS, and AWS ([56c0fee](https://github.com/aynaash/NextDeploy/commit/56c0feeeb532de098da1724aa8fbe14313cb897f))

## [0.18.0](https://github.com/aynaash/NextDeploy/compare/v0.17.0...v0.18.0) (2026-11-07)


### Features

* **dev:** improve Air live-reloading, strip macOS metadata files, and document local workflow ([5f547dd](https://github.com/aynaash/NextDeploy/commit/5f547dd19b4eae29572ad3767c43ce521783dc34))


### Bug Fixes

* **nextcompile:** fallback to project root for RSC vendoring and emit stubs when skipped ([9a5734e](https://github.com/aynaash/NextDeploy/commit/9a5734e099c4f49bba221ff005000fb3f8f91087))

## [0.17.0](https://github.com/aynaash/NextDeploy/compare/v0.16.3...v0.17.0) (2026-11-07)


### Features

* add debug.log to Caddy logs, assetVersion to manifest, and Cloudflare remote state sync ([029427d](https://github.com/aynaash/NextDeploy/commit/029427df7e6a57cbe638cc273c043eb95fee961d))


### Bug Fixes

* **ci:** bump golangci-lint to v2.15.0 for Go 1.26 compatibility ([c1961ee](https://github.com/aynaash/NextDeploy/commit/c1961ee2d8a589bc0c23659ab895cdfd48a2f3f8))
* **ci:** use stable Go for govulncheck to avoid stdlib CVE failures ([190ae8a](https://github.com/aynaash/NextDeploy/commit/190ae8ad77190e271df22a65c26b24819ace2ce1))
* **serverless:** adopt Wrangler D1 migrations and handle token rotation in local state ([16484d8](https://github.com/aynaash/NextDeploy/commit/16484d87eb9d53ffb6bd5cbd00e692ef902e5705))

## [0.16.0](https://github.com/aynaash/NextDeploy/compare/v0.15.1...v0.16.0) (2026-11-02)

### ⚠ BREAKING CHANGES

* **prepare:** provision over static Go agent; fix deploy correctness (`prepare` uses Go agent by default; `app.name` restricted to `^[a-z0-9-]+$`).

### Features

* **cloudflare:** SSR runtime, resource adoption, named environments, and shared CI.
* **prepare:** provision Caddy, the daemon service, and Doppler in agent mode.

### Security & Bug Fixes

* **security:** resolve CodeQL SSRF vulnerability in `cmd/imgopt`.
* **security:** bump `golang.org/x/crypto` to v0.56.0, `google.golang.org/grpc` to v1.84.0, and `vitest` to v4.1.11.
* **cloudflare:** rollback now picks active version and purges cache.
* **prepare:** add caddy to nextdeploy group for static asset access.
* **ship:** point DNS guide at server IP address rather than config nickname.

### Performance Improvements

* **caddy:** serve static assets (`public/`) directly from Caddy instead of proxying to Node.

## [0.15.1](https://github.com/aynaash/NextDeploy/compare/v0.15.0...v0.15.1) (2026-07-03)


### Bug Fixes

* **cloudflare:** destroy actually tears everything down ([#43](https://github.com/aynaash/NextDeploy/issues/43)) ([84e0a73](https://github.com/aynaash/NextDeploy/commit/84e0a732e4cdc824de4b9e669bd3d0bbd0d08b78))

## [0.15.0](https://github.com/aynaash/NextDeploy/compare/v0.14.4...v0.15.0) (2026-07-03)


### Features

* **runtime:** execute Server Actions on Cloudflare ([#41](https://github.com/aynaash/NextDeploy/issues/41)) ([27d72db](https://github.com/aynaash/NextDeploy/commit/27d72db33444d64b3f8eb48483cea1de0a058af9))

## [0.14.4](https://github.com/aynaash/NextDeploy/compare/v0.14.3...v0.14.4) (2026-07-03)


### Bug Fixes

* **nextcompile:** parse real Next 14/15 server-action manifest shape ([#40](https://github.com/aynaash/NextDeploy/issues/40)) ([74013c5](https://github.com/aynaash/NextDeploy/commit/74013c595102ea2123837a4d659c66986d41905c))


### Documentation

* **cloudflare:** correct over-claim on client hydration ([#38](https://github.com/aynaash/NextDeploy/issues/38)) ([6d3fdaa](https://github.com/aynaash/NextDeploy/commit/6d3fdaa4e5a50b4549cc4ddcf2cedacc58fff36c))

## [0.14.3](https://github.com/aynaash/NextDeploy/compare/v0.14.2...v0.14.3) (2026-07-03)


### Bug Fixes

* harden Cloudflare deploy pipeline (+ Go modernization & test coverage) ([#36](https://github.com/aynaash/NextDeploy/issues/36)) ([5904aa8](https://github.com/aynaash/NextDeploy/commit/5904aa85cec7b088ff23189f5cdc52107c7d7f31))

## [0.14.2](https://github.com/aynaash/NextDeploy/compare/v0.14.1...v0.14.2) (2026-06-15)


### Bug Fixes

* **nextcompile:** URL-decode R2 asset keys (fixes ChunkLoadError) ([#34](https://github.com/aynaash/NextDeploy/issues/34)) ([35d7c3b](https://github.com/aynaash/NextDeploy/commit/35d7c3b67086409125a93aaaed0188e8c8d4dcaa))

## [0.14.1](https://github.com/aynaash/NextDeploy/compare/v0.14.0...v0.14.1) (2026-06-15)


### Bug Fixes

* **nextcompile:** wire Next 15 .js client-reference-manifests ([#30](https://github.com/aynaash/NextDeploy/issues/30)) ([251a86b](https://github.com/aynaash/NextDeploy/commit/251a86bdafb6f911750a7558562bf23f43e19837))


### Documentation

* **cloudflare:** mark client-component hydration resolved ([#32](https://github.com/aynaash/NextDeploy/issues/32)) ([aac13fb](https://github.com/aynaash/NextDeploy/commit/aac13fbbe0ff8dafd65db21035e6cdcc5f9f3b70))

## [0.14.0](https://github.com/aynaash/NextDeploy/compare/v0.13.1...v0.14.0) (2026-06-15)


### Features

* **mage:** add dogfood target to ship a real app with the local build ([#24](https://github.com/aynaash/NextDeploy/issues/24)) ([ef01eed](https://github.com/aynaash/NextDeploy/commit/ef01eed76ecd53d1576ed0f0bbaf296f37105fef))
* **ship:** auto-provision declared CF resources before deploying ([#27](https://github.com/aynaash/NextDeploy/issues/27)) ([807f3cc](https://github.com/aynaash/NextDeploy/commit/807f3cc58f0f43d6c0988538e687be2fd59e2cca))


### Bug Fixes

* **archive:** stop rejecting Next.js catch-all routes on extract ([#23](https://github.com/aynaash/NextDeploy/issues/23)) ([3c279fe](https://github.com/aynaash/NextDeploy/commit/3c279fe926b1039814fc5a85c53a8c6e0df7e587))
* **cloudflare:** externalize critters / AMP / react-dom server.edge ([#26](https://github.com/aynaash/NextDeploy/issues/26)) ([6ac6433](https://github.com/aynaash/NextDeploy/commit/6ac6433e243672af10ff74fbaaca0e9361d70153))
* **cloudflare:** override existing origin when attaching custom domain ([#28](https://github.com/aynaash/NextDeploy/issues/28)) ([ee88aea](https://github.com/aynaash/NextDeploy/commit/ee88aea57cbdbe168f2f23b43551ff51ef88b609))


### Documentation

* **cloudflare:** document App Router runtime limitations ([#29](https://github.com/aynaash/NextDeploy/issues/29)) ([4d87f85](https://github.com/aynaash/NextDeploy/commit/4d87f85943adbaed959b4cfe0024735cf3d5f40e))

## [0.13.1](https://github.com/aynaash/NextDeploy/compare/v0.13.0...v0.13.1) (2026-06-15)


### Bug Fixes

* **updater:** let download retries recover from a partial file ([#21](https://github.com/aynaash/NextDeploy/issues/21)) ([85950fc](https://github.com/aynaash/NextDeploy/commit/85950fcfb29f4476d8e4e34f35b11cdaf5a8fef1))

## [0.13.0](https://github.com/aynaash/NextDeploy/compare/v0.12.2...v0.13.0) (2026-06-15)


### Features

* **telemetry:** anonymous, signed "apps shipped" counter ([#18](https://github.com/aynaash/NextDeploy/issues/18)) ([4622e63](https://github.com/aynaash/NextDeploy/commit/4622e630bfde1168ea5a94d6147ce4065db234aa))

## [0.12.2](https://github.com/aynaash/NextDeploy/compare/v0.12.1...v0.12.2) (2026-06-15)


### Bug Fixes

* **cloudflare:** sanitize R2 bucket and Worker names to lowercase ([#17](https://github.com/aynaash/NextDeploy/issues/17)) ([b296c78](https://github.com/aynaash/NextDeploy/commit/b296c7855c9fb3348a795751f5244b68808fd9a8))
* **updater:** match GoReleaser's lowercase asset names ([#16](https://github.com/aynaash/NextDeploy/issues/16)) ([a80e3dc](https://github.com/aynaash/NextDeploy/commit/a80e3dca0c71c4fe1625563cec8ec3bea3e6d9eb))

## [0.12.1](https://github.com/aynaash/NextDeploy/compare/v0.12.0...v0.12.1) (2026-06-15)


### Bug Fixes

* **security:** resolve both open Dependabot alerts ([abed562](https://github.com/aynaash/NextDeploy/commit/abed562e8353dec4cf4d37594b00f1de5ef7c5b2))
* **security:** resolve both open Dependabot alerts ([a5a8f0f](https://github.com/aynaash/NextDeploy/commit/a5a8f0fe0c4861fe921e94029d0c26857dd3e5cb))

## v0.9.0 — Cloudflare deployment pipeline

A complete, turnkey Cloudflare Workers deployment pipeline: resource
provisioning, an edge protection guard, secure secrets handling, reconcile/apply,
an infra sniffer, and a deployment-infra scaffolder. NextDeploy stays a
**deployment pipeline** — it provisions and protects; it does not build your app.

### New capabilities (line by line)

#### D1 — provisioning + idempotent migrations
- `cli/internal/serverless/cloudflare_d1.go`
  - `ensureD1Database` — creates a D1 DB by name if absent; returns the UUID.
  - `findD1ID` — resolves a DB name → UUID via the list endpoint (exact match).
  - `applyD1Migrations` — applies `*.sql` from `migrations_dir` once each, in
    filename order, tracked in a `_nextdeploy_migrations` table (idempotent;
    survives DB recreation).
  - `d1Exec` / `d1Record` / `queryAppliedMigrations` — D1 `/query` helpers.
  - Pure helpers: `sortedMigrationFiles`, `pendingMigrations`,
    `parseAppliedMigrations`.
- `shared/config/types.go` — `CFD1Binding` (`id` | `ref`) + `CFD1Resource`
  (`name`, `migrations_dir`, `location_hint`).

#### KV — provisioning (backs the rate limiter)
- `cli/internal/serverless/cloudflare_kv.go`
  - `ensureKVNamespace` / `findKVNamespaceID` — create-by-title, idempotent.
- `shared/config/types.go` — `CFKVBinding.Ref` + `CFKVResource`. The protection
  rate-limiter's KV namespace now auto-provisions (no manual id).

#### Edge protection guard (proxy layer)
- `shared/protection/protection.go` — decoupled normalizer. `BuildRuntime`
  validates `CFProtection` and resolves defaults (login path auto-public,
  always-public `/_next/*`, dedup/sort, secure validation) → emits the JSON the
  runtime reads.
- `shared/nextcompile/runtime_src/guard.mjs` — the edge guard (runs before the
  app): IP allow/deny, **KV-backed per-IP rate limit**, **stateless HMAC
  session-cookie auth** (no DB round-trip → works with D1 *or* BYO Postgres).
  `runGuard` returns a `Response` to short-circuit (403/429/401/302) or null.
- `shared/nextcompile/protection.go` — `EmitProtectionConfig` writes
  `_nextdeploy/protection.json` (`null` when no protection).
- Wiring: `CompileOpts.Protection` (types.go), emitted in `compiler.go`,
  imported by `entry.go` (`worker_entry.mjs`), invoked first in `dispatcher.mjs`;
  `nextcompile_bridge.go` maps YAML → runtime. `globalThis.__nextdeployEnv`
  exposes bindings to user `proxy.ts`.
- `shared/config/types.go` — `CFProtection` / `CFAuth` / `CFRateLimit`.

#### Workers Logs (observability)
- `cli/internal/serverless/cloudflare_bindings.go` — `buildObservability`
  enables Workers Logs by default in the script metadata (invocation logs + head
  sampling, clamped 0..1). Config: `CFObservability`.

#### Secure vars & secrets
- `shared/secenv/secenv.go`
  - `Classify` — secure-by-default split: only `NEXT_PUBLIC_*` + an explicit
    allowlist are public vars; everything else is a secret.
  - `RegisterSecrets` — feeds `shared/sensitive` so secret values are scrubbed
    from logs.
  - `Preflight` / `PlaintextSecretWarnings` / `GitignoreCovered` — commit-safety
    (uncommitted `.env`, plaintext secrets) + Doppler / CF Secret Store nudge.
- `cli/internal/serverless/secrets_preflight.go` — gathers signals from cwd +
  config; wired into `deploy.go` (register + warn before any logging).
- `cli/internal/serverless/cloudflare_bindings.go` — **CF Secret Store** binding
  (`bindings.secrets_store`): reference a secret by `store_id`/`secret_name`; the
  value never enters yaml or the upload metadata.

#### Reconcile / recreate
- `cli/internal/serverless/cloudflare_apply.go` — `Apply` = Plan → provision all
  declared resources; recreates anything deleted out-of-band; stops on immutable
  drift.
- `cli/internal/serverless/cloudflare_plan.go` — `planD1`, `planKV` added.
- `cli/internal/serverless/cloudflare_resources.go` — provisions D1 + KV.
- `cli/cmd/apply.go` — `nextdeploy apply` (plan → confirm → reconcile; `--yes`).

#### Infra sniffer (use-my-existing-app path)
- `cli/internal/infrasniff/` — `Sniff` scans source heuristics **and** parses
  `wrangler.{jsonc,json,toml}` (authoritative bindings; JSONC comment/trailing-
  comma stripper) → detects D1/R2/KV/AI/Hyperdrive/Vectorize/Queue + secrets +
  auth, then renders a prefilled `nextdeploy.yml`.

#### Scaffolder (deployment infra, NOT an app)
- `cli/internal/scaffold/` — embeds a deployment-infra template: `nextdeploy.yml`
  (bindings/resources/protection/observability/secrets_store), `proxy.ts`
  placeholder, `lib/env.ts` binding accessor, `migrations/`, CI workflow, minimal
  `package.json` (no imposed auth/ORM). Pluggable DB: `d1` | `byo` (Hyperdrive).
  Never overwrites. Auth UI, password hashing, schema, and business logic are the
  user's — not generated.
- `cli/internal/initialcommand/init.go` — Cloudflare init offers
  **[scaffold infra | use my cwd app]**; the cwd path runs the sniffer.

### Tests
~110 Go tests + 26 `node --test` guard cases, all passing. SDK calls are
httptest-mocked; the runtime guard is node-tested. Test files (`*.test.mjs`) are
excluded from the shipped Worker runtime.

### Notes
- Cloudflare-only; the AWS subpackage refactor remains WIP and is unaffected.
- Scratch design notes live in `cf.md` / `proxy-fullstack-plan.md` (gitignored).
