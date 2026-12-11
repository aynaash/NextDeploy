# Concept-mining fixes: combined branch

`fix/concept-mining-batches`, stacked on PR #124 (`3b70d23`). It merges the fix batches from
`md/plans/concept-mining-triage.md` (B-1 to B-17, without B-13, B-8b and B-18), the
`perf/benchmarks-profiling` branch, and the cross-batch follow-ups below. Each batch is one
`merge: <branch> (<batch>)` commit. Its merge message explains how the conflicts were resolved.

Status per finding: **fixed (commit)**, **decision** (open for the user, see the triage's
section 3), **not done** or **duplicate**. Commit hashes are the batch commits (reachable
through their merges) or commits on this branch.

## Testing / process (T)

| ID | Status |
|---|---|
| T1 | fixed: B-15 `397bc80` (golangci `run.build-tags`, plus what it found in magefile.go, secrets_integration_test.go and firewall_real_test.go). `4c9d7f0` keeps the hook's `vet_tags` the same as the lint tags |
| T2 | fixed: B-15 `397bc80` (`mage testCover` fails on test failures and writes no `cover.tmp`) |
| T3 | fixed: B-15 `397bc80` (canary workflow uses the real harness). The Next 16.5 compile failure it then hit is fixed in `3fe5964` |
| T4 | partly fixed: B-15 `397bc80` drops dependabot's stale `/docs` and `/tests/canary` entries. Whether to keep dependabot next to Renovate is a **decision** (D-RENOVATE) |
| T5 | partly fixed: B-15 `397bc80` (tools pinned, osv-scanner checked by sha256, Go from go.mod). D-SECURITY-YML decided: osv-scanner blocks and scans every tracked JS lockfile; gosec blocks through golangci-lint, the standalone step is removed (ci/blocking-security-scans) |
| T6 | fixed: B-17 `4be17f1` (CONTRIBUTING: never `!`/BREAKING CHANGE) and B-15 `397bc80` (release-please comment) |
| T7 | fixed: B-15 `397bc80` (mage, scc, govulncheck, gosec pinned). `6026448` pins the documented mage install to CI's v1.17.2 |
| T8 | fixed: perf `a8ae26d` and `1abb44f` (real benchmarks; `mage bench` saves, compares and profiles them) |
| T9 | fixed: B-15 `397bc80` (one `UPDATE_GOLDEN`, docfacts prints its error, NUL-separated hook loop, stale ci.yml comment) |

## Next.js (N)

| ID | Status |
|---|---|
| N1 | fixed: B-8 `1960c5d` (sidecar leaves PPR shells to Node) |
| N2 | **not done**: B-8b waits on **decision** D-SIDECAR-REVALIDATE |
| N3 | fixed: B-9 `6d45107` (top-level `deploymentId`). `7b43574` drops the dead `experimental.useDeploymentId*` fields |
| N4 | fixed: B-9 `6d45107` (boolean `instrumentationHook`) |
| N5 | fixed: B-9 `6d45107` (Turbopack detection in the real distDir). `febd0c9` also checks for the build, BUILD_ID and the Actions-key stamp in the custom distDir |
| N6 | fixed: B-9 `6d45107` (comments) |
| N7 | fixed: B-9 `6d45107` (spacing and quoting). `a5d1265` also reads `next.config.mts`, and only the file Next loads |
| N8 | fixed: B-17 `4be17f1` (go-sidecar.md). `a12165d` fixes the same claims in vps/overview.md and concepts/architecture.md, with a test |
| N9 | fixed: B-17 `4be17f1` (lambda-bridge.md) |
| N10 | fixed: B-17 `4be17f1` (cloudflare/overview.md) |
| N11 | fixed: B-8 `1960c5d` (RSC navigations served when `_rsc` matches) |
| N12 | fixed: B-9 `6d45107` (one `RoutesManifestRuleFree`) |
| N13 | fixed: B-9 `6d45107` (revalidator comment) |

## Build (B)

