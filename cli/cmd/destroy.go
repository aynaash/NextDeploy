package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/aynaash/nextdeploy/v2/shared"
	"github.com/aynaash/nextdeploy/v2/shared/config"
)

// destroyCmdName is the command's name, shared by Use, the logger and the explain text.
const destroyCmdName = "destroy"

// destroyMetadataPath is where `build` leaves the deployment metadata.
const destroyMetadataPath = ".nextdeploy/metadata.json"

// How long each teardown may take before it is canceled.
const (
	destroyServerlessTimeout = 10 * time.Minute
	destroyVPSTimeout        = 5 * time.Minute
)

// destroyOptions holds the flag values of one `destroy` run.
type destroyOptions struct {
	force       bool
	yes         bool
	environment string
	server      string
}

// destroyGuard decides whether deletion_protection stops a destroy.
type destroyGuard struct {
	protected bool
	force     bool
}

// destroyMetadata is the part of .nextdeploy/metadata.json that destroy reads.
type destroyMetadata struct {
	AppName string `json:"app_name"`
}

// check reports whether the destroy is blocked, and why.
func (g destroyGuard) check() (blocked bool, reason string) {
	if g.protected && !g.force {
		return true, "deletion_protection is enabled for this app — refusing to destroy. " +
			"Re-run with --force to override (this can delete the R2 bucket and its data)."
	}

	return false, ""
}

// newDestroyCmd returns a fresh `destroy` command with its own flag values.
func newDestroyCmd() *cobra.Command {
	var opts destroyOptions

	cmd := &cobra.Command{
		Use:   destroyCmdName,
		Short: "Remove the application and its provisioned resources",
		Long: "Decommissions the deployment. For VPS this removes the app files/services; " +
			"for serverless it deletes the Worker and its R2 bucket. This is destructive and " +
			"can erase data — guarded by deletion_protection and an interactive confirmation.",
		RunE: func(_ *cobra.Command, _ []string) error {
			return runDestroy(&opts, defaultRemoteCommandDeps().withServer(opts.server))
		},
	}

	cmd.Flags().BoolVar(&opts.force, "force", false, "Override deletion_protection")
	cmd.Flags().BoolVar(&opts.yes, "yes", false, "Skip the interactive confirmation (non-interactive)")
	cmd.Flags().StringVarP(&opts.environment, "environment", "e", "",
		"Destroy a named environment's stack (e.g. pr-42) instead of the configured one")
	addServerFlag(cmd, &opts.server)
	registerExplain(cmd, destroyExplanation())

	return cmd
}

func runDestroy(opts *destroyOptions, deps remoteCommandDeps) error {
	log := shared.PackageLogger(destroyCmdName, " DESTROY")
	log.Info("Starting NextDeploy destruction process...")

	cfg, err := config.Load()
	if err != nil {
		log.Error("Failed to load config: %v", err)

		return exitWith(1)
	}

	// Env-scoped teardown. Because the environment is the namespace, a
	// preview teardown can never reach production: a different environment
	// means a different Worker script and a different R2 bucket entirely.
	err = applyEnvironmentOverride(cfg, opts.environment)
	if err != nil {
		log.Error("%v", err)

		return exitWith(1)
	}

	if opts.environment != "" {
		log.Info("Destroying environment: %s", cfg.App.Environment)
	}

	guard := destroyGuard{protected: cfg.App.DeletionProtection, force: opts.force}
	if blocked, reason := guard.check(); blocked {
		log.Error("%s", reason)

		return exitWith(1)
	}

	// Several servers and no --server: refuse before asking the user to
	// confirm, not after they have typed the app name.
	err = destroyCheckServer(cfg, opts.server)
	if err != nil {
		log.Error("%v", err)

		return exitWith(1)
	}

	appName, err := destroyConfirmableAppName(log, cfg)
	if err != nil {
		log.Error("%v", err)

		return exitWith(1)
	}

	if !opts.yes && !destroyConfirm(log, cfg.App.Name) {
		log.Info("Aborted — name did not match; nothing was destroyed.")

		return nil
	}

	if !destroyTarget(log, cfg, appName, deps) {
		return exitWith(1)
	}

	log.Info("\n App and all associated resources (services, Caddy configs, and files) have been decommissioned.")
	log.Info("Note: Manual DNS records or project-specific external integrations may still require manual cleanup.")

	return nil
}

// destroyTarget runs the teardown for the configured target. It logs the
// error and returns false on failure.
func destroyTarget(log *shared.Logger, cfg *config.NextDeployConfig, appName string, deps remoteCommandDeps) bool {
	switch strings.ToLower(cfg.ResolveTargetType("")) {
	case targetServerless:
		return destroyServerless(log, cfg, deps)
	case targetVPS:
		return destroyVPS(log, cfg, appName, deps)
	default:
		log.Error("Unknown or unsupported target_type: %s", cfg.TargetType)
		log.Info("Supported types are: vps, serverless")

		return false
	}
}

// destroyCheckServer checks --server on VPS targets; serverless targets have
// no servers to choose from.
func destroyCheckServer(cfg *config.NextDeployConfig, name string) error {
	if !strings.EqualFold(cfg.ResolveTargetType(""), targetVPS) {
		return nil
	}

	return checkServerChoice(cfg, name)
}

