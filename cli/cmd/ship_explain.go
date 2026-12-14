package cmd

// Phase numbers of `ship explain`, in the order the steps run.
const (
	shipPhaseLoadConfig = iota + 1
	shipPhaseGitCheck
	shipPhaseLoadMetadata
	shipPhaseResolveTarget
	shipPhaseInitProvider
	shipPhasePackage
	shipPhaseSecrets
	shipPhaseStatic
	shipPhaseWorkerBundle
	shipPhaseUploadCompute
	shipPhaseWireEdges
	shipPhaseInvalidateCDN
	shipPhaseSmokeVerify
	shipPhaseResourceView
)

// Step numbers of the nextcompile inner pipeline (phase shipPhaseWorkerBundle).
const (
	shipCompileDetectVersions = iota + 1
	shipCompileScan
	shipCompileServerActions
	shipCompileBindingHints
	shipCompileElideDead
	shipCompileOutDir
	shipCompileManifest
	shipCompileDispatch
	shipCompileRuntime
	shipCompileVendorRSC
	shipCompileActionManifest
	shipCompileWorkerEntry
	shipCompileHash
	shipCompileEsbuild
)

// Phase fields `ship explain` shares with other commands' explanations.
const (
	shipExplainLoadConfigTitle   = "Load config"
	shipExplainConfigLoadFn      = "config.Load"
	shipExplainConfigType        = "*config.NextDeployConfig"
	shipExplainInitProviderTitle = "Initialize provider"
	shipExplainCFInitRef         = "cli/internal/serverless/cloudflare/provider.go:212"
	shipExplainCFInitFn          = "CloudflareProvider.Initialize"
)

// shipExplanation covers the end-to-end flow when `nextdeploy ship` lands
// on a Cloudflare serverless target. The AWS path shares steps 1–4 and
// diverges at DeployCompute — the explanation calls that out inline
// rather than branching the phase list.
func shipExplanation() *explanation {
	return &explanation{
		Name:     cmdShip,
		Synopsis: "Deploy the build to the configured serverless or VPS target.",
		Summary: "`ship` deploys your Next.js build to the target declared in " +
			"nextdeploy.yml (serverless=AWS or Cloudflare, or VPS). The " +
			"Cloudflare path invokes the nextcompile pipeline to produce a " +
			"single Worker bundle; the AWS path produces a Lambda zip + " +
			"CloudFront distribution. `ship` is aliased to `deploy`.",
		Phases:      shipExplainPhases(),
		SubPipeline: shipExplainSubPipeline(),
		DataFlow: `  nextdeploy.yml  ──▶  *config.NextDeployConfig
  metadata.json   ──▶  nextcore.NextCorePayload
                       │
                       ▼
  Payload          ◀──  toCompilePayload (nextcompile_bridge.go)
                       │
                       ▼
  nextcompile.Compile
    ├─ manifest.json
    ├─ dispatch.mjs
    ├─ action_manifest.json
    ├─ runtime/*.mjs (embedded)
    ├─ runtime/vendor/react-server-dom-webpack/server.edge.mjs
    └─ worker_entry.mjs
                       │
                       ▼
  esbuild (--format=esm --alias:next/*=runtime/next_shims/*)
                       │
                       ▼
  worker.mjs  ──▶  CloudflareProvider.DeployCompute
                       │
                       ▼
  Workers.Scripts.Update + bindings metadata
`,
	}
}

func shipExplainPhases() []phase {
	phases := shipExplainSetupPhases()
	phases = append(phases, shipExplainPackagePhases()...)
	phases = append(phases, shipExplainBundlePhases()...)

	return append(phases, shipExplainEdgePhases()...)
}

func shipExplainSetupPhases() []phase {
	return []phase{
		{
			Num:   shipPhaseLoadConfig,
			Title: shipExplainLoadConfigTitle,
			Narrative: "Reads nextdeploy.yml from the project root — app metadata, serverless provider, " +
				"secrets policy, custom domain, bindings.",
			Ref:      "shared/config/load.go:120",
			Function: shipExplainConfigLoadFn,
			Input:    "nextdeploy.yml on disk",
			Output:   shipExplainConfigType,
			Notes:    nil,
		},
		{
			Num:   shipPhaseGitCheck,
			Title: "Git sanity check",
			Narrative: "Warns if the working tree is dirty. Non-fatal — committed deploys produce better " +
				"provenance but uncommitted deploys still ship.",
			Ref:      "cli/cmd/ship.go:179",
			Function: "git.IsDirty",
			Input:    "",
			Output:   "log warning, continue",
			Notes:    nil,
		},
		{
			Num:   shipPhaseLoadMetadata,
			Title: "Load build metadata",
			Narrative: "Runs the build (or reuses it when its inputs are unchanged) and takes the " +
				"NextCorePayload it wrote to .nextdeploy/metadata.json — route classification, middleware, " +
				"ISR tags, detected features.",
			Ref:      "cli/cmd/ship.go:191",
			Function: "shipRun.build",
			Input:    shipMetadataPath,
			Output:   "nextcore.NextCorePayload",
			Notes:    nil,
		},
		shipExplainResolveTargetPhase(),
	}
}

