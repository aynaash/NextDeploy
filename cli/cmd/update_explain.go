package cmd

// updateUpdaterGoFile is where the self-update logic lives, for the explain refs.
const updateUpdaterGoFile = "shared/updater/updater.go"

// Step numbers of the update explanation.
const (
	updateStepResolve = iota + 1
	updateStepSkip
	updateStepDownload
	updateStepReplace
)

func updateExplanation() *explanation {
	return &explanation{
		Name:     updateCmdName,
		Synopsis: "Check for and install CLI updates.",
		Summary: "`update` is the self-update path for the nextdeploy binary. It " +
			"queries the latest release, compares against the running " +
			"version, and atomically replaces the binary on disk when a " +
			"newer one is available. Safe to run inside CI — no-op when " +
			"already current.",
		Phases: []phase{
			{
				Num:   updateStepResolve,
				Title: "Resolve latest version",
				Narrative: "Fetches the release feed from the configured update endpoint. " +
					"Compares against the baked-in binary version via semver.",
				Ref:      updateUpdaterGoFile,
				Function: "updater.CheckLatest",
				Input:    "",
				Output:   "latestVersion, downloadURL",
				Notes:    nil,
			},
			{
				Num:       updateStepSkip,
				Title:     "Skip if current",
				Narrative: "Current == latest → exit 0 with a friendly 'already current' line. Most CI invocations land here.",
				Ref:       "",
				Function:  "",
				Input:     "",
				Output:    "skip if up-to-date",
				Notes:     nil,
			},
			{
				Num:   updateStepDownload,
				Title: "Download + verify",
				Narrative: "Downloads the release tarball to a temp file, verifies the checksum " +
					"(and signature if configured), unpacks the new binary. checksums.txt " +
					"and the tarball have size caps, and G110 decompression-bomb " +
					"protection applies.",
				Ref:      updateUpdaterGoFile,
				Function: "updater.SelfUpdateWithOptions",
				Input:    "",
				Output:   "tempfile with new binary",
				Notes:    nil,
			},
			{
				Num:   updateStepReplace,
				Title: "Atomic replace",
				Narrative: "Copies the new binary next to the installed one, syncs it, and " +
					"renames it over the running binary: one filesystem, so the rename is " +
					"atomic. On Linux/macOS the old inode survives the rename so the running process " +
					"keeps working; subsequent invocations pick up the new version.",
				Ref:      updateUpdaterGoFile,
				Function: "atomicReplace",
				Input:    "",
				Output:   "binary on PATH replaced in place",
				Notes:    nil,
			},
		},
		SubPipeline: nil,
		DataFlow:    "",
	}
}
