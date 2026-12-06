package cloudflare

import (
	"context"

	"github.com/aynaash/nextdeploy/cli/internal/serverless/cloudflare/cfstate"
	"github.com/aynaash/nextdeploy/shared/config"
)

// ResourceDriver is the uniform contract implemented by every standalone
// Cloudflare resource product in NextDeploy's native Go reconciliation engine.
// Each driver participates identically in `plan`, `apply`, `ship`, `destroy`,
// live ref resolution, and encrypted state tracking.
type ResourceDriver interface {
	Kind() string
	Plan(ctx context.Context, cfg *config.NextDeployConfig) ([]PlanItem, error)
	Apply(ctx context.Context, cfg *config.NextDeployConfig, provisioned *resourceMap) error
	Destroy(ctx context.Context, rec cfstate.Record) error
	FindLiveID(ctx context.Context, name string) (string, error)
}

type funcResourceDriver struct {
	kind       string
	planFn     func(ctx context.Context, cfg *config.NextDeployConfig) ([]PlanItem, error)
	applyFn    func(ctx context.Context, cfg *config.NextDeployConfig, provisioned *resourceMap) error
	destroyFn  func(ctx context.Context, rec cfstate.Record) error
	findLiveFn func(ctx context.Context, name string) (string, error)
}

func (d funcResourceDriver) Kind() string { return d.kind }
func (d funcResourceDriver) Plan(ctx context.Context, cfg *config.NextDeployConfig) ([]PlanItem, error) {
	if d.planFn == nil {
		return nil, nil
	}

	return d.planFn(ctx, cfg)
}

func (d funcResourceDriver) Apply(ctx context.Context, cfg *config.NextDeployConfig, provisioned *resourceMap) error {
	if d.applyFn == nil {
		return nil
	}

	return d.applyFn(ctx, cfg, provisioned)
}

func (d funcResourceDriver) Destroy(ctx context.Context, rec cfstate.Record) error {
	if d.destroyFn == nil {
		return nil
	}

	return d.destroyFn(ctx, rec)
}

func (d funcResourceDriver) FindLiveID(ctx context.Context, name string) (string, error) {
	if d.findLiveFn == nil {
		return "", nil
	}

	return d.findLiveFn(ctx, name)
}

// resourceDrivers returns the ordered registry of standalone Cloudflare resource
// drivers managed by plan / apply / ship / destroy.
func (p *CloudflareProvider) resourceDrivers() []ResourceDriver {
	return []ResourceDriver{
		funcResourceDriver{
			kind: "r2",
			planFn: func(ctx context.Context, cfg *config.NextDeployConfig) ([]PlanItem, error) {
				var items []PlanItem

				for _, r := range cfg.Serverless.Cloudflare.Resources.R2 {
					it, err := p.planR2Resource(ctx, r)
					if err != nil {
						return nil, err
					}

					items = append(items, it)
				}

				return items, nil
			},
			applyFn: func(ctx context.Context, cfg *config.NextDeployConfig, provisioned *resourceMap) error {
				for _, r := range cfg.Serverless.Cloudflare.Resources.R2 {
					id, err := p.ensureR2Resource(ctx, r)
					if err != nil {
						return err
					}

					provisioned.setWithMeta("r2", r.Name, id, "", r.Protect)
					provisioned.setJurisdiction("r2", r.Name, r2Jurisdiction(r.Jurisdiction))
				}

				return nil
			},
			destroyFn: func(ctx context.Context, rec cfstate.Record) error {
				return p.deleteR2Resource(ctx, rec.ID, rec.Jurisdiction)
			},
			findLiveFn: p.findR2BucketName,
		},
		funcResourceDriver{
			kind: "secrets_store",
			planFn: func(ctx context.Context, cfg *config.NextDeployConfig) ([]PlanItem, error) {
				var items []PlanItem

				for _, s := range cfg.Serverless.Cloudflare.Resources.SecretsStore {
					it, err := p.planSecretsStore(ctx, s)
					if err != nil {
						return nil, err
					}

					items = append(items, it)
				}

				return items, nil
			},
			applyFn: func(ctx context.Context, cfg *config.NextDeployConfig, provisioned *resourceMap) error {
				for _, s := range cfg.Serverless.Cloudflare.Resources.SecretsStore {
					id, err := p.ensureSecretsStore(ctx, cfg, s)
					if err != nil {
						return err
					}

					provisioned.set("secrets_store", s.Name, id)
				}

				return nil
			},
			destroyFn: func(ctx context.Context, rec cfstate.Record) error {
				return p.deleteSecretsStore(ctx, rec.ID)
			},
			findLiveFn: p.findSecretsStoreID,
		},
		funcResourceDriver{
			kind: "dispatch_namespace",
			planFn: func(ctx context.Context, cfg *config.NextDeployConfig) ([]PlanItem, error) {
				var items []PlanItem

				for _, dn := range cfg.Serverless.Cloudflare.Resources.DispatchNamespaces {
					it, err := p.planDispatchNamespace(ctx, dn)
					if err != nil {
						return nil, err
					}

					items = append(items, it)
				}

				return items, nil
			},
			applyFn: func(ctx context.Context, cfg *config.NextDeployConfig, provisioned *resourceMap) error {
				for _, dn := range cfg.Serverless.Cloudflare.Resources.DispatchNamespaces {
					id, err := p.ensureDispatchNamespace(ctx, dn)
					if err != nil {
						return err
					}

					provisioned.set("dispatch_namespace", dn.Name, id)
				}

				return nil
			},
			destroyFn: func(ctx context.Context, rec cfstate.Record) error {
				return p.deleteDispatchNamespace(ctx, rec.ID)
			},
			findLiveFn: p.findDispatchNamespace,
		},
	}
}
