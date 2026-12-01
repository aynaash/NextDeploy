---
title: nextdeploy trace
lede: Commands for Agent Trace, checkpoints and human takeover.
status: ready
sourceRef: cli/cmd/trace.go
related:
  - title: Agent-First Infrastructure
    href: /docs/agent-trace/agent-first-infra
  - title: Agent Trace Architecture
    href: /docs/agent-trace/architecture
  - title: CLI & Human Takeover
    href: /docs/agent-trace/cli-takeover
---

## Usage

```bash
nextdeploy trace [command] [flags]
# or root alias for takeover:
nextdeploy takeover [flags]
```

---

## Subcommands

| Subcommand | Description |
| :--- | :--- |
| `nextdeploy trace checkpoint` | Save the agent's current reasoning, intent and git diffs to `.nextdeploy/trace/`. |
| `nextdeploy trace status` | Display the active agent session, modified files, and deployment state. |
| `nextdeploy trace takeover` | Print the 20-line takeover brief, and optionally open the touched files. |
| `nextdeploy trace ui` | Start the local web dashboard at `http://localhost:4044`. |
| `nextdeploy trace resume` | Print a handoff prompt that carries the context into another agent. |
| `nextdeploy takeover` | Root-level alias for `nextdeploy trace takeover`. |

---

## Flags and examples

### `nextdeploy trace checkpoint`
```bash
nextdeploy trace checkpoint \
  --agent antigravity \
  --model gemini-3.8-flash \
  --objective "Add Stripe webhook signature verification" \
  --unfinished "Run integration tests"
```

| Flag | Shorthand | Type | Description |
| :--- | :--- | :--- | :--- |
| `--objective` | `-m` | string | Intent or goal of the agent session. |
| `--agent` | | string | Agent name (e.g. `antigravity`, `claude`, `cursor`). |
| `--model` | | string | Model identifier (e.g. `claude-opus-5-5`, `gemini-3.8-flash`). |
| `--unfinished` | | string | Summary of remaining work. |

### `nextdeploy takeover` (or `nextdeploy trace takeover`)
```bash
# Print takeover brief
nextdeploy takeover

# Print brief and open all touched files in $EDITOR
nextdeploy takeover -o
```

| Flag | Shorthand | Type | Description |
| :--- | :--- | :--- | :--- |
| `--open` | `-o` | boolean | Open all modified files in `$EDITOR`. |
| `--editor` | | string | Editor binary to use (default: `$EDITOR`, `nvim`, `code`, `vim`, `nano`). |

### `nextdeploy trace ui`
```bash
nextdeploy trace ui --port 4044
```

| Flag | Shorthand | Type | Description |
| :--- | :--- | :--- | :--- |
| `--port` | `-p` | int | Local port for the web dashboard (default: `4044`). |

### `nextdeploy trace resume`
```bash
nextdeploy trace resume --agent claude
```

| Flag | Shorthand | Type | Description |
| :--- | :--- | :--- | :--- |
| `--agent` | `-a` | string | Target AI agent (`claude`, `cursor`, `antigravity`). |