// shipExplainResolveTargetPhase is the target phase, with the multi-server notes.
func shipExplainResolveTargetPhase() phase {
	return phase{
		Num:   shipPhaseResolveTarget,
		Title: "Resolve effective target",
		Narrative: "Picks between 'serverless' (AWS or Cloudflare) and 'vps' (Caddy + SSH). " +
			"Routing is driven by cfg + metadata's detected target type.",
		Ref:      "cli/cmd/ship.go:334",
		Function: "cfg.ResolveTargetType",
		Input:    "",
		Output:   `"serverless" | "vps"`,
		Notes: []string{
			"--dry-run (cli/cmd/ship_plan.go, cli/internal/serverless/ship_plan.go, " +
				"cli/internal/serverless/cloudflare/ship_plan.go): Cloudflare only; a VPS or AWS target is " +
				"refused here, before any connection or build (\"not supported for provider X yet\"). The " +
				"provider is made read-only before it logs in: every client it builds (Cloudflare SDK, R2, raw " +
				"uploads) sends through readOnlyTransport (cloudflare/readonly.go), which sends GET/HEAD and " +
				"one SELECT to the D1 query endpoint and answers every other request 405 without sending it. " +
				"Preflight, build and bundle run as usual; then, instead of deploying, it diffs against the " +
				"live state: secrets (names only; stale ones kept unless delete_stale_secrets), bindings, " +
				"cron triggers, custom domains and routes, pending D1 migrations, declared resources, R2 " +
				"assets to upload and releases to prune, and bundle size and deploy hash vs the live Worker. " +
				"--json: status \"planned\", dry_run true, and the diff under plan. Remote state sync and " +
				"the agent trace are skipped. A refused write fails the run with stage plan.",
			"VPS, every ship, before the build (cli/cmd/ship_actions_key.go): pins " +
				"NEXT_SERVER_ACTIONS_ENCRYPTION_KEY so Server Action IDs stay the same across deploys. " +
				"Order: the environment, else the app's secret on the servers, else a generated key stored " +
				"there. --all copies one key to servers missing it and refuses two different keys. " +
				"--json reports actions_key (env, server, generated, none). `nextdeploy build` reads the " +
				"servers' key the same way, read-only (cli/cmd/build_actions_key.go), never generating one.",
			"VPS with several servers: --server picks one; --all deploys one release to all of them. " +
				"Before the build, --all reads every server's live release and refuses if one is " +
				"unreachable (--allow-partial skips and reports it). --server on a multi-server config " +
				"runs the readiness checks as warnings, reading the other servers without changing them.",
			"VPS --all after the build (cli/cmd/ship_fleet.go, cli/internal/fleet): one release id " +
				"{unix}-{sha} for every server; upload + `nextdeployd stage` on all servers in parallel " +
				"(no traffic moves); then `nextdeployd activate` in batches of deployment.batch_size " +
				"(default 1), each health-gated by the daemon. A failed batch stops the deploy and, with " +
				"deployment.on_failure rollback_fleet (default), every switched server goes back to its " +
				"previous release; `halt` leaves them. --json adds a `fleet` object, one entry per server.",
			"VPS --all readiness (cli/cmd/ship_readiness.go, cli/internal/fleet/readiness.go): before the " +
				"build it checks nextdeploy.yml, next.config and the source (shared cache, TLS); after the " +
				"build, the ISR routes, Server Actions and each server's secret names and key checksums. " +
				"Findings go to `readiness` in --json; any error (CACHE_NOT_SHARED, REDIS_URL_MISSING, " +
				"ACTIONS_KEY_DIFFERS, TLS_NEEDS_DNS01, ...) refuses with stage config before anything changes. " +
				"A server with a missing SSH key file, or whose host key does not match known_hosts " +
				"(server.ErrHostKeyRejected), is a config error that --allow-partial does not skip. " +
				"With ssl_config.dns_provider cloudflare, the daemon gets certificates by DNS-01 using " +
				"the NEXTDEPLOY_DNS_API_TOKEN secret (DNS_TOKEN_MISSING when a server lacks it).",
		},
	}
}

