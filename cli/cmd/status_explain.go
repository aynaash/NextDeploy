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
			"the daemon's report for each configured server (running release, " +
			"process health, open ports).",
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
				Narrative: "Serverless: calls Provider.GetResourceMap. VPS: opens SSH sessions to each " +
					"configured server and queries the nextdeploy daemon's /status endpoint.",
				Ref:      statusSourceRef,
				Function: "Provider.GetResourceMap | daemon./status",
				Input:    "",
				Output:   "",
				Notes:    nil,
			},
			{
				Num:   statusPhaseRender,
				Title: "Render table",
				Narrative: "Prints a compact status table per host / resource. Colored by health; " +
					"errors highlighted. Exit 0 when all probes pass; non-zero on any failure.",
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
