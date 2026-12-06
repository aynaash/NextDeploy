package cmd

// upgradeDaemonGoFile is where the upgrade-daemon command lives, for the explain refs.
const upgradeDaemonGoFile = "cli/cmd/upgrade_daemon.go"

// upgradeConfigLoadFunc is the function that reads nextdeploy.yml.
const upgradeConfigLoadFunc = "config.Load"

// Step numbers of the upgrade-daemon explanation.
const (
	upgradeStepLoad = iota + 1
	upgradeStepResolve
	upgradeStepReplace
	upgradeStepVerify
)

func upgradeDaemonExplanation() *explanation {
	return &explanation{
		Name:     upgradeDaemonCmdName,
		Synopsis: "Upgrade the remote NextDeploy daemon on configured VPS servers.",
		Summary: "`upgrade-daemon` (alias `update-daemon`) pushes the latest " +
			"nextdeployd binary to every configured VPS and restarts the " +
			"systemd service. Non-destructive — in-flight requests complete " +
			"before the socket closes. Only relevant for VPS targets; " +
			"serverless deploys don't run a persistent daemon.",
		Phases: []phase{
			{
				Num:   upgradeStepLoad,
				Title: "Load config + server list",
				Narrative: "Reads nextdeploy.yml for the servers[] array. Errors if the target isn't " +
					"VPS or no servers are defined.",
				Ref:      upgradeDaemonGoFile,
				Function: upgradeConfigLoadFunc,
				Input:    "",
				Output:   "",
				Notes:    nil,
			},
			{
				Num:   upgradeStepResolve,
				Title: "Resolve target daemon version",
				Narrative: "Either latest (default) or --version <semver>. Downloads the matching " +
					"nextdeployd release tarball locally, verifies checksum.",
				Ref:      upgradeDaemonGoFile,
				Function: "",
				Input:    "",
				Output:   "local tempfile with new daemon binary",
				Notes:    nil,
			},
			{
				Num:   upgradeStepReplace,
				Title: "SCP + atomic replace per server",
				Narrative: "For each server: scp the new binary to /tmp, atomically replace " +
					"/usr/local/bin/nextdeployd, systemctl restart nextdeployd, wait for " +
					"healthcheck. Aborts remaining servers on first failure so you don't " +
					"cascade a broken binary.",
				Ref:      upgradeDaemonGoFile,
				Function: "server.Upload → sudo mv → systemctl restart",
				Input:    "",
				Output:   "",
				Notes:    nil,
			},
			{
				Num:   upgradeStepVerify,
				Title: "Post-upgrade verify",
				Narrative: "Queries each daemon's /version endpoint to confirm the new binary is " +
					"live. Prints a summary — upgraded OK, skipped (already current), failed " +
					"(with reason).",
				Ref:      upgradeDaemonGoFile,
				Function: "",
				Input:    "",
				Output:   "stdout summary per server",
				Notes:    nil,
			},
		},
		SubPipeline: nil,
		DataFlow:    "",
	}
}