func shipExplainPackagePhases() []phase {
	return []phase{
		{
			Num:   shipPhaseInitProvider,
			Title: shipExplainInitProviderTitle,
			Narrative: "Loads Cloudflare credentials (env → credstore → nextdeploy.yml), verifies the API token, " +
				"wires the CF SDK client + an R2-S3 client for object uploads.",
			Ref:      shipExplainCFInitRef,
			Function: shipExplainCFInitFn,
			Input:    shipExplainConfigType,
			Output:   "p.cf wired, p.r2s3 wired, token verified",
			Notes:    []string{"AWS path: AWSProvider.Initialize (resolves AWS creds + STS caller)"},
		},
		{
			Num:   shipPhasePackage,
			Title: "Package build artifact",
			Narrative: "Splits the Next.js standalone build into two pieces: a compute payload " +
				"(Lambda zip or Worker input tree) and a static-asset list bound for the CDN/R2.",
			Ref:      "cli/internal/serverless/deploy.go:273",
			Function: "packaging.NewPackager().Package",
			Input:    "project dir + nextcore payload",
			Output:   "*packaging.PackageResult (LambdaZipSize, S3Assets, StandaloneTarPath)",
			Notes:    nil,
		},
		{
			Num:   shipPhaseSecrets,
			Title: "Push secrets (order depends on target)",
			Narrative: "AWS: secrets land in Secrets Manager BEFORE DeployCompute so Lambda can bake them into env. " +
				"Cloudflare: secrets land AFTER the Worker exists because they attach to the Worker itself. " +
				"VPS: read before the build, written to each server's secret store before the daemon starts " +
				"the release, which renders the store into the release's EnvironmentFile.",
			Ref:      "cli/internal/serverless/deploy.go:332",
			Function: "loadLocalSecrets → UpdateSecrets (VPS: shipRun.loadShipSecrets → shipRun.pushSecrets)",
			Input:    ".env + secrets.files[] + Doppler + .nextdeploy/.env",
			Output:   "secrets written to Secrets Manager / Worker secrets / each server's store",
			Notes: []string{
				"VPS (cli/cmd/ship_secrets.go): same sources and precedence as serverless. A declared source " +
					"that fails to load stops the ship before the build (stage secrets). Merge only: remote keys " +
					"that are not local are kept (`secrets prune` removes them). NEXT_PUBLIC_* and DOPPLER_* are " +
					"not synced. Values go to the daemon on stdin (never on a remote command line) with " +
					"--defer-restart, so the live release is not restarted. A local " +
					"NEXT_SERVER_ACTIONS_ENCRYPTION_KEY that differs from the build's key is not synced. " +
					"One line per server lists the pushed key names and the unchanged count; --json adds " +
					"`secrets` [{server, pushed, unchanged, doppler_runtime}]. --skip-secrets turns it off. " +
					"ship --all writes every server before any is staged.",
				"VPS with secrets.doppler.runtime: true: the Doppler service token (DOPPLER_TOKEN, dp.st. only; " +
					"a personal or CLI token is refused) is stored as NEXTDEPLOY_DOPPLER_TOKEN; the daemon " +
					"hands it to the app as DOPPLER_TOKEN and starts it under `doppler run`. With runtime off, " +
					"a token an earlier ship stored is removed.",
			},
		},
	}
}

func shipExplainBundlePhases() []phase {
	return []phase{
		{
			Num:   shipPhaseStatic,
			Title: "Deploy static assets",
			Narrative: "Cloudflare: uploads the S3Assets to the R2 bucket via the S3-compatible endpoint, " +
				"creating the bucket if missing. One GET of the last deploy's sync manifest " +
				"(_nextdeploy/sync-manifest.json) picks the new or changed keys; without a usable one, " +
				"or with --full-sync, every object is HEAD-checked. Concurrency capped at 8.",
			Ref:      "cli/internal/serverless/cloudflare/provider.go:275",
			Function: "CloudflareProvider.DeployStatic",
			Input:    "*packaging.PackageResult",
			Output:   "R2 bucket populated",
			Notes:    []string{"AWS path: DeployStatic → S3 sync under app prefix"},
		},
		{
			Num:   shipPhaseWorkerBundle,
			Title: "Build Worker bundle (Cloudflare)",
			Narrative: "Converts the standalone build into a single Worker ESM module. This is where nextcompile " +
				"runs: detects Next/React versions, scans compiled routes, emits dispatch + manifest + runtime + " +
				"vendored RSC, then invokes esbuild to produce worker.mjs.",
			Ref:      "cli/internal/serverless/cloudflare/adapter/adapter.go:66",
			Function: "BuildWorkerBundle → nextcompile.Compile → esbuild",
			Input:    "standalone dir + NextCorePayload",
			Output:   "worker.mjs (single ESM bundle)",
			Notes: []string{
				"See --code for the 14 nextcompile sub-phases.",
				"AWS path: Lambda zip upload + layer attach, no esbuild.",
			},
		},
		{
			Num:   shipPhaseUploadCompute,
			Title: "Upload compute (Cloudflare Worker or Lambda)",
			Narrative: "Cloudflare: posts worker.mjs via Workers.Scripts.Update with bindings metadata " +
				"(R2, KV, D1, Hyperdrive, Queues, Vectorize, AI Gateway). " +
				"AWS: updates Lambda function code + attaches the Secrets Manager layer.",
			Ref:      "cli/internal/serverless/cloudflare/provider.go:300",
			Function: "CloudflareProvider.DeployCompute",
			Input:    "worker.mjs + bindings config",
			Output:   "Worker active at workers.dev",
			Notes:    nil,
		},
	}
}

