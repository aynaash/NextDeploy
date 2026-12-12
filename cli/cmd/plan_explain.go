package cmd

const planGoFile = "cli/cmd/plan.go"

// Text the plan explain shares with other commands' explain steps.
const (
	planInitTitle    = "Initialize provider"
	planInitRef      = "cli/internal/serverless/cloudflare/provider.go:193"
	planInitFunc     = "CloudflareProvider.Initialize"
	planConfigInput  = "*config.NextDeployConfig"
	planRenderOutput = "stdout table"
)

// Step numbers of the `plan` pipeline, in the order `plan explain` prints them.
const (
	planStepValidate = iota + 1
	planStepInitialize
	planStepPlan
	planStepOnly
	planStepRender
	planStepExitCode
)

// planExplanation returns the `plan explain` text. It's a function, not a
// package variable, so nothing can change it between runs.
func planExplanation() *explanation {
	return &explanation{
		Name:     cmdPlan,
		Synopsis: "Dry-run: show what nextdeploy would create, update, or flag as drift.",
		Summary: "`plan` is the Terraform-style diff for Cloudflare deployments. " +
			"Read-only: inspects every resource declared under " +
			"serverless.cloudflare.resources and emits a PlanResult with " +
			"per-resource actions (create / update / no-op / drift). Exits " +
			"non-zero (code 2) when immutable-drift is detected so CI can " +
			"gate on it.",
		Phases:      planExplainPhases(),
		SubPipeline: nil,
		DataFlow:    "",
	}
}

func planExplainPhases() []phase {
	return append(planExplainComputePhases(), planExplainOutputPhases()...)
}

// planExplainComputePhases are the steps up to a computed plan.
func planExplainComputePhases() []phase {
	return []phase{
		{
			Num:   planStepValidate,
			Title: "Validate config target",
			Narrative: "Plan is Cloudflare-only today. Missing cloudflare block → fatal. " +
				"AWS deploys use the cloud-native plan tooling (terraform/cdk) instead.",
			Ref:      planGoFile + ":44",
			Function: "",
			Input:    "",
			Output:   "fatal if provider != cloudflare",
			Notes:    nil,
		},
		{
			Num:   planStepInitialize,
			Title: planInitTitle,
			Narrative: "Same CF SDK wiring as ship's step 5 — loads creds, verifies token, " +
				"creates the R2-S3 client. Read-only operations need the same auth as writes.",
			Ref:      planInitRef,
			Function: planInitFunc,
			Input:    "",
			Output:   "",
			Notes:    nil,
		},
		{
			Num:   planStepPlan,
			Title: "Plan resources",
			Narrative: "Walks every resource kind (Hyperdrive, Queues, Vectorize, AI Gateway, DNS) " +
				"and compares declared config vs. current CF state. Produces []PlanItem entries " +
				"with per-resource verdicts.",
			Ref:      "cli/internal/serverless/cloudflare/plan.go:109",
			Function: "CloudflareProvider.Plan",
			Input:    planConfigInput,
			Output:   "*PlanResult with PlanCreate / PlanUpdate / PlanNoOp / PlanImmutableDrift",
			Notes:    nil,
		},
	}
}

// planExplainOutputPhases are the steps from the computed plan to the exit code.
func planExplainOutputPhases() []phase {
	return []phase{
		{
			Num:   planStepOnly,
			Title: "--only filter (optional)",
			Narrative: "Narrows output to specific resource kinds. Useful in CI pipelines that only " +
				"want to block on specific drift (e.g. `plan --only dns,queues`).",
			Ref:      planGoFile,
			Function: "filterPlanByModules",
			Input:    "",
			Output:   "",
			Notes:    nil,
		},
		{
			Num:   planStepRender,
			Title: "Render plan",
			Narrative: "Prints the results in a grouped-by-kind table, colored by action. " +
				"Immutable-drift rows are loudest — those require manual intervention.",
			Ref:      planGoFile,
			Function: "renderPlan",
			Input:    "",
			Output:   planRenderOutput,
			Notes:    nil,
		},
		{
			Num:   planStepExitCode,
			Title: "Exit code",
			Narrative: "Exit 0 on clean + create/update/no-op. Exit 2 on any immutable-drift so CI " +
				"can fail the build. Non-CI callers inspect the printed output.",
			Ref:      planGoFile,
			Function: "",
			Input:    "",
			Output:   "exit 0 / 2",
			Notes:    nil,
		},
	}
}
