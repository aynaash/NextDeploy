package cmd

import (
	"context"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/aynaash/nextdeploy/v2/cli/internal/serverless"
	"github.com/aynaash/nextdeploy/v2/shared"
	"github.com/aynaash/nextdeploy/v2/shared/config"
)

// newPromoteCmd returns a fresh `promote` command with its own --environment value.
func newPromoteCmd() *cobra.Command {
	var environment string

	cmd := &cobra.Command{
		Use:   "promote",
		Short: "Promote the active Cloudflare Worker canary deployment to 100% traffic",
		Long: "Shifts 100% of traffic to the canary version deployed with " +
			"`nextdeploy ship --canary <pct>` and purges the configured edge cache.",
		RunE: func(_ *cobra.Command, _ []string) error {
			return runPromote(environment, defaultRemoteCommandDeps())
		},
	}

	cmd.Flags().StringVarP(&environment, "environment", "e", "", "Target environment (e.g. staging, pr-42)")

	return cmd
}

func runPromote(environment string, deps remoteCommandDeps) error {
	log := shared.PackageLogger("promote", "🚀 PROMOTE")

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	cfg, err := config.Load()
	if err != nil {
		log.Error("Failed to load config: %v", err)

		return exitWith(1)
	}

	err = applyEnvironmentOverride(cfg, environment)
	if err != nil {
		log.Error("%v", err)

		return exitWith(1)
	}

	if cfg.Serverless == nil || !strings.EqualFold(cfg.Serverless.Provider, providerCloudflare) {
		log.Error("`nextdeploy promote` currently requires `serverless.provider: cloudflare`.")

		return exitWith(1)
	}

	provider := deps.newCloudflare()

	err = provider.Initialize(ctx, cfg)
	if err != nil {
		log.Error("Cloudflare initialization failed: %v", err)

		return exitWith(1)
	}

	versionID, err := provider.Promote(ctx, cfg)
	if err != nil {
		log.Error("Promote failed: %v", err)

		return exitWith(1)
	}

	log.Success("Promoted %s to 100%% traffic (version %s)",
		serverless.CloudflareWorkerName(cfg.App.Name, cfg.App.Environment), versionID)

	return nil
}
