package cmd

// Phase numbers of the `status` explanation, in run order.
const (
	statusPhaseLoadConfig = iota + 1
	statusPhaseBranch
	statusPhaseRender
)

const (
	// statusSourceRef is the file every `status` phase points at.
	statusSourceRef = "cli/cmd/status.go"
	// statusLoadTitle and statusLoadFunc describe the config-loading phase.
	statusLoadTitle = "Load config"
	statusLoadFunc  = "config.Load"
	// statusRenderOutput is where the rendered status goes.
	statusRenderOutput = "stdout table"
)

// statusExplanation returns the `nextdeploy status explain` text.
func statusExplanation() *explanation {
	return &explanation{
		Name:     cmdStatus,
		Synopsis: "Show the current state of the deployed app.",
		Summary: "`status` queries the configured provider for the live state of " +
			"the app: serverless surfaces the worker/function name, most " +
			"recent deployment timestamp, and health probes; VPS surfaces " +
			"the daemon's report for one server (running release, process " +
			"health, open ports): the one named by --server, which is required " +
			"when nextdeploy.yml lists more than one.",
		Phases: []phase{
			{
				Num:       statusPhaseLoadConfig,
				Title:     statusLoadTitle,
				Narrative: "Reads nextdeploy.yml to determine target type and provider.",
				Ref:       statusSourceRef,
				Function:  statusLoadFunc,
				Input:     "",
				Output:    "",
				Notes:     nil,
			},
			{
				Num:   statusPhaseBranch,
				Title: "Branch by target",
				Narrative: "Serverless: calls Provider.GetResourceMap. VPS: opens one SSH session, to the " +
					"server chosen by --server (no other server is dialed), and runs `nextdeployd status` there.",
				Ref:      statusSourceRef,
				Function: "Provider.GetResourceMap | nextdeployd status",
				Input:    "",
				Output:   "",
				Notes: []string{
					"VPS --all (cli/cmd/status_fleet.go): every server in parallel, one SSH session each; " +
						"reads the live release (the `current` link) and the daemon status. The --json report " +
						"has servers[] {server, reachable, release, service, error}, releases and " +
						"mixed_releases; healthy needs every server reachable, Online and on one release. " +
						"Exit 1 otherwise, in text mode too.",
				},
			},
			{
				Num:   statusPhaseRender,
				Title: "Render table",
				Narrative: "Prints the status of the one target (the VPS server or the serverless " +
					"resources), or one JSON object with --json. Exit 0 when all probes pass; non-zero on any failure.",
				Ref:      statusSourceRef,
				Function: "",
				Input:    "",
				Output:   statusRenderOutput,
				Notes:    nil,
			},
		},
		SubPipeline: nil,
		DataFlow:    "",
	}
}
