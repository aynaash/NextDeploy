---
title: Agent-first infrastructure
lede: How NextDeploy lets AI coding agents deploy, read build errors, and roll back without a human at the terminal.
status: ready
sourceRef: shared/agenttrace, cli/cmd/ship.go
related:
  - title: Agent Trace Architecture
    href: /docs/agent-trace/architecture
  - title: CLI & Human Takeover
    href: /docs/agent-trace/cli-takeover
  - title: Trace Command Reference
    href: /docs/cli/trace
---

## Why this exists

Coding agents (Google Antigravity IDE, Anthropic Claude Code, Cursor, Windsurf, Devin, Kiro) can write a Next.js app with Server Components, Server Actions, dynamic routes and database models in minutes. Writing the code is no longer the slow part.

Deploying it is. Most deploy tooling assumes a person is clicking through a console or reading terminal output. An agent trying to build, deploy or debug runs into a few walls:

- Interactive prompts. A headless agent hangs when a CLI asks for confirmation.
- Noisy logs. When a Next.js build fails, the agent gets 2,000 lines of ANSI-colored text instead of a pointer to the problem.
- Databases. The agent can write Prisma or Drizzle code, but creating and binding the database (D1, Postgres, SQLite) still needs a person in a console.
- False success. An agent sees exit code 0 and assumes it worked, even when SSR routes are returning HTTP 500 or hitting hydration mismatches.

NextDeploy is built so an agent can drive the whole deploy itself.

---

## The five pieces

### 1. MCP tools
Agents can call NextDeploy through [MCP tools](/docs/mcp/tools) instead of shelling out to bash. Each tool runs the real CLI command and returns JSON:
- `nextdeploy_inspect`: routes, Server Actions and integrations from the last build.
- `nextdeploy_plan`: a dry run of Cloudflare resource changes.
- `nextdeploy_ship`: builds, deploys and smoke-checks. Production needs `confirm_production`.
- `nextdeploy_status` and `nextdeploy_logs`: is it up, and what's failing.
- `nextdeploy_traffic` and `nextdeploy_security_check` (VPS): who is hitting the server, and whether it shows signs of a break-in.
- `nextdeploy_rollback`: back to an earlier release.
- `nextdeploy_trace` and `nextdeploy_takeover`: checkpoints and handoff.
- `nextdeploy_report_issue`: when a failure is NextDeploy's own bug, draft a GitHub issue with secrets and hosts removed, and file it only after you approve. Reports come back to the project labeled `agent-reported`, so what agents hit in real deploys feeds the next fix.

### 2. Output an agent can read
`ship`, `plan`, `status`, `logs` and `target` take `--json`. Logs go to stderr, so stdout is only JSON. `ship --json` always ends with one result object, saying whether it worked, the live URL, and, on failure, the stage that failed (`build`, `deploy`, `verify` and so on). Commands never wait on a prompt when the MCP server runs them, so a headless agent can't hang.

When `next build` fails, NextDeploy reads the compiler output and turns it into `diagnostics`: the file, line, what kind of problem it is, and how to fix it. It understands Turbopack and webpack output from Next 14 to 16:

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

The kinds are `type_error`, `module_not_found`, `syntax_error`, `client_api_in_server_component`, `server_api_in_client_component`, `dynamic_server_usage`, `missing_suspense_boundary`, `prerender_error`, `out_of_memory`, `build_error`. `build_error` is the fallback when it recognizes the failure but not its type. The raw compiler output is still on stderr if the agent needs more.

### 3. Preview environments
Agents work best with a fast feedback loop. On Cloudflare, `nextdeploy ship -e pr-42` deploys a separate copy of the app: its own Worker, R2 bucket and resources, named `<app>-pr-42`. You can try changes there without touching production. Preview environments are Cloudflare only for now.

### 4. Databases and storage
On Cloudflare, NextDeploy creates the D1 databases, KV namespaces, R2 buckets and other resources you declare in `nextdeploy.yml` and binds them to the Worker. `nextdeploy init --target cloudflare --db d1` sets up a D1 database for a new app. On a VPS you bring your own database and pass the connection string with `nextdeploy secrets set`.

