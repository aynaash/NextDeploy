package cmd

// Phase numbers of the `secrets explain` walkthrough.
const (
	secretsPhaseSet = iota + 1
	secretsPhaseGet
	secretsPhaseUnset
	secretsPhaseList
	secretsPhaseLoad
	secretsPhaseSync
)

func secretsExplanation() *explanation {
	return &explanation{
		Name:     secretsCmdName,
		Synopsis: "Manage the managed JSON secret store (.nextdeploy/.env).",
		Summary: "`secrets` is the CLI surface over NextDeploy's managed secret " +
			"file (.nextdeploy/.env). It's one of three secret sources that " +
			"ship merges at deploy time — the other two are the project-root " +
			".env and any files declared under secrets.files[] in " +
			"nextdeploy.yml. Secrets set here have the highest precedence " +
			"(explicit user intent wins). Subcommands: set, get, unset, list, " +
			"load, sync.",
		Phases:      append(secretsExplainKeyPhases(), secretsExplainStorePhases()...),
		SubPipeline: nil,
		DataFlow:    "",
	}
}

// secretsExplainGoFile is the source file the phases point at.
func secretsExplainGoFile() string { return "cli/cmd/secrets.go" }

// secretsExplainKeyPhases covers the subcommands that act on named keys.
func secretsExplainKeyPhases() []phase {
	goFile := secretsExplainGoFile()

	return []phase{
		{
			Num:   secretsPhaseSet,
			Title: "secrets set KEY=VALUE…",
			Narrative: "Parses KEY=VALUE args (multiple allowed) and writes each one straight to the " +
				"target: the VPS daemon over SSH (`nextdeployd secrets --action=set`), Cloudflare Worker " +
				"secrets, or AWS Secrets Manager. Before anything is written it checks " +
				"NEXT_SERVER_ACTIONS_ENCRYPTION_KEY (base64 of 16, 24 or 32 bytes) and " +
				"NEXTDEPLOY_REDIS_URL (redis:// or rediss://), and refuses quoted values. " +
				"Exits 1 if any argument is not KEY=VALUE or any key fails to write; the valid ones are still set.",
			Ref:      "cli/cmd/secrets_validate.go",
			Function: "checkSecretValues → secretsVPSStore.set / secretsServerlessStore.set",
			Input:    "",
			Output:   "",
			Notes:    nil,
		},
		{
			Num:   secretsPhaseGet,
			Title: "secrets get KEY",
			Narrative: "Reads one value from the target and prints KEY=VALUE in plain text. " +
				"Exits 1 when the key does not exist or the target can't be read.",
			Ref:      goFile,
			Function: "secretsVPSStore.get / secretsServerlessStore.get",
			Input:    "",
			Output:   "",
			Notes:    nil,
		},
		{
			Num:   secretsPhaseUnset,
			Title: "secrets unset KEY",
			Narrative: "Deletes the keys on the target (VPS daemon, Cloudflare Worker secrets or " +
				"AWS Secrets Manager). Exits 1 if any key fails.",
			Ref:      goFile,
			Function: "secretsVPSStore.unset / secretsServerlessStore.unset",
			Input:    "",
			Output:   "",
			Notes:    nil,
		},
	}
}

// secretsExplainStorePhases covers the subcommands that act on the whole store.
func secretsExplainStorePhases() []phase {
	goFile := secretsExplainGoFile()

	return []phase{
		{
			Num:       secretsPhaseList,
			Title:     "secrets list",
			Narrative: "Prints the key names stored on the target. Exits 1 if the target can't be read.",
			Ref:       goFile,
			Function:  "secretsVPSStore.list / secretsServerlessStore.list",
			Input:     "",
			Output:    "",
			Notes:     nil,
		},
		{
			Num:   secretsPhaseLoad,
			Title: "secrets load FILE",
			Narrative: "Reads the KEY=VALUE lines of a dotenv file and sets them on the target, " +
				"like `secrets set` (same value checks, existing keys overwritten), except the pinned " +
				"Server Actions key on a VPS (see the note on sync).",
			Ref:      goFile,
			Function: "runSecretsLoad → secretsWriteVPS (VPS) / runSecretAction(set) (serverless)",
			Input:    "",
			Output:   "",
			Notes:    nil,
		},
		{
			Num:   secretsPhaseSync,
			Title: "secrets sync",
			Narrative: "Pushes the current managed store state to the cloud provider without a full ship. " +
				"Useful when rotating a key mid-cycle. " +
				"Calls Provider.UpdateSecrets identically to ship's secret-push step. " +
				"Exits 1 if any key failed to sync.",
			Ref:      goFile,
			Function: "Provider.UpdateSecrets",
			Input:    "",
			Output:   "",
			Notes: []string{
				"VPS load and sync keep the pinned NEXT_SERVER_ACTIONS_ENCRYPTION_KEY: a value that differs " +
					"from the server's is skipped with a warning (changing it changes every Server Action ID " +
					"once, and open pages fail their next form submit); the same value is left alone; with " +
					"no key stored it is set. --replace-actions-key writes a different value anyway. " +
					"A stored key that can't be read fails the run unless that flag is given.",
				"VPS --all (set, unset, load, sync, get, list; not prune): runs on every server in turn, " +
					"then for writes asks each daemon for a sha256 of the app's secrets " +
					"(`nextdeployd secrets --action=checksum`) and exits 1 naming the servers that differ. " +
					"A daemon too old to answer is reported as unknown, which is not a pass.",
			},
		},
	}
}
