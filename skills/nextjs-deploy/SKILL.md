---
name: nextjs-deploy
description: Deploy, check, and roll back a Next.js app with the NextDeploy CLI (Linux VPS, Cloudflare Workers, or AWS Lambda). Use when the user wants to deploy or ship a Next.js app, set up nextdeploy.yml, preview a PR environment, check if production is healthy, read deploy or runtime logs, manage deploy secrets, roll back a bad release, or hand a half-finished deploy over to a person. Also use when a repo has a nextdeploy.yml file or a .nextdeploy/ folder and the task touches deployment.
---

# Deploying Next.js with NextDeploy

NextDeploy is one Go binary (`nextdeploy`) that reads `nextdeploy.yml` and deploys a Next.js 14/15/16 app to a VPS, Cloudflare Workers, or AWS. You drive it through the CLI. Prefer `--json` output wherever a command offers it, and never guess at flags: run `nextdeploy <cmd> --help` if you're unsure.

## Ground rules

1. **Never run anything that prompts.** You can't answer a prompt, so the command just hangs. Always pass the flags that skip prompts (listed below). If a command still asks a question, stop and tell the user to run it themselves with `! <command>`.
2. **Plan before you change anything.** Run `nextdeploy plan --json` before every `ship` or `apply`.
3. **A successful exit code doesn't mean the site works.** Always deploy with `--verify`, then confirm with `nextdeploy status --json`.
4. **Don't destroy, roll back production, or rotate secrets without a clear yes from the user.** Deploying to a named preview environment is fine without asking. Deploying to production needs the user's go-ahead unless they already gave it.
5. **Never write secrets into files.** No `.env` commits and no values in `nextdeploy.yml`. Use `nextdeploy secrets set`.
6. **Don't hand-write `wrangler.toml`, Dockerfiles, or Lambda configs.** NextDeploy generates them from `nextdeploy.yml`.
7. **Run from the folder that holds `nextdeploy.yml`.** That folder is the project root. In a monorepo it's the app's folder, next to `next.config`. NextDeploy handles Next.js nesting the app inside `.next/standalone`; don't add a `monorepo:` key, it doesn't exist.

## Workflow

### 1. Orient

```bash
nextdeploy version
nextdeploy target          # resolved target and provider for this repo
nextdeploy inspect         # routes, Server Actions, middleware, detected integrations
nextdeploy doctor --json   # outdated compatibility_date / Lambda runtime; `doctor --fix` updates them
```

If `nextdeploy` isn't installed, tell the user to install it (`curl -fsSL https://nextdeploy.org/install.sh | sh`). Don't pipe an install script into a shell yourself without asking.

If there's no `nextdeploy.yml`, set one up without prompts:

```bash
nextdeploy init --target vps|cloudflare|aws
# Cloudflare only, to skip the remaining prompts:
nextdeploy init --target cloudflare --mode sniff --db none   # existing app
nextdeploy init --target cloudflare --mode scaffold --db d1  # new starter app with D1
```

Run `init` inside an existing Next.js project. In an empty folder it offers to scaffold a starter app, and that's a prompt.

### 2. Credentials and secrets

Cloud credentials (`nextdeploy creds set <provider>`) are usually interactive. If `nextdeploy creds list` shows the provider is missing, ask the user to run `! nextdeploy creds set cloudflare` (or `aws`) themselves.

App secrets:

```bash
nextdeploy secrets list [-e <env>]
nextdeploy secrets set KEY=VALUE [-e <env>]   # ask the user for the value; don't invent it
nextdeploy secrets load .env.production       # bulk import from a file the user points you to
nextdeploy secrets sync
```

