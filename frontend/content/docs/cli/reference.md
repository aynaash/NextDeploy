---
title: CLI command reference
lede: Every NextDeploy command, subcommand, global flag, alias and exit code.
status: ready
sourceRef: cli/cmd/, cli/main.go
related:
  - title: Trace & Takeover Reference
    href: /docs/cli/trace
  - title: Self-Update
    href: /docs/cli/self-update
  - title: YAML Configuration Reference
    href: /docs/config/reference
---

## Global flags

`--help` / `-h` works with every command. Other flags belong to each command and are listed below. NextDeploy always reads `nextdeploy.yml` from the current folder.

Logs go to stderr. Commands that take `--json` (`ship`, `status`, `plan`, `logs`, `target`) print only JSON on stdout, so you can pipe them into `jq`.

Every command also has an `explain` subcommand that walks through what it does:
```bash
nextdeploy <command> explain
# Example:
nextdeploy ship explain
nextdeploy plan explain
```

### Choosing a server (VPS)

`ship`, `rollback`, `status`, `logs`, `logs traffic`, `secrets`, `security check`, `destroy` and `upgrade-daemon` each act on one server.

- One server in `nextdeploy.yml`: nothing to choose. Leave `--server` out.
- More than one server: pass `--server <name>`, using the server's `name` or `host` from `nextdeploy.yml`. Without it the command stops before it builds, downloads or connects, and lists your servers:

```text
nextdeploy.yml lists 2 servers (web-01, web-02); choose one with --server, e.g. --server web-01
```

Only the chosen server is contacted, so a server that's down doesn't block a command aimed at another one.

