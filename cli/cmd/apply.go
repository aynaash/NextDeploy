package cmd

import (
	"context"
	"errors"
	"fmt"

	"github.com/spf13/cobra"

	"github.com/aynaash/nextdeploy/v2/cli/internal/serverless"
	"github.com/aynaash/nextdeploy/v2/shared"
	"github.com/aynaash/nextdeploy/v2/shared/config"
)

// applyCmdName is the command's name, shared by Use and the logger.
const applyCmdName = "apply"

// applyExitDrift is the exit code for immutable drift: nothing was applied.
// The help text documents it.
const applyExitDrift = 2

// applyAnswerYes is the long form of "y" that confirm accepts.
const applyAnswerYes = "yes"

// applyOptions are the `apply` flags.
type applyOptions struct {
	yes         bool
	environment string
}

// newApplyCmd returns a fresh `apply` command. Each call has its own flag values.
func newApplyCmd() *cobra.Command {
	var opts applyOptions

	cmd := &cobra.Command{
		Use:   applyCmdName,
		Short: "Reconcile: create every declared Cloudflare resource that's missing",
		Long: `Computes the plan (like 'nextdeploy plan'), then provisions everything
declared under cloudflare.resources.* that doesn't already exist — D1 databases
(with migrations), KV namespaces, Hyperdrive configs, queues, Vectorize indexes,
AI gateways, and DNS records.

Idempotent and safe to re-run: existing resources are left untouched, and a
resource deleted out-of-band is recreated. Stops without changes if immutable
drift is detected (e.g. a Vectorize dimension mismatch).

Exit codes:
  0  reconcile applied cleanly
  1  unable to apply (auth, network, etc.)
  2  immutable drift detected — nothing applied`,
		RunE: func(_ *cobra.Command, _ []string) error {
			return runApply(opts, defaultRemoteCommandDeps())
		},
	}

	cmd.Flags().BoolVar(&opts.yes, "yes", false, "Skip the confirmation prompt (non-interactive)")
	cmd.Flags().StringVarP(&opts.environment, "environment", "e", "",
		"Reconcile a named environment's resources (e.g. pr-42, staging) instead of the configured one")

	return cmd
}

func runApply(opts applyOptions, deps remoteCommandDeps) error {
	log := shared.PackageLogger(applyCmdName, "🛠️  APPLY")

	cfg, err := applyLoadConfig(log, opts.environment)
	if err != nil {
		return err
	}

	if cfg.Serverless == nil || cfg.Serverless.Cloudflare == nil {
		log.Error("apply only supports Cloudflare deployments : no serverless.cloudflare block found")

		return exitWith(1)
	}

	ctx := context.Background()
	provider := deps.newCloudflare()

	err = provider.Initialize(ctx, cfg)
	if err != nil {
		log.Error("Cloudflare initialize failed: %v", err)

		return exitWith(1)
	}

	plan, err := provider.Plan(ctx, cfg)
	if err != nil {
		log.Error("Plan failed: %v", err)

		return exitWith(1)
	}

	renderPlan(plan)

	if plan.HasDrift() {
		return exitWith(applyExitDrift)
	}

	if pendingChanges(plan) == 0 {
		fmt.Println("Nothing to apply — all declared resources already exist.")

		return nil
	}

	if !opts.yes && !confirm("Apply these changes to Cloudflare?") {
		fmt.Println("Aborted.")

		return nil
	}

	return applyChanges(ctx, log, provider, cfg)
}

// applyChanges provisions the planned resources. A failure caused by
// immutable drift exits with applyExitDrift, any other failure with 1.
func applyChanges(
	ctx context.Context, log *shared.Logger, provider cloudflareControlPlane, cfg *config.NextDeployConfig,
) error {
	_, err := provider.Apply(ctx, cfg)
	if err != nil {
		log.Error("Apply failed: %v", err)

		_, isDrift := errors.AsType[*serverless.ApplyDriftError](err)
		if isDrift {
			return exitWith(applyExitDrift)
		}

		return exitWith(1)
	}

	fmt.Println()
	fmt.Println(success("Reconcile complete — declared resources are in place."))

	return nil
}

// applyLoadConfig loads nextdeploy.yml and points it at the --environment, if
// one was given. Errors are already logged; the returned error is the exit code.
func applyLoadConfig(log *shared.Logger, environment string) (*config.NextDeployConfig, error) {
	cfg, err := config.Load()
	if err != nil {
		log.Error("Failed to load config: %v", err)

		return nil, exitWith(1)
	}

	// Provision into a named environment so preview/staging stacks get
	// their own resources instead of sharing (or colliding with) the
	// configured environment's.
	err = applyEnvironmentOverride(cfg, environment)
	if err != nil {
		log.Error("%v", err)

		return nil, exitWith(1)
	}

	if environment != "" {
		log.Info("Applying to environment: %s", cfg.App.Environment)
	}

	return cfg, nil
}

func pendingChanges(r *serverless.PlanResult) int {
	count := 0

	for _, it := range r.Items {
		if it.Action == serverless.PlanCreate || it.Action == serverless.PlanUpdate {
			count++
		}
	}

	return count
}

func confirm(prompt string) bool {
	fmt.Printf("%s [y/N]: ", prompt)

	var answer string

	_, err := fmt.Scanln(&answer)
	if err != nil {
		return false
	}

	return answer == "y" || answer == "Y" || answer == applyAnswerYes
}
