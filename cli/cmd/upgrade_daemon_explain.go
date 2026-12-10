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
	upgradeStepReport
)

func upgradeDaemonExplanation() *explanation {
	return &explanation{
		Name:     upgradeDaemonCmdName,
		Synopsis: "Upgrade the remote NextDeploy daemon on one VPS server.",
		Summary: "`upgrade-daemon` (alias `update-daemon`) pushes the latest " +
			"nextdeployd binary to one VPS, the one named by --server (required " +
			"when nextdeploy.yml lists more than one), and restarts the " +
			"systemd service. Upgrade each server with its own run. Only " +
			"relevant for VPS targets; serverless deploys don't run a " +
			"persistent daemon.",
		Phases:      upgradeDaemonExplainPhases(),
		SubPipeline: nil,
		DataFlow:    "",
	}
}

// upgradeDaemonExplainPhases returns the upgrade-daemon steps in run order.
func upgradeDaemonExplainPhases() []phase {
	return []phase{
		{
			Num:   upgradeStepLoad,
			Title: "Load config + server list",
			Narrative: "Reads nextdeploy.yml for the servers[] array and picks the target: --server " +
				"(by name or host), or the only server. Several servers and no --server is refused here, " +
				"before anything is downloaded. A serverless target exits 0 with a note; no servers is an error.",
			Ref:      upgradeDaemonGoFile,
			Function: upgradeConfigLoadFunc,
			Input:    "",
			Output:   "",
			Notes:    nil,
		},
		{
			Num:   upgradeStepResolve,
			Title: "Resolve target daemon version",
			Narrative: "Looks up the latest GitHub release and downloads its linux/amd64 " +
				"nextdeployd tarball to a local temp dir, checks it against the release's " +
				"checksums.txt the way self-update does (a mismatch stops the upgrade; a missing " +
				"checksums.txt is reported and skipped), then extracts the binary. There is no version flag.",
			Ref:      upgradeDaemonGoFile,
			Function: "updater.DownloadVerifiedForCLI",
			Input:    "",
			Output:   "local tempfile with new daemon binary",
			Notes:    nil,
		},
		{
			Num:   upgradeStepReplace,
			Title: "Upload + replace on the target server",
			Narrative: "Connects to the target server only (other servers are never dialed), " +
				"uploads the binary to /tmp/nextdeployd over SFTP, then runs sudo mv to " +
				"/usr/local/bin/nextdeployd, chmod +x and systemctl restart nextdeployd " +
				"(falling back to pkill + start). It does not wait for a health check.",
			Ref:      upgradeDaemonGoFile,
			Function: "server.Upload → sudo mv → systemctl restart",
			Input:    "",
			Output:   "",
			Notes:    nil,
		},
		{
			Num:   upgradeStepReport,
			Title: "Report",
			Narrative: "Runs `nextdeployd version` on the server and fails unless it reports the new " +
				"tag. An error from the install command alone is only a warning, because the pkill " +
				"fallback can succeed after systemctl fails; the version check decides. With --all " +
				"the download happens once and the servers are upgraded one at a time, stopping at " +
				"the first failure (servers after it are not touched).",
			Ref:      upgradeDaemonGoFile,
			Function: "",
			Input:    "",
			Output:   "stdout summary for the target server",
			Notes:    nil,
		},
	}
}
