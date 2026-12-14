package serverless

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/aynaash/nextdeploy/v3/cli/internal/serverless/cloudflare"
	"github.com/aynaash/nextdeploy/v3/cli/internal/serverless/core"
	"github.com/aynaash/nextdeploy/v3/shared/config"
)

// planningProvider is a capable provider that can be made read-only and
// plans a ship.
type planningProvider struct {
	*capableProvider

	dryRun  bool
	planned *cloudflare.ShipPlanInput
	planErr error
}

func (p *planningProvider) EnableDryRun() {
	p.record("EnableDryRun")
	p.dryRun = true
}

func (p *planningProvider) PlanShip(
	_ context.Context, _ *config.NextDeployConfig, input *cloudflare.ShipPlanInput,
) (*core.ShipPlan, error) {
	p.record("PlanShip")
	p.planned = input

	if p.planErr != nil {
		return nil, p.planErr
	}

	plan := new(core.ShipPlan)
	plan.Provider = providerCloudflare

	return plan, nil
}

// A dry run makes the provider read-only before it logs in, plans with
// the preflight's secrets, and never deploys.
func TestPlanShipUsesDryRunPreflight(t *testing.T) {
	meta := setupProject(t)

	provider := &planningProvider{capableProvider: newCapableProvider(), dryRun: false, planned: nil, planErr: nil}
	opts := deployOpts(true, false, 0)
	opts.DryRun = true

	pre, err := preflightProvider(context.Background(), provider, serverlessConfig(providerCloudflare), opts)
	if err != nil {
		t.Fatalf("preflightProvider: %v", err)
	}

	if len(provider.calls) < 2 || provider.calls[0] != "EnableDryRun" || provider.calls[1] != "Initialize" {
		t.Fatalf("calls = %v, want EnableDryRun before Initialize", provider.calls)
	}

	opts.Preflighted = pre

	plan, err := PlanShip(context.Background(), serverlessConfig(providerCloudflare), meta, opts)
	if err != nil || plan == nil || plan.Provider != providerCloudflare {
		t.Fatalf("PlanShip = %+v, %v", plan, err)
	}

	if provider.planned == nil || provider.planned.Package == nil || !provider.planned.Provision {
		t.Fatalf("planned input = %+v", provider.planned)
	}

	provider.planErr = errFakeSecretSet

	_, err = PlanShip(context.Background(), serverlessConfig(providerCloudflare), meta, opts)
	if !errors.Is(err, errFakeSecretSet) {
		t.Fatalf("a failed plan: %v", err)
	}

	meta.DistDir = "does-not-exist"

	_, err = PlanShip(context.Background(), serverlessConfig(providerCloudflare), meta, opts)
	if err == nil || !strings.Contains(err.Error(), "failed to initialize packager") {
		t.Fatalf("a failed packaging: %v", err)
	}

	for _, call := range []string{"DeployStatic", "DeployCompute", "UpdateSecrets", "InvalidateCache"} {
		if slices.Contains(provider.calls, call) {
			t.Fatalf("a dry run called %s: %v", call, provider.calls)
		}
	}

	_, err = DeployWithOptions(context.Background(), serverlessConfig(providerCloudflare), meta,
		DeployOptions{Verbose: false, Provision: true, Verify: false, CanaryPercent: 0, FullAssetSync: false, Preflighted: pre, DryRun: false})
	if !errors.Is(err, errDryRunDeploy) {
		t.Fatalf("deploying with a dry-run preflight: %v", err)
	}
}

// A deploy asked for in dry-run mode is refused before anything runs.
func TestDeployWithOptionsRefusesDryRun(t *testing.T) {
	meta := setupProject(t)

	opts := deployOpts(true, false, 0)
	opts.DryRun = true

	_, err := DeployWithOptions(context.Background(), serverlessConfig(providerCloudflare), meta, opts)
	if !errors.Is(err, errDryRunDeploy) {
		t.Fatalf("err = %v, want errDryRunDeploy", err)
	}
}

// A provider that can't be made read-only refuses the dry run before it
// logs in, naming the provider.
func TestPreflightDryRunUnsupportedProvider(t *testing.T) {
	setupProject(t)

	provider := newCapableProvider()
	opts := deployOpts(true, false, 0)
	opts.DryRun = true

	_, err := preflightProvider(context.Background(), provider, serverlessConfig(providerAWS), opts)
	if !errors.Is(err, errDryRunUnsupported) || !strings.Contains(err.Error(), "provider aws yet") {
		t.Fatalf("err = %v", err)
	}

	if slices.Contains(provider.calls, "Initialize") {
		t.Fatalf("an unsupported dry run logged in: %v", provider.calls)
	}
}

// PlanShip needs DryRun, and a planner.
func TestPlanShipRefusals(t *testing.T) {
	meta := setupProject(t)

	_, err := PlanShip(context.Background(), serverlessConfig(providerCloudflare), meta, deployOpts(true, false, 0))
	if !errors.Is(err, errPlanNeedsDryRun) {
		t.Fatalf("without DryRun: %v", err)
	}

	opts := deployOpts(true, false, 0)
	opts.DryRun = true
	opts.Preflighted = &Preflighted{provider: newCapableProvider(), secrets: nil, dryRun: true}

	_, err = PlanShip(context.Background(), serverlessConfig(providerCloudflare), meta, opts)
	if !errors.Is(err, errDryRunUnsupported) {
		t.Fatalf("without a planner: %v", err)
	}
}

// Without a dry-run preflight, PlanShip runs the preflight itself; on a
// provider that can't plan it stops there, before any login.
func TestPlanShipRunsPreflight(t *testing.T) {
	meta := setupProject(t)

	opts := deployOpts(true, false, 0)
	opts.DryRun = true

	_, err := PlanShip(context.Background(), serverlessConfig(providerAWS), meta, opts)
	if !errors.Is(err, errDryRunUnsupported) || !strings.Contains(err.Error(), "provider aws yet") {
		t.Fatalf("err = %v", err)
	}
}
