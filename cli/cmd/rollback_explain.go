package cmd

// Step numbers of the `rollback` pipeline, in the order `rollback explain` prints them.
const (
	rollbackStepValidate = iota + 1
	rollbackStepLoad
	rollbackStepServerless
	rollbackStepVPS
)

// rollbackExplanation returns the `rollback explain` text. It's a function,
// not a package variable, so nothing can change it between runs.
func rollbackExplanation() *explanation {
	return &explanation{
		Name:     cmdRollback,
		Synopsis: "Revert to a previous deployment — instantly, no rebuild.",
		Summary: "`rollback` re-points the live workload at an older version of " +
			"the compute layer. Serverless routes through the provider's own " +
			"versioning (Lambda aliases / Worker deployments); VPS uses the " +
			"daemon's `releases/` directory and just flips the `current` " +
			"symlink. Two mutually exclusive modes: --steps N walks back N " +
			"deployments, --to <commit> pins to a specific git commit (when " +
			"the provider supports commit-tagged history).",
		Phases:      rollbackExplainPhases(),
		SubPipeline: nil,
		DataFlow:    "",
	}
}

func rollbackExplainPhases() []phase {
	return []phase{
		{
			Num:   rollbackStepValidate,
			Title: "Validate flags",
			Narrative: "--steps must be non-negative; --to and --steps > 1 are mutually exclusive. " +
				"Early exit with clear error avoids the provider learning about the bad input.",
			Ref:      "cli/cmd/rollback.go:34",
			Function: "",
			Input:    "",
			Output:   "fatal on invalid combination",
			Notes:    nil,
		},
		{
			Num:   rollbackStepLoad,
			Title: "Load config + resolve target",
			Narrative: "Same loader as ship. TargetType drives which rollback path runs — " +
				"serverless via the provider, vps via SSH + daemon.",
			Ref:      "cli/cmd/rollback.go:44",
			Function: "config.Load → cfg.TargetType",
			Input:    "",
			Output:   "",
			Notes:    nil,
		},
		{
			Num:   rollbackStepServerless,
			Title: "Serverless rollback",
			Narrative: "AWS: selects the prior Lambda alias target. Cloudflare: activates a previous " +
				"Worker deployment version via Workers.Scripts.Deployments. CF doesn't track git " +
				"commits so --to degrades to --steps with a warning.",
			Ref:      "cli/internal/serverless/cloudflare/provider.go:442",
			Function: "serverless.Rollback → Provider.Rollback",
			Input:    "RollbackOptions{Steps, ToCommit}",
			Output:   "prior version active",
			Notes:    []string{"CF: Workers.Scripts.Deployments.New with 100% traffic on previous version."},
		},
		{
			Num:   rollbackStepVPS,
			Title: "VPS rollback (alternative path)",
			Narrative: "Opens an SSH session to one server, the one named by --server (required when " +
				"nextdeploy.yml lists more than one), and issues a daemon rollback command there. Other " +
				"servers are not contacted or rolled back. Daemon flips the `current` symlink in " +
				"/opt/nextdeploy/apps/<app>/releases/ to the prior release and restarts the systemd service.",
			Ref:      "cli/cmd/rollback.go:66",
			Function: "server.New(WithTarget) → ssh into daemon",
			Input:    "",
			Output:   "",
			Notes: []string{
				"The daemon now finds the live release from the `current` link, not by assuming the newest " +
					"release dir is live, so a second rollback in a row walks further back.",
				"--release <id> (VPS): goes to that exact release (`nextdeployd rollback --toRelease`), " +
					"then reads the `current` link back to confirm it landed.",
				"--all (cli/internal/fleet/rollback.go): reads every server's live release first and refuses " +
					"if they differ (unless --release names the target). The first server resolves --steps/--to; " +
					"every other server is sent to that exact release id. One server at a time, stopping at the " +
					"first failure.",
			},
		},
	}
}
