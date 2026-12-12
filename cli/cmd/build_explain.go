package cmd

// Step numbers of the `build` pipeline, in the order `build explain` prints them.
const (
	buildStepGate = iota + 1
	buildStepMetadata
	buildStepValidate
	buildStepAssemble
	buildStepTarball
	buildStepAudit
)

// buildExplanation returns the `build explain` text. It's a function, not a
// package variable, so nothing can change it between runs.
func buildExplanation() *explanation {
	return &explanation{
		Name:     buildCmdName,
		Synopsis: "Build the Next.js app and prepare a deployable tarball.",
		Summary: "`build` runs the Next.js build (via nextcore), validates the " +
			"resulting output mode against the declared target (serverless " +
			"vs vps), assembles a release directory, and produces app.tar.gz " +
			"— the artifact `ship` uploads. Git-aware: re-running without " +
			"code changes is a no-op unless --force is passed.",
		Phases:      buildExplainPhases(),
		SubPipeline: nil,
		DataFlow:    "",
	}
}

func buildExplainPhases() []phase {
	return append(buildExplainBuildPhases(), buildExplainPackagePhases()...)
}

// buildExplainBuildPhases covers deciding whether to build, building, and
// checking the output mode.
func buildExplainBuildPhases() []phase {
	return []phase{
		{
			Num:   buildStepGate,
			Title: "Incremental build gate",
			Narrative: "Checks .nextdeploy/build.lock against the current git commit, a hash of the " +
				"uncommitted changes (diff against HEAD plus untracked files), AND a fingerprint " +
				"of the build-affecting config (app.name, domain, environment, port, target, cdn). " +
				"If all match, `next build` is skipped — but metadata and the VPS tarball are still " +
				"regenerated so what ships matches the current config. --force bypasses this gate.",
			Ref:      "shared/nextcore/nextcore.go:666",
			Function: "nextcore.ValidateBuildState",
			Input:    "",
			Output:   "skip (exit 0) or proceed",
			Notes:    nil,
		},
		{
			Num:   buildStepMetadata,
			Title: "Generate metadata",
			Narrative: "Runs the Next.js build, parses next.config + all .next/ manifests, produces " +
				".nextdeploy/metadata.json (the NextCorePayload the rest of the toolchain consumes).",
			Ref:      "shared/nextcore/nextcore.go:62",
			Function: "nextcore.GenerateMetadata",
			Input:    "next.config.{js,mjs}, .next/",
			Output:   ".nextdeploy/metadata.json + NextCorePayload",
			Notes:    nil,
		},
		{
			Num:   buildStepValidate,
			Title: "Pre-build validations",
			Narrative: "Enforces output-mode requirements. Serverless requires 'output: standalone'; " +
				"Server Actions forbid 'output: export'. Exits non-zero with clear guidance on mismatch.",
			Ref:      "cli/internal/buildflow/buildflow.go:401",
			Function: "",
			Input:    "",
			Output:   "fatal error on mismatch, warning on suboptimal choice",
			Notes:    nil,
		},
	}
}

// buildExplainPackagePhases covers turning the build output into the
// artifact ship uploads.
func buildExplainPackagePhases() []phase {
	return []phase{
		{
			Num:   buildStepAssemble,
			Title: "Assemble release directory",
			Narrative: "Standalone: copies public/ and .next/static/ into .next/standalone/, plus " +
				"metadata.json. Export: uses the export dir directly. Default: metadata at repo root.",
			Ref:      "cli/internal/buildflow/buildflow.go:664",
			Function: "stageRelease",
			Input:    "",
			Output:   "releaseDir populated with the full deploy tree",
			Notes:    nil,
		},
		{
			Num:   buildStepTarball,
			Title: "Create tarball",
			Narrative: "Streams releaseDir into app.tar.gz. Content filtering is target-aware " +
				"(serverless strips dev-only files; vps keeps more).",
			Ref:      "cli/internal/buildflow/buildflow.go:653",
			Function: "releasepack.CreateTarball",
			Input:    "releaseDir + TargetType",
			Output:   "app.tar.gz at repo root",
			Notes:    nil,
		},
		{
			Num:   buildStepAudit,
			Title: "Post-build audit",
			Narrative: "Serverless only: measures final bundle size and node_modules overhead. " +
				"Warns at 200MB; hard warning at 250MB (Lambda's unzipped limit).",
			Ref:      "cli/internal/buildflow/buildflow.go:372",
			Function: buildAuditFunc,
			Input:    "",
			Output:   "log summary + size warnings",
			Notes:    []string{"Use `nextdeploy inspect` for the full offender breakdown."},
		},
	}
}

// buildAuditFunc is the function the post-build audit step points at.
const buildAuditFunc = "packaging.AuditStandaloneSize"