On a VPS, `ship` syncs local secrets by itself before each release: `.env`, `secrets.files[]`, Doppler (under `doppler run` or `inject_env`) and the managed store, later wins. It only adds or updates keys (never deletes), skips `NEXT_PUBLIC_*` and `DOPPLER_*`, sends values over stdin, and logs `Secrets → <server>: pushed N (NAMES), M unchanged`; `--json` has `secrets` per server. A declared source that can't be read stops it with `stage: "secrets"` before the build: fix the file, don't reach for `--skip-secrets` unless the user wants the servers left as they are. With `secrets.doppler.runtime: true` the app runs under `doppler run` on the server; it needs a Doppler service token (`dp.st.`) as `DOPPLER_TOKEN`. A personal or CLI token is refused (`stage: "config"`): ask the user to create a service token, never work around it.

On a VPS, `load` and `sync` keep the server's pinned `NEXT_SERVER_ACTIONS_ENCRYPTION_KEY` if the source has a different one, and warn (`NOT replacing ...`). Don't add `--replace-actions-key` unless the user asks to change that key: it changes every Server Action ID once and open tabs fail until they reload.

### 3. Plan

```bash
nextdeploy plan --json [-e <env>] [--only dataplane,edge]
```

Read the JSON. If it shows resources being deleted or replaced, stop and tell the user before you go further. For Cloudflare resources such as D1, KV, and R2, `nextdeploy apply --yes [-e <env>]` provisions them. `ship` also provisions them unless you pass `--no-provision`.

### 4. Ship

On Cloudflare, see what a ship would change first. This builds and bundles but uploads and changes nothing:

```bash
nextdeploy ship --dry-run --json [-e <env>]
```

`status` is `planned` and `plan` has the diff: `secrets` (names only; `removed` are stale secrets the Worker keeps unless `removed_action` is `delete`), `bindings`, `crons`, `custom_domains`, `routes`, `d1_migrations`, `resources`, `assets` and `bundle`. A section with `known: false` couldn't be read; say so, don't call it unchanged. Show the user anything removed or deleted, and pending D1 migrations, before a production ship. On a VPS or AWS target `--dry-run` is refused (`not supported for provider ... yet`) and nothing is built or changed.

Preview first, then production:

```bash
nextdeploy ship --verify --json -e pr-<number>   # isolated preview environment (Cloudflare)
nextdeploy ship --verify --json                  # production, only with the user's go-ahead
```

`--json` prints one result object on stdout when the deploy ends, and the logs go to stderr. Read `status` (`success` or `failed`), `live_url`, and on failure `stage` (`config`, `build`, `deploy`, `connect`, `upload`, `activate`, `verify`) and `error`. When `stage` is `build`, read `diagnostics`: each entry has `kind`, `file`, `line`, `message` and a `hint`. Fix those first. The full compiler output is on stderr if you need more.

On a VPS the result also has `waf_mode`. It is `detect` unless `app.waf.mode` in `nextdeploy.yml` says otherwise: the Coraza WAF logs attacks to `/var/log/caddy/audit.log` but doesn't block them, and `ship` prints a note saying so. That is expected, not a failure. Don't switch it to `block` (403 for flagged requests) or `off` yourself; tell the user and let them choose. `security check` reports `detect` as medium and `off` as high.

It also has `csp_mode`. It is `report-only` unless `app.csp.mode` says `enforce`: browsers report what the generated Content-Security-Policy would block and block nothing, and `ship` prints a note while the mode is not set. That is expected, not a failure. If the user wants to enforce it, add the sources the browser console reports under `app.csp.allow` (per directive: `script-src`, `frame-src`, `connect-src`, `img-src`, `style-src`, `font-src`, `media-src`, `default-src`) first; let the user decide when to set `enforce`.