func shipExplainEdgePhases() []phase {
	return []phase{
		{
			Num:   shipPhaseWireEdges,
			Title: "Wire edges (custom domains, routes, cron, queue consumers)",
			Narrative: "Idempotent wiring — hostnames attached via Workers.Domains.Update, zone-level routes via " +
				"Workers.Routes, cron schedules replaced wholesale, queue consumers bound.",
			Ref:      "cli/internal/serverless/cloudflare/provider_edge.go:199",
			Function: "ensureCustomDomain / ensureWorkerRouteForZone / applyCronTriggers / ensureQueueConsumer",
			Input:    "",
			Output:   "custom domains + routes + crons + queue consumers active",
			Notes:    nil,
		},
		{
			Num:   shipPhaseInvalidateCDN,
			Title: "Invalidate CDN cache",
			Narrative: "Cloudflare: purges the zone cache so the new deploy is served immediately. " +
				"AWS: DeployCompute already triggered a CloudFront invalidation so this hop is skipped.",
			Ref:      "cli/internal/serverless/cloudflare/provider.go:427",
			Function: "CloudflareProvider.InvalidateCache",
			Input:    "",
			Output:   "zone purged",
			Notes:    nil,
		},
		{
			Num:   shipPhaseSmokeVerify,
			Title: "Post-deploy smoke verify",
			Narrative: "Probes up to four URLs (root + three static routes) with 3-attempt retry, 5s delay. " +
				"Non-fatal by default — CI callers can opt into FailOnError to gate the deploy on this check.",
			Ref:      "cli/internal/serverless/smoke.go:123",
			Function: "SmokeVerify",
			Input:    "cfg.App.Domain + meta.RouteInfo.StaticRoutes",
			Output:   "probe results logged; error returned only when FailOnError is set",
			Notes:    nil,
		},
		{
			Num:   shipPhaseResourceView,
			Title: "Generate resource view",
			Narrative: "Writes an HTML report summarizing the deployment: worker URL, custom domain, resource map, " +
				"and the exact DNS records the user must set for a custom domain.",
			Ref:      "cli/internal/serverless/deploy.go:462",
			Function: "GetResourceMap + GenerateResourceView",
			Input:    "",
			Output:   "HTML report at a printable file:// URL",
			Notes:    nil,
		},
	}
}

func shipExplainSubPipeline() *subPipeline {
	return &subPipeline{
		Title:  "nextcompile inner pipeline (runs during phase 9, Cloudflare only)",
		Entry:  "shared/nextcompile/compiler.go:66 (Compile)",
		Phases: shipExplainCompilePhases(),
	}
}

func shipExplainCompilePhases() []phase {
	return append(shipExplainCompileFrontPhases(), shipExplainCompileEmitPhases()...)
}