### 5. Verification
`nextdeploy ship --verify` fails the deploy if the post-deploy smoke check doesn't pass, so the agent can't mistake exit code 0 for success. On a VPS the check requests `https://<app.domain>` for up to 30 seconds after cutover. The daemon also keeps the previous release running if the new one fails to start: it only flips the `current` symlink and the Caddy route once the new process is up. Neither of these rolls back a release that starts fine but then misbehaves. For that, the agent checks `nextdeploy status` and asks you before running `nextdeploy rollback`.

---

## Sending Next.js runtime errors to the trace

To get runtime errors from Server Components, Server Actions and API routes into the NextDeploy trace stream, add `instrumentation.ts` and `app/global-error.tsx` to your app.

This is for local development: `next dev` or `next start` on your own machine, in the same folder as `.nextdeploy/trace/`. It writes to the local disk, so it does nothing on Cloudflare Workers or Lambda, and on a VPS the events land on the server, not where your agent is. For deployed apps, use `nextdeploy logs --errors --json` instead.

### 1. `instrumentation.ts`
```typescript
import fs from 'node:fs';
import path from 'node:path';

export async function register() {
  if (process.env.NEXT_RUNTIME === 'nodejs') {
    appendTraceEvent({
      type: 'runtime_boot',
      runtime: 'nodejs',
      timestamp: new Date().toISOString(),
    });
  }
}

export function onRequestError(
  err: { digest: string } & Error,
  request: {
    path: string;
    method: string;
    headers: { [key: string]: string };
  }
) {
  appendTraceEvent({
    type: 'server_error',
    digest: err.digest,
    message: err.message,
    stack: err.stack,
    route: request.path,
    method: request.method,
    timestamp: new Date().toISOString(),
  });
}

function appendTraceEvent(event: Record<string, unknown>) {
  try {
    const traceDir = path.join(process.cwd(), '.nextdeploy', 'trace');
    if (fs.existsSync(traceDir)) {
      const eventsFile = path.join(traceDir, 'events.json');
      let events: unknown[] = [];
      if (fs.existsSync(eventsFile)) {
        events = JSON.parse(fs.readFileSync(eventsFile, 'utf8'));
      }
      events.push(event);
      fs.writeFileSync(eventsFile, JSON.stringify(events, null, 2), 'utf8');
    }
  } catch {
    // Graceful no-op in production
  }
}
```

### 2. Global error boundary (`app/global-error.tsx`)
```tsx
'use client';

import { useEffect } from 'react';

export default function GlobalError({
  error,
  reset,
}: {
  error: Error & { digest?: string };
  reset: () => void;
}) {
  useEffect(() => {
    // /api/__agent_trace is a route you add yourself; NextDeploy doesn't ship one.
    if (process.env.NODE_ENV === 'development') {
      fetch('/api/__agent_trace', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({
          type: 'client_hydration_error',
          message: error.message,
          stack: error.stack,
          digest: error.digest,
        }),
      }).catch(() => {});
    }
  }, [error]);

  return (
    <html>
      <body className="p-8 text-center bg-slate-950 text-white">
        <h2 className="text-xl font-bold mb-4">Application Runtime Error</h2>
        <button
          onClick={() => reset()}
          className="px-4 py-2 bg-emerald-600 rounded-lg text-sm font-semibold"
        >
          Retry
        </button>
      </body>
    </html>
  );
}
```

### 3. Agent instructions (`AGENTS.md` / `.cursorrules`)
Put something like this in your agent's instructions file so it knows when to checkpoint, deploy and hand off:
```markdown
# Agent Instructions: Continuous Development & Deployment

1. Checkpointing Context:
   - Run `nextdeploy trace checkpoint -m "<summary>"` before major refactors and after milestones.
2. Validating & Deploying:
   - Preview: `nextdeploy ship --verify -e pr-<number>`
   - Check it: `nextdeploy status --json`
   - Production: `nextdeploy ship --verify`, only after the user says yes
3. Autonomous Handoff Protocol:
   - If blocked or failing SSR probes for 2 iterations, save a checkpoint with `nextdeploy trace checkpoint` so the developer can take over via `nextdeploy takeover -o`.
```
