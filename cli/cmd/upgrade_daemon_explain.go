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
			"when nextdeploy.yml lists more than one), or to every server with --all, " +
			"and restarts the daemon into it once no deploy is running. Only " +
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
			Narrative: "Looks up the latest GitHub release. For each server it reads `uname -m` " +
				"(x86_64 → amd64, aarch64 → arm64; anything else stops with an error naming the arch) " +
				"and downloads that linux nextdeployd tarball to a local temp dir, once per arch, " +
				"checks it against the release's checksums.txt the way self-update does (a mismatch " +
				"or a missing checksums.txt stops the upgrade), then extracts the binary. There is no version flag.",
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
				"uploads the binary to /tmp/nextdeployd over SFTP and moves it to " +
				"/usr/local/bin/nextdeployd. Then `nextdeployd restart` asks the running daemon to " +
				"restart once no deploy holds a lock, the same wait its own auto-update makes; a " +
				"deploy still running after 5 minutes fails the run and nothing is restarted. A daemon " +
				"too old to have `restart` is polled until no `nextdeployd ship/stage/activate/rollback/" +
				"destroy/stop/secrets` command is running (same 5-minute limit), then restarted with " +
				"systemctl (falling back to pkill + start).",
			Ref:      upgradeDaemonGoFile,
			Function: "upgradeRestartWhenIdle → nextdeployd restart (appLocker.closeWhenIdleWithin)",
			Input:    "",
			Output:   "",
			Notes:    nil,
		},
		{
			Num:   upgradeStepReport,
			Title: "Report",
			Narrative: "Runs `nextdeployd version` on the server and fails unless it reports the new " +
				"tag, then checks the running daemon process: it fails if none runs or one still runs the " +
				"replaced binary (/proc/<pid>/exe ends in \"(deleted)\"). On an old daemon an error from the " +
				"restart command alone is only a warning, because the pkill fallback can succeed after " +
				"systemctl fails; these checks decide. With " +
				"--all each arch is downloaded once and the servers are upgraded one at a time, stopping at " +
				"the first failure (servers after it are not touched).",
			Ref:      upgradeDaemonGoFile,
			Function: "",
			Input:    "",
			Output:   "stdout summary for the target server",
			Notes:    nil,
		},
	}
}
