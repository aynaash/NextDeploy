package cloudflare

import (
	"context"
	"errors"
	"fmt"

	"github.com/aynaash/nextdeploy/v2/shared/config"
)

// errApplyImmutableDrift is returned by Apply when the plan contains a change
// that cannot be made in place (it would destroy data).
var errApplyImmutableDrift = errors.New("immutable drift detected — resolve it before applying (see plan)")

// ApplyDriftError is the error Apply returns when the plan contains immutable
// drift. It carries the drifting plan so the caller can show it and pick a
// drift-specific exit code; get it with errors.As. It unwraps to
// errApplyImmutableDrift.
type ApplyDriftError struct {
	Plan *PlanResult
}

// Error returns the immutable-drift message.
func (*ApplyDriftError) Error() string {
	return errApplyImmutableDrift.Error()
}

// Unwrap exposes errApplyImmutableDrift to errors.Is.
func (*ApplyDriftError) Unwrap() error {
	return errApplyImmutableDrift
}

// Apply reconciles the declared IaC layer: it computes a read-only plan (the
// diff), then provisions everything that is missing (create-if-absent),
// returning the plan so the caller can report what was created / updated /
// already in place.
//
// This is the "recreate resources" path: a D1 database, KV namespace, queue,
// Hyperdrive config, etc. that was deleted out-of-band shows up as a Create in
// the plan and is recreated by ProvisionResources. Re-running is safe — already
// existing resources are no-ops, and D1 migrations are idempotent (tracked in
// the _nextdeploy_migrations table), so a recreated database re-applies its
// schema exactly once.
//
// Apply stops on the first immutable drift (e.g. Vectorize dimension change),
// surfacing it instead of silently destroying data. In that case it returns
// an *ApplyDriftError carrying the plan, so the caller can show the drift and
// pick a drift-specific exit code. A provisioning failure returns a plain
// error: the plan is drift-free by then, so there is nothing more for the
// caller to inspect.
func (p *CloudflareProvider) Apply(ctx context.Context, cfg *config.NextDeployConfig) (*PlanResult, error) {
	plan, err := p.Plan(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("plan: %w", err)
	}

	if plan.HasDrift() {
		// The plan is the error report: cli/cmd/apply.go extracts it with errors.As to exit with applyExitDrift.
		return nil, &ApplyDriftError{Plan: plan}
	}

	err = p.ProvisionResources(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("provision: %w", err)
	}

	return plan, nil
}
