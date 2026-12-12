package cmd

// Phase numbers for `prepare explain`, in run order.
const (
	preparePhaseContext = iota + 1
	preparePhaseResolve
	preparePhaseBootstrap
	preparePhaseAgentRun
	preparePhaseLegacy
)

func prepareExplanation() *explanation {
	return &explanation{
		Name:     prepareCmdName,
		Synopsis: "Provision a VPS with the tools NextDeploy's daemon needs.",
		Summary: "`prepare` provisions the declared VPS server(s) with the JS runtimes, " +
			"Caddy support directories, log rotation, fail2ban jails and the " +
			"nextdeployd control plane. By default it runs in AGENT mode: the " +
			"nextdeployd static binary is installed on the server and does the work " +
			"there, so the target needs no Python and this machine needs no Ansible. " +
			"Idempotent — every step checks before it changes, so re-running on a " +
			"prepared server is a fast no-op. `--ansible` selects the legacy playbook.",
		Phases:      prepareExplainPhases(),
		SubPipeline: nil,
		DataFlow:    "",
	}
}

func prepareExplainPhases() []phase {
	return append(prepareExplainLocalPhases(), prepareExplainRemotePhases()...)
}

// prepareExplainLocalPhases are the phases up to and including the agent bootstrap.
func prepareExplainLocalPhases() []phase {
	return []phase{
		{
			Num:   preparePhaseContext,
			Title: "Context + signal handling",
			Narrative: "Sets a timeout for the whole run (provisioning over slow SSH can take minutes) " +
				"and installs a SIGINT/SIGTERM trap so Ctrl-C cancels cleanly.",
			Ref:      "cli/cmd/prepare.go:70",
			Function: "",
			Input:    "",
			Output:   "context.Context with cancellation",
			Notes:    nil,
		},
		{
			Num:   preparePhaseResolve,
			Title: "Resolve target server",
			Narrative: "Reads nextdeploy.yml's servers[] list and app.behind_cloudflare, " +
				"and refuses a root SSH login unless --allow-root is passed.",
			Ref:      "cli/cmd/prepare.go:600",
			Function: "resolveTargetServers",
			Input:    "",
			Output:   "serverName, ServerConfig",
			Notes:    nil,
		},
		{
			Num:   preparePhaseBootstrap,
			Title: "Bootstrap the agent (default path)",
			Narrative: "Runs a POSIX-sh script over SSH that picks this CLI's own release tag (the latest " +
				"release for a dev build) and prints its checksums.txt and checksums.txt.minisig. The CLI " +
				"verifies the signature with its built-in release key (updater.VerifyReleaseChecksums: refused " +
				"if bad, or missing from updater.FirstSignedVersion on), then runs a second script pinned to that " +
				"tag that downloads the nextdeployd archive, refuses it unless its sha256 matches the verified " +
				"checksums.txt, extracts and checks the ELF binary, and installs it to /usr/local/bin.",
			Ref:      "cli/cmd/prepare_agent.go:303",
			Function: "releaseCheckScript + pinRelease + bootstrapScript + runPrepareAgent",
			Input:    "",
			Output:   "",
			Notes: []string{
				"Needs only a shell and curl (or wget) on the target — no Python interpreter.",
				"Handles hosts with no sudo binary by checking id -u first.",
			},
		},
	}
}

// prepareExplainRemotePhases are the phases that provision the target.
func prepareExplainRemotePhases() []phase {
	return []phase{
		{
			Num:   preparePhaseAgentRun,
			Title: "Run nextdeployd prepare on the target",
			Narrative: "The daemon provisions itself: package index, base packages, the nextdeploy user/group, " +
				"/opt/nextdeploy tree, Node (NodeSource signed repo), Corepack pnpm/yarn shims, Caddy log dirs, " +
				"logrotate and the fail2ban jails. Apps built with Bun use Node.js to run on the server. " +
				"Each step declares a Done predicate; satisfied steps are skipped.",
			Ref:      "daemon/internal/prepare/plan.go:90",
			Function: "prepare.Plan + prepare.RunSteps",
			Input:    "",
			Output:   "a per-step report; non-zero exit if a required step failed",
			Notes: []string{
				"A required failure stops the run — later steps assume earlier ones landed.",
				"Optional steps (Doppler, fail2ban) warn and continue.",
				"With app.behind_cloudflare (always passed as --behind-cloudflare=true|false), the firewall admits " +
					"80/443 from Cloudflare's ranges only and fail2ban bans by client_ip in Caddy (nextdeployd caddy-ban). " +
					"A prepare without the flag keeps the host's current mode.",
				"Every package manager the daemon can emit an ExecStart for is installed, " +
					"so a pnpm/yarn app can't ship successfully and then fail to start.",
			},
		},
		{
			Num:   preparePhaseLegacy,
			Title: "Legacy: ansible-playbook (--ansible only)",
			Narrative: "Ensures ansible-playbook locally, writes a temp inventory + the embedded playbook, " +
				"and runs it. Requires python3 on the target because Ansible executes its modules there. " +
				"Then runs `nextdeployd prepare --skip-runtimes` over SSH, so the host gets the same " +
				"hardening (firewall, SSH, fail2ban, automatic updates, ingress lockdown) as the default path.",
			Ref:      "cli/cmd/prepare.go:118",
			Function: "ensureAnsible + writeInventory + runAnsible",
			Input:    "",
			Output:   "",
			Notes: []string{
				"Kept until the agent path has proven parity in the field; the inventory sets " +
					"ansible_python_interpreter=auto_silent so discovery doesn't assume a hard-coded path.",
			},
		},
	}
}
