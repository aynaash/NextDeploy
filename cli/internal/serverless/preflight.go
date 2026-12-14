package serverless

import (
	"context"
	"fmt"

	"github.com/aynaash/nextdeploy/v3/shared"
	"github.com/aynaash/nextdeploy/v3/shared/config"
)

// secretSetChecker is implemented by providers that can tell, before the
// build, whether the secret set about to be pushed is safe to deploy.
type secretSetChecker interface {
	CheckSecretSet(ctx context.Context, cfg *config.NextDeployConfig, secrets map[string]string) error
}

// permissionChecker is implemented by providers that can tell, right after
// login, whether their credentials can do everything the config needs.
type permissionChecker interface {
	CheckPermissions(ctx context.Context, cfg *config.NextDeployConfig) error
}

// The Cloudflare provider runs both checks before the build; without these
// the preflight silently skipped them and the problems showed up after it.
var (
	_ secretSetChecker  = (*CloudflareProvider)(nil)
	_ permissionChecker = (*CloudflareProvider)(nil)
)

// Preflighted is a provider that passed the checks ship runs before
// `next build`, with the secret set they loaded. Pass it in
// DeployOptions.Preflighted and the deploy reuses both instead of starting
// over (Doppler is read once, credentials are checked once).
type Preflighted struct {
	provider Provider
	secrets  map[string]string
	// dryRun: the provider is read-only, so it can only plan.
	dryRun bool
}

// Preflight runs every deploy check that needs no build output, before
// `next build`: the provider's credentials (Initialize), what they are
// allowed to do (Cloudflare: Workers, R2, D1, KV, zone, cache purge), the
// secret set, and the provider's own check of that set (Cloudflare: stale
// live secrets, a pushed deploy token). A deploy that would fail on any of them fails in seconds
// instead of after a full build.
func Preflight(ctx context.Context, cfg *config.NextDeployConfig, opts DeployOptions) (*Preflighted, error) {
	err := validateProviderConsistency(cfg)
	if err != nil {
		return nil, err
	}

	provider, err := New(cfg.Serverless.Provider, opts.Verbose)
	if err != nil {
		return nil, err
	}

	return preflightProvider(ctx, provider, cfg, opts)
}

// preflightProvider runs the pre-build checks against a resolved provider.
func preflightProvider(
	ctx context.Context, provider Provider, cfg *config.NextDeployConfig, opts DeployOptions,
) (*Preflighted, error) {
	log := shared.PackageLogger(logPackage, logDisplay)

	err := initProvider(ctx, provider, cfg, opts)
	if err != nil {
		return nil, err
	}

	if checker, ok := provider.(permissionChecker); ok {
		err = checker.CheckPermissions(ctx, cfg)
		if err != nil {
			return nil, fmt.Errorf("token check before the build: %w", err)
		}
	}

	secrets, err := loadSecrets(ctx, cfg, log)
	if err != nil {
		return nil, err
	}

	if checker, ok := provider.(secretSetChecker); ok {
		err = checker.CheckSecretSet(ctx, cfg, secrets)
		if err != nil {
			return nil, fmt.Errorf("secret check before the build: %w", err)
		}
	}

	log.Info("Preflight passed: credentials and their permissions verified and the secret set checked, " +
		"before the build.")

	return &Preflighted{provider: provider, secrets: secrets, dryRun: opts.DryRun}, nil
}
