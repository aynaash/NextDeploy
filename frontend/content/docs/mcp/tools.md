---
title: MCP tool schemas
lede: What each of the 15 NextDeploy MCP tools does, what it takes, and what it returns.
status: ready
sourceRef: cli/cmd/mcp.go
related:
  - title: MCP Server Overview
    href: /docs/mcp/server
  - title: Agent Rules & Prompts
    href: /docs/mcp/prompt-engineering
  - title: CLI Reference
    href: /docs/cli/reference
---

## Tools

| Tool | Runs | Changes anything? |
| :--- | :--- | :--- |
| `nextdeploy_inspect` | reads `.nextdeploy/metadata.json` | No |
| `nextdeploy_plan` | `nextdeploy plan --json` | No |
| `nextdeploy_status` | `nextdeploy status --json` | No |
| `nextdeploy_logs` | `nextdeploy logs --errors --since <since> --json` | No |
| `nextdeploy_traffic` | `nextdeploy logs traffic --since <since> --json` (VPS) | No |
| `nextdeploy_security_check` | `nextdeploy security check --json` (VPS) | No |
| `nextdeploy_ship` | `nextdeploy ship --json --verify` | Yes. Production needs `confirm_production` |
| `nextdeploy_rollback` | `nextdeploy rollback` | Yes. Production needs `confirm_production` |
| `nextdeploy_trace` | writes `.nextdeploy/trace/checkpoint.json` | Local files only |
| `nextdeploy_takeover` | reads `.nextdeploy/trace/` | No |
| `nextdeploy_ingress_status` | `nextdeploy ingress status --json` (load balancer) | No |
| `nextdeploy_ingress_apply` | `nextdeploy ingress apply --json` (load balancer) | Yes, unless `dry_run`. Applying needs `confirm` |
| `nextdeploy_drain` | `nextdeploy drain <server> --json` (load balancer) | Yes. Needs `confirm_production` |
| `nextdeploy_undrain` | `nextdeploy undrain <server> --json` (load balancer) | Yes. Needs `confirm_production` |
| `nextdeploy_report_issue` | drafts a bug report about NextDeploy; with `confirm`, `gh issue create` | Only with `confirm`, after you approve. Files one GitHub issue |

