package cmd

// inspectGoFile is where the inspect command lives, for the explain refs.
const inspectGoFile = "cli/cmd/inspect.go"

// inspectAuditFunc is the function that measures the bundle.
const inspectAuditFunc = "packaging.AuditStandaloneSize"

// Step numbers of the inspect explanation.
const (
	inspectStepResolve = iota + 1
	inspectStepAudit
	inspectStepRender
)

func inspectExplanation() *explanation {
	return &explanation{
		Name:     inspectCmdName,
		Synopsis: "Inspect the deployment bundle size and dependency offenders.",
		Summary: "`inspect` runs the same size-audit the build step uses as a " +
			"post-build warning, but reports it in full detail. Useful when " +
			"you hit the 250 MB Lambda unzipped limit and need to know which " +
			"node_modules packages are the culprits.",
		Phases: []phase{
			{
				Num:   inspectStepResolve,
				Title: "Resolve standalone dir",
				Narrative: "Uses the same standalone lookup as ship — .next/standalone or the " +
					"tarball-extracted path. Errors clearly if no build artifact is found.",
				Ref:      inspectGoFile,
				Function: "",
				Input:    "",
				Output:   "absolute path to the standalone tree",
				Notes:    nil,
			},
			{
				Num:   inspectStepAudit,
				Title: "Audit size",
				Narrative: "Walks the standalone tree, bins bytes by top-level directory and by " +
					"node_modules package. Produces total, node_modules total, and a sorted list " +
					"of top offenders.",
				Ref:      "internal/packaging/audit.go",
				Function: inspectAuditFunc,
				Input:    "",
				Output:   "SizeReport{TotalMB, NodeModulesMB, TopOffenders[]}",
				Notes:    nil,
			},
			{
				Num:   inspectStepRender,
				Title: "Render report",
				Narrative: "Prints a full offender table with per-package sizes and an actionable " +
					"summary. Flags packages over 10 MB as likely reduction targets.",
				Ref:      inspectGoFile,
				Function: "",
				Input:    "",
				Output:   "stdout table + warnings",
				Notes:    nil,
			},
		},
		SubPipeline: nil,
		DataFlow:    "",
	}
}