// destroyConfirm warns, then asks the user to type the app name. It reports
// whether the typed name matched.
func destroyConfirm(log *shared.Logger, appName string) bool {
	log.Warn("This will permanently destroy app %q and its resources "+
		"(services, Caddy config, or the Worker + R2 bucket).", appName)
	fmt.Printf("Type the app name %q to confirm destruction: ", appName)

	return confirmExact(appName)
}

// errDestroyNameMismatch means the deployment metadata names a different app
// than nextdeploy.yml.
var errDestroyNameMismatch = errors.New("refusing to destroy either app")

// destroyConfirmableAppName returns the app the teardown will remove. The VPS
// teardown targets the app named in the deployment metadata, but the user
// confirms the name in nextdeploy.yml, so the two must agree: a stale or
// copied metadata.json must never make destroy remove an app the user did
// not type (and --yes skips the question). It runs before the prompt.
func destroyConfirmableAppName(log *shared.Logger, cfg *config.NextDeployConfig) (string, error) {
	appName := destroyAppName(log, cfg.App.Name)
	if appName == cfg.App.Name || !strings.EqualFold(cfg.ResolveTargetType(""), targetVPS) {
		return appName, nil
	}

	return "", fmt.Errorf("%s names app %q but nextdeploy.yml names %q; %w. "+
		"Point app.name at the app you mean, or delete %s if it is stale",
		destroyMetadataPath, appName, cfg.App.Name, errDestroyNameMismatch, destroyMetadataPath)
}

// destroyAppName returns the app name from the deployment metadata, falling
// back to cfgName when there is no metadata or it names no app.
func destroyAppName(log *shared.Logger, cfgName string) string {
	var meta destroyMetadata

	metadataBytes, err := os.ReadFile(destroyMetadataPath)
	if err != nil {
		log.Warn("No deployment metadata found (did you deploy yet?). destruction may be incomplete.")
	} else {
		err = json.Unmarshal(metadataBytes, &meta)
		if err != nil {
			log.Debug("Ignoring unreadable %s: %v", destroyMetadataPath, err)
		}
	}

	if meta.AppName != "" {
		return meta.AppName
	}

	return cfgName
}

// destroyServerless tears down the Worker/Lambda stack. It logs the error
// and returns false on failure.
func destroyServerless(log *shared.Logger, cfg *config.NextDeployConfig, deps remoteCommandDeps) bool {
	log.Info("Targeting SERVERLESS for destruction...")

	if cfg.Serverless == nil {
		log.Error("TargetType is 'serverless' but 'serverless' config block is missing.")

		return false
	}

	switch cfg.Serverless.Provider {
	case providerAWS, providerCloudflare:
	default:
		log.Error("Unsupported serverless provider: %s", cfg.Serverless.Provider)

		return false
	}

	provider, err := deps.newProvider(cfg.Serverless.Provider, false)
	if err != nil {
		log.Error("Failed to initialize serverless provider: %v", err)

		return false
	}

	ctx, cancel := context.WithTimeout(context.Background(), destroyServerlessTimeout)
	defer cancel()

	err = provider.Initialize(ctx, cfg)
	if err != nil {
		log.Error("Failed to initialize serverless provider: %v", err)

		return false
	}

	err = provider.Destroy(ctx, cfg)
	if err != nil {
		log.Error("Serverless destruction failed: %v", err)

		return false
	}

	log.Info(" Serverless resources successfully destroyed.")

	return true
}

// destroyVPS asks the daemon on the deployment server to remove the app. It
// logs the error and returns false on failure.
func destroyVPS(log *shared.Logger, cfg *config.NextDeployConfig, appName string, deps remoteCommandDeps) bool {
	if len(cfg.Servers) == 0 {
		log.Error("TargetType is 'vps' but no servers are defined in config.")

		return false
	}

	log.Info("Targeting VPS for destruction of app: %s", appName)

	srv, err := deps.openSSH(deps.server)
	if err != nil {
		log.Error("Failed to initialize server connection: %v", err)

		return false
	}
	defer destroyCloseSSH(log, srv)

	deploymentServer, err := srv.Target()
	if err != nil {
		log.Error("Failed to get deployment server: %v", err)

		return false
	}

	log.Info("Connecting to %s...", deploymentServer)

	ctx, cancel := context.WithTimeout(context.Background(), destroyVPSTimeout)
	defer cancel()

	// 4. Trigger daemon to destroy app.
	log.Info("Triggering daemon to destroy app: %s...", appName)
	daemonCmd := fmt.Sprintf("sudo /usr/local/bin/nextdeployd destroy --appName=%s "+
		"--socket-path=/run/nextdeployd/nextdeployd.sock", shellQuote(appName))

	output, err := srv.ExecuteCommand(ctx, deploymentServer, daemonCmd, os.Stdout)
	if err != nil {
		log.Error("Failed to destroy app via daemon: %v\nOutput: %s", err, output)

		return false
	}

	log.Info("App resources successfully destroyed by daemon.")

	return true
}

// destroyCloseSSH closes the SSH connection once the daemon call is done. A
// failure there can't undo the teardown, so it is only logged at debug level.
func destroyCloseSSH(log *shared.Logger, srv sshDeploySession) {
	err := srv.CloseSSHConnection()
	if err != nil {
		log.Debug("Closing SSH connection: %v", err)
	}
}

func confirmExact(expected string) bool {
	var answer string

	_, err := fmt.Scanln(&answer)
	if err != nil {
		return false
	}

	return answer == expected
}
