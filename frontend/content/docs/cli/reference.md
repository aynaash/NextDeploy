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
- `--verbose` / `-v`: Print streaming progress for asset uploads and deployment steps.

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

`status` is `success` or `failed`. On failure, `stage` says where it stopped: `config`, `build`, `deploy`, `connect`, `upload`, `activate` or `verify`. The full build or deploy output is on stderr.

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

`kind` is one of `type_error`, `module_not_found`, `syntax_error`, `client_api_in_server_component`, `server_api_in_client_component`, `dynamic_server_usage`, `missing_suspense_boundary`, `prerender_error`, `out_of_memory`, `build_error`. Prerender problems carry `route` instead of (or as well as) `file`. Without `--json`, the same list is printed at the end of the build log with a `fix:` line under each one. On success you also get `live_url`, plus `preview_url` and `worker_name` on Cloudflare, or `server` on a VPS.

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
```

#### Flags
- `--steps <int>`: Number of releases to roll back (default: 1).
- `--to <sha>`: The git commit of the release to roll back to.
- `--environment` / `-e <name>`: Roll back a named environment.

---

### `nextdeploy status`
Asks the provider (or the daemon on your VPS) what's running and requests the live URL.

```bash
nextdeploy status
nextdeploy status --json -e pr-42
```

With `--json` you get the same core fields on every target: `healthy`, `status` (for example `Online (HTTP 200 - 84ms)`, `Degraded (HTTP 500 - 120ms)` or `Unreachable (...)`), `live_url`, `app`, `target` and `environment`. A VPS also gets `service` (the systemd state, PID and memory). Serverless targets also get `resources`. In `--json` mode, `status` exits 1 when `healthy` is false, so you can use it as a CI gate.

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

---

### `nextdeploy prepare`
Sets up a Linux VPS over SSH, once: installs Caddy, configures sandboxed systemd services, enables cgroups v2, and prepares `/opt/nextdeploy/`.

```bash
nextdeploy prepare [flags]
```

#### Flags
- `--server` / `-s <name>`: Prepare one server defined in `nextdeploy.yml`.
- `--all`: Prepare every configured server, one after another.
- `--allow-root`: Allow setup to run as root.
- `--skip-runtimes`: Skip Node.js/Bun runtime installation.
- `--skip-hardening`: Skip all hardening: logrotate, fail2ban, SSH hardening, the firewall and automatic security updates.
- `--skip-firewall`: Harden the host but leave the firewall alone (for a host that serves other ports, or one your provider firewalls).
- `--stream`: Stream raw remote SSH output to your terminal.
- `--verbose` / `-v`: Enable detailed diagnostic output.

---

### `nextdeploy security check`
VPS only. Looks for signs the server was hacked and for open doors. See [Security check](/docs/operations/security-check).

```bash
nextdeploy security check
nextdeploy security check --accept   # the changes it found are yours
```

#### Flags
- `--json`: The report as JSON.
- `--accept`: Record the current state (keys, accounts, cron jobs, services, listeners) as expected.
- `--verbose` / `-v`: Also list passed checks.
- `--environment <env>`: A named environment.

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
