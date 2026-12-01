---
title: MCP tool schemas
lede: What each of the 8 NextDeploy MCP tools does, what it takes, and what it returns.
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

Every tool takes an optional `project_dir`: the folder with `nextdeploy.yml`. Leave it out and the server uses the folder it was started in, which for Claude Code, Cursor and Antigravity is your project.

Every tool that takes an `environment` treats an empty value, or `production`, as production. Anything else (`pr-42`, `staging`) is a separate preview stack. Environment names are lowercase letters, digits and hyphens.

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

---

## `nextdeploy_status`

Asks the provider (or the daemon on your VPS) what's running and probes the live URL.

```json
{
  "type": "object",
  "properties": {
    "environment": { "type": "string" },
    "project_dir": { "type": "string" }
  }
}
```

Result:

```json
{ "healthy": true, "status": { "…": "the same JSON as nextdeploy status --json" } }
```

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
    "project_dir": { "type": "string" }
  }
}
```

---

## `nextdeploy_security_check`

VPS only. Looks for signs the server was hacked and for open doors. Returns `verdict` (`possible-compromise`, `at-risk`, `needs-attention` or `no-signs-found`) and `findings`, worst first. Findings are an answer, not an error: `isError` stays false even when the CLI exits 2 or 3. The tool never accepts changes into the baseline. Only a person should do that, with `nextdeploy security check --accept`.

```json
{
  "type": "object",
  "properties": {
    "environment": { "type": "string" },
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
    "environment": { "type": "string" },
    "confirm_production": { "type": "boolean", "description": "Required for production." },
    "project_dir": { "type": "string" }
  }
}
```

Use `steps` or `to`, not both. Run `nextdeploy_status` afterwards to check it worked.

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

## Not available over MCP

Secrets, `apply`, `destroy`, `promote` and server setup (`prepare`) are CLI only. Secrets need values that shouldn't pass through a model, and the others are rare enough that a person should run them.