| ID | Status |
|---|---|
| B1 | fixed: B-5 `ee06811` (dirty-tree fingerprint in build.lock). `8b37ad7` moves `DirtyHash` into `BuildLock` and removes the wrapper |
| B2 | fixed: B-6 `7c7dd2c` (flock-based update lock) |
| B3 | fixed: B-7 `c653736` (expand inside parsed YAML scalars). The perf merge `ce2713d` changes the pinning test to assert no keys are added and fuzzes the full input space |
| B4 | fixed: B-7 `c653736` (DNS-label app names) |
| B5 | fixed: B-7 `c653736` (.gitignore coverage of `.env`) |
| B6 | fixed: B-7 `c653736` (secrets replaced longest first) plus perf `aae1e1f` (bearer token after a tab or newline). Both kept in `ce2713d` |
| B7 | **decision** (D-TELEMETRY, batch B-18): not done |
| B8 | fixed: B-10 `238966d` (secret-wipe guard fails closed) |
| B9 | fixed: B-6 `7c7dd2c` (bounded update notice) |
| B10 | fixed: B-6 `7c7dd2c` (temp-path check) |
| B11 | fixed: B-7 `c653736` (`--porcelain -z`) |
| B12 | fixed: B-7 `c653736` (package manager by exact field) |
| B13 | fixed: B-7 `c653736` (1 MiB cap, oversize refused) plus perf `cc2b682` (LimitReader read). Combined in `ce2713d` |
| B14 | fixed: B-5 `ee06811` (atomic, capped agenttrace; corrupt file kept) |
| B15 | server part fixed: B-12 `b000c85` (NodeSource repo with a pinned key, Caddy fallback checked with sha512, Doppler installer saved and run, not piped). The Doppler install method is a **decision** (D-DOPPLER). CI part (B-13) **not done** |
| B16 | fixed: B-6 `7c7dd2c` (download caps) |
| B17 | fixed: B-5 `ee06811` (atomic metadata.json/build.lock) |

## Daemon (D)

| ID | Status |
|---|---|
| D1 | fixed: B-2 `fa19233` (SIGHUP ignored) |
| D2 | fixed: B-2 `fa19233` (replay window) |
| D3 | fixed: B-2 `fa19233` (rate limit by IP) |
| D4 | fixed: B-3 `e1aaf4d` (rejections audited) |
| D5 | duplicate of B2 |
| D6 | fixed: B-6 `7c7dd2c` (staged next to the target) |
| D7 | duplicate of B10 |
| D8 | fixed: B-2 `fa19233` (lock retry on restart) |
| D9 | fixed: B-3 `e1aaf4d` (`systemctl kill --signal=SIGKILL`) |
| D10 | fixed: B-4 `09709da` (main Caddyfile) and B-5 `ee06811` (state, config, prepare host, nil ports map) |
| D11 | fixed: B-4 `09709da` (host Caddy flock). `8716527` holds it across the whole activation and rollback |
| D12 | fixed: B-4 `09709da` (transactional supersede). The supersede policy itself is **decision** D-SUPERSEDE, unchanged |
| D13 | fixed: B-3 `e1aaf4d` (secrets set/unset and stop take the app lock) |
| D14 | fixed: B-3 `e1aaf4d`, `6d898d3`, `75be9b2` (bounded drain, admission closed) |
| D15 | fixed: B-8 `1960c5d` (old table closed after unlock) |
| D16 | fixed: B-8 `1960c5d` (sidecar.port through os.Root) |
| D17 | fixed: B-12 `b000c85` (base packages and logrotate Done checks) |
| D18 | **decision** (D-NODE): prepared hosts still get Node 22 (`NodeMajor = "22"`) |
| D19 | **decision** (D-PROTECTHOME): unchanged |
| D20 | partly fixed: B-12 `b000c85` (checksum, `mktemp -d`). The fallback unit still runs `User=root`. Keeping the fallback at all is **decision** D-CADDY-RPM |
| D21 | fixed: B-14 `c9dc02b` (exact unit allow-list, distDir cache only) |
| D22 | fixed: 6h comment (B-2 `fa19233`), `isCrossDevice` and `writeRootOnlyFile` (B-3 `e1aaf4d`), `hasAuthorizedKeys` (B-12 `b000c85`), logger rotation fields (`bb28d82`). pprof on 127.0.0.1:6060 is **decision** D-PPROF and still on by default. The firewall comment was not re-checked: **not done** |

## Go (G)

