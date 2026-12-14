---
title: Agent rules and prompts
lede: Instruction files you can drop into a repo so Cursor, Claude Code and Antigravity IDE deploy with NextDeploy correctly.
status: ready
sourceRef: cli/cmd/mcp.go
related:
  - title: MCP Server Overview
    href: /docs/mcp/server
  - title: MCP Tool Schemas
    href: /docs/mcp/tools
  - title: Agent-First Infrastructure
    href: /docs/agent-trace/agent-first-infra
---

## Overview

If you want a coding agent to build and deploy your app without you watching every step, give it written instructions. Each agent reads its own context file:
- `.cursorrules` (Cursor IDE)
- `CLAUDE.md` (Anthropic Claude Code / Claude Desktop)
- `AGENTS.md` (Standardized agent instructions)

---

## A general `AGENTS.md`

Put this in the root of any Next.js project that uses NextDeploy:

```markdown
# Agent Directives: Next.js Engineering with NextDeploy

You are an autonomous senior software engineer operating on this Next.js repository.

## 1. Context Continuity & Checkpointing (Handoff)
- Before beginning a complex refactor or after completing a significant milestone, snapshot your context:
  `nextdeploy trace checkpoint -m "<what you did and what remains>"`
- Never leave an unfinished feature without an updated checkpoint. The human developer may take over via `nextdeploy takeover -o`.

## 2. Infrastructure & Deployment Protocol
- NextDeploy manages all infrastructure across Linux VPS, Cloudflare Workers, and AWS.
- Configuration lives in `nextdeploy.yml`. Do not create separate `wrangler.toml` or `Dockerfile` configs unless explicitly instructed.
- Always validate infrastructure changes before deploying:
  `nextdeploy plan --json`
- Deploy to a preview environment first, always with the smoke check on:
  `nextdeploy ship --verify -e pr-<number>`
- Only deploy to production (`nextdeploy ship --verify`) after the user says yes.
- Confirm every deploy: `nextdeploy status --json`
- If deployment fails, read the error output and `nextdeploy logs --errors --since 15m --json`. Fix the root cause in application code or configuration rather than guessing.

## 3. When Production Breaks
- `--verify` fails the deploy when the smoke check fails. It does not roll back for you.
- If production is broken, tell the user and propose `nextdeploy rollback`. Don't run it without their yes.
- Read the trace for context:
  `nextdeploy trace status`
- If you cannot resolve a deployment error within 2 iterations:
  1. Record the blocking issue: `nextdeploy trace checkpoint -m "Blocked: <error>"`
  2. Stop and notify the human developer to run `nextdeploy takeover -o`.

## 4. When NextDeploy Itself Is Wrong
- Report a bug only when NextDeploy's own logic failed: a crash in `nextdeploy`, a wrong generated config, a step that breaks on a valid `nextdeploy.yml`.
- Not for missing secrets or credentials, DNS, network or provider outages, or errors in the app's own code.
- Reproduce it (or run `nextdeploy plan --json`) first, then call `nextdeploy_report_issue` without `confirm` and show the user the draft.
- Only pass `confirm: true` after the user says yes. If the tool returns a link instead, give the user the link.
```

---

## Claude Code skill

For Claude Code there's a ready-made skill in the repo at [`skills/nextjs-deploy/SKILL.md`](https://github.com/aynaash/NextDeploy/tree/main/skills/nextjs-deploy). It covers the whole loop: orient, plan, ship to a preview, verify, recover from a failure, and hand over. It also lists the commands an agent must never run without asking.

Install it for every project:

```bash
mkdir -p ~/.claude/skills/nextjs-deploy
curl -fsSL https://raw.githubusercontent.com/aynaash/NextDeploy/main/skills/nextjs-deploy/SKILL.md \
  -o ~/.claude/skills/nextjs-deploy/SKILL.md
```

Or commit it to one project at `.claude/skills/nextjs-deploy/SKILL.md`. Claude Code loads it when you ask it to deploy, check, or roll back the app. You can use it together with the [MCP server](/docs/mcp/server) or on its own.

---

## Cursor rules (`.cursorrules`)

```markdown
# NextDeploy Project Rules

- When modifying Next.js routes, verify Server Actions and App Router conventions.
- Use `nextdeploy plan --json` to dry-run Cloudflare resource changes.
- Use `nextdeploy ship --verify -e pr-<number>` for previews. Ask before shipping to production.
- Call `nextdeploy trace checkpoint` after completing substantial multi-file edits.
- Consult `/llms.txt` or `/llms-full.txt` for the complete NextDeploy API.
```

---

## Tips

1. Point the model at `llms.txt`. If it accepts URLs or doc files, give it `https://nextdeploy.org/llms.txt` so it uses the correct syntax.
2. Keep secrets out of files. Tell agents to use `nextdeploy secrets set KEY=VALUE` instead of writing credentials into `.env.local` or committing them to git.
3. Use preview environments. During PR review, have agents deploy to a separate preview worker (`nextdeploy ship -e pr-$ID`).