The tools that change production (ship, rollback, ingress apply, drain, undrain) are annotated `destructiveHint: true`, so clients that honor it ask you before running them. The server also asks you itself: if your client supports MCP elicitation, you get a confirmation prompt and nothing runs if you decline. If it doesn't, the server can't ask, so it refuses the production change unless you started it with `--trust-client-approval` (see [Clients that can't ask you](/docs/mcp/server#clients-that-cant-ask-you)).

Every tool takes an optional `project_dir`: the folder with `nextdeploy.yml`. Leave it out and the server uses the folder it was started in, which for Claude Code, Cursor and Antigravity is your project.

Every tool that takes an `environment` treats an empty value, or `production`, as production. Anything else (`pr-42`, `staging`) is a separate preview stack. Environment names are lowercase letters, digits and hyphens.

The VPS tools (`ship`, `status`, `logs`, `traffic`, `security_check`, `rollback`) also take an optional `server`: a server's `name` or `host` from `nextdeploy.yml`. Leave it out when `nextdeploy.yml` lists one server. When it lists more than one, the tool fails without it, and the error lists the servers (for `nextdeploy_ship`, `result.stage` is `config`). Ask the user which server, then call again with `server`. Only that server is contacted.

`nextdeploy_ship`, `nextdeploy_status` and `nextdeploy_rollback` also take `all_servers: true`, which acts on every server (the CLI's `--all`). You can't pass it together with `server`.

### When a tool fails

If the CLI exits non-zero, the result has `isError: true` and looks like this:

```json
{
  "command": "nextdeploy ship --verify --environment pr-42",
  "exit_code": 1,
  "output": "…the last ~12 KB of CLI output…",
  "stderr": "…"
}
```

`timed_out: true` or `canceled: true` show up when the call hit its time limit or you cancelled it. Read `output` to see what went wrong. It's the same text you'd see in a terminal, without the colors.

---

## `nextdeploy_inspect`

Returns the metadata from the last `nextdeploy build` or `ship`: routes and how each one renders, Server Actions, middleware matchers and detected integrations. If the app hasn't been built yet you get `{"status": "unbuilt"}` instead of an error.

```json
{
  "type": "object",
  "properties": {
    "project_dir": { "type": "string" }
  }
}
```

---

## `nextdeploy_plan`

A dry run. It compares the Cloudflare resources declared in `nextdeploy.yml` (Hyperdrive, Queues, Vectorize, AI Gateway, DNS) with what's in your account and returns the diff. It changes nothing. Cloudflare targets only: on a VPS or AWS project it returns an error that says so.

```json
{
  "type": "object",
  "properties": {
    "environment": { "type": "string", "description": "e.g. 'staging' or 'pr-42'. Empty means production." },
    "only": { "type": "string", "description": "'dataplane', 'edge', or 'dataplane,edge'." },
    "project_dir": { "type": "string" }
  }
}
```

Result:

```json
{ "drift": false, "plan": { "…": "the same JSON as nextdeploy plan --json" } }
```

`drift: true` means an immutable resource doesn't match (for example a Vectorize index with the wrong dimensions). Nothing can fix that automatically, so stop and ask the user.

---

## `nextdeploy_ship`

Builds the app and deploys it to the target in `nextdeploy.yml`. This can take several minutes. The call times out after 30 minutes.

```json
{
  "type": "object",
  "properties": {
    "environment": { "type": "string", "description": "e.g. 'pr-42'. Empty means production." },
    "server": { "type": "string", "description": "VPS only: server name or host. Required when nextdeploy.yml lists more than one." },
    "all_servers": { "type": "boolean", "description": "VPS only: deploy one release to every server (--all)." },
    "allow_partial": { "type": "boolean", "description": "With all_servers: skip unreachable servers instead of refusing. Only with the user's approval." },
    "confirm_production": { "type": "boolean", "description": "Required for production. Only set after the user approves." },
    "verify": { "type": "boolean", "description": "Fail if the post-deploy smoke check fails. Default true." },
    "force": { "type": "boolean", "description": "Full rebuild even if the build cache matches." },
    "canary": { "type": "integer", "description": "Cloudflare only: 1-99 percent of traffic to the new version." },
    "project_dir": { "type": "string" }
  }
}
```

Result:

```json
{
  "result": {
    "status": "success",
    "live_url": "https://my-app-pr-42.example.workers.dev",
    "preview_url": "https://my-app-pr-42.example.workers.dev",
    "verified": true,
    "build": "fresh",
    "git_commit": "a1b2c3d",
    "duration_ms": 48211
  }
}
```

On failure, `isError` is true, `result.status` is `failed`, `result.stage` says where it stopped (`config`, `build`, `deploy`, `connect`, `upload`, `activate`, `verify`), and `log_tail` has the end of the build or deploy output. For a build failure, `result.diagnostics` lists each problem with `kind`, `file`, `line`, `message` and a `hint`. Fix those, then ship again. Read `log_tail` only if the diagnostics aren't enough.

`verify` makes the deploy fail when the smoke check fails. On a VPS the check requests `https://<app.domain>` for up to 30 seconds. It doesn't roll back for you. If production is broken after a failed verify, check `nextdeploy_status` and use `nextdeploy_rollback`.

With `canary`, finish the rollout from the CLI with `nextdeploy promote`.

With `all_servers`, `result.server` is `"all"` and `result.fleet` has one entry per server: `server`, `state` (`live`, `rolled_back`, `failed`, `staged`, `skipped` or `unchanged`), `previous_release`, `drained` (behind a Cloudflare load balancer: taken out of rotation for its switch), `manually_drained` (already out of rotation before the deploy: it stays out) and `error`, plus `release_id`, `partial` and `failed_phase`. See [Deploying to every server](/docs/cli/reference#deploying-to-every-server-vps). If a server can't be reached, the deploy is refused before the build (`result.stage` is `connect`) and the error mentions `allow_partial`. Don't set `allow_partial` yourself. Tell the user which servers are down and let them decide.

With `all_servers`, `result.readiness` lists the multi-server checks as `{level, code, message, fix}` (see [Shared state](/docs/cli/reference#shared-state-readiness)). An `error` such as `CACHE_NOT_SHARED` refuses the deploy with `result.stage` `config` and nothing changed. Report it to the user. Don't set `deployment.shared_cache: none` yourself. A host key that doesn't match `known_hosts` is a `config` error for that server, never skipped: tell the user to check the fingerprint; don't edit `known_hosts`. With `server` on a config with several servers, `result.readiness` has the same checks as warnings. On a VPS, `result.waf_mode` is the site's WAF mode, and `result.actions_key` says where the build's Server Actions key came from (`env`, `server`, `generated` or `none`, which it also is when the shipped build wasn't made with the key; see [Server Actions key](/docs/cli/reference#server-actions-key-vps)).

---

## `nextdeploy_status`

Asks the provider (or the daemon on your VPS) what's running and probes the live URL.

```json
{
  "type": "object",
  "properties": {
    "environment": { "type": "string" },
    "server": { "type": "string" },
    "all_servers": { "type": "boolean" },
    "project_dir": { "type": "string" }
  }
}
```

Result:

```json
{ "healthy": true, "status": { "…": "the same JSON as nextdeploy status --json" } }
```

With `all_servers`, `status.servers` has one row per server (`server`, `reachable`, `release`, `service`, `error`), and `status.mixed_releases` is true when they aren't all on one release. `healthy` needs every server online on the same release.

`healthy: false` means the app is degraded, unreachable or not deployed. That's a real answer, not a tool error, so `isError` stays false. `status.status` reads like `Online (HTTP 200 - 84ms)` on every target, and `status.live_url` is the URL that was checked.

---

## `nextdeploy_logs`

Returns recent errors as a grouped summary: which routes are failing, how often, and whether the fault is in your app, in NextDeploy or in the platform.

```json
{
  "type": "object",
  "properties": {
    "since": { "type": "string", "description": "Go duration: '15m', '1h', '24h'. Default '15m'." },
    "route": { "type": "string", "description": "e.g. '/api/checkout'." },
    "all": { "type": "boolean", "description": "Include non-error events." },
    "environment": { "type": "string" },
    "server": { "type": "string" },
    "project_dir": { "type": "string" }
  }
}
```

The historical query (`since`) works for Cloudflare Workers. On a VPS or AWS, `logs` streams instead, so the tool stops after 45 seconds and returns what it collected with `timed_out: true`.

---

## `nextdeploy_traffic`

VPS only. Who is hitting the app: requests per visitor class (`human`, `verified-bot`, `declared-bot`, `fake-bot`, `scanner`, `automation`), per country, and per serving layer (`caddy-static`, `go-sidecar`, `node` with the reason the sidecar passed it on). Includes crawler verification results and the IPs of fake bots and scanners.

```json
{
  "type": "object",
  "properties": {
    "since": { "type": "string", "description": "'1h', '24h', '7d'. Default '24h'." },
    "top": { "type": "integer", "description": "Rows per section, 1-200. Default 10." },
    "environment": { "type": "string" },
    "server": { "type": "string" },
    "project_dir": { "type": "string" }
  }
}
```

---

## `nextdeploy_security_check`

VPS only. Looks for signs the server was hacked and for open doors. Returns `verdict` (`possible-compromise`, `at-risk`, `needs-attention` or `no-signs-found`) and `findings`, worst first. Findings are an answer, not an error: `isError` stays false even when the CLI exits 2 or 3. The tool never accepts changes into the baseline. Only a person should do that, with `nextdeploy security check --accept`.

The open doors include ports 80/443 open to everyone on a server behind Cloudflare, and each app's WAF mode: `detect` (the default) is a medium finding and `off`, or a site still running Coraza with no rules, is high. `waf` lists every app's mode. Don't change `app.waf.mode` yourself; tell the user (see [The WAF](/docs/vps/caddy#the-waf)).

```json
{
  "type": "object",
  "properties": {
    "environment": { "type": "string" },
    "server": { "type": "string" },
    "project_dir": { "type": "string" }
  }
}
```

---

## `nextdeploy_rollback`

Points traffic at an earlier release. Nothing is rebuilt. NextDeploy keeps the last 5 releases.

```json
{
  "type": "object",
  "properties": {
    "steps": { "type": "integer", "description": "How many releases back, 1-5. Default 1." },
    "to": { "type": "string", "description": "Git commit SHA of the release to restore." },
    "release": { "type": "string", "description": "VPS only: exact release id, e.g. 1765000000-abc1234." },
    "environment": { "type": "string" },
    "server": { "type": "string" },
    "all_servers": { "type": "boolean" },
    "confirm_production": { "type": "boolean", "description": "Required for production." },
    "project_dir": { "type": "string" }
  }
}
```

Use one of `steps`, `to` or `release`. With `all_servers`, every server goes back to the same release, one at a time. It refuses when the servers are on different releases, unless `release` names the target (get the ids from `nextdeploy_status` with `all_servers`). Run `nextdeploy_status` afterwards to check it worked.

---

## `nextdeploy_trace`

Saves a checkpoint to `.nextdeploy/trace/checkpoint.json`: what the agent is doing, what's left, and which files git says have changed. Once the trace folder exists, `ship` also records its own events there.

```json
{
  "type": "object",
  "required": ["objective"],
  "properties": {
    "objective": { "type": "string", "description": "What you're working on and what's done." },
    "unfinished_work": { "type": "string", "description": "What's left or blocking." },
    "agent": { "type": "string", "description": "e.g. 'claude-code', 'cursor'." },
    "model": { "type": "string" },
    "project_dir": { "type": "string" }
  }
}
```

Older clients that send `message` instead of `objective` still work.

---

## `nextdeploy_takeover`

Returns the takeover brief: the latest checkpoint, the last deploy result and the touched files. It's the same thing `nextdeploy takeover` prints.

```json
{
  "type": "object",
  "properties": {
    "project_dir": { "type": "string" }
  }
}
```

---

## Load balancer tools

These four work with `ingress.type: cloudflare_lb` only (see [Load balancer](/docs/vps/load-balancer)). The load balancer serves production, so every change needs an explicit yes. `server` goes through the same check as in the other VPS tools: a name or host, never anything that starts with `-`.

### `nextdeploy_ingress_status`

Returns `{zone, monitor, pool, load_balancer}`. In `pool.origins`, a drained server has `enabled: false`. A `null` resource hasn't been created yet.

```json
{ "type": "object", "properties": { "project_dir": { "type": "string" } } }
```

### `nextdeploy_ingress_apply`

Creates or updates the monitor, pool and load balancer (and, with `tls_challenge: origin_ca`, installs the certificate). Returns `{dry_run, zone, changes, certificates, error}`. `dry_run` is required: call it with `true` first and show the user `changes`. `dry_run: false` is refused unless `confirm: true`.

```json
{
  "type": "object",
  "required": ["dry_run"],
  "properties": {
    "dry_run": { "type": "boolean" },
    "confirm": { "type": "boolean", "description": "Required when dry_run is false." },
    "rotate_cert": { "type": "boolean" },
    "project_dir": { "type": "string" }
  }
}
```

### `nextdeploy_drain` and `nextdeploy_undrain`

Take one server out of the load balancer, or put it back. Return `{server, in_rotation}`. `drain` refuses to take out the last server in rotation.

```json
{
  "type": "object",
  "required": ["server", "confirm_production"],
  "properties": {
    "server": { "type": "string" },
    "confirm_production": { "type": "boolean", "description": "Must be true." },
    "project_dir": { "type": "string" }
  }
}
```

---

## `nextdeploy_report_issue`

Reports a bug in NextDeploy itself to [github.com/aynaash/nextdeploy](https://github.com/aynaash/nextdeploy/issues). It's for failures of NextDeploy's own logic: a crash in `nextdeploy`, a wrong generated config, a step that breaks on a valid `nextdeploy.yml`. It's not for missing secrets or credentials, bad DNS, network or provider outages, or build errors in your app's code. The agent is told to reproduce the failure (or run `nextdeploy_plan`) first.

It takes two calls:

1. **Without `confirm`** it returns a draft and sends nothing: `{status: "draft", title, body, fingerprint, prefilled_url, warnings, possible_duplicates}`. The agent shows you the title and body. `warnings` flags an error that looks like your setup (a missing token, DNS) and a failure that wasn't reproduced. If `gh` is installed and signed in, `possible_duplicates` lists open issues with the same fingerprint.
2. **With `confirm: true`**, after you said yes, the server asks you itself through MCP elicitation, the same confirmation prompt as a production change. Filing always needs that prompt: `--trust-client-approval` doesn't apply to this tool. A client without elicitation gets `{status: "needs_manual_filing", prefilled_url}` and nothing is filed, so the agent hands you the link to review and submit yourself. That isn't an error. After you accept, it files the issue with your own `gh` CLI, labeled `agent-reported` and `needs-triage` (without labels if your account can't add them). If an open issue already has the same fingerprint, it adds a comment there instead. It returns `{status: "filed" | "commented", issue_url}`.

Without `gh`, or when `gh` isn't signed in, it returns `{status: "gh_unavailable", prefilled_url}`: open the link to file the issue yourself, with every field of the bug report form filled in. That isn't an error.

A project reports each bug once. The fingerprint is a hash of the failed step, the error line with times, paths, ids and numbers stripped, and NextDeploy's major.minor version. `.nextdeploy/reported.json` records each fingerprint filed from the project, and a second `confirm` returns `{status: "already_reported", issue_url}` without calling GitHub.

Nothing private leaves your machine. Everything the agent wrote and everything the server attaches goes through the same redaction as NextDeploy's logs, after the server registers the values in your `.env` files and secret-like environment variables. On top of that it removes token shapes (GitHub, Stripe, Slack, JWTs, private keys, `KEY=value` for secret-like keys), IPv4 addresses, the hosts and domains in `nextdeploy.yml`, and your project and home paths. The server attaches the NextDeploy version, OS and architecture, the target and environment, `nextdeploy.yml` with every secret, environment value and comment removed, and the latest checkpoint, trace event and takeover brief from `.nextdeploy/trace/`. The body goes to `gh` on stdin, never on the command line.

```json
{
  "type": "object",
  "required": ["summary", "failed_step", "error_excerpt", "why_nextdeploy", "reproduced"],
  "properties": {
    "summary": { "type": "string", "description": "One line: what went wrong in NextDeploy." },
    "failed_step": { "type": "string", "description": "The tool or phase, e.g. 'nextdeploy_ship/build'." },
    "error_excerpt": { "type": "string", "description": "The exact error output." },
    "why_nextdeploy": { "type": "string", "description": "Evidence it isn't config, network or credentials." },
    "reproduced": { "type": "boolean", "description": "Filing needs true." },
    "expected": { "type": "string" },
    "steps": { "type": "string" },
    "confirm": { "type": "boolean", "description": "true files it, after the user approved the draft." },
    "project_dir": { "type": "string" }
  }
}
```

It's annotated `readOnlyHint: false`, `destructiveHint: false`, `idempotentHint: false` and `openWorldHint: true`.

---

## Not available over MCP

Secrets, `apply`, `destroy`, `promote` and server setup (`prepare`) are CLI only. Secrets need values that shouldn't pass through a model, and the others are rare enough that a person should run them.