| ID | Status |
|---|---|
| G1 | fixed: perf `44bc9ea` (`--since` via ParseUint, with an overflow bound) |
| G2 | duplicate of B13 |
| G3 | fixed: B-16 `7ac748d` (envstore trimmed) |
| G4 | duplicate of D22 (`isCrossDevice`, fixed in B-3) |
| G5 | fixed: B-1 `10dfa64` (no credential log; ServerConfig redacts) |
| G6 | fixed: B-16 `7ac748d` (MigrateToProvider removed) |

## Network / security / fleet / cloud (S)

| ID | Status |
|---|---|
| S1 | fixed: B-1 `10dfa64` (handshake deadline). `f61cba2` lets `ship` and `logs` cancel the connect with their context |
| S2 | **decision** (D-FIPS) |
| S3 | fixed: B-10 `238966d` (paginated CloudFront count, real quota) |
| S4 | fixed: B-14 `c9dc02b` (IPv6 bypass is High) |
| S5 | **decision** (D-XSS-HEADER): header unchanged |
| S6 | **decision** (D-ROLLBACK-DRAIN) |
| S7 | fixed: B-10 `238966d` (zones via `ingress.ResolveZone`) |
| S8 | fixed: B-3 `e1aaf4d` (health probe stays on the candidate) |
| S9 | fixed: B-11 `71096e6` (LRU and TTL verdict cache) |
| S10 | **decision** (D-RELEASE-ID): not done |
| S11 | fixed: B-16 `7ac748d` (and B-15, the same deletion) |
| S12 | false at triage. The residual in `secrets prune --apply` is fixed in B-11 `71096e6` |

## Cross-batch follow-ups on this branch

Each follow-up has a test that fails before its fix and passes after.

- `8b37ad7`: `DirtyHash` moved into `BuildLock`, and the B-5 wrapper is gone.
- `8716527`: the Caddy lock is held across the whole of `routeCaddyToCandidate` and `rollbackCaddy`. It takes one hold, and a held-lock view of the manager makes nested steps re-entrant.
- `febd0c9`: a custom distDir is used for the reuse checks and the Server Actions key stamp, so a ship no longer rebuilds every time.
- `a5d1265`: `next.config.mts` (Next's `CONFIG_FILES`), and only the file Next would load.
- `7b43574`: `experimental.useDeploymentId` and `useDeploymentIdServerActions` removed (dropped in Next 14.2, `02a06175e3`).
- `a12165d`: sidecar docs in vps/overview.md and concepts/architecture.md. A test stops sidecar lines from claiming WebP/AVIF transcoding or sub-millisecond serving.
- `bb28d82`: D22 log rotation fields removed (logrotate owns rotation).
- `4c9d7f0`: the pre-commit `vet_tags` must match `.golangci.yml` build-tags.
- `6026448`: the documented mage install is pinned to CI's v1.17.2.
- `3fe5964`: Cloudflare keeps Next 16.5's `@next/safe-image-optimization` external, warns on `experimental.imgOptSafeMode`, and has a docs note. This was reproduced on a fresh create-next-app@16.5.1 app: the canary compile failed before the fix and passes after.
- `3d1f0f5`: perf's sidecar RSC benchmark sends a real app-router navigation (`?_rsc=` matching the router headers), which B-8 now requires before it serves RSC from the cache. Before this, `mage bench` failed.
- `f61cba2`, `40d26c6`: findings from the whole-repo lint. contextcheck fired on B-1's connect from `ship` and `logs`, and revive on the flipped YAML test.
- `eda93ca`: `frontend/lib/docs-content.generated.json` is regenerated once from the merged docs.
- `a4bf281`: the coverage floor is raised (covratchet bump, 96.53% to 96.58%).

## Still open

- Decisions: D-FIPS (S2), D-ROLLBACK-DRAIN (S6), D-TELEMETRY (B7), D-RENOVATE (T4), D-DOPPLER (B15), D-PROTECTHOME (D19), D-NODE (D18), D-SECURITY-YML (T5), D-PPROF (D22), D-SUPERSEDE (D12), D-SIDECAR-REVALIDATE (N2), D-XSS-HEADER (S5), D-RELEASE-ID (S10), D-CADDY-RPM (D20).
- Batches not run: B-13 (generated CI supply chain, B15 CI part), B-8b (N2), B-18 (B7).
- D22's firewall comment was never re-checked.
- A host prepared with `--skip-hardening` gets no logrotate policy, so nextdeployd.log grows there.
