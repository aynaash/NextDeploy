package cmd

import (
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/aynaash/nextdeploy/v2/cli/internal/serverless"
	"github.com/aynaash/nextdeploy/v2/shared"
	"github.com/aynaash/nextdeploy/v2/shared/config"
)

// rollbackOptions holds the flag values of one `rollback` run.
type rollbackOptions struct {
	steps       int
	toCommit    string
	environment string
}

// newRollbackCmd returns a fresh `rollback` command with its own flag values.
func newRollbackCmd() *cobra.Command {
	var opts rollbackOptions

	cmd := &cobra.Command{
		Use:   cmdRollback,
		Short: "Rollback to a previous deployment instantly",
		Long: `Roll back to a previous deployment.

By default, rolls back one step (the deployment immediately before the active one).
Use --steps N to walk further back (up to the retention limit, currently 5).
Use --to <commit> to roll back to a specific git commit (full or short SHA prefix);
the commit must still be within the retention window.`,
		RunE: func(_ *cobra.Command, _ []string) error {
			return runRollback(&opts, defaultRemoteCommandDeps())
		},
	}

	cmd.Flags().IntVar(&opts.steps, "steps", 1,
		"number of deployments to walk back from the active one (max = retention, currently 5)")
	cmd.Flags().StringVar(&opts.toCommit, "to", "",
		"git commit (full or short SHA prefix) to roll back to; must be within the retention window")
	cmd.Flags().StringVarP(&opts.environment, "environment", "e", "",
		"Rollback a named environment (e.g. staging, pr-42)")
	registerExplain(cmd, rollbackExplanation())

	return cmd
}

func runRollback(opts *rollbackOptions, deps remoteCommandDeps) error {
	log := shared.PackageLogger(cmdRollback, "⏪ ROLLBACK")
	log.Info("Starting NextDeploy rollback process...")

	if opts.steps < 0 {
		log.Error("--steps must be >= 0")

		return exitWith(1)
	}

	if opts.toCommit != "" && opts.steps > 1 {
		log.Error("--to and --steps are mutually exclusive")

		return exitWith(1)
	}

	cfg, err := config.Load()
	if err != nil {
		log.Error("Failed to load config: %v", err)

		return exitWith(1)
	}

	err = applyEnvironmentOverride(cfg, opts.environment)
	if err != nil {
		log.Error("%v", err)

		return exitWith(1)
	}

	if !rollbackTarget(log, cfg, opts, deps) {
		return exitWith(1)
	}

	return nil
}

// rollbackTarget runs the rollback for the configured target. It logs the
// error and returns false on failure.
func rollbackTarget(
	log *shared.Logger, cfg *config.NextDeployConfig, opts *rollbackOptions, deps remoteCommandDeps,
) bool {
	switch strings.ToLower(cfg.ResolveTargetType("")) {
	case targetServerless:
		return rollbackServerless(log, cfg, opts, deps)
	case targetVPS:
		return rollbackVPS(log, cfg, opts, deps)
	default:
		log.Error("Unknown or unsupported target_type: %s", cfg.TargetType)
		log.Info("Supported types are: vps, serverless")

		return false
	}
}

// rollbackServerless re-activates an older Worker/Lambda version. It logs the
// error and returns false on failure.
func rollbackServerless(
	log *shared.Logger, cfg *config.NextDeployConfig, opts *rollbackOptions, deps remoteCommandDeps,
) bool {
	log.Info("Deployment Target: SERVERLESS (No VPS required)")

	if cfg.Serverless == nil {
		log.Error("TargetType is 'serverless' but 'serverless' config block is missing.")

		return false
	}

	rollbackOpts := serverless.RollbackOptions{
		Steps:    opts.steps,
		ToCommit: opts.toCommit,
	}

	err := deps.rollbackServerless(context.Background(), cfg, rollbackOpts)
	if err != nil {
		log.Error("Serverless rollback failed: %v", err)

		return false
	}

	log.Info("Serverless rollback successful!")

	return true
}

// rollbackVPS asks the daemon on the deployment server to flip back to an
// older release. It logs the error and returns false on failure.
func rollbackVPS(log *shared.Logger, cfg *config.NextDeployConfig, opts *rollbackOptions, deps remoteCommandDeps) bool {
	log.Info("Deployment Target: VPS (Daemon execution)")

	if len(cfg.Servers) == 0 {
		log.Error("TargetType is 'vps' but no servers are defined in config.")

		return false
	}

	srv, err := deps.openSSH()
	if err != nil {
		log.Error("Failed to initialize server connection: %v", err)

		return false
	}
	defer rollbackCloseSSH(log, srv)

	deploymentServer, err := srv.GetDeploymentServer()
	if err != nil {
		log.Error("Failed to get deployment server: %v", err)

		return false
	}

	log.Info("Triggering daemon to rollback %s on %s...", cfg.App.Name, deploymentServer)

	output, err := srv.ExecuteCommand(context.Background(), deploymentServer,
		rollbackDaemonCommand(cfg.App.Name, opts), os.Stdout)
	if err != nil {
		log.Error("Rollback failed: %v\nOutput: %s", err, output)

		return false
	}

	log.Info("Rollback successful!")

	return true
}

// rollbackDaemonCommand builds the nextdeployd command line for the rollback.
// --to wins over --steps; --steps 0 sends neither and the daemon uses its default.
func rollbackDaemonCommand(appName string, opts *rollbackOptions) string {
	daemonCmd := "sudo /usr/local/bin/nextdeployd rollback --appName=" + shellQuote(appName)
	if opts.toCommit != "" {
		daemonCmd += " --toCommit=" + shellQuote(opts.toCommit)
	} else if opts.steps > 0 {
		daemonCmd += fmt.Sprintf(" --steps=%d", opts.steps)
	}

	return daemonCmd
}

// rollbackCloseSSH closes the SSH connection once the daemon call is done. A
// failure there can't undo the rollback, so it is only logged at debug level.
func rollbackCloseSSH(log *shared.Logger, srv sshDeploySession) {
	err := srv.CloseSSHConnection()
	if err != nil {
		log.Debug("Closing SSH connection: %v", err)
	}
}
