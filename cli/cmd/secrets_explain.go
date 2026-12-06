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
			Narrative: "Parses KEY=VALUE args (multiple allowed) and writes them into the managed store " +
				"via SecretManager.Set. File is created with 0600 perms on first write. " +
				"Values appear in the next `ship` without extra steps.",
			Ref:      goFile + ":78",
			Function: "secrets.NewSecretManager → .Set",
			Input:    "",
			Output:   ".nextdeploy/.env updated",
			Notes:    nil,
		},
		{
			Num:   secretsPhaseGet,
			Title: "secrets get KEY",
			Narrative: "Reads one value from the managed store. Redacted by default " +
				"(prints '[set]' or last-4 chars) — pass --reveal for the full value. " +
				"Does not touch cloud-side secrets.",
			Ref:      goFile + ":87",
			Function: "secrets.NewSecretManager → .Get",
			Input:    "",
			Output:   "",
			Notes:    nil,
		},
		{
			Num:   secretsPhaseUnset,
			Title: "secrets unset KEY",
			Narrative: "Removes a key from the managed store. No cloud-side action — " +
				"the next ship will stop pushing this secret, but existing values in " +
				"Secrets Manager / CF Worker secrets persist until a sync/ship runs.",
			Ref:      goFile,
			Function: "secrets.NewSecretManager → .Unset",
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
			Narrative: "Prints all keys (values redacted). Useful for auditing what will ship.",
			Ref:       goFile,
			Function:  "secrets.NewSecretManager → .FlattenSecrets",
			Input:     "",
			Output:    "",
			Notes:     nil,
		},
		{
			Num:   secretsPhaseLoad,
			Title: "secrets load FILE",
			Narrative: "Imports a dotenv file into the managed store. Existing keys are overwritten. " +
				"Same parser as ship's .env ingestion.",
			Ref:      goFile,
			Function: "secrets.NewSecretManager → .ImportSecrets",
			Input:    "",
			Output:   "",
			Notes:    nil,
		},
		{
			Num:   secretsPhaseSync,
			Title: "secrets sync",
			Narrative: "Pushes the current managed store state to the cloud provider without a full ship. " +
				"Useful when rotating a key mid-cycle. " +
				"Calls Provider.UpdateSecrets identically to ship's secret-push step.",
			Ref:      goFile,
			Function: "Provider.UpdateSecrets",
			Input:    "",
			Output:   "",
			Notes:    nil,
		},
	}
}
