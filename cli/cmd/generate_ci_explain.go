package cmd

const generateCIGoFile = "cli/cmd/generate_ci.go"

// ciConfigLoadFunc is the function the read-config step names.
const ciConfigLoadFunc = "config.Load"

// Step numbers of the `generate-ci` pipeline, in the order `generate-ci explain` prints them.
const (
	ciStepDetect = iota + 1
	ciStepReadConfig
	ciStepRender
	ciStepFollowUp
)

// generateCIExplanation returns the `generate-ci explain` text. It's a function,
// not a package variable, so nothing can change it between runs.
func generateCIExplanation() *explanation {
	return &explanation{
		Name:     ciCmdName,
		Synopsis: "Emit a GitHub Actions workflow that runs build + ship on push.",
		Summary: "`generate-ci` writes a minimal, opinionated workflow file to " +
			".github/workflows/nextdeploy.yml. The workflow triggers on push " +
			"to main, installs Node + pnpm, runs nextdeploy build, then ships. " +
			"Secrets are read from GitHub Actions env — the workflow " +
			"references them with the same names the credstore expects " +
			"(AWS_ACCESS_KEY_ID / CLOUDFLARE_API_TOKEN / etc.), so no " +
			"bespoke mapping is needed.",
		Phases: []phase{
			{
				Num:   ciStepDetect,
				Title: "Detect existing workflow",
				Narrative: "Checks for .github/workflows/nextdeploy.yml. Existing file → warn + exit; " +
					"overwrite only with --force to prevent silent CI config loss.",
				Ref:      generateCIGoFile,
				Function: "",
				Input:    "",
				Output:   "skip or proceed",
				Notes:    nil,
			},
			{
				Num:   ciStepReadConfig,
				Title: "Read config for target",
				Narrative: "Loads nextdeploy.yml to pick the right template: serverless workflows skip " +
					"the server-ssh steps; VPS workflows include them.",
				Ref:      generateCIGoFile,
				Function: ciConfigLoadFunc,
				Input:    "",
				Output:   "",
				Notes:    nil,
			},
			{
				Num:   ciStepRender,
				Title: "Render + write workflow",
				Narrative: "Renders the embedded template with {AppName, Provider, NodeVersion} substituted. " +
					"Writes to .github/workflows/nextdeploy.yml with 0644 perms.",
				Ref:      generateCIGoFile,
				Function: "",
				Input:    "",
				Output:   ".github/workflows/nextdeploy.yml",
				Notes:    nil,
			},
			{
				Num:   ciStepFollowUp,
				Title: "Print follow-up",
				Narrative: "Echoes the exact GitHub Secrets the user still needs to set in their repo " +
					"(provider API token, SSH key for VPS, etc.). CI runs fail loudly until those are " +
					"populated — by design.",
				Ref:      generateCIGoFile,
				Function: "",
				Input:    "",
				Output:   "stdout instructions",
				Notes:    nil,
			},
		},
		SubPipeline: nil,
		DataFlow:    "",
	}
}
