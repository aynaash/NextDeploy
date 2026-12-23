---
title: Troubleshooting
lede: "Fixes for the build, Cloudflare API, DNS, SSH, runtime and Agent Trace problems people hit most often when deploying Next.js apps with NextDeploy."
status: ready
sourceRef: cli/internal/serverless/, shared/nextcompile/, cli/internal/dns/guide.go, shared/agenttrace/
related:
  - title: Limitations
    href: /docs/reference/limitations
  - title: FAQ
    href: /docs/reference/faq
  - title: Agent Trace Architecture
    href: /docs/agent-trace/architecture
---

## Known issues in v1.3.0

These are bugs in v1.3.0. Each one has a workaround here until the fix ships.

### `field provider not found in type config.Storage`
Any command fails with:

```text
Failed to load config: ⚠️ Invalid config format in nextdeploy.yml: yaml: unmarshal errors:
  line 90: field provider not found in type config.Storage
  line 92: field region not found in type config.Storage
```

- Cause: v1.3.0 is the first release that rejects keys it doesn't know. The `nextdeploy.yml` that `nextdeploy init` writes (and older copies of it) uses keys the config never had. Before v1.3.0 they were silently ignored.
- Fix: under `backup.storage`, rename `provider` to `type` and delete the `region` line. Nothing reads `region`.
  ```yaml
  backup:
    storage:
      type: s3
      bucket: nextdeploy-backups
  ```
- Serverless configs from `init` can also fail on `field isrRevalidation not found` and `field imageOptimization not found`. Rename them to `isr_revalidation` and `image_optimization`.

### AWS deploy fails with `failed to open lambda zip`
```text
failed to stage lambda zip in S3: failed to open lambda zip : open : no such file or directory
```

