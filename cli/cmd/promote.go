package cmd

import (
	"context"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/aynaash/nextdeploy/cli/internal/serverless"
	"github.com/aynaash/nextdeploy/shared"
	"github.com/aynaash/nextdeploy/shared/config"
	"github.com/spf13/cobra"
)

var promoteEnvironment string

var promoteCmd = &cobra.Command{
	Use:   "promote",
	Short: "Promote the active Cloudflare Worker canary deployment to 100% traffic",
	Long:  "Shifts 100% of traffic to the canary version deployed with `nextdeploy ship --canary <pct>` and purges the configured edge cache.",
	Run: func(cmd *cobra.Command, args []string) {
		log := shared.PackageLogger("promote", "🚀 PROMOTE")
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()

		cfg, err := config.Load()
		if err != nil {
			log.Error("Failed to load config: %v", err)
			os.Exit(1)
		}
		if err := applyEnvironmentOverride(cfg, promoteEnvironment); err != nil {
			log.Error("%v", err)
			os.Exit(1)
		}
		if cfg.Serverless == nil || !strings.EqualFold(cfg.Serverless.Provider, "cloudflare") {
			log.Error("`nextdeploy promote` currently requires `serverless.provider: cloudflare`.")
			os.Exit(1)
		}

		p := serverless.NewCloudflareProvider()
		if err := p.Initialize(ctx, cfg); err != nil {
			log.Error("Cloudflare initialization failed: %v", err)
			os.Exit(1)
		}
		versionID, err := p.Promote(ctx, cfg)
		if err != nil {
			log.Error("Promote failed: %v", err)
			os.Exit(1)
		}
		log.Success("Promoted %s to 100%% traffic (version %s)", serverless.CloudflareWorkerName(cfg.App.Name, cfg.App.Environment), versionID)
	},
}

func init() {
	promoteCmd.Flags().StringVarP(&promoteEnvironment, "environment", "e", "", "Target environment (e.g. staging, pr-42)")
	rootCmd.AddCommand(promoteCmd)
}
