package serverless

import (
	"context"
	"errors"
	"fmt"

	"github.com/aynaash/nextdeploy/v3/cli/internal/serverless/cloudflare"
	"github.com/aynaash/nextdeploy/v3/cli/internal/serverless/core"
	"github.com/aynaash/nextdeploy/v3/shared"
	"github.com/aynaash/nextdeploy/v3/shared/config"
	"github.com/aynaash/nextdeploy/v3/shared/nextcore"
)

// Ship plan types (`ship --dry-run`).
type (
	ShipPlan        = core.ShipPlan
	NameDiff        = core.NameDiff
	D1MigrationPlan = core.D1MigrationPlan
	ResourceChange  = core.ResourceChange
	AssetPlan       = core.AssetPlan
	BundlePlan      = core.BundlePlan
)

// What ship does with the live entries a deploy no longer lists.
const (
	RemovedDelete = core.RemovedDelete
	RemovedKeep   = core.RemovedKeep
)

// errPlanNeedsDryRun is returned by PlanShip without DeployOptions.DryRun.
var errPlanNeedsDryRun = errors.New("PlanShip needs DeployOptions.DryRun")

// dryRunner is implemented by providers that can be made read-only before
// they log in. Only those can run `ship --dry-run`.
type dryRunner interface {
	EnableDryRun()
}

// shipPlanner is implemented by providers that can work out what a ship
// would change without changing it.
type shipPlanner interface {
	PlanShip(ctx context.Context, cfg *config.NextDeployConfig, in *cloudflare.ShipPlanInput) (*core.ShipPlan, error)
}

// The Cloudflare provider is the one that plans a ship.
var (
	_ dryRunner   = (*CloudflareProvider)(nil)
	_ shipPlanner = (*CloudflareProvider)(nil)
)

// PlanShip is `ship --dry-run` after the build: it packages the build and
// asks the read-only provider what a ship would change. It reuses
// opts.Preflighted (which must come from a dry-run Preflight) or runs the
// preflight itself. Nothing is uploaded or changed: the provider's clients
// refuse every write.
func PlanShip(
	ctx context.Context, cfg *config.NextDeployConfig, meta *nextcore.NextCorePayload, opts DeployOptions,
) (*ShipPlan, error) {
	if !opts.DryRun {
		return nil, errPlanNeedsDryRun
	}

	preflighted := opts.Preflighted
	if preflighted == nil || !preflighted.dryRun {
		var err error

		preflighted, err = Preflight(ctx, cfg, opts)
		if err != nil {
			return nil, err
		}
	}

	planner, ok := preflighted.provider.(shipPlanner)
	if !ok {
		return nil, fmt.Errorf("%w %s yet", errDryRunUnsupported, cfg.Serverless.Provider)
	}

	log := shared.PackageLogger(logPackage, logDisplay)

	pkgResult, cleanup, err := packageProject(cfg, meta, log)
	if err != nil {
		return nil, err
	}
	defer cleanup()

	plan, err := planner.PlanShip(ctx, cfg, &cloudflare.ShipPlanInput{
		Package:   pkgResult,
		Meta:      meta,
		Secrets:   preflighted.secrets,
		Provision: opts.Provision,
	})
	if err != nil {
		return nil, fmt.Errorf("plan the ship: %w", err)
	}

	return plan, nil
}
