# Contributing to NextDeploy

Thanks for considering contributing to NextDeploy! This guide covers local
setup, commit and PR conventions, and the checks CI runs on every pull request.

For larger features or architectural changes, open an issue or ask on
[Discord](https://discord.gg/xd9Cub9fm) first so we can align on direction
before you invest time in a big PR.

## Prerequisites

- **Go 1.26+** (matches `go.mod`)
- **Mage:** `go install github.com/magefile/mage@v1.17.2`
- **Node.js 20+** (only needed if you edit `docs/` or JS runtime code under
  `shared/nextcompile/runtime_src/` or `tests/canary/`)

## First-Time Setup

```bash
git clone https://github.com/aynaash/NextDeploy.git
cd NextDeploy

# Install the repo's pre-commit hook (blocks binaries, secrets, and unformatted Go)
mage preCommitInstall

# Run the unit test suite
go test ./...
```

### Useful Local Commands

```bash
mage buildCLI       # Build ./bin/nextdeploy
mage buildDaemon    # Build ./bin/nextdeployd (Linux)
mage buildLambdas   # Compile embedded AWS Lambdas (imgopt, revalidator)
mage dev            # Live-reload CLI via Air
mage fmt            # Run gofmt + goimports
mage testUnit       # Run unit tests with race detector
mage bench          # Run the benchmarks (see "Benchmarks, Profiling and Fuzzing")
```

## Pull Request Workflow

1. **Always branch from `main`** — keep one logical change per PR. Avoid mixing
   unrelated refactors, docs rewrites, and feature code in the same PR.
2. **Use Conventional Commits** for your PR title (squash-merged PR titles feed
   directly into `release-please` for semantic versioning and `CHANGELOG.md`):
   - `feat(scope): ...` — user-facing feature (bumps minor)
   - `fix(scope): ...` — bug fix (bumps patch)
   - `perf(scope): ...` — performance improvement
   - `refactor(scope): ...` — internal restructuring without behavior change
   - `docs(scope): ...` — documentation only
   - `test(scope): ...` — tests only
   - `ci(scope): ...` / `chore(scope): ...` — CI, dependencies, maintenance
   - **Never mark a commit as breaking.** Don't add `!` after the type/scope
     (`feat(config)!: ...`) and don't write a `BREAKING CHANGE:` footer.
     release-please turns either one into a major release, so `2.x` would
     jump to `3.0.0`. The Go module path is `github.com/aynaash/nextdeploy/v2`,
     and Go only accepts a v3 tag from a module whose path ends in `/v3`, so
     that release would be unusable until go.mod and every import moved. If
     your change breaks something, say so in the PR description and I'll plan
     the major version on purpose.
3. **Write tests:** New business logic should ship with unit tests; bug fixes
   should include a regression test.
4. **Follow [CODE_QUALITY.md](./CODE_QUALITY.md):** Especially the boy-scout
   rule for large files and avoiding `strings.Contains(err.Error(), ...)` or
   silent `_ =` error ignores.
5. **Never commit secrets, binaries, or local paths:** Use RFC 2606 domains
   (`example.com`) and RFC 5737 IPs (`192.0.2.0/24`, `203.0.113.0/24`) in
   examples and tests.

## What CI Checks on Every PR

- `go mod verify` and `go mod tidy` cleanliness
- `gofmt` formatting (`mage fmtCheck`)
- Cross-platform CLI builds (Linux & macOS), auxiliary Lambda builds, and Linux
  daemon build
- Unit tests (`mage testUnit`) and the coverage ratchet (`mage coverRatchet`, see below)
- `nextdeploy.schema.json` matches the Go config types (`TestSchemaUpToDate`, part of the unit tests; see below)
- The lint ratchet (`mage lintRatchet`, see below)
- `golangci-lint` over the whole module (`.golangci.yml`): any finding fails the build
- `govulncheck` vulnerability scan
- Pre-commit hook smoke test (`.githooks/pre-commit`)

## Coverage Ratchet

Coverage only goes up. `mage coverRatchet` runs the tests and fails when:

- **Any package loses coverage**, or the total does
  (`.coverage-baseline.json` holds the best each package has reached).
- **Coverage rose but the baseline didn't.** Once a package is more than 1
  point above its recorded value, run `mage coverBump` and commit
  `.coverage-baseline.json`. That's what moves the floor up.
- **A function you added isn't run by any test.** Every new function or
  method since `origin/main` must be called by at least one test. If one truly
  can't run in a unit test, put a reason in its doc comment:

  ```go
  //coverage:ignore needs a live SSH server; covered by the integration suite
  func dialAndUpload(...) error {
  ```

`main()`, `init()`, generated files and files with a `//go:build` line are
exempt. To lower a floor on purpose (for example, after deleting tests that
were wrong), edit `.coverage-baseline.json` by hand in the same PR and say why.

## Lint Ratchet

The lint backlog only goes down. `.golangci.yml` turns on every linter, and
the existing findings are counted per package and linter in
`.lint-baseline.json`. `mage lintRatchet` lints the whole repo as linux/amd64
(like CI) and fails when:

- **A (package, linter) pair gains findings.** Fix them. A bare `//nolint`
  is not a fix; a `//nolint:<linter> // <reason>` that a reviewer accepts is.
- **Findings were fixed but the baseline still allows them.** Run
  `mage lintBump` and commit `.lint-baseline.json`, so they can't come back.

`mage lintRecord` overwrites the baseline, raising counts if needed. Use it
only when upgrading golangci-lint (keep `GOLANGCI_LINT_VERSION` in `ci.yml`
and `golangciLintVersion` in `magefile.go` the same) or changing
`.golangci.yml`, and say which in the PR. Never use it to make a failing check
pass.

## Config Schema

`nextdeploy.schema.json` is generated, never edited by hand. `tools/schemagen`
reads the `nextdeploy.yml` keys and types from the yaml tags on
`config.NextDeployConfig`, the descriptions from the Go doc comments in
`shared/config`, and the enums, patterns, bounds and defaults from the table in
`tools/schemagen/overrides.go` (each entry names the Go validator it mirrors).
After changing any of those, run:

```bash
go generate ./shared/config   # or: mage schema
```

and commit the schema. `TestSchemaUpToDate` fails when the committed file is
stale, and `TestOverridesMatchGo` fails when an override and the Go loader
disagree about a value.

## Benchmarks, Profiling and Fuzzing

Benchmarks sit next to the code they measure, in `*_bench_test.go` files,
and cover what a user waits on: the SFTP upload, tarball packing, the bundle
content hash, config loading, secret scrubbing, Caddyfile generation, the Go
sidecar's prerendered hits and index, and the daemon's command decode and
signature check. Output and profiles go to `.bench/`, which git ignores.

```bash
mage bench                         # every benchmark, 6 runs each, saved to .bench/latest.txt
BENCH=Scrub BENCH_PKGS=./shared/sensitive mage bench   # one benchmark
mage benchCompare origin/main      # base ref vs your working tree, via benchstat
mage profile BenchmarkCreateTarball               # CPU + memory profile and a flame graph
mage profile 'BenchmarkUploadFile/latency=20ms/inflight=64'
mage fuzz FuzzParseSince 2m        # fuzz one target for longer than CI does
```

`BENCH_COUNT` (default 6) and `BENCH_TIME` (default `1s`; `3s` for
`profile`) tune the runs. `benchCompare` checks the base ref out in a
temporary `git worktree`, runs both sides with the same settings, and prints
`benchstat` (pinned in `magefile.go` as `benchstatVersion`). A benchmark that
exists on only one side is listed without a delta.

`mage profile` writes `.bench/cpu.pprof`, `.bench/mem.pprof` and
`.bench/cpu-flamegraph.html`, a self-contained flame graph you can open in a
browser or attach to a PR. For the interactive view:

```bash
go tool pprof -http=:8080 .bench/cpu.pprof           # then View > Flame Graph
go tool pprof -http=:8080 -sample_index=alloc_space .bench/mem.pprof
go tool pprof -top -cum .bench/cpu.pprof             # quick text summary
```

None of this needs graphviz: the flame graph, top and source views work
without it. Only the Graph view and `-svg`/`-png` output need `dot`.

### Profiling a live server

`nextdeployd` serves `net/http/pprof` on `127.0.0.1:6060`, which includes the
Go sidecar because it runs in the daemon process. The port is loopback only,
so reach it through an SSH tunnel and profile while the server takes traffic:

```bash
ssh -N -L 6060:127.0.0.1:6060 deploy@203.0.113.10 &   # your server
go tool pprof -http=:8080 'http://127.0.0.1:6060/debug/pprof/profile?seconds=30'
go tool pprof -http=:8080 http://127.0.0.1:6060/debug/pprof/heap
curl -o goroutines.txt 'http://127.0.0.1:6060/debug/pprof/goroutine?debug=2'
kill %1                                                # close the tunnel
```

`go tool pprof` saves every profile it fetches under `~/pprof/`, so you can
open it again later, or diff two of them with `-diff_base old.pb.gz`.

### Fuzz tests

Parsers that take user or network input have `Fuzz*` targets: `--since`
(`FuzzParseSince`), `${VAR}` config expansion, app names, release ids, the
MCP Content-Length framing, secret scrubbing, and the daemon's wire decode and
signature round trip. Plain `go test` runs each one over its seeds and over
the inputs saved in `testdata/fuzz/<Target>/`, so CI checks them on every PR
without fuzzing. To fuzz, run `mage fuzz <Target> <duration>`. When it finds
a failure, it writes the input to `testdata/fuzz/<Target>/`. Fix the bug and
commit that file with the fix: it becomes a regression test.

## Reporting Security Issues

Do not open a public issue for security vulnerabilities. Follow
[SECURITY.md](./SECURITY.md) instead.