**VPS with more than one server.** If `servers:` in `nextdeploy.yml` lists more than one, every VPS command (`ship`, `status`, `logs`, `logs traffic`, `rollback`, `secrets`, `security check`, `destroy`, `upgrade-daemon`, `prepare`) needs `--server <name>` (a server's `name` or `host`) or `--all`. Without either, the command fails before building or connecting (`ship --json` reports `stage: "config"`) and lists the servers. Ask the user whether they mean one server or all of them; don't pick.

`ship --all --json` deploys one release to every server. It stages on all of them, then switches them in health-gated batches. If one fails, the servers that already switched go back to their previous release. The report has `fleet.nodes`, one per server, with `state` (`live`, `rolled_back`, `failed`, `staged`, `skipped`), plus `drained: true` on each server taken out of a Cloudflare load balancer for its switch, and `manually_drained: true` on a server that was already drained by hand (it stays out of rotation; tell the user). If a server is unreachable, it refuses before the build with `stage: "connect"` and changes nothing. Tell the user which servers are down. Add `--allow-partial` only if they say to deploy without those servers. `status --all --json` shows each server's live `release` and `mixed_releases`. `rollback --all` sends every server back to the same release, and `rollback --release <id>` targets an exact release. If a server reports a daemon too old for fleet deploys, run `nextdeploy upgrade-daemon --all`. Over MCP, pass `server`, or `all_servers: true` (ship, status, rollback).

**Load balancer.** With `ingress.type: cloudflare_lb` in `nextdeploy.yml`, run `nextdeploy ingress apply --dry-run`, then `nextdeploy ingress apply`, once and again after adding or removing a server (it needs `CLOUDFLARE_API_TOKEN` and an account id; it finds the zone from `app.domain` unless `CLOUDFLARE_ZONE_ID` or `ingress.zone_id` is set). `ship --all` then drains each server around its switch, and refuses before the build if `deployment.batch_size` would drain every server still in rotation. A server drained by hand stays drained. If it reports it couldn't put a server back, run the `nextdeploy undrain <server>` it names. `nextdeploy ingress status --json` shows which servers are in rotation. Ask before `drain` on production. With `ingress.type: external`, re-run `nextdeploy prepare --all` after changing `ingress.trusted_proxies`.

Before it builds, `ship --all` checks the app can run on several servers. Findings are in `readiness` (`level`, `code`, `message`, `fix`); any `error` stops it with `stage: "config"` and nothing changed. `CACHE_NOT_SHARED` means the app revalidates (ISR, `revalidatePath`, `revalidateTag`, `"use cache"`) and each server would keep its own cache: tell the user and suggest `nextdeploy cache init` plus a Redis they run. Don't set `deployment.shared_cache: none` yourself; that's their call. For `REDIS_URL_MISSING`, ask the user for the URL and set it with `secrets set --all`. Every VPS ship pins the Server Actions key by itself (`actions_key` in the JSON; `none` means the shipped build wasn't made with a pinned key, and `ship --force` rebuilds); if the servers hold two different keys it stops with `stage: "config"`: ask the user which value to keep, don't pick one. A server with no usable SSH key is `stage: "config"` too. A missing `key_path` file is fine when `SSH_PRIVATE_KEY_<SERVER>`, `SSH_PRIVATE_KEY` or ssh-agent holds the key (CI does this, with the same `nextdeploy.yml`); otherwise ask the user to fix the server's entry or set the variable. Never write the key to a file yourself. `--allow-partial` doesn't skip it. Neither does it skip a host key that doesn't match `known_hosts`: that can be an attack, so tell the user and let them check the server's fingerprint; never remove the entry yourself. `TLS_NEEDS_DNS01` (a domain on several servers): suggest `ssl_config.dns_provider: cloudflare`, `nextdeploy prepare --all`, and a Cloudflare token the user gives you for `secrets set --all NEXTDEPLOY_DNS_API_TOKEN=...` (`DNS_TOKEN_MISSING` until every server has it). `ship --server <name>` on a several-server config reports the same checks as warnings. `nextdeploy build` alone reads the pinned Server Actions key from the servers, read-only. If `--verify` fails after `ship --all`, check `status --all` before suggesting `rollback --all`.

The first VPS ship after upgrading NextDeploy pins the Server Actions key (`actions_key: "generated"`) and changes every action ID once: tell the user that pages opened before it need a reload. If forms fail with `Failed to find Server Action` after every deploy, `actions_key` is `none`: read the ship's `Server Actions key` warning, and suggest `ship --force` when it says the build wasn't made with the pinned key. If a VPS command fails with `nextdeployd is restarting into an update it just installed; retry in a few seconds`, wait for the running deploy to finish (usually seconds) and run it again. That's not a failed deploy. `nextdeployd is restarting; retry in a few seconds` means an `upgrade-daemon` restart is waiting on a deploy: retry the same way. `secrets set`/`unset` and `stop` are refused with `another deploy or rollback for "<app>" is already in progress` while a ship, rollback or destroy of that app runs: wait for it and retry.

Other useful flags:
- `--force` / `-f`: full rebuild when the incremental cache is stale.
- `--canary <1-99>` (Cloudflare): send a percentage of traffic to the new version, then run `nextdeploy promote [-e <env>]` to take it to 100%.
- `--full-sync` (Cloudflare): check every R2 asset instead of trusting the last deploy's sync manifest. Use it if someone changed the R2 bucket outside NextDeploy, or assets are missing although `ship` said they were unchanged.
- `-v`: verbose logs. Use only when you're debugging, because the output is long. Without it, the log ends with a recap of every warning and error; with `--json`, read `warnings` instead (it has every finding with or without `-v`).

Cloudflare: a deploy never deletes a Worker secret. If `ship` warns that secrets on the live Worker are not in this deploy, tell the user which ones and why (the warning gives each one's reason and fix). Deleting them (`nextdeploy secrets unset KEY`, or `serverless.cloudflare.delete_stale_secrets: true` for one deploy) is the user's call.

### 5. Verify

```bash
nextdeploy status --json [-e <env>]
nextdeploy logs --errors --since 10m --json [--environment <env>]   # on logs, -e means --errors
```

`status --json` has `healthy` and exits 1 when it's false. Report the live URL and the status to the user. Don't say a deploy worked until `healthy` is true.

### 6. When it fails

1. **The build failed.** Work through `diagnostics` from `ship --json` (or the "next build failed with N problem(s)" list at the end of the log), fix each one in the app code, and ship again. What the kinds usually mean:
   - `type_error`, `syntax_error`: fix the code at `file:line`.
   - `module_not_found`: install the package, or fix the import path.
   - `client_api_in_server_component`: add `"use client"`, or move the hook into a Client Component.
   - `server_api_in_client_component`: move the server-only call into a Server Component or Server Action.
   - `dynamic_server_usage`, `missing_suspense_boundary`: the route reads request data but is being prerendered. Wrap the dynamic part in `<Suspense>` or make the route dynamic.
   - `prerender_error`: the page threw at build time, usually because an env var or database the build needs is missing. Ask the user before adding secrets.
2. **The smoke check failed** (`--verify` exits non-zero). Look at `nextdeploy logs --errors --json` and fix the cause.
3. **Production is broken right now.** Tell the user and propose a rollback. Once they agree:
   ```bash
   nextdeploy rollback [--steps 1 | --to <sha>] [-e <env>]
   nextdeploy status --json
   ```
4. **Two fix attempts haven't worked.** Stop, record a checkpoint (next section), and hand over to the user.

## Handing over to a person or another agent

If `.nextdeploy/trace/` exists, `ship` already records its events and keeps `takeover.md` up to date. Record a checkpoint at milestones and whenever you get stuck:

```bash
nextdeploy trace checkpoint -m "<what you were doing>" \
  --agent claude-code --model <your model id> \
  --unfinished "<what's left / what's blocking>"
nextdeploy trace status
```

Then tell the user they can run `nextdeploy takeover -o` to read the brief and open the files you changed, or `nextdeploy trace resume --agent <name>` to hand off to another agent.

## Commands that need explicit permission

| Command | Why |
|---|---|
| `nextdeploy destroy --yes` | Deletes infrastructure. Never run it unless the user asks for exactly this. |
| `nextdeploy ship` (production) | Puts the change in front of real users. |
| `nextdeploy rollback` (production) | Changes live traffic. |
| `nextdeploy secrets prune --apply` | Deletes secrets. Run it without `--apply` first; that's a dry run. |
| `nextdeploy prepare` / `upgrade-daemon` | Changes the VPS itself. |

## About the MCP server

If the `nextdeploy_*` MCP tools are connected, you can use them instead of the shell commands. They run the same CLI commands and return JSON:

| Instead of | Use |
|---|---|
| `nextdeploy plan --json` | `nextdeploy_plan` (returns `drift`) |
| `nextdeploy ship --verify --json -e <env>` | `nextdeploy_ship` with `environment` (returns `result`, with `diagnostics` on a build failure, and `log_tail`) |
| `nextdeploy status --json` | `nextdeploy_status` (returns `healthy`) |
| `nextdeploy logs --errors --since 15m --json` | `nextdeploy_logs` |
| `nextdeploy logs traffic --since 24h --json` (VPS) | `nextdeploy_traffic` |
| `nextdeploy security check --json` (VPS) | `nextdeploy_security_check` |
| `nextdeploy rollback` | `nextdeploy_rollback` |
| `nextdeploy trace checkpoint` | `nextdeploy_trace` |
| `nextdeploy ingress status --json` | `nextdeploy_ingress_status` |
| `nextdeploy ingress apply --json` | `nextdeploy_ingress_apply` (`dry_run` required; applying needs `confirm: true`) |
| `nextdeploy drain <server>` / `undrain <server>` | `nextdeploy_drain` / `nextdeploy_undrain` (need `confirm_production: true`) |

`nextdeploy_ship` and `nextdeploy_rollback` refuse production unless you pass `confirm_production: true`. Only pass it after the user has said yes in this conversation. These tools, and `nextdeploy_ingress_apply`, `nextdeploy_drain` and `nextdeploy_undrain`, are marked destructive, so the client may ask the user too; a client with elicitation gets a confirmation prompt from the server, and if the user declines the tool returns an error and nothing runs. A client without elicitation gets production refused (the error says the client "cannot show NextDeploy's confirmation prompt"): tell the user, and offer a preview environment or the CLI command for them to run. Never suggest `--trust-client-approval` on your own; that is the user's choice. Don't retry a declined or refused call. Ground rule 4 still applies. Secrets, `apply`, `promote`, and `destroy` aren't available over MCP. Use the CLI for those.

### Reporting a bug in NextDeploy itself

`nextdeploy_report_issue` reports a bug in NextDeploy to github.com/aynaash/nextdeploy. Use it only when NextDeploy's own logic failed: a panic or crash in `nextdeploy`, a wrong generated config, a step that breaks on a valid `nextdeploy.yml`, a `--json` result that contradicts what happened. Don't use it for missing secrets or credentials, bad DNS, wrong server access, network errors, provider outages, or build errors in the app's code; fix those or tell the user. Before reporting, reproduce the failure or run `nextdeploy_plan` to rule out the config.

1. Call it without `confirm`, with `summary`, `failed_step`, `error_excerpt`, `why_nextdeploy` (your evidence it isn't the user's setup) and `reproduced`. It returns a scrubbed draft and sends nothing. Read `warnings`: one that says the error looks like a user-side problem usually means you shouldn't report it.
2. Show the user the `title` and `body`, and `possible_duplicates` if any.
3. Only if they approve, call again with the same arguments and `confirm: true`. The server asks them too, then files it with their `gh`, or comments on an open issue with the same fingerprint. Give the user the returned `issue_url`.

`status: "needs_manual_filing"` means your client can't show NextDeploy's confirmation prompt (no elicitation); filing always needs it, whatever `--trust-client-approval` says. Nothing was filed: give the user `prefilled_url` to review and submit the issue themselves. `status: "gh_unavailable"` means `gh` is missing or signed out: give the user `prefilled_url` to file it in their browser. `status: "already_reported"` means this project already filed this bug: give them `issue_url` and don't report it again.

In nextdeploy v1.2.1 and earlier, `plan`, `status`, `ship`, and `rollback` over MCP returned placeholder results. If `nextdeploy version` shows one of those versions, use the CLI instead.
