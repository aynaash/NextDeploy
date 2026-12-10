package cmd

import (
	"errors"
	"fmt"

	"github.com/aynaash/nextdeploy/v2/shared/config"

	"github.com/spf13/cobra"
)

const (
	// serverFlagName is the flag every VPS command uses to pick its server.
	serverFlagName = "server"
	// serverFlagHelp is the one help string for --server, so the commands
	// cannot drift apart in how they describe it.
	serverFlagHelp = "VPS server to act on, by name or host from nextdeploy.yml " +
		"(required when more than one server is configured)"
)

// addServerFlag registers --server on cmd, bound to target. With one server
// in nextdeploy.yml it can be left out; with several the command refuses to
// guess until it is given.
func addServerFlag(cmd *cobra.Command, target *string) {
	cmd.Flags().StringVar(target, serverFlagName, "", serverFlagHelp)
}

// addPersistentServerFlag is addServerFlag for a parent command whose
// subcommands all act on the server (secrets set/get/list/...).
func addPersistentServerFlag(cmd *cobra.Command, target *string) {
	cmd.PersistentFlags().StringVar(target, serverFlagName, "", serverFlagHelp)
}

// checkServerChoice reports a --server problem (several servers and no
// --server, or a name that matches none) before a command does anything slow
// or destructive: a build, a download, a confirmation prompt. It checks only
// the choice. An empty server list and unresolved credentials are left to the
// command's own checks, so a one-server config behaves exactly as before.
func checkServerChoice(cfg *config.NextDeployConfig, name string) error {
	if len(cfg.Servers) == 0 {
		return nil
	}

	_, err := config.SelectServers(cfg.Servers, config.ServerSelection{Name: name, All: false})
	if errors.Is(err, config.ErrServerChoiceRequired) || errors.Is(err, config.ErrServerNotFound) {
		return fmt.Errorf("target server: %w", err)
	}

	return nil
}
