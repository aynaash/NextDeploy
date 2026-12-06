package cmd

import (
	"fmt"

	"github.com/spf13/cobra"

	"github.com/aynaash/nextdeploy/v2/shared"
)

// newVersionCmd returns a fresh `version` command.
func newVersionCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   cmdVersion,
		Short: "Show the current version of the NextDeploy CLI",
		Long:  `Display the version number and build metadata of the NextDeploy command-line tool.`,
		RunE: func(_ *cobra.Command, _ []string) error {
			fmt.Printf("nextdeploy %s\n", shared.Version)

			return nil
		},
	}

	registerExplain(cmd, versionExplanation())

	return cmd
}
