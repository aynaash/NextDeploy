---
title: Model Context Protocol (MCP) server
lede: Connect NextDeploy to AI coding agents through the Model Context Protocol, over stdio.
status: ready
sourceRef: cli/cmd/mcp.go
related:
  - title: MCP Tool Schemas
    href: /docs/mcp/tools
  - title: Agent Rules & Prompts
    href: /docs/mcp/prompt-engineering
  - title: Agent-First Infrastructure
    href: /docs/agent-trace/agent-first-infra
---

## What is MCP?

The Model Context Protocol (MCP) is an open standard that lets coding agents (Claude Code, Claude Desktop, Cursor, Antigravity IDE, Windsurf) call external tools.

Without it, an agent shells out to bash, guesses CLI flags and reads colored terminal output. With MCP it gets a list of tools, each with a schema, and gets JSON back.

NextDeploy is an MCP server. Start it with:
```bash
nextdeploy mcp
```

You don't usually run that yourself. Your editor starts it when it reads the config below.

---

## How it works

The MCP tools don't have their own deploy logic. `nextdeploy_ship` runs `nextdeploy ship`, `nextdeploy_status` runs `nextdeploy status --json`, and so on. Each one starts the same binary as a child process in your project folder. Whatever the CLI does, the tool does. If the CLI fails, the tool tells the agent it failed and passes on the exit code and the end of the output.

A few things follow from that:

- **Nothing can prompt.** The child process gets no stdin, so a command that tries to ask a question fails straight away instead of hanging the agent.
- **Production needs a yes.** `nextdeploy_ship` and `nextdeploy_rollback` refuse to touch production unless the agent passes `confirm_production: true`. Preview environments (`pr-42`, `staging`) don't need it. Most clients also ask you before running a tool marked as destructive. These two are marked that way, and so are `nextdeploy_ingress_apply`, `nextdeploy_drain` and `nextdeploy_undrain`, which change what the load balancer sends production traffic to.
- **The server asks you itself, or refuses.** `confirm_production` is set by the agent, so it doesn't prove a person said yes. If your client supports MCP elicitation, the server shows you a confirmation prompt before any production change and runs nothing unless you tick the box and accept. If your client doesn't support elicitation, the server can't ask you, so it refuses the production change and tells the agent why. Clients differ in whether they prompt before a destructive tool, and the server can't tell whether yours did. Preview environments are never blocked. See [Clients that can't ask you](#clients-that-cant-ask-you).
- **Bug reports need you too.** `nextdeploy_report_issue` lets the agent report a bug in NextDeploy itself. It only drafts until you approve; filing asks you through the server's prompt (a client without elicitation gets a prefilled link instead, whatever the flags), uses your own `gh`, redacts secrets, IPs and your hosts, and files each bug once per project. See [the tool](/docs/mcp/tools#nextdeployreportissue).
- **Long deploys don't block.** Tool calls run in the background, so the server still answers pings during a 5-minute ship, and cancelling the call in your editor stops the deploy process.
- **Inputs are checked before they reach the CLI.** An environment name like `--force` is rejected, so an agent can't sneak in extra flags.

```mermaid
flowchart LR
    Agent["Coding agent<br/>(Claude Code / Cursor / Antigravity)"] <-->|"stdio JSON-RPC"| Server["nextdeploy mcp"]
    Server -->|"child process"| CLI["nextdeploy ship / status / plan / logs / rollback"]
    Server -->|"in process"| Trace["nextdeploy_inspect / trace / takeover"]
    CLI --> VPS["Linux VPS (nextdeployd)"]
    CLI --> CF["Cloudflare Workers"]
    CLI --> AWS["AWS Lambda + CloudFront"]
```

---

## Setting up your editor

`nextdeploy mcp init` writes the config for you. It adds a `nextdeploy` entry and leaves any other MCP servers in the file alone.

```bash
nextdeploy mcp init --client claude-code   # .mcp.json
nextdeploy mcp init --client cursor        # .cursor/mcp.json
nextdeploy mcp init --client antigravity   # .antigravity/mcp_servers.json
nextdeploy mcp init --client claude        # prints the Claude Desktop snippet
nextdeploy mcp init                        # all of the above
```

The project files use the plain command `nextdeploy`, so they're safe to commit. Claude Desktop doesn't see your shell's `PATH`, so for that one it prints the full path to the binary.

### Claude Code

Either run `nextdeploy mcp init --client claude-code`, or add it from the terminal:

```bash
claude mcp add nextdeploy -- nextdeploy mcp
```

That gives you a `.mcp.json` like this in the project root:

```json
{
  "mcpServers": {
    "nextdeploy": {
      "command": "nextdeploy",
      "args": ["mcp"]
    }
  }
}
```

Cursor (`.cursor/mcp.json`) and Antigravity (`.antigravity/mcp_servers.json`) use exactly the same shape.

### Clients that can't ask you

If your client doesn't support MCP elicitation, production ship, rollback, ingress apply, drain and undrain are refused with a message saying the client can't show NextDeploy's confirmation prompt. You can still ship previews over MCP, and run production changes yourself in a terminal.

If you know your client asks you before every tool marked destructive, you can let production through by adding `--trust-client-approval` to the server's arguments:

```json
{
  "mcpServers": {
    "nextdeploy": {
      "command": "nextdeploy",
      "args": ["mcp", "--trust-client-approval"]
    }
  }
}
```

The flag lives in the client's config file, which you write. An agent's tool arguments can't turn it on. It only covers clients that can't be asked: a client with elicitation still gets the server's prompt. It never applies to `nextdeploy_report_issue`: filing a GitHub issue as you always needs the server's own prompt, so a client without elicitation gets a prefilled link to the issue form (`status: "needs_manual_filing"`) for you to submit yourself.

### Claude Desktop

On macOS the file is `~/Library/Application Support/Claude/claude_desktop_config.json`. Use the full path to the binary (`which nextdeploy`):

```json
{
  "mcpServers": {
    "nextdeploy": {
      "command": "/usr/local/bin/nextdeploy",
      "args": ["mcp"]
    }
  }
}
```

Claude Desktop starts the server from its own folder, not your project, so pass `project_dir` in tool calls or the tools won't find `nextdeploy.yml`.

### Credentials

The server uses the same credentials as the CLI. If `nextdeploy creds list` works in your terminal, the tools will work too. You don't need to put API tokens in the MCP config.

---

## MCP or plain CLI?

Both are fine. The MCP tools are a thin layer over the CLI. What they add:

- the agent sees a schema instead of guessing flags
- results come back as JSON, cut down to the useful part of the output
- production changes need an explicit `confirm_production`
- your editor can ask you before anything destructive runs

If your agent works better with shell commands, use the CLI directly and give it the [NextDeploy skill or AGENTS.md](/docs/mcp/prompt-engineering).