func shipExplainCompileFrontPhases() []phase {
	return []phase{
		shipCompilePhase(shipCompileDetectVersions, "DetectVersions",
			"Parse Next + React versions from standalone package.json to pick the correct runtime variant + "+
				"vendored react-server-dom-webpack.",
			"shared/nextcompile/version_detect.go:61", "nextcompile.DetectVersions", "NextVersion, ReactVersion"),
		shipCompilePhase(shipCompileScan, "ScanCompiledServer",
			"Walk .next/server/** in parallel; regex-lite analysis for route kind, RSC markers, action markers, "+
				"env.X refs, fetch targets, PPR opt-ins.",
			"shared/nextcompile/scanner.go:42", "nextcompile.ScanCompiledServer", "[]ModuleRef"),
		shipCompilePhase(shipCompileServerActions, "DetectServerActions",
			"Parse Next's server-reference-manifest.json into a flat actionId → {module, export, runtime} map.",
			"shared/nextcompile/actions.go:112", "nextcompile.DetectServerActions", "*ActionManifest"),
		shipCompilePhase(shipCompileBindingHints, "Derive binding hints",
			"Surfaces every unique process.env.X reference as a candidate secret binding. "+
				"Fetch-target analysis is a stub.",
			"shared/nextcompile/compiler.go:753", "deriveBindingsStub", "[]BindingHint"),
		shipCompilePhase(shipCompileElideDead, "Elide dead routes",
			"Drops compiled modules that aren't in the route manifest (orphans from refactors). "+
				"Stub today; production implementation is a set-difference.",
			"shared/nextcompile/compiler.go:789", "elideDeadRoutes", ""),
		shipCompilePhase(shipCompileOutDir, "Ensure OutDir",
			"Creates the build output directory with restrictive 0o750 perms since the tree may carry "+
				"compiled secret references.",
			"shared/nextcompile/compiler.go:703", "ensureOutDir", ""),
	}
}

func shipExplainCompileEmitPhases() []phase {
	return []phase{
		shipCompilePhase(shipCompileManifest, "Emit manifest.json",
			"Builds + writes the deterministic runtime manifest: routes, ISR tags, middleware matchers, "+
				"image config, i18n, capability features summary.",
			"shared/nextcompile/manifest.go", "BuildManifest + EmitManifest", "_nextdeploy/manifest.json"),
		shipCompilePhase(shipCompileDispatch, "Emit dispatch.mjs",
			"Generates the routes table as ESM: static table (O(1) lookup), dynamic table "+
				"(specificity-ordered regex), middleware + proxy refs, action loaders.",
			"shared/nextcompile/dispatch.go", "EmitDispatchTable", "_nextdeploy/dispatch.mjs"),
		shipCompilePhase(shipCompileRuntime, "Extract embedded JS runtime",
			"Copies the embedded runtime (dispatcher, serve, context, rsc, actions, cache, image, errors + "+
				"next/ shims) out of the Go binary into the bundle tree.",
			"shared/nextcompile/runtime.go:34", "ExtractRuntime", "_nextdeploy/runtime/*.mjs"),
		shipCompilePhase(shipCompileVendorRSC, "Vendor RSC runtime",
			"For Cloudflare Worker targets: resolves react-server-dom-webpack from node_modules "+
				"(walks up 5 levels) and copies the matching server.edge bundle. "+
				"Fails loudly when RSC is used but the package is missing.",
			"shared/nextcompile/vendor.go:108", "VendorRSC",
			"_nextdeploy/runtime/vendor/react-server-dom-webpack/server.edge.mjs"),
		shipCompilePhase(shipCompileActionManifest, "Emit action_manifest.json",
			"Writes the flattened Server Actions map the runtime's actions.mjs consults. "+
				"Always written (even empty) so the worker_entry import never 404s.",
			"shared/nextcompile/actions.go:259", "EmitActionManifest", "_nextdeploy/action_manifest.json"),
		shipCompilePhase(shipCompileWorkerEntry, "Emit worker_entry.mjs",
			"The esbuild entrypoint. Imports runtime + dispatch table + manifests and exports the "+
				"Worker fetch handler.",
			"shared/nextcompile/entry.go", "EmitWorkerEntry", "_nextdeploy/worker_entry.mjs"),
		shipCompilePhase(shipCompileHash, "Content hash + stats",
			"SHA-256 over every generated and extracted file in sorted order — the reproducible-build "+
				"fingerprint. Adapter uses this to skip no-op redeploys.",
			"shared/nextcompile/compiler.go:717", "hashBundle", "CompileStats{ContentHash, BundleBytes, Duration, …}"),
		shipCompilePhase(shipCompileEsbuild, "esbuild",
			"Spawns `npx esbuild` on worker_entry.mjs with --format=esm --conditions=workerd,worker,node "+
				"--external:node:* and --alias:next/{cache,headers,server} redirecting to runtime shims so "+
				"user imports resolve unchanged.",
			"cli/internal/serverless/cloudflare/adapter/esbuild.go:173", "runEsbuild",
			"worker.mjs (single Worker-deployable ESM bundle)"),
	}
}

// shipCompilePhase builds one nextcompile sub-phase. Sub-phases have no input
// or notes, only what they produce.
func shipCompilePhase(num int, title, narrative, ref, function, output string) phase {
	return phase{
		Num:       num,
		Title:     title,
		Narrative: narrative,
		Ref:       ref,
		Function:  function,
		Input:     "",
		Output:    output,
		Notes:     nil,
	}
}
