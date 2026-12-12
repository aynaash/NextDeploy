package cmd

// Step numbers of the `destroy` pipeline, in the order `destroy explain` prints them.
const (
	destroyStepLoad = iota + 1
	destroyStepBranch
	destroyStepProvider
	destroyStepDNS
)

// destroyExplanation returns the `destroy explain` text. It's a function, not
// a package variable, so nothing can change it between runs.
func destroyExplanation() *explanation {
	return &explanation{
		Name:     destroyCmdName,
		Synopsis: "Remove all deployed resources for this app.",
		Summary: "`destroy` tears down the cloud-side footprint of the app: " +
			"serverless compute + CDN/storage for AWS or Cloudflare, or the " +
			"on-disk installation on VPS targets. Driven by the same " +
			"nextdeploy.yml as ship — resource names are derived from app " +
			"metadata, so stale configs will miss resources.",
		Phases:      destroyExplainPhases(),
		SubPipeline: nil,
		DataFlow:    "",
	}
}

func destroyExplainPhases() []phase {
	return []phase{
		{
			Num:   destroyStepLoad,
			Title: "Load config + metadata",
			Narrative: "Reads nextdeploy.yml for target type + provider, and .nextdeploy/metadata.json " +
				"for the app name. Missing metadata is a warning — destroy proceeds with whatever cfg declares. " +
				"On VPS, metadata naming a different app than nextdeploy.yml is refused before the prompt.",
			Ref:      "cli/cmd/destroy.go:22",
			Function: "config.Load + json.Unmarshal(metadata.json)",
			Input:    "",
			Output:   "*NextDeployConfig + NextCorePayload",
			Notes:    nil,
		},
		{
			Num:   destroyStepBranch,
			Title: "Branch by target type",
			Narrative: "Serverless route initializes the provider (AWS/Cloudflare) and calls Destroy. " +
				"VPS route acts on one server: the one named by --server, which is required when nextdeploy.yml " +
				"lists more than one (checked before the confirmation prompt). It opens an SSH session to that " +
				"server only and issues a daemon-side cleanup command. Other servers are not touched.",
			Ref:      "cli/cmd/destroy.go:41",
			Function: "",
			Input:    "",
			Output:   "dispatched to serverless or vps destroyer",
			Notes:    nil,
		},
		{
			Num:   destroyStepProvider,
			Title: "Provider Destroy",
			Narrative: "Cloudflare: deletes the Worker script + R2 bucket. AWS: removes Lambda functions, " +
				"CloudFront distribution, S3 bucket, Secrets Manager entries (best-effort). " +
				"10-minute context deadline.",
			Ref:      "cli/internal/serverless/cloudflare/provider.go:492",
			Function: "Provider.Destroy",
			Input:    "",
			Output:   "",
			Notes:    []string{"R2 bucket delete fails if non-empty; we don't sweep objects yet."},
		},
		{
			Num:   destroyStepDNS,
			Title: "DNS guidance",
			Narrative: "Prints the list of DNS records the user should remove from their DNS provider " +
				"(custom domain CNAMEs, verification TXTs). Manual step — Cloudflare-managed zones " +
				"get cleaned automatically.",
			Ref:      "cli/cmd/destroy.go",
			Function: "",
			Input:    "",
			Output:   "printed instructions",
			Notes:    nil,
		},
	}
}
