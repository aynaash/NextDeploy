package cmd

import (
	"github.com/spf13/cobra"

	"github.com/aynaash/nextdeploy/v2/shared"
	"github.com/aynaash/nextdeploy/v2/shared/updater"
)

// updateCmdName is the command's name, shared by Use and the explain text.
const updateCmdName = "update"

// newUpdateCmd returns a fresh `update` command.
func newUpdateCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   updateCmdName,
		Short: "Check for and install CLI updates",
		Long: "Automatically check for the latest version of the NextDeploy CLI and " +
			"upgrade the local binary if a newer version is available.",
		RunE: func(_ *cobra.Command, _ []string) error {
			return updater.SelfUpdate(shared.Version)
		},
	}

	registerExplain(cmd, updateExplanation())

	return cmd
}
