---
title: Local Development & Air
lede: "How to work on the NextDeploy Go CLI, daemon, and JS runtimes locally, with Mage tasks, Air live reload, and the standalone test harness."
status: ready
sourceRef: magefile.go, .air.cli.toml, .air.daemon.toml
related:
  - title: NextCompile (Cloudflare Runtime)
    href: /docs/advanced/nextcompile
  - title: CLI Reference
    href: /docs/cli/reference
---

## How the repo is laid out

The repository holds the Go packages, the JavaScript runtime shims, and the Next.js docs site:

```text
NextDeploy/
├── cli/                   # NextDeploy CLI entrypoint & subcommands (Cobra)
│   ├── cmd/               # plan, ship, trace, takeover, status, rollback
│   └── internal/          # Serverless, VPS, and DNS orchestrators
├── daemon/                # nextdeployd Linux systems daemon
│   └── cmd/nextdeployd/   # Standalone Go daemon binary for Linux VPS
├── shared/                # Core shared Go packages
│   ├── agenttrace/        # Native Agent Trace engine & Web UI (:4044)
│   ├── config/            # nextdeploy.yml parser & validator
│   ├── nextcompile/       # Cloudflare NextServer bundler & runtime JS shims
│   └── secrets/           # AES-256-GCM encryption & Doppler bridge
├── frontend/              # Next.js 16 (Turbopack) documentation & web app
└── magefile.go            # Cross-platform Mage build script
```

---

## Prerequisites

- **Go 1.25+**
- **Node.js 20+** or **Bun 1.2+**
- **Mage:** `brew install mage` or `go install github.com/magefile/mage@v1.17.2`
- **Air:** `go install github.com/air-verse/air@latest` (auto-installed on first `mage dev`)

---

## Live-reloading the CLI (`.air.cli.toml`)

When you're working on a CLI subcommand or a bug, Air watches the Go files and rebuilds the binary every time you save:

```bash
mage dev
# or directly:
air -c .air.cli.toml
```

### Path setup
Air writes the development binary to `~/.nextdeploy/bin/nextdeploy`. Add that directory to your `PATH` in `~/.zshrc` or `~/.bashrc`:

```bash
export PATH="$HOME/.nextdeploy/bin:$PATH"
```

Now, after you save a Go file in `cli/` or `shared/`, running `nextdeploy` in another terminal tab runs the code you just wrote.

### Sample `.air.cli.toml`

```toml
root = "."
tmp_dir = "tmp"

[build]
  bin = "./tmp/nextdeploy"
  cmd = "go build -o ~/.nextdeploy/bin/nextdeploy ./cli"
  delay = 500
  exclude_dir = ["assets", "tmp", "vendor", "testdata", "frontend", ".nextdeploy", "docs"]
  include_ext = ["go", "tpl", "tmpl", "html"]
  exclude_regex = ["_test.go"]
  stop_on_error = true

[log]
  time = true
```

---

## Live-reloading the VPS daemon (`.air.daemon.toml`)

To work on the Linux daemon (`nextdeployd`):

```bash
mage devDaemon
# or:
air -c .air.daemon.toml
```

Air builds `nextdeployd` to `~/.nextdeploy/bin/nextdeployd` and starts it, so you can test socket communication, port arbitration, and release directory handling on your own machine.

---

## Running the tests

There are three kinds: Go unit tests, JS runtime conformance tests, and smoke tests against a real standalone build.

### 1. Go unit tests
```bash
# Run all unit tests across the entire monorepo
mage test

# Run tests in a specific package
go test -v ./shared/agenttrace/...
go test -v ./shared/config/...
go test -v ./cli/cmd/...
```

### 2. NextCompile and NextServer runtime tests
These check that the Cloudflare runtime shims behave like the Node.js standard libraries they stand in for (`http`, `crypto`, `async_hooks`):

```bash
node --test shared/nextcompile/runtime_src/*.test.mjs shared/nextcompile/runtime_src/nextserver/*.test.mjs
```

### 3. Smoke test with a real standalone build
Compile and run a real Next.js 15 or 16 standalone build through the `nextserver` engine locally, without deploying to Cloudflare:

```bash
NEXTDEPLOY_TEST_STANDALONE=/path/to/my-nextjs-app/.next/standalone \
  go test -v ./cli/internal/serverless -run TestBuildWorkerBundle_RealStandaloneSmoke
```

---

## Working on the docs site (`frontend/`)

The docs site in `./frontend` is a Next.js 16 app built with Turbopack:

```bash
cd frontend
bun install
bun run dev
```

Open `http://localhost:3000`. Markdown and MDX files in `frontend/content/docs/` hot-reload as you edit them.

Before you submit changes, check that a production build works:
```bash
bun run build
```

---

## Common Mage tasks

| Command | Action |
| :--- | :--- |
| `mage build` | Compiles both `nextdeploy` and `nextdeployd` into `./bin/` |
| `mage check` | Runs formatting, linting (`golangci-lint`), and tests |
| `mage dev` | Launches Air live reloader for the CLI |
| `mage devDaemon` | Launches Air live reloader for the VPS daemon |
| `mage lint` | Executes `golangci-lint run ./...` |
| `mage clean` | Cleans temporary build artifacts and test caches |