- Cause: a packaging bug in v1.3.0 skips the Lambda zip for AWS (and builds it for Cloudflare, which doesn't need it). Every AWS deploy hits this.
- Fix: deploy AWS apps with v1.2.2 until the fix ships:
  ```bash
  NEXTDEPLOY_VERSION=v1.2.2 curl -fsSL https://nextdeploy.org/install.sh | sh
  ```

### `The server's nextdeployd predates traffic`
`nextdeploy logs traffic` needs the v1.3.0 daemon on your server. Run `nextdeploy upgrade-daemon` from your project folder, then `sudo nextdeployd geoip update` on the server so countries show up. See [Who's visiting](/docs/operations/monitoring).

### `nextdeploy logs traffic --follow` keeps running on the server
After Ctrl-C, `nextdeployd traffic --follow` can stay running on the server. Stop it with:

```bash
ssh root@<server-ip> 'sudo pkill -f "nextdeployd traffic --follow"'
```

### Caddy trusts `X-Forwarded-For` from any Cloudflare IP
The `trusted_proxies` block that v1.3.0 adds to `/etc/caddy/Caddyfile` lets a Cloudflare Worker fake the visitor IP that your logs and fail2ban see. The next ship removes `X-Forwarded-For` from it. Set `app.behind_cloudflare: true` if your domain is proxied by Cloudflare, or the ship after that turns the Cloudflare trust off. See [Behind Cloudflare, or not](/docs/operations/monitoring).

### A `public/` file skips my proxy.ts or next.config headers
Fixed: Caddy only serves `public/` from disk when the build has no proxy/middleware and no next.config headers, redirects, rewrites, i18n or basePath. Re-ship to get the new Caddy block. See [What Caddy serves](/docs/vps/caddy).

### `curl: (56) The requested URL returned error: 404` right after a release
The installer fetched a release whose binaries were still uploading. Building and uploading takes about 10 minutes after a release appears on GitHub. Wait a few minutes and run the installer again.

---

## Cloudflare deploys

### `Error: KV PUT failed: 429 Too Many Requests` (`checkRateLimit`)
If your deployed Cloudflare Worker throws a `500 Internal Server Error` with:

```text
Error: KV PUT failed: 429 Too Many Requests
    at async checkRateLimit (worker.mjs:...)
    at async runGuard (worker.mjs:...)
```

- Cause: Workers KV allows only 1 `PUT` per second to the same key (and 1,000 `PUT`s/day on the Free plan). A Next.js page navigation sends the document request and several `<Link>` RSC prefetches in the same second, and they all write the same `rl:<ip>:<windowId>` rate-limit key.
- Fix 1: keep rate limiting off static and docs routes. In `nextdeploy.yml`, exclude marketing and docs routes and point `rate_limit.paths` at the sensitive routes only:
  ```yaml
  serverless:
    cloudflare:
      protection:
        enabled: true
        public_paths: ["/", "/docs", "/docs/*"]
        rate_limit:
          kv_binding: RATE_LIMIT
          requests_per_minute: 60
          paths: ["/api/*", "/app/*", "/login"]
  ```
- Fix 2: update or rebuild the NextDeploy binary. Current builds of `shared/nextcompile/runtime_src/guard.mjs` write `kv.put` at most once every `1,100ms` per key per isolate, run writes through `ctx.waitUntil(...)`, and catch KV `429` errors so requests don't fail with a 500. Rebuild your `nextdeploy` CLI binary (`nextdeploy update` or `go build`) and re-run `nextdeploy ship`.

### Next.js 16.4+ Worker 500: `TypeError: l2 is not a function` / `Cannot set property setImmediate`
If every route (`/`, `/docs`, `/api/health`) returns `HTTP 500 Internal Server Error` after you upgrade to Next.js `16.4+`, and the Cloudflare logs (`nextdeploy logs`) or local smoke tests show either:

```text
TypeError: l2 is not a function
    at r0.loadManifests (...)
```

or:

```text
Error: Failed to load external module next/dist/compiled/next-server/app-page-turbo.runtime.prod.js:
TypeError: Cannot set property setImmediate of #<Object> which has only a getter
```

- Cause:
  1. Next.js `16.4+` imports `evalManifestFromRelativePath` (and relies on `handleMissing` returning `undefined`) from `next/dist/server/load-manifest.external.js`. Older Worker shims only exported `evalManifest` and `loadManifestFromRelativePath`.
  2. Next.js `16.4+` runs `install()` at module load inside `next/dist/server/node-environment-extensions/fast-set-immediate.external.js`, which assigns `require("node:timers").setImmediate = patchedSetImmediate`. On Cloudflare Workers that throws, because esbuild's ESM namespace wrapper is read-only.
- Fix: update or rebuild the `nextdeploy` CLI binary (`nextdeploy update` or `go build -o ./bin/nextdeploy ./cli`) so `cli/internal/serverless/cloudflare/adapter/adapter.go` and `shared/nextcompile/runtime_src/next_shims/fast_set_immediate.mjs` include the updated `load-manifest.external.js` and `fast-set-immediate.external.js` shims, then re-run `nextdeploy ship`.

### `Error: Failed to load external module node:process: Dynamic require of "node:process" is not supported`
If markdown/MDX routes or Next.js 16 RSC `/_tree` segment prefetches (`GET /docs/...?_rsc=...`) return `HTTP 500` with:

```text
Error: Failed to load external module node:process: Error: Dynamic require of "node:process" is not supported
    at Context.externalRequire [as x] (worker.mjs:...)
```

- Cause: older adapter builds left `"process"` out of `nativeNodeModules`. esbuild then kept `require("node:process")` (used by libraries like `vfile`) external and emitted ESM `__require("node:process")`, which throws at runtime in `workerd`.
- Fix: update or rebuild the `nextdeploy` CLI binary (`nextdeploy update` or `go build -o ./bin/nextdeploy ./cli`) and re-run `nextdeploy ship`. `adapter.go` now maps `node:process` natively, and has a fallback so unlisted `require("node:...")` calls never emit `__require("node:...")`.

### `native Node addon "*.node" cannot run on Cloudflare Workers`
- Cause: a dependency imports a compiled C++ `.node` addon (for example native `bcrypt`, `better-sqlite3`, or a native image/crypto binding), which Cloudflare `workerd` can't run. NextDeploy rejects real `.node` binaries during bundling rather than upload a Worker that won't work.
- Fix: replace the package with a pure JS / WebAssembly / Web Crypto alternative (e.g. `bcryptjs` or Web Crypto `SubtleCrypto`, Cloudflare D1/Hyperdrive instead of native SQLite), or move the workload behind an external HTTP service.

### Inspecting `.nextdeploy-cf/_nextdeploy/compat-report.json`
Every Worker compile writes `<standalone>/.nextdeploy-cf/_nextdeploy/compat-report.json`, and keeps a copy at `.nextdeploy/compat-report.json` in your project: after `ship`, open that one, because `ship` builds from a temp copy of the standalone tree and deletes it. It lists the bundle SHA-256, raw and gzipped sizes, which Node built-ins are native and which are partial, any `stubbed_app_modules` (your code importing unsupported built-ins, with the files and the routes that load them), trimmed packages, and Free/Paid plan warnings. Look here first when something is unexpectedly stubbed or the bundle is too big.

### `purge_cache: 401 Unauthorized` (non-fatal)
The deploy worked, but your Cloudflare API token doesn't have the Zone → Cache Purge: Purge permission. Add it in the Cloudflare dashboard to turn on automatic edge cache purges.

### `duplicate Worker binding name`
An `.env` or Doppler secret key has the same name as a declared Cloudflare binding (e.g. `ASSETS`, `DB`, `RATE_LIMIT`). Rename the binding or remove the conflicting key from `.env`.

### `script size exceeds 10MB limit` (Worker script limit exceeded)
Cloudflare limits a compressed script to 10MB on the Paid plan (3MB on Free). NextDeploy already moves `.next/static` and `public/` to R2, but very large Node.js server dependencies can still push the bundle over.
- Fix 1: mark heavy server dependencies as external in `nextdeploy.yml`:
  ```yaml
  serverless:
    cloudflare:
      bundle:
        external:
          - "@aws-sdk/*"
          - "canvas"
  ```
- Fix 2: look at the standalone build output. Find the large modules in `.next/standalone/node_modules`, and make sure heavy development tools are in `devDependencies`, not `dependencies`.
- Fix 3: check that assets go to R2. `serverless.cloudflare.resources.r2` needs an `assets_bucket`, or static media ends up in the bundle.

### `could not locate next.js version in standalone tree`, or `engine=legacy` on a Turbopack app
- Cause: NextDeploy 2.0.1 and earlier expected `server.js` at the top of `.next/standalone`. A lockfile in a parent folder (a monorepo, or tooling at the repo root) makes Next.js nest the app at `.next/standalone/<folder>/server.js`, so the version and the Turbopack build weren't found.
- Fix: upgrade NextDeploy. It reads the nested location from `.next/required-server-files.json` and logs `Next.js traced from <dir> … so the app is at standalone/<folder>`. To keep the output flat instead, set `outputFileTracingRoot` in `next.config` to the folder that holds `nextdeploy.yml`.

### `the Next.js build belongs to a different directory than nextdeploy.yml`
- Cause: `.next` was built from another folder than the one holding `nextdeploy.yml`. NextDeploy treats the `nextdeploy.yml` folder as the project root and only deploys a build made there.
- Fix: move `nextdeploy.yml` next to `next.config` and run `nextdeploy` from that folder.

### `standalone output has no server.js where Next.js placed the app`
- Cause: `.next/required-server-files.json` says the app is nested (for example at `standalone/apps/web`), but `server.js` isn't there. The build is stale or incomplete.
- Fix: delete `.next` and run `nextdeploy ship` again so it rebuilds.

### Forcing or comparing Worker engines
To force the `nextserver` or `legacy` engine while debugging:

```bash
NEXTDEPLOY_CF_ENGINE=nextserver nextdeploy ship
NEXTDEPLOY_CF_ENGINE=legacy nextdeploy ship
```

### Reproducing a Worker bundle locally
Test the compiled Worker against Node before you upload it:

```bash
NEXTDEPLOY_CF_ENGINE=nextserver NEXTDEPLOY_TEST_STANDALONE=/path/to/your-app/.next/standalone \
  go test -v ./cli/internal/serverless/cloudflare/adapter -run TestBuildWorkerBundle_RealStandaloneSmoke
```

---

## Next.js runtime and build errors

### `DYNAMIC_SERVER_USAGE` error during prerendering
A page or component uses a dynamic function (such as `cookies()`, `headers()` or `searchParams`) but the route segment isn't marked dynamic.
- Fix: add route segment config at the top of the route file:
  ```typescript
  export const dynamic = 'force-dynamic';
  ```
  Or, if you want a static shell, wrap the dynamic parts in a `<Suspense>` boundary.

### `NEXT_NOT_FOUND` or `NEXT_REDIRECT` uncaught exception in edge middleware
`notFound()` and `redirect()` work by throwing internal errors that the Next.js runtime has to catch.
- Fix: if your middleware or route handler wraps calls in `try/catch`, re-throw Next.js's internal errors:
  ```typescript
  try {
    // business logic
  } catch (error) {
    if (error && typeof error === 'object' && 'digest' in error) {
      throw error; // Let Next.js handle NEXT_REDIRECT or NEXT_NOT_FOUND
    }
    // log application error
  }
  ```

### `Cannot find name 'R2Bucket'` or `'KVNamespace'` during `next build`
Install `@cloudflare/workers-types` as a dev dependency (or type the bindings as `any` / minimal interfaces in `lib/env.ts`) so the TypeScript check in `next build` can find the Cloudflare binding types:
```bash
npm install -D @cloudflare/workers-types
```
Add to `tsconfig.json`:
```json
{
  "compilerOptions": {
    "types": ["@cloudflare/workers-types/2023-07-01"]
  }
}
```

### Doppler CLI prints help text instead of running `nextdeploy`
Include `--` before the command so Doppler doesn't parse `nextdeploy` flags:

```bash
doppler run -- nextdeploy ship
```

---

## AWS serverless deploys

### `504 Gateway Timeout` on Lambda invocations
- Cause: the Lambda cold start took longer than the 30-second origin response timeout in CloudFront or API Gateway.
- Fix 1: raise memory in `nextdeploy.yml` (`memory: 1792` or `2048`). AWS gives you CPU in proportion to RAM, which can cut cold-start time by up to 60%.
- Fix 2: check database connection pooling. Your Prisma/Drizzle pool should reconnect quickly, or go through AWS RDS Proxy.
- Fix 3: turn on NextDeploy's Lambda Response Streaming so the response headers and first HTML chunk reach CloudFront right away.

### `RequestEntityTooLargeException: Request must be smaller than 6MB`
Synchronous Lambda calls have a hard 6MB payload limit.
- Fix: for large uploads, generate S3 presigned URLs with the AWS SDK so the browser uploads straight to S3 instead of through a Next.js server action.

### ACM validation stuck in "Pending Validation"
If your domain uses Cloudflare DNS in front of AWS CloudFront, set the ACM validation CNAME records to DNS only (gray cloud), not proxied (orange cloud). Proxying changes how the CNAME resolves, and AWS can't verify the certificate.

---

## VPS and SSH

### `host key rejected: ... which is not the key pinned in ~/.ssh/known_hosts`
The server presented a different SSH host key from the one NextDeploy recorded the first time it connected. That happens when the server was reinstalled or rekeyed, and it's also what a man-in-the-middle looks like, so NextDeploy refuses the connection, and `ship --all --allow-partial` won't skip the server. Don't just delete the entry. First check the fingerprint on the server itself (your provider's web console, not SSH):
```bash
sudo ssh-keygen -lf /etc/ssh/ssh_host_ed25519_key.pub
```
If it matches the `SHA256:...` fingerprint in the error, remove the old entry and connect again; the error prints the exact command:
```bash
ssh-keygen -R <server-ip> -f ~/.ssh/known_hosts
```
With `NEXTDEPLOY_STRICT_HOST_KEY=1`, an unknown host is refused too (`unknown host ...: host key rejected`). Pin it after comparing fingerprints: `ssh-keyscan -t ed25519 <server-ip> >> ~/.ssh/known_hosts`.

### `daemon.sh is retired.`

An old guide or script ran `curl https://nextdeploy.org/daemon.sh | sh` on the server. That script installed `nextdeployd` by hand with a systemd unit that ran `nextdeployd serve`, a command that doesn't exist, so the service crash-looped. It now prints this message and exits 1, so old links fail loudly:

```text
daemon.sh is retired.

Install the NextDeploy daemon from your own machine instead:

  curl -sSf https://nextdeploy.org/install.sh | sh   # the CLI
  nextdeploy prepare                                 # sets up the server and installs nextdeployd
```

- Fix: install the CLI on your machine and run `nextdeploy prepare`. It installs `nextdeployd` from a checked release with the hardened systemd unit, and sets up the rest of the server.

### `Permission denied (publickey)`
Check that your SSH key works for the configured user:
```bash
ssh -i ~/.ssh/id_ed25519 deploy@<server-ip>
```
Your private key's permissions must be strict (`chmod 600 ~/.ssh/id_ed25519`).

### `nextdeploy.yml lists 2 servers (web-01, web-02); choose one with --server`
With more than one server in `nextdeploy.yml`, VPS commands no longer use the first one. Pass `--server <name>` (a server's `name` or `host`), or `--all` on `ship`, `rollback`, `status`, `secrets`, `upgrade-daemon` and `prepare`. See [Choosing a server](/docs/cli/reference#choosing-a-server-vps).

### Upload fails: `upload size mismatch` or `partial upload left on the server`
`ship` checks every upload: the bytes it read must match the local file's size when the upload started, and the file on the server must be the same size. `upload size mismatch` means one of them didn't, usually because something rewrote the release tarball during the upload. Ship again.

When an upload fails or you cancel it, ship removes the partial file from the server. If the connection is already gone it can't, and the error says `partial upload left on the server` with the path. It's harmless, since the daemon never unpacks it, and you can delete it by hand.

### `nextdeployd is restarting; retry in a few seconds`
Someone ran `nextdeploy upgrade-daemon` (or `nextdeployd restart` on the server), and the daemon is waiting for running deploys to finish before it restarts. It refuses new commands while it waits, for up to 5 minutes. Run the command again once the restart is done; it's usually a few seconds. If the deploy is still running after 5 minutes, the restart is called off and commands are accepted again.

### `nextdeployd is restarting into an update it just installed; retry in a few seconds`
The daemon installed a newer version of itself and is about to restart into it. It refuses new commands while the deploys already running finish (for up to 5 minutes), then restarts. Run the command again once that deploy is done; it's usually a few seconds. See [Automatic daemon updates](/docs/cli/self-update#automatic-daemon-updates).

### `another deploy or rollback for "<app>" is already in progress`
Something else is changing that app on the server: a ship, rollback, destroy, `stop`, or `secrets set`/`unset`. The daemon runs one of them per app at a time, because each one restarts or replaces the app and two at once could leave it on the wrong release or lose a secret. Wait for the other one to finish and run the command again. `secrets get` and `secrets list` are never refused.

### `upgrade-daemon`: `a deploy is still running after 5m0s, so the daemon was not restarted`
`upgrade-daemon` installed the new `nextdeployd` binary, but a deploy, rollback or destroy on that server was still running after 5 minutes, so it didn't restart the daemon. The old daemon keeps running and the deploy isn't touched. Run `nextdeploy upgrade-daemon` again once the deploy has finished. The message is the same whether the daemon waited (this release onward) or, for an older daemon, the CLI watched the server for running deploy commands.

### `upgrade-daemon`: `unsupported server architecture: the server reports "…"`
`nextdeployd` is published for 64-bit Linux on `x86_64` (amd64) and `aarch64` (arm64). The server's `uname -m` reported something else, such as `armv7l` (32-bit ARM) or `riscv64`, so there is no daemon to install. Use a 64-bit x86 or ARM server.

### `secrets sync` or `load`: `NOT replacing NEXT_SERVER_ACTIONS_ENCRYPTION_KEY`
Your `.env` file or Doppler has a `NEXT_SERVER_ACTIONS_ENCRYPTION_KEY` that differs from the key the server holds (the first ship pinned it). A new key changes every Server Action ID once, so the server keeps its key; the other secrets were written. If you didn't mean to change the key, remove it from that source. To change it on purpose, run the command again with `--replace-actions-key` (and `--all` with several servers), then ship.

### `ship` stops with `stage: "secrets"`: `Secrets are declared but failed to load`
A VPS ship reads your secrets before the build, and a source you declared couldn't be read: a file under `secrets.files` that doesn't exist or doesn't parse, or a broken `.nextdeploy/.env`. Nothing was built or deployed. Fix or remove the entry and ship again. A missing `.env` at the project root is not an error. See [Secrets on a VPS ship](/docs/secrets/overview#secrets-on-a-vps-ship).

### `ship` stops with `stage: "secrets"`: `secret(s) failed to sync`
A server refused one or more secrets (the lines above name them, never their values), so nothing was uploaded to it. Check that the daemon is running (`nextdeploy status`) and that the value is valid, then ship again. To deploy without touching the server's secrets, pass `--skip-secrets`.

### `secrets.doppler.runtime needs a Doppler service token`
`runtime: true` stores a Doppler token on the server, and the token you gave is a personal, CLI or service-account token (or not a Doppler token at all). Those act as your account, so a server holding one could read every project you can see. Create a service token for the one config you deploy and set it as `DOPPLER_TOKEN`:

```bash
doppler configs tokens create vps-runtime --project my-app --config prd --plain
```

`secrets.doppler.runtime is on, but there is no Doppler service token` means `DOPPLER_TOKEN` (or `secrets.doppler.token`) is empty. Set it, or turn `runtime` off to sync the values instead. See [Doppler on a VPS](/docs/secrets/doppler#vps).

### `nextdeployd on this server is too old for secrets.doppler.runtime`
Storing the runtime token needs a daemon that can write a secret without restarting the live app. Run `nextdeploy upgrade-daemon` (`--all` with several servers), then ship again. Without `runtime`, an older daemon still works, but it restarts the running app once for each secret that changed.

### Forms fail after a deploy: `Failed to find Server Action`
The server log shows `Failed to find Server Action "…". This request might be from an older or newer deployment.` A page opened before the deploy posted an action ID the new build doesn't have.

- **Right after you upgraded NextDeploy:** the first ship that pins the Server Actions key changes every action ID once. Ship says so. Reloading the page fixes it, and later deploys keep the IDs.
- **On every deploy:** the build isn't using a pinned key. Look for `Building without a pinned Server Actions key` or `the build being shipped was not made with the pinned key` in the ship output, and `"actions_key": "none"` in `ship --json`. Run `nextdeploy ship --force` to rebuild with the key. If a server couldn't be read, fix that first.
- **Only on some servers:** the servers hold different keys. `ship --all` refuses that (`ACTIONS_KEY_DIFFERS`); set one value everywhere with `nextdeploy secrets set --all NEXT_SERVER_ACTIONS_ENCRYPTION_KEY=<value>`.
- **For one action only:** you renamed or removed it. A stable key can't make it exist in the new code.

See [The Server Actions key](/docs/vps/several-servers#the-server-actions-key).

### TLS certificate not issuing on VPS (Caddy error)
1. Check that your domain's `A` record points to the VPS IP (`dig example.com A +short`).
2. Check that ports `80` and `443` are open in the firewall:
   ```bash
   sudo ufw status
   sudo ufw allow 80/tcp
   sudo ufw allow 443/tcp
   ```
   With `app.behind_cloudflare: true`, don't open them to everyone: prepare allows them from Cloudflare's ranges only, and that is enough as long as every hostname of the app is proxied (orange cloud). A grey-cloud hostname pointing at the server is blocked, and so is its certificate request.
3. Read the Caddy logs:
   ```bash
   journalctl -u caddy -n 100 --no-pager
   ```
4. With the domain pointing at several servers, the HTTP challenge can land on a server that didn't ask for the certificate. Use a DNS-01 challenge (`ssl_config.dns_provider: cloudflare`) or a Cloudflare load balancer with Origin CA. See [TLS certificates](/docs/vps/several-servers#tls-certificates).

### `caddy has no DNS provider module for ssl_config.dns_provider; run nextdeploy prepare on this server to install it`
The deploy asked Caddy for a DNS-01 certificate, but the Caddy on that server was installed by an older `prepare` without the Cloudflare DNS module. Caddy's config check fails before anything reloads, so the deploy stops and the live release keeps serving. Run `nextdeploy prepare --server <name>` (or `--all`); it replaces Caddy once with a build that has the module. Then ship again.

If the daemon log says `ssl_config.dns_provider is cloudflare but the NEXTDEPLOY_DNS_API_TOKEN secret is not set; using the HTTP challenge`, set the token: `nextdeploy secrets set NEXTDEPLOY_DNS_API_TOKEN=<token>` (`--all` with several servers). It takes effect on the next ship.

### `not enabling the firewall: sshd listens on a web port, so restricting 80/443 would restrict SSH too`
`app.behind_cloudflare: true` (or `ingress.type: external`) makes prepare limit ports 80 and 443 to Cloudflare or your load balancer. Your `sshd` listens on one of those ports, so the same rule would lock SSH to them too. Prepare stops before it changes the firewall. Move SSH to another port (`Port` in `/etc/ssh/sshd_config`, then `systemctl restart ssh`, and update `servers[].port`), then run prepare again.

### `WARNING: the lockdown covers IPv4 only`
Prepare locked 80/443 to Cloudflare, but ufw on this server doesn't manage IPv6 (`IPV6=no` in `/etc/default/ufw`), and the server has a public IPv6 address. Anyone can still reach 80 and 443 over IPv6. Set `IPV6=yes` in `/etc/default/ufw`, run `sudo ufw reload`, then run `nextdeploy prepare` again. `nextdeploy security check` warns about the same thing.

### fail2ban never bans anyone (Ubuntu 24.04)
Ubuntu 24.04's fail2ban package sets `backend = systemd` for every jail. A jail on that backend reads only the journal, and Caddy's `access.log` and `audit.log` never go there, so the `caddy` and `caddy-waf` jails started and never banned. The jails NextDeploy writes now set `backend = auto`, and prepare installs `nftables`, which fail2ban's firewall bans need on Debian and Ubuntu. Run `nextdeploy prepare` again to get both. Check with:
```bash
sudo fail2ban-client status caddy
```

### The daemon log says a port was taken and the app moved
```text
[restore] Node.js port 3002 for my-app is taken; moved release 1765000000-a1b2c3d to 3005
[gosidecar] persisted port 4001 for my-app is taken; moved to 4007
[activate] port 3002 for my-app was taken before Node bound it; moved release 1765000000-a1b2c3d to 3005
```
Another process took the app's port, usually during a reboot. The daemon moved the app to a free port and pointed Caddy at it, so nothing is down and nothing needs doing. If it happens on every reboot, find what takes the port (`sudo ss -ltnp 'sport = :3002'`). See [After a reboot](/docs/vps/daemon#after-a-reboot).

### `systemctl reload caddy` fails: `open /etc/caddy/Caddyfile: permission denied`
Caddy's systemd unit runs both `caddy run` and `caddy reload` as the `caddy` user. Older daemons could create `/etc/caddy/Caddyfile` readable by root only. Deploys still worked, because the daemon falls back to reloading as root, but Caddy could not start again after a reboot. The daemon now writes the file `0644` and repairs a root-only one whenever it starts, ships or applies a ban. To fix it by hand:
```bash
sudo chmod 0644 /etc/caddy/Caddyfile && sudo systemctl restart caddy
```

### `nextdeploy prepare` says `... timed out after 5m0s and was stopped`
Prepare stops any command that runs past its limit, and names it in the error: 5 minutes for `apt-get update`, 30 for a package install, 10 for anything else. Every `apt-get` it runs retries a download 3 times and gives up on a connection that sends nothing for 30 seconds (`dnf` and `yum` the same), so a timeout almost always means the package mirror or the server's network was slow or down for minutes. A mirror that trickles data stays under that 30-second rule, which is why the limits exist. When `apt-get update` times out, prepare warns and carries on with the index the server already has. Any other timeout fails the run. Run `nextdeploy prepare` again: steps that already finished are skipped. If it keeps happening, run the named command on the server to see where it stalls:
```bash
sudo apt-get update
```

### Static files return `403` on a freshly prepared server
Caddy serves `/_next/static` from `/opt/nextdeploy`, which only the `nextdeploy` group can read, and prepare adds the `caddy` user to that group. A running process keeps the groups it started with, so older versions left a Caddy started before that step unable to read the files until it restarted. Prepare now restarts Caddy when it adds the group. On a server prepared before that, restart it once:
```bash
sudo systemctl restart caddy
```

### Node.js memory exhaustion (`SIGKILL` / Exit code 137)
On a small VPS (1GB RAM), a Next.js build or a traffic spike can set off the Linux out-of-memory (OOM) killer.
- Fix 1: add a swapfile:
  ```bash
  sudo fallocate -l 2G /swapfile
  sudo chmod 600 /swapfile
  sudo mkswap /swapfile
  sudo swapon /swapfile
  ```
- Fix 2: set a memory limit in `nextdeploy.yml`:
  ```yaml
  vps:
    resources:
      memory_limit: 1024M
  ```

---

## Agent Trace and handoff

### Corrupted checkpoint or missing trace
If an agent crashed mid-turn, or an interrupted Git rebase damaged `.nextdeploy/trace/`:
- Check trace health:
  ```bash
  nextdeploy trace status
  ```
- If the index is out of sync, look at the latest raw checkpoints:
  ```bash
  ls -lat .nextdeploy/trace/checkpoints/
  cat .nextdeploy/trace/events.jsonl | tail -n 20
  ```
- To reset a corrupted active session without losing git history:
  ```bash
  rm -f .nextdeploy/trace/active_session.json
  nextdeploy trace checkpoint -m "Manual recovery checkpoint"
  ```

### Web UI port conflict (`:4044` already in use)
If something else is on port 4044, use another port:
```bash
nextdeploy trace ui --port 4055
```
Or kill the stale process:
```bash
lsof -ti :4044 | xargs kill -9
```

---

## MCP server

### `nextdeploy_report_issue` returns a link instead of filing
`status: "needs_manual_filing"` means your client doesn't support MCP elicitation, so the server can't ask you before filing a GitHub issue as you. `--trust-client-approval` doesn't change that for this tool. `status: "gh_unavailable"` means the `gh` CLI isn't installed or isn't signed in (`gh auth login`). Either way nothing was filed: open `prefilled_url`, check the form and submit it yourself.

### Cursor or Claude Code reports "MCP server disconnected"
1. Check that the `nextdeploy-mcp` binary is built and on your `PATH`:
   ```bash
   which nextdeploy-mcp || go build -o /usr/local/bin/nextdeploy-mcp ./mcp
   ```
2. Check that `nextdeploy-mcp` answers on `stdio`:
   ```bash
   echo '{"jsonrpc":"2.0","method":"tools/list","id":1}' | nextdeploy-mcp
   ```
3. In the Cursor or Claude Code MCP settings, set `command` to the absolute path of `nextdeploy-mcp` and `cwd` to your workspace root.
