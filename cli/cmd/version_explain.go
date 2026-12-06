package cmd

// Step numbers of the version explanation.
const (
	versionStepRead = iota + 1
	versionStepPrint
)

func versionExplanation() *explanation {
	return &explanation{
		Name:     cmdVersion,
		Synopsis: "Print the nextdeploy CLI version.",
		Summary: "`version` prints the semver baked into this binary plus the " +
			"build commit when available. No network access. Used by scripts " +
			"that want to gate on a minimum version.",
		Phases: []phase{
			{
				Num:   versionStepRead,
				Title: "Read baked-in version",
				Narrative: "Version string is set by the build via -ldflags -X " +
					"github.com/aynaash/nextdeploy/v2/shared.Version=<tag>. Falls back to 'dev' " +
					"for local builds without the ldflag.",
				Ref:      "shared/version.go",
				Function: "shared.Version",
				Input:    "",
				Output:   "semver string",
				Notes:    nil,
			},
			{
				Num:       versionStepPrint,
				Title:     "Print",
				Narrative: "Writes the version (+ optional commit hash) to stdout. No errors; exit 0 always.",
				Ref:       "cli/cmd/version.go:14",
				Function:  "",
				Input:     "",
				Output:    "",
				Notes:     nil,
			},
		},
		SubPipeline: nil,
		DataFlow:    "",
	}
}
