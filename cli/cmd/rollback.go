package cmd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/aynaash/nextdeploy/v2/cli/internal/fleet"
	"github.com/aynaash/nextdeploy/v2/cli/internal/serverless"
	"github.com/aynaash/nextdeploy/v2/shared"
	"github.com/aynaash/nextdeploy/v2/shared/config"
)

// rollbackOptions holds the flag values of one `rollback` run.
type rollbackOptions struct {
	steps       int
	toCommit    string
	environment string
	server      string
	// all is --all: roll every server back to the same release.
	all bool
	// release is --release: an exact release id to go back to (VPS only).
	release string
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
the commit must still be within the retention window.
Use --release <id> to go back to an exact release id (VPS; see status --all).

With several servers, --all rolls every server back to the same release,
one server at a time, stopping at the first failure. The servers must all
be on one release first, unless --release names the target.`,
		RunE: func(_ *cobra.Command, _ []string) error {
			return runRollback(&opts, defaultRemoteCommandDeps().withServer(opts.server).withAllServers(opts.all))
		},
	}

	cmd.Flags().IntVar(&opts.steps, "steps", 1,
		"number of deployments to walk back from the active one (max = retention, currently 5)")
	cmd.Flags().StringVar(&opts.toCommit, "to", "",
		"git commit (full or short SHA prefix) to roll back to; must be within the retention window")
	cmd.Flags().StringVarP(&opts.environment, "environment", "e", "",
		"Rollback a named environment (e.g. staging, pr-42)")
	cmd.Flags().StringVar(&opts.release, "release", "",
		"exact release id to roll back to, e.g. 1765000000-abc1234 (VPS; see status --all)")
	addServerFlag(cmd, &opts.server)
	cmd.Flags().BoolVar(&opts.all, "all", false,
		"roll back every server in nextdeploy.yml to the same release (VPS)")
	registerExplain(cmd, rollbackExplanation())

	return cmd
}

func runRollback(opts *rollbackOptions, deps remoteCommandDeps) error {
	log := shared.PackageLogger(cmdRollback, "⏪ ROLLBACK")
	log.Info("Starting NextDeploy rollback process...")

	err := validateRollbackFlags(opts)
	if err != nil {
		log.Error("%v", err)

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

var (
	errRollbackSteps     = errors.New("--steps must be >= 0")
	errRollbackToSteps   = errors.New("--to and --steps are mutually exclusive")
	errRollbackRelease   = errors.New("--release cannot be combined with --to or --steps")
	errRollbackVPSOnly   = errors.New("--all and --release are for VPS targets (servers in nextdeploy.yml)")
	errRollbackNoServers = errors.New("TargetType is 'vps' but no servers are defined in config")
)

// validateRollbackFlags rejects flag combinations before anything is loaded.
func validateRollbackFlags(opts *rollbackOptions) error {
	switch {
	case opts.steps < 0:
		return errRollbackSteps
	case opts.toCommit != "" && opts.steps > 1:
		return errRollbackToSteps
	case opts.release != "" && (opts.toCommit != "" || opts.steps > 1):
		return errRollbackRelease
	case opts.release == "":
		return nil
	}

	err := fleet.ValidateReleaseID(opts.release)
	if err != nil {
		return fmt.Errorf("--release: %w", err)
	}

	return nil
}

// rollbackFleetVPS sends the selected servers (--all, or the --server one
// for --release) to one release through the fleet orchestrator, which reads
// each server's live release back to confirm it moved. It logs the outcome
// per server and returns false on failure.
func rollbackFleetVPS(
	log *shared.Logger, cfg *config.NextDeployConfig, opts *rollbackOptions, deps remoteCommandDeps,
) bool {
	if len(cfg.Servers) == 0 {
		log.Error("%v", errRollbackNoServers)

		return false
	}

	nodes, err := fleetNodes(cfg, deps, deps.selection())
	if err != nil {
		log.Error("%v", err)

		return false
	}
	defer closeNodes(nodes)

	log.Info("Rolling back %s on %d server(s), one at a time...", cfg.App.Name, len(nodes))

	rep, err := fleet.Rollback(context.Background(), asRollbackNodes(nodes), fleet.RollbackRequest{
		App: cfg.App.Name, Steps: opts.steps, ToCommit: opts.toCommit, ToRelease: opts.release,
	})

	for _, node := range rep.Nodes {
		switch {
		case node.Error != "":
			log.Error("  %s: on %s: %s", node.Server, orNone(node.From), node.Error)
		case node.To != "":
			log.Info("  %s: %s -> %s", node.Server, orNone(node.From), node.To)
		default:
			log.Info("  %s: not touched (on %s)", node.Server, orNone(node.From))
		}
	}

	if err != nil {
		log.Error("Rollback failed: %v", err)

		return false
	}

	log.Info("Rollback successful: every server is on %s", rep.ReleaseID)

	return true
}

// orNone shows an empty release id as "nothing".
func orNone(release string) string {
	if release == "" {
		return "nothing"
	}

	return release
}

// rollbackTarget runs the rollback for the configured target. It logs the
// error and returns false on failure.
func rollbackTarget(
	log *shared.Logger, cfg *config.NextDeployConfig, opts *rollbackOptions, deps remoteCommandDeps,
) bool {
	fleetMode := opts.all || opts.release != ""

	switch strings.ToLower(cfg.ResolveTargetType("")) {
	case targetServerless:
		if fleetMode {
			log.Error("%v", errRollbackVPSOnly)

			return false
		}

		return rollbackServerless(log, cfg, opts, deps)
	case targetVPS:
		if fleetMode {
			return rollbackFleetVPS(log, cfg, opts, deps)
		}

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

	srv, err := deps.openSSH(deps.server)
	if err != nil {
		log.Error("Failed to initialize server connection: %v", err)

		return false
	}
	defer rollbackCloseSSH(log, srv)

	deploymentServer, err := srv.Target()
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