To act on every server at once, pass `--all` instead of `--server` (you can't combine them). `ship --all` deploys one release to every server (see [Deploying to every server](#deploying-to-every-server-vps)). `rollback --all`, `status --all`, `secrets ... --all`, `upgrade-daemon --all` and `prepare --all` also take it. `logs`, `logs traffic`, `security check` and `destroy` still act on one server.

### Deploying to every server (VPS)

```bash
nextdeploy ship --all
nextdeploy ship --all --allow-partial   # skip servers that are down, and say so
```

`ship --all` builds once and gives the build one release id, `<unix seconds>-<commit>`, on every server. Then:

1. Before the build, it checks the app can run on several servers at all (see [Shared state](#shared-state-readiness) below). Then it connects to every server and reads the live release. If one can't be reached, it stops right there and changes nothing, unless you pass `--allow-partial`. That flag skips unreachable servers and reports them. They keep their old release. A server whose SSH settings are wrong on your machine (a `key_path` that doesn't exist, a key that won't parse) is a config error, not an unreachable server: `--allow-partial` doesn't skip it. Neither does it skip a server whose host key doesn't match the one in `known_hosts` (or, with `NEXTDEPLOY_STRICT_HOST_KEY=1`, isn't there at all). That's a security failure: the message names the server and says how to check the key on the server and replace the old entry (`ssh-keygen -R`), and the deploy stops with `stage: "config"`.
2. It uploads the build to every server in parallel and unpacks it next to the live release. Traffic doesn't move yet. If any server fails here, none has switched.
3. It switches servers in batches of `deployment.batch_size` (default 1), in `nextdeploy.yml` order. On each server the daemon starts the new release and waits for its health check before moving traffic.
4. If a server fails its health check, the deploy stops. The daemon has already put that server back. With `deployment.on_failure: rollback_fleet` (the default), every server that already switched goes back to its previous release too. With `halt`, they stay on the new release and nothing more is switched.

Configure it in `nextdeploy.yml`:

```yaml
deployment:
  batch_size: 1              # servers switched at a time
  on_failure: rollback_fleet # or: halt
```

All servers need a daemon that knows `stage` and `activate`. An older one is reported with the command that fixes it: `nextdeploy upgrade-daemon --all`.

#### Server Actions key (VPS)

Every VPS `ship` builds with a fixed `NEXT_SERVER_ACTIONS_ENCRYPTION_KEY`, so Server Action IDs don't change between deploys and open tabs keep working. Before the build it reads the app's secret of that name on the servers it deploys to. If none has one, it generates a key, stores it there and uses it. A key in your environment wins. `ship --all` copies an existing key to servers without one and refuses servers with different keys (`stage: "config"`). `--server <name>` on a config with several servers uses that server's key but doesn't generate one. If a server can't be read, the build goes ahead unpinned, with a warning. `nextdeploy build` reads the servers' key the same way, read-only, and warns loudly when it can't. A build on disk is reused only if it was made with the same key (it records a hash of the key in `.next`), so changing or pinning the key rebuilds. The first pinned ship changes the IDs once. `--json` has `actions_key`: `env`, `server`, `generated` or `none`; it's `none` whenever the build being shipped wasn't made with the key. See [Several servers](/docs/vps/several-servers#the-server-actions-key).

#### Shared state (readiness)

On one server, Next.js keeps ISR pages and `fetch`/`unstable_cache` data in its own memory and disk. On several servers each one keeps its own copy, so `revalidatePath` on one server leaves the others serving the old page. `ship --all` checks for this, and for other per-server state, before it changes anything. It checks twice: before the build (nextdeploy.yml, next.config and your source, without connecting), and again after the build (the build's ISR routes and Server Actions, and each server's secret *names*, never values). Every finding is printed with a `fix:` line and is in `--json` as `readiness`. Any error stops the deploy with `stage: "config"` and nothing changed.

| Code | Level | When |
| :--- | :--- | :--- |
| `CACHE_NOT_SHARED` | error | The app has ISR routes, calls `revalidatePath`, `revalidateTag`, `unstable_cache` (or sets `revalidate`), or uses `"use cache"`, and nothing shares the cache. Fix: `nextdeploy cache init`. |
| `CACHE_NEEDS_STANDALONE` | error | `deployment.shared_cache: redis`, but the build isn't `output: 'standalone'`. |
| `REDIS_URL_MISSING` | error | `shared_cache: redis`, and some servers have no `NEXTDEPLOY_REDIS_URL` secret. |
| `REDIS_URL_DIFFERS` | error | The servers have different `NEXTDEPLOY_REDIS_URL` values, so different caches. |
| `ACTIONS_KEY_PARTIAL` | error | `NEXT_SERVER_ACTIONS_ENCRYPTION_KEY` is set on some servers only. A form rendered by one server fails when it's posted to another. |
| `ACTIONS_KEY_DIFFERS` | error | The key has different values on different servers. |
| `TLS_NEEDS_DNS01` | error | `app.domain` is set and there's no `ssl_config.dns_provider`. Each server's Caddy gets its certificate with an HTTP challenge, which can land on another server. Fix: `dns_provider: cloudflare` and the token below. |
| `DNS_TOKEN_MISSING` | error | `ssl_config.dns_provider: cloudflare`, and some servers have no `NEXTDEPLOY_DNS_API_TOKEN` secret, so their Caddy would use the HTTP challenge. |
| `ACTIONS_KEY_NOT_PINNED` | warn | The app uses Server Actions and no server has the key, because ship couldn't pin one (see [Server Actions key](#server-actions-key-vps)). This deploy is fine (every server gets one build); a form opened before the next deploy fails after it. |
| `TLS_DNS01_MANUAL` | warn | `ssl_config.dns_provider` names a provider NextDeploy doesn't configure in Caddy (it does `cloudflare`). Each server needs that DNS plugin and token set up by hand. |
| `CUSTOM_CACHE_HANDLER` | warn | next.config sets its own `cacheHandler`. NextDeploy can't check it's shared. |
| `LOCAL_CACHE` | warn | `deployment.shared_cache: none`: you chose a separate cache per server. |
| `SECRETS_UNREADABLE` | warn | A server's secret names couldn't be read, so its keys weren't checked. |

```json
"readiness": [
  {"level": "error", "code": "CACHE_NOT_SHARED",
   "message": "this app caches pages or data (revalidate or cache calls in app/api/revalidate/route.ts), and each of the 2 servers would keep its own copy: ...",
   "fix": "run `nextdeploy cache init` and follow its steps (one Redis for every server), or set deployment.shared_cache: none to accept a separate cache per server"}
]
```

`ship --server <name>` on a multi-server config runs the same checks, as warnings, and deploys to that server: it reads the other servers' secret names and checksums to compare, and changes nothing on them. See [Several servers](/docs/vps/several-servers) for the shared cache and the Server Actions key.
With `ingress.type: cloudflare_lb`, each server is also taken out of the Cloudflare load balancer before it switches and put back after, with `ingress.drain_seconds` in between. `deployment.batch_size` must then be smaller than the number of reachable servers. See [Load balancer](/docs/vps/load-balancer).

---

## Exit codes

| Code | Meaning | Context |
| :--- | :--- | :--- |
| `0` | Success | Operation completed normally. |
| `1` | Fatal error | Configuration error, build failure, network timeout, or health check failure. |
| `2` | Drift detected | Returned by `nextdeploy plan --detailed-exitcode` when pending changes exist. |

---

## Commands

### `nextdeploy init`
Creates a `nextdeploy.yml` by looking at the Next.js project in the current directory.

```bash
nextdeploy init [flags]
```

#### Flags
- `--target` / `-t <vps|cloudflare|aws>`: Pre-select the deployment target (`vps`, `cloudflare`, `aws`).
- `--platform` / `-p <name>`: Framework type (`nextjs`, `remix`, `astro`, `sveltekit`).
- `--mode` / `-m <name>`: Runtime mode (`serverless`, `container`, `standalone`).
- `--db` / `-d <name>`: Database template (`postgres`, `mysql`, `sqlite`, `mongodb`, `none`).
- `--force` / `-f`: Overwrite existing configuration file without confirmation.

---

### `nextdeploy plan`
Shows what a deploy would change, Terraform-style: infrastructure changes, route updates and drift. Nothing is applied.

```bash
nextdeploy plan [flags]
```

#### Flags
- `--detailed-exitcode`: Returns exit code `2` if there are infrastructure changes or drift. Use this to gate CI/CD.
- `--only <modules>`: Only plan specific resource types (e.g. `d1,r2,dns`).

---

### `nextdeploy build`
Builds the Next.js project for the active target and produces `.nextdeploy/metadata.json`.

```bash
nextdeploy build [flags]
```

#### Flags
- `--force` / `-f`: Rebuild everything even if the inputs match `.nextdeploy/build.lock`.

On a VPS target without `NEXT_SERVER_ACTIONS_ENCRYPTION_KEY` in the environment, `build` reads the key `ship` pinned on the servers (read-only; it never generates or stores one), so its Server Action IDs match a deploy's. If no server can be read, or they hold different keys, it builds without one and warns that the IDs will differ from the deployed release.

---

### `nextdeploy ship` (alias: `deploy`)
The main deploy command. It validates, builds, syncs static chunks, provisions resources and does an atomic cutover. It never prompts.

```bash
nextdeploy ship [flags]
```

#### Flags
- `--environment` / `-e <name>`: Deploy to a separate named environment (e.g. `staging`, `pr-42`). Cloudflare only for now.
- `--verify`: Fail the deploy if the post-deploy smoke check fails. On a VPS it requests `https://<app.domain>` for up to 30 seconds. It doesn't roll back: if the check fails, the new release is live and you decide whether to run `nextdeploy rollback`.
- `--json`: Print one JSON result on stdout when the deploy finishes or fails. Logs go to stderr.
- `--force` / `-f`: Full rebuild even if the incremental build cache matches.
- `--canary <1-99>`: Cloudflare only. Send this percentage of traffic to the new version, then run `nextdeploy promote`.
- `--no-provision`: Skip creating Cloudflare resources (assumes `nextdeploy apply` already ran).
- `--full-sync`: Cloudflare only. Check every R2 asset against the bucket instead of trusting the last deploy's sync manifest. Normally `ship` reads one manifest object (`_nextdeploy/sync-manifest.json`: each key with its content hash), uploads only what is new or changed and writes the new manifest after every upload succeeded, so an unchanged build skips its assets in about a second. The manifest can't see changes made to the bucket outside NextDeploy (a dashboard delete, `rclone`, a lifecycle rule): use `--full-sync` after one. `ship` also checks every object when the manifest is missing, unreadable or more than 7 days past its last full check, and after a deploy that failed half-way.
- `--server <name>`: VPS only. The server to deploy to, by `name` or `host`. Required when `nextdeploy.yml` lists more than one; checked before the build. See [Choosing a server](#choosing-a-server-vps).
- `--all`: VPS only. Deploy one release to every server: stage on all, then switch in health-gated batches. See [Deploying to every server](#deploying-to-every-server-vps).
- `--allow-partial`: With `--all`. Skip servers that are unreachable when the deploy starts instead of refusing. They're listed in the output and keep their old release.
- `--skip-secrets`: VPS only. Don't sync local secrets to the servers before the release starts; each server keeps the secrets it holds. See [Secrets on a VPS ship](/docs/secrets/overview#secrets-on-a-vps-ship).
- `--verbose` / `-v`: Print the detail behind each step and finding: each prerendered page queued for upload, esbuild warnings, the files that import each stubbed Node built-in, the Caddy preview, and step timings. Without it, ship prints one line per step and one grouped line per finding (for example `Node built-ins workerd doesn't provide were stubbed ...: os (12 files)`), and ends by repeating every warning and error. `--json` reports every finding either way.

#### Dry run (Cloudflare)

`nextdeploy ship --dry-run` runs the preflight, the build and the Worker bundle like a ship, then diffs the result against what is live instead of deploying:

- **Secrets**, names only: added, stale (on the Worker but not in this deploy: kept, or deleted when `delete_stale_secrets` is set) and unchanged.
- **Bindings, cron triggers, custom domains and routes**: added, removed and unchanged. The upload replaces bindings and a `triggers` block replaces the cron schedule; ship never removes a domain or route.
- **D1 migrations** not yet applied, and the declared resources ship would create or update (as in `nextdeploy plan`).
- **R2 assets** to upload (the same content check ship makes before each upload) and old releases it would prune.
- **Worker bundle** size next to the live script's, and whether its deploy hash matches the live Worker (then ship skips the upload).

It only reads. The provider is made read-only before it logs in: every request it would send that isn't a read is refused before it leaves the machine, and a refused request fails the dry run. The one exception is a single `SELECT` on D1 to read the migrations table. Remote state sync is skipped. When something can't be read (a missing permission, or R2 credentials that ship would mint from `R2_PARENT_ACCESS_KEY_ID`), that part says so; it is never shown as unchanged.

With `--json` the report has `status: "planned"`, `dry_run: true` and the diff under `plan`. A VPS or AWS target fails right away with `not supported for provider <name> yet` and nothing is built or changed.

```text
Secrets (names only)
  + STRIPE_KEY
  - OLD_TOKEN  (kept: ship leaves it in place)
  = 12 unchanged
D1 migrations
  + main: 1 pending: 0003_orders.sql
R2 assets
  + 14 to upload, = 1203 unchanged, of 1217; release 9f2c4e1a7b3d
Worker bundle
  2345 KB (612 KB gzip), live 2300 KB (+45 KB)
  ~ new deploy hash 4be0c19d2f6a: ship uploads the Worker
```

#### Uploading the release (VPS)

The release tarball goes to each server over SFTP with many writes in flight at once, so a long round trip doesn't cap the speed. Every 5 seconds ship prints how far it got:

```text
Upload progress to web-01: 41943040/83886080 bytes (50%), 12.4 MB/s, ETA 3s
```

When the upload finishes, ship checks that the bytes it read and the file on the server both match the local size (`upload size mismatch` otherwise). An upload that fails or that you cancel has its partial file removed from the server, over the same connection, before ship exits; only when that can't be done does the error say `partial upload left on the server`, with the path. The CLI offers AES-GCM ciphers first and ChaCha20-Poly1305 as a fallback.

A server whose SSH host key doesn't match `~/.ssh/known_hosts` is refused with `host key rejected`, and the error says how to check the server's fingerprint. `ship --all` treats that as a configuration error (`stage: "config"`), not a server that's down, so `--allow-partial` never skips it. See [Troubleshooting](/docs/reference/troubleshooting).

#### `--json` output

```json
{
  "status": "failed",
  "stage": "build",
  "error": "Build flow failed: next build exited with status 1",
  "app": "my-app",
  "environment": "pr-42",
  "target": "serverless",
  "provider": "cloudflare",
  "build": "fresh",
  "verified": false,
  "git_commit": "a1b2c3d",
  "git_dirty": false,
  "duration_ms": 48211,
  "nextdeploy_version": "1.3.0"
}
```

`status` is `success` or `failed`. On failure, `stage` says where it stopped: `config`, `preflight` (credentials, the token's permissions for what the config uses, and secrets, checked right after login and before the build), `secrets` (VPS: a declared secret source that can't be read, or a server that refused a secret), `build`, `deploy`, `connect`, `upload`, `activate` or `verify`. The full build or deploy output is on stderr.

`warnings` lists every warning and error the run logged, first line only and never shortened, each once (for example a failed cache purge or an outdated `compatibility_date`). It is the same with or without `-v`. Without `--json`, the same list is printed at the end of the run so it doesn't get lost in the log above; there, lines over 240 characters are shortened.

When `stage` is `build`, the report also has `diagnostics`, parsed from the `next build` output:

```json
"diagnostics": [
  {
    "kind": "module_not_found",
    "file": "app/page.tsx",
    "line": 1,
    "column": 1,
    "message": "Can't resolve '@/lib/db'",
    "hint": "The file imported as \"@/lib/db\" doesn't exist. Fix the import path or create the file.",
    "docs_url": "https://nextjs.org/docs/messages/module-not-found"
  }
]
```

`kind` is one of `type_error`, `module_not_found`, `syntax_error`, `client_api_in_server_component`, `server_api_in_client_component`, `dynamic_server_usage`, `missing_suspense_boundary`, `prerender_error`, `out_of_memory`, `build_error`. Prerender problems carry `route` instead of (or as well as) `file`. Without `--json`, the same list is printed at the end of the build log with a `fix:` line under each one. On success you also get `live_url`, plus `preview_url` and `worker_name` on Cloudflare, or `server` on a VPS. A VPS ship always carries `waf_mode` (`detect`, `block` or `off`; see [The WAF](/docs/vps/caddy#the-waf)), and in `detect` ship prints a one-line note that attacks are logged, not blocked.

With `--all`, `server` is `"all"` and the report has a `fleet` object with one entry per server, in `nextdeploy.yml` order. Its keys are stable:

```json
"fleet": {
  "release_id": "1765000100-a1b2c3d",
  "batch_size": 1,
  "on_failure": "rollback_fleet",
  "allow_partial": false,
  "partial": false,
  "failed_phase": "activate",
  "nodes": [
    {"server": "web-01", "state": "rolled_back", "previous_release": "1765000000-9f8e7d6",
     "staged": true, "activated": false, "rolled_back": true, "skipped": false},
    {"server": "web-02", "state": "failed", "previous_release": "1765000000-9f8e7d6",
     "staged": true, "activated": false, "rolled_back": false, "skipped": false,
     "error": "health check failed"},
    {"server": "web-03", "state": "staged", "previous_release": "1765000000-9f8e7d6",
     "staged": true, "activated": false, "rolled_back": false, "skipped": false}
  ]
}
```

`state` is one of `live` (serving the new release), `rolled_back` (switched, then put back), `failed` (this server's own step failed; after a failed health check it's back on its previous release), `staged` (unpacked, never switched), `skipped` (unreachable, `--allow-partial`) or `unchanged`. `failed_phase` is `inspect`, `stage` or `activate`, and the top-level `stage` is `connect`, `upload` or `activate` to match (`config` when a server's SSH settings in `nextdeploy.yml` can't be used). `partial` is true when any server was skipped. The deploy then succeeds, but the servers aren't all on one release.

With `--all`, the report can also have `readiness` (see [Shared state](#shared-state-readiness)). If `--verify` fails after a fleet deploy, the error points at `nextdeploy status --all` and `nextdeploy rollback --all`.

With a [load balancer](/docs/vps/load-balancer) (`ingress.type: cloudflare_lb`), each node that was taken out of rotation for its switch also has `"drained": true`. It's back in rotation unless its `error` says the undrain failed (then run `nextdeploy undrain <server>`). A node that was already out of rotation (drained by hand) has `"manually_drained": true` instead: it switched but stays out until you run `nextdeploy undrain <server>`. Without a load balancer both keys are absent.

---

### `nextdeploy rollback`
Points traffic back at an earlier release. Nothing is rebuilt. NextDeploy keeps the last 5 releases.

```bash
# Revert to last working release
nextdeploy rollback

# Revert back multiple versions
nextdeploy rollback --steps 2

# Roll back to a specific commit or release hash
nextdeploy rollback --to a1b2c3d

# VPS: go to an exact release id (see status --all)
nextdeploy rollback --release 1765000000-a1b2c3d

# VPS: every server back to the same release
nextdeploy rollback --all
```

#### Flags
- `--steps <int>`: Number of releases to roll back (default: 1).
- `--to <sha>`: The git commit of the release to roll back to.
- `--release <id>`: VPS only. The exact release id to go back to. Can't be combined with `--to` or `--steps`. NextDeploy reads the live release back afterwards to check it landed.
- `--environment` / `-e <name>`: Roll back a named environment.
- `--server <name>`: VPS only. The server to roll back. Required when `nextdeploy.yml` lists more than one. Other servers keep their current release.
- `--all`: VPS only. Roll every server back to the same release, one at a time, stopping at the first failure. It refuses when the servers are on different releases, unless `--release` names the target. It also refuses if any server can't be reached.

---

### `nextdeploy status`
Asks the provider (or the daemon on your VPS) what's running and requests the live URL.

```bash
nextdeploy status
nextdeploy status --json -e pr-42
```

With `--json` you get the same core fields on every target: `healthy`, `status` (for example `Online (HTTP 200 - 84ms)`, `Degraded (HTTP 500 - 120ms)` or `Unreachable (...)`), `live_url`, `app`, `target` and `environment`. A VPS also gets `service` (the systemd state, PID and memory). Serverless targets also get `resources`. In `--json` mode, `status` exits 1 when `healthy` is false, so you can use it as a CI gate.

On a VPS with more than one server, add `--server <name>` to choose which one to ask, or `--all` to ask every server. With `--all` you get one row per server (`servers[]`: `server`, `reachable`, `release`, `service`, `error`) plus `releases` and `mixed_releases`. `healthy` is true only when every server is reachable, online and on the same release. `status --all` exits 1 otherwise, with or without `--json`.

---

### `nextdeploy logs`
Streams production logs from the active target. Live streaming is the default.

```bash
# Stream live logs
nextdeploy logs

# Filter by route path
nextdeploy logs --route /api/webhooks

# Stream security and daemon audit events
nextdeploy logs --audit

# Stream nextdeployd daemon internal logs
nextdeploy logs --daemon

# Stream all channels simultaneously
nextdeploy logs --all
```

#### Flags
- `--route <path>`: Only show requests matching a route pattern.
- `--audit`: Stream security and deployment audit events.
- `--daemon`: Stream `nextdeployd` system service logs.
- `--all`: Stream all log channels simultaneously.
- `--server <name>`: VPS only. The server to stream from. Required when `nextdeploy.yml` lists more than one.

### `nextdeploy logs traffic`
VPS only. Reads Caddy's access log on the server and reports who visited (human, verified-bot, declared-bot, fake-bot, scanner, automation), from which countries, and which layer served them (Caddy static, Go sidecar, Node). See [Monitoring](/docs/operations/monitoring) for what each label means.

It needs the v1.3.0 daemon. On a server prepared with an older version, run `nextdeploy upgrade-daemon` first, then `sudo nextdeployd geoip update` on the server for countries.

```bash
nextdeploy logs traffic --since 7d
nextdeploy logs traffic --follow
nextdeploy logs traffic --json
```

#### Flags
- `--since <dur>`: How far back to look: `1h`, `24h`, `7d`. Default `24h`.
- `--host <a,b>`: Only these hostnames. Default: your app's domain and its `www` variant.
- `--all-hosts`: Every site on the server.
- `--follow`, `-F`: Stream new requests live, one labelled line each.
- `--json`: The report as JSON (NDJSON lines with `--follow`).
- `--top <n>`: Rows per section. Default 10.
- `--no-verify`: Skip the DNS check of crawler identities.
- `--environment <env>`: A named environment.
- `--server <name>`: The server whose access log to read. Required when `nextdeploy.yml` lists more than one.

---

### `nextdeploy secrets`
Manages environment variables encrypted with ChaCha20-Poly1305 and syncs them to the remote target.

```bash
# Set a secret
nextdeploy secrets set STRIPE_SECRET=sk_live_123

# Get secret value
nextdeploy secrets get STRIPE_SECRET

# List all declared secret keys (values masked)
nextdeploy secrets list

# Remove a secret key
nextdeploy secrets unset STRIPE_SECRET

# Load secrets from a local .env file
nextdeploy secrets load .env.production

# Re-encrypt and sync declared secrets with remote daemon/target
nextdeploy secrets sync

# Prune undeclared remote secrets
nextdeploy secrets prune
```

#### Flags
These work on every `secrets` subcommand.
- `--environment` / `-e <name>`: A named environment.
- `--server <name>`: VPS only. The server whose daemon holds the secrets. Required when `nextdeploy.yml` lists more than one. Secrets are stored per server.
- `--all`: VPS only. Run on every server in turn (`set`, `unset`, `load`, `sync`, `get`, `list`; not `prune`). After a write, NextDeploy asks each daemon for a checksum of the app's secrets and exits 1, naming the servers, if they differ.
- `--replace-actions-key`: VPS only, on `load` and `sync`. Without it, a `NEXT_SERVER_ACTIONS_ENCRYPTION_KEY` that differs from the one the server holds is skipped with a warning and the server keeps its key, because a new key changes every Server Action ID once. The same value is left alone, and a server with no key gets it. See [Secrets NextDeploy uses on a VPS](/docs/secrets/overview#secrets-nextdeploy-uses-on-a-vps).

If a key fails to write, or `get` can't find it, the command exits 1 on every target (VPS, Cloudflare, AWS). So does a `set` argument that isn't `KEY=VALUE`; the valid ones are still set. They used to exit 0.

Two values are checked before anything is written, on every target, because a bad one breaks every server that gets it:
- `NEXT_SERVER_ACTIONS_ENCRYPTION_KEY` must be base64 of 16, 24 or 32 bytes. Generate it with `openssl rand -base64 32`.
- `NEXTDEPLOY_REDIS_URL` must be `redis://` or `rediss://` with a host, an optional port and an optional numeric database.

Neither may keep the quotes of a `.env` line. The error never repeats the value.

---

### `nextdeploy cache`
Shares the Next.js cache between VPS servers through a Redis you run.

```bash
nextdeploy cache init          # set deployment.shared_cache: redis and print the next steps
nextdeploy cache init --json   # {changed, config, standalone, next_steps}
nextdeploy cache explain
```

`cache init` adds one line, `shared_cache: redis` under `deployment`, to `nextdeploy.yml` and keeps everything else as it was. It checks the edited file loads before it replaces the original. Running it again changes nothing. It refuses on a serverless target, and when `shared_cache` is already `none` (change that by hand if you mean it). Then:

```bash
nextdeploy secrets set --all NEXTDEPLOY_REDIS_URL=redis://:<password>@<private-ip>:6379
nextdeploy ship --all
```

The build needs `output: 'standalone'`. See [Several servers](/docs/vps/several-servers).

---

### `nextdeploy trace` & `nextdeploy takeover`
Agent Trace: records what an AI coding agent did so another agent or a person can continue.

```bash
# Print Developer Takeover Brief
nextdeploy takeover

# Print brief AND open all touched files in $EDITOR
nextdeploy takeover -o

# Launch embedded web dashboard at http://localhost:4044
nextdeploy trace ui --port 4044

# Snapshot agent thought process and git diffs
nextdeploy trace checkpoint -m "Implement Stripe Server Actions"

# Resume session in another AI agent without losing context
nextdeploy trace resume --agent claude
```

---

### `nextdeploy target`
Shows the deployment target set in `nextdeploy.yml`.

```bash
# Display current active target
nextdeploy target

# Output active target as JSON
nextdeploy target --json
```

---

### `nextdeploy generate-ci`
Generates a CI/CD pipeline that detects the deployment target at runtime.

```bash
# Generate GitHub Actions workflow (.github/workflows/nextdeploy.yml)
nextdeploy generate-ci --provider github

# Generate GitLab CI pipeline (.gitlab-ci.yml)
nextdeploy generate-ci --provider gitlab

# Include ephemeral pull request preview worker deployments
nextdeploy generate-ci --provider github --preview
```

On a VPS target with more than one server in `nextdeploy.yml`, the deploy step runs `nextdeploy ship --verify --all`; with one server it runs `nextdeploy ship --verify`. If you add or remove servers, run `generate-ci --force` again.

---

### `nextdeploy prepare`
Sets up a Linux VPS over SSH, once: installs Caddy, configures sandboxed systemd services, enables cgroups v2, and prepares `/opt/nextdeploy/`.

```bash
nextdeploy prepare [flags]
```

#### Flags
- `--server <name>`: Prepare one server defined in `nextdeploy.yml`, by `name` or `host`. Required when it lists more than one, unless you pass `--all`.
- `--all`: Prepare every configured server, one after another. Each one gets its own SSH connection.
- `--allow-root`: Allow setup to run as root.
- `--skip-runtimes`: Skip Node.js/Bun runtime installation.
- `--skip-hardening`: Skip all hardening: logrotate, fail2ban, SSH hardening, the firewall and automatic security updates.
- `--skip-firewall`: Harden the host but leave the firewall alone (for a host that serves other ports, or one your provider firewalls).
- `--ansible`: Use the legacy Ansible playbook (needs `ansible-playbook` on your machine and `python3` on the server). After the playbook, prepare runs `nextdeployd prepare --skip-runtimes` on the server with the same flags, so the host is hardened as on the default path. If that step fails, prepare fails.
- `--stream`: Stream raw remote SSH output to your terminal.
- `--verbose` / `-v`: Enable detailed diagnostic output.

Caddy is installed with the Coraza WAF and the Cloudflare DNS module (for `ssl_config.dns_provider: cloudflare`, see [Several servers](/docs/vps/several-servers#tls-certificates)). A Caddy from an older prepare is replaced once to add the DNS module.

Prepare keeps the server's clock synced: it enables `systemd-timesyncd` (chrony on RHEL-family) unless chrony or ntpd already runs, and warns when `timedatectl` reports the clock isn't synchronized. This runs even with `--skip-hardening`.

With `--ansible`, the playbook installs the packages, then prepare runs `nextdeployd prepare --skip-runtimes` on the server, so the hardening comes from the same place as the default path.

With `ingress.type: external`, prepare admits 80/443 from `ingress.trusted_proxies` only and fail2ban never bans them. `status` and `security check` then warn about any app on the server without `ingress.type: external`. See [Load balancer](/docs/vps/load-balancer).

There is no flag for Cloudflare: prepare reads `app.behind_cloudflare` from `nextdeploy.yml`. When it is `true`, the firewall allows 80/443 from Cloudflare's IP ranges only, fail2ban bans in Caddy, and prepare prints the hostnames that must be proxied (orange cloud). When it is `false`, prepare opens 80/443 to everyone again. See [Behind Cloudflare](/docs/vps/caddy).

---

### `nextdeploy security check`
VPS only. Looks for signs the server was hacked and for open doors. See [Security check](/docs/operations/security-check).

```bash
nextdeploy security check
nextdeploy security check --accept   # the changes it found are yours
```

#### Flags
- `--json`: The report as JSON. `waf` lists each app's WAF mode (`{"app", "mode"}`).
- `--accept`: Record the current state (keys, accounts, cron jobs, services, listeners) as expected.
- `--verbose` / `-v`: Also list passed checks.
- `--environment <env>`: A named environment.
- `--server <name>`: The server to check. Required when `nextdeploy.yml` lists more than one.

Exit codes: `0` no high or critical findings, `2` high, `3` critical.

---

### `nextdeploy inspect`
Reports standalone bundle sizes, how Next.js routes are classified, Server Actions, and dependency weight.

```bash
nextdeploy inspect
```

---

### `nextdeploy doctor`
Checks the versions `nextdeploy.yml` pins against the ones NextDeploy is built and tested on: `serverless.cloudflare.compatibility_date` and `serverless.runtime`. An old date or runtime turns off features your app may need, so a pin that's behind is reported with the file line. `--fix` rewrites each outdated value in place and keeps your comments, quotes and layout. Values set with `${VAR}` are skipped.

```bash
# Report outdated pins
nextdeploy doctor

# Update them, then review the diff
nextdeploy doctor --fix

# For scripts and agents: {"outdated": [...], "fixed": false}
nextdeploy doctor --json
```

---

### `nextdeploy destroy`
Removes the infrastructure NextDeploy created (workers, Lambda functions, S3 buckets, Caddy reverse proxies).

```bash
# Destroy current environment
nextdeploy destroy

# Destroy named preview stack with confirmation bypass
nextdeploy destroy --environment pr-42 --force
```

On a VPS with more than one server, `destroy` removes the app from one server: pass `--server <name>`. It refuses before asking for confirmation if you leave it out.

---

### `nextdeploy ingress`
VPS with `ingress.type: cloudflare_lb` only. Manages the Cloudflare load balancer in front of your servers. See [Load balancer](/docs/vps/load-balancer).

```bash
nextdeploy ingress apply --dry-run
nextdeploy ingress apply
nextdeploy ingress status --json
```

`ingress apply` creates or updates a health monitor, a pool `nextdeploy-<app>` with every server, and a proxied load balancer for `app.domain`. With `ingress.tls_challenge: origin_ca` it also installs a Cloudflare Origin CA certificate on every server that has none.

#### Flags
- `apply --dry-run`: Show what would change, change nothing. The zone is still looked up.
- `apply --rotate-cert`: Issue a new Origin CA certificate and install it on every server.
- `apply --json`, `status --json`: The result as JSON.

---

### `nextdeploy drain` / `nextdeploy undrain`
VPS with `ingress.type: cloudflare_lb` only. Takes one server out of the load balancer, or puts it back.

```bash
nextdeploy drain web-02
nextdeploy undrain web-02
```

The server is named by its `name` or `host`. `drain` refuses to take out the last server in rotation. `--json` prints `{server, in_rotation}`.

---

### `nextdeploy upgrade-daemon` (alias: `update-daemon`)
Downloads the latest `nextdeployd` release for your server's architecture (`x86_64` or `aarch64`, read with `uname -m`), checks it against the release's `checksums.txt` (as `nextdeploy update` does), uploads it to your VPS and restarts the daemon once no deploy is running. Use it when the daemon on the server is too old for a command.

```bash
nextdeploy upgrade-daemon
nextdeploy upgrade-daemon --server web-02
```

The restart refuses new commands and waits until no deploy, rollback or destroy is running on that server, the same wait the daemon's own updates make (see [Automatic daemon updates](/docs/cli/self-update#automatic-daemon-updates)). If one is still running after 5 minutes, nothing is restarted, commands are accepted again and the command fails; run it again once the deploy has finished. After the restart it runs `nextdeployd version` on the server and fails unless that reports the new release. Any architecture other than x86_64 or aarch64 is refused with an error that names it.

#### Flags
- `--server <name>`: The server to upgrade. Required when `nextdeploy.yml` lists more than one.
- `--all`: Upgrade every server, one at a time. Each architecture's release is downloaded once. It stops at the first server that fails, and the servers after it aren't touched.

---

### `nextdeploy update`
Checks GitHub Releases for a newer CLI and updates your local binary.

```bash
# Check and upgrade binary
nextdeploy update
```

---

### `nextdeploy mcp`
Runs the Model Context Protocol (MCP) server over stdio, or writes MCP config files for coding agents. The deploy tools run the matching CLI command as a child process. See [MCP tools](/docs/mcp/tools).

```bash
# Run the stdio server (your editor starts this for you)
nextdeploy mcp

# Write client config. Merges with any MCP servers already in the file.
nextdeploy mcp init --client claude-code   # .mcp.json
nextdeploy mcp init --client cursor        # .cursor/mcp.json
nextdeploy mcp init --client antigravity   # .antigravity/mcp_servers.json
nextdeploy mcp init --client claude        # prints the Claude Desktop snippet
nextdeploy mcp init                        # all of them
```
