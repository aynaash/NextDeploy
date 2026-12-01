---
title: Agent Trace architecture
lede: How NextDeploy records an AI agent's prompts, reasoning, git diffs and deploy events so the next agent, or you, can pick up where it stopped.
status: ready
sourceRef: shared/agenttrace/types.go, shared/agenttrace/trace.go
related:
  - title: Agent-First Infrastructure
    href: /docs/agent-trace/agent-first-infra
  - title: CLI & Human Takeover
    href: /docs/agent-trace/cli-takeover
  - title: Trace Command Reference
    href: /docs/cli/trace
---

## Overview

> "Your coding agent should be replaceable. Your engineering context and production deployments shouldn't be."

Sessions with coding agents (Antigravity IDE, Claude Code, Cursor, Windsurf, Kiro) often stop partway: the agent hits a token limit, gets stuck in a loop, or finishes the boilerplate and you want to take over.

Agent Trace keeps a record that doesn't depend on which agent you use. It captures:
1. Prompts and objectives: what you asked for, in order.
2. Reasoning: the model's steps and any model switches (Claude ➔ Gemini ➔ Cursor).
3. Repository state: touched files and uncommitted diffs.
4. Execution results: exit codes, build errors and deployment status.

```
┌────────────────────────────────────────────────────────────────────────┐
│                        AI CODING AGENT                                │
│       (Google Antigravity, Claude Code, Cursor, Windsurf, Kiro)        │
└───────────────────┬────────────────────────────────┬───────────────────┘
                    │ 1. Code Edits + Intent         │ 2. Infra Invocations
                    ▼                                ▼
       ┌─────────────────────────┐      ┌─────────────────────────┐
       │   AGENT TRACE ENGINE    │◄────►│       NEXTDEPLOY        │
       │                         │      │                         │
       │ • Prompt & Objectives   │      │ • nextcompile (CF/AWS)  │
       │ • Step-by-Step Thoughts │      │ • nextdeployd (VPS)     │
       │ • Workspace Git Diffs   │      │ • Atomic Zero-Downtime  │
       │ • takeover.md           │      │ • Synthetic Probing     │
       └────────────┬────────────┘      └────────────┬────────────┘
                    │                                │
                    └────────────────┬───────────────┘
                                     │ Continuous Telemetry
                                     ▼
        ┌────────────────────────────────────────────────────────┐
        │     LOCAL WEB DASHBOARD (http://localhost:4044)        │
        │                                                        │
        │  [Session: "Add Next.js 15 Server Action & Deploy"]    │
        │  ├─ Model: Antigravity IDE (Gemini 3.8 Flash)          │
        │  ├─ Diffs: 5 files (+112, -18)                         │
        │  ├─ Target: Cloudflare Workers (nextcompile)           │
        │  ├─ Status: SSR Probing Succeeded (HTTP 200)           │
        │  └─ Live URL: https://preview-7b91.workers.dev         │
        └────────────────────────────┬───────────────────────────┘
                                     │
           ┌─────────────────────────┴─────────────────────────┐
           ▼                                                   ▼
┌───────────────────────────────┐               ┌───────────────────────────────┐
│  HUMAN TAKEOVER (`takeover`)  │               │   NEXT AGENT RESUME (`resume`) │
│  - View 20-line scannable     │               │   - Inherits mental model     │
│    mental model & failures    │               │   - Reads touched diffs       │
│  - Opens touched files in IDE │               │   - Continues unfinished work │
└───────────────────────────────┘               └───────────────────────────────┘
```

---

## Files and schema

Agent Trace writes to `.nextdeploy/trace/`, and falls back to `.handoff/` for backward compatibility:

```
.nextdeploy/trace/
├── checkpoint.json   # Machine-readable snapshot of the active agent state
├── events.json       # Chronological event stream of tool & infra events
└── takeover.md       # Scannable 20-line Developer Takeover Brief
```

### 1. `checkpoint.json`
```json
{
  "session_id": "sess_9821",
  "agent": "antigravity",
  "model": "gemini-3.8-flash",
  "objective": "Build Next.js 15 Server Actions and deploy to Cloudflare Workers",
  "timestamp": "2026-11-23T15:37:00Z",
  "modified_files": [
    "app/checkout/page.tsx",
    "app/checkout/actions.ts"
  ],
  "unfinished_work": "Add input validation for international phone numbers"
}
```

### 2. `events.json`
```json
[
  {
    "type": "nextdeploy_ship_start",
    "timestamp": "2026-11-23T15:36:50Z",
    "source": "nextdeploy",
    "target": "serverless/cloudflare",
    "environment": "production",
    "details": "Initiated deployment for checkout-app"
  },
  {
    "type": "nextdeploy_ship_success",
    "timestamp": "2026-11-23T15:37:00Z",
    "source": "nextdeploy",
    "target": "serverless/cloudflare",
    "environment": "production",
    "live_url": "https://checkout-app.workers.dev",
    "details": "Serverless deployment succeeded"
  }
]
```

### 3. `takeover.md`
```markdown
# Developer Takeover Brief

## Active AI Coding Agent
- **Agent & Model**: antigravity (gemini-3.8-flash)
- **Session ID**: `sess_9821`
- **Objective**: Build Next.js 15 Server Actions and deploy to Cloudflare Workers
- **Unfinished Work**: Add input validation for international phone numbers

## NextDeploy Infrastructure Status
- **Target**: `serverless/cloudflare` (environment: `production`)
- **Status**: `SUCCESS` (at 2026-11-23T15:37:00Z)
- **Deployment URL**: https://checkout-app.workers.dev

## Modified Files & Git State
- `app/checkout/page.tsx`
- `app/checkout/actions.ts`

## Quick Actions
- Open touched files: `nextdeploy trace takeover -o`
- View local dashboard: `nextdeploy trace ui` (http://localhost:4044)
- Deploy changes: `nextdeploy ship`
```
