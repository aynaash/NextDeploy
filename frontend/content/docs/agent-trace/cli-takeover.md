---
title: CLI and human takeover
lede: How you take over from an AI agent mid-session, and how to inspect sessions in the local web dashboard.
status: ready
sourceRef: cli/cmd/trace.go, shared/agenttrace/webui.go
related:
  - title: Agent-First Infrastructure
    href: /docs/agent-trace/agent-first-infra
  - title: Agent Trace Architecture
    href: /docs/agent-trace/architecture
  - title: Trace Command Reference
    href: /docs/cli/trace
---

## Taking over from an agent

When an agent gets stuck, runs out of tokens, or finishes the scaffolding, you shouldn't have to work out from scratch what it did.

### 1. Read the takeover brief
```bash
nextdeploy takeover
# or
nextdeploy trace takeover
```
This prints a 20-line summary: what the agent was trying to do, what's left unfinished, which files it touched and their uncommitted git status, and the live deployment state along with any failing commands.

### 2. Open the touched files in your editor
```bash
nextdeploy takeover -o
```
Opens every modified file in `$EDITOR` (Neovim, VS Code, Cursor, Vim).

---

## Local web dashboard on port 4044 (`nextdeploy trace ui`)

The Go binary also serves a small local web dashboard:

```bash
nextdeploy trace ui --port 4044
```

Open `http://localhost:4044` to see:
- Active agent: the current prompt, model switches and session timestamps.
- Infrastructure: the active target (Cloudflare / VPS / AWS), live preview URL and SSR probe health.
- Git evidence: syntax-highlighted diffs of touched files.
- Event stream: a timeline of prompts, builds and cutover attempts.
- Takeover: buttons that copy the takeover commands.

---

## Handing off to another agent (`nextdeploy trace resume`)

When you switch agents (say, from Google Antigravity to Anthropic Claude Code):

```bash
# 1. Snapshot current agent session
nextdeploy trace checkpoint -m "Refactor authentication Server Actions"

# 2. Output the context-preserving resume payload
nextdeploy trace resume --agent claude
```

Paste the output into the next agent and it starts with the same context, without you repeating the prompt.
