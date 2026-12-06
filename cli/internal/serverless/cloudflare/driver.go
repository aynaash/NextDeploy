package cloudflare

import (
	"context"

	"github.com/aynaash/nextdeploy/cli/internal/serverless/cloudflare/cfstate"
	"github.com/aynaash/nextdeploy/shared/config"
)

// Resource driver kinds. They double as cfstate record kinds and as the
// provisioned resource map keys, so their values must never change.
const (
	resourceDriverKindR2                = "r2"
	resourceDriverKindSecretsStore      = "secrets_store"
	resourceDriverKindDispatchNamespace = "dispatch_namespace"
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
	destroyFn  func(ctx context.Context, rec *cfstate.Record) error
	findLiveFn func(ctx context.Context, name string) (string, error)
}

// Kind returns the resource kind this driver manages.
func (d funcResourceDriver) Kind() string { return d.kind }

// Plan returns the plan rows for every declaration of this kind.
func (d funcResourceDriver) Plan(ctx context.Context, cfg *config.NextDeployConfig) ([]PlanItem, error) {
	if d.planFn == nil {
		return nil, nil
	}

	return d.planFn(ctx, cfg)
}

// Apply provisions every declaration of this kind into provisioned.
func (d funcResourceDriver) Apply(ctx context.Context, cfg *config.NextDeployConfig, provisioned *resourceMap) error {
	if d.applyFn == nil {
		return nil
	}

	return d.applyFn(ctx, cfg, provisioned)
}

// Destroy deletes the live resource recorded in rec.
//
//nolint:gocritic // hugeParam: by-value ResourceDriver signature; teardown.go (outside this slice) calls it.
func (d funcResourceDriver) Destroy(ctx context.Context, rec cfstate.Record) error {
	if d.destroyFn == nil {
		return nil
	}

	return d.destroyFn(ctx, &rec)
}

// FindLiveID resolves the live ID of the named resource, or "" if absent.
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
		p.r2ResourceDriver(),
		p.secretsStoreResourceDriver(),
		p.dispatchNamespaceResourceDriver(),
	}
}

func (p *CloudflareProvider) r2ResourceDriver() funcResourceDriver {
	return funcResourceDriver{
		kind:    resourceDriverKindR2,
		planFn:  p.planDeclaredR2Buckets,
		applyFn: p.applyDeclaredR2Buckets,
		destroyFn: func(ctx context.Context, rec *cfstate.Record) error {
			return p.deleteR2Resource(ctx, rec.ID, rec.Jurisdiction)
		},
		findLiveFn: p.findR2BucketName,
	}
}

func (p *CloudflareProvider) secretsStoreResourceDriver() funcResourceDriver {
	return funcResourceDriver{
		kind:    resourceDriverKindSecretsStore,
		planFn:  p.planDeclaredSecretsStores,
		applyFn: p.applyDeclaredSecretsStores,
		destroyFn: func(ctx context.Context, rec *cfstate.Record) error {
			return p.deleteSecretsStore(ctx, rec.ID)
		},
		findLiveFn: p.findSecretsStoreID,
	}
}

func (p *CloudflareProvider) dispatchNamespaceResourceDriver() funcResourceDriver {
	return funcResourceDriver{
		kind:    resourceDriverKindDispatchNamespace,
		planFn:  p.planDeclaredDispatchNamespaces,
		applyFn: p.applyDeclaredDispatchNamespaces,
		destroyFn: func(ctx context.Context, rec *cfstate.Record) error {
			return p.deleteDispatchNamespace(ctx, rec.ID)
		},
		findLiveFn: p.findDispatchNamespace,
	}
}

func (p *CloudflareProvider) planDeclaredR2Buckets(
	ctx context.Context,
	cfg *config.NextDeployConfig,
) ([]PlanItem, error) {
	buckets := cfg.Serverless.Cloudflare.Resources.R2

	var items []PlanItem

	for i := range buckets {
		item, err := p.planR2Resource(ctx, buckets[i])
		if err != nil {
			return nil, err
		}

		items = append(items, item)
	}

	return items, nil
}

func (p *CloudflareProvider) applyDeclaredR2Buckets(
	ctx context.Context,
	cfg *config.NextDeployConfig,
	provisioned *resourceMap,
) error {
	buckets := cfg.Serverless.Cloudflare.Resources.R2
	for i := range buckets {
		bucket := &buckets[i]

		bucketID, err := p.ensureR2Resource(ctx, *bucket)
		if err != nil {
			return err
		}

		provisioned.setWithMeta(resourceDriverKindR2, bucket.Name, bucketID, "", bucket.Protect)
		provisioned.setJurisdiction(resourceDriverKindR2, bucket.Name, r2Jurisdiction(bucket.Jurisdiction))
	}

	return nil
}

func (p *CloudflareProvider) planDeclaredSecretsStores(
	ctx context.Context,
	cfg *config.NextDeployConfig,
) ([]PlanItem, error) {
	var items []PlanItem

	for _, store := range cfg.Serverless.Cloudflare.Resources.SecretsStore {
		item, err := p.planSecretsStore(ctx, store)
		if err != nil {
			return nil, err
		}

		items = append(items, item)
	}

	return items, nil
}

func (p *CloudflareProvider) applyDeclaredSecretsStores(
	ctx context.Context,
	cfg *config.NextDeployConfig,
	provisioned *resourceMap,
) error {
	for _, store := range cfg.Serverless.Cloudflare.Resources.SecretsStore {
		storeID, err := p.ensureSecretsStore(ctx, cfg, store)
		if err != nil {
			return err
		}

		provisioned.set(resourceDriverKindSecretsStore, store.Name, storeID)
	}

	return nil
}

func (p *CloudflareProvider) planDeclaredDispatchNamespaces(
	ctx context.Context,
	cfg *config.NextDeployConfig,
) ([]PlanItem, error) {
	var items []PlanItem

	for _, namespace := range cfg.Serverless.Cloudflare.Resources.DispatchNamespaces {
		item, err := p.planDispatchNamespace(ctx, namespace)
		if err != nil {
			return nil, err
		}

		items = append(items, item)
	}

	return items, nil
}

func (p *CloudflareProvider) applyDeclaredDispatchNamespaces(
	ctx context.Context,
	cfg *config.NextDeployConfig,
	provisioned *resourceMap,
) error {
	for _, namespace := range cfg.Serverless.Cloudflare.Resources.DispatchNamespaces {
		namespaceID, err := p.ensureDispatchNamespace(ctx, namespace)
		if err != nil {
			return err
		}

		provisioned.set(resourceDriverKindDispatchNamespace, namespace.Name, namespaceID)
	}

	return nil
}
