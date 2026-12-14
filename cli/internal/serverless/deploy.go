// Package serverless orchestrates serverless deployments across cloud providers.
package serverless

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/aynaash/nextdeploy/v3/cli/internal/serverless/core"
	"github.com/aynaash/nextdeploy/v3/internal/packaging"
	"github.com/aynaash/nextdeploy/v3/shared"
	"github.com/aynaash/nextdeploy/v3/shared/config"
	"github.com/aynaash/nextdeploy/v3/shared/nextcore"
	"github.com/aynaash/nextdeploy/v3/shared/secenv"
)

const (
	providerAWS        = "aws"
	providerCloudflare = "cloudflare"

	logPackage = "serverless"
	logDisplay = "☁️  SERVERLESS"

	bytesPerMB = 1024 * 1024
)

var (
	errUnsupportedProvider = errors.New("unsupported serverless provider")
	errCanaryUnsupported   = errors.New("--canary is only supported for serverless.provider: cloudflare")
	errProviderRequired    = errors.New(
		"serverless.provider is required for target_type: serverless (one of: aws, cloudflare)")
	errProviderMismatch = errors.New("provider mismatch")
	// errDryRunDeploy is returned when a deploy is asked for in dry-run mode.
	errDryRunDeploy = errors.New("refusing to deploy: this is a dry run (use PlanShip)")
	// errDryRunUnsupported is returned by a dry run on a provider without one.
	errDryRunUnsupported = errors.New("ship --dry-run is not supported for provider")
)

// New returns a new serverless provider based on the provider name.
//
//nolint:ireturn // factory: the concrete provider is chosen at runtime from config, so callers need the interface.
func New(providerName string, verbose bool) (Provider, error) {
	switch providerName {
	case providerAWS:
		return NewAWSProvider(verbose), nil
	case providerCloudflare:
		return NewCloudflareProvider(), nil
	default:
		return nil, fmt.Errorf("%w: %s (supported: aws, cloudflare)", errUnsupportedProvider, providerName)
	}
}

// resourceProvisioner is implemented by providers that can reconcile declared
// infra (KV, Hyperdrive, D1, …) before deploying. CloudflareProvider implements
// it; AWS doesn't (and doesn't need to).
type resourceProvisioner interface {
	ProvisionResources(ctx context.Context, cfg *config.NextDeployConfig) error
}

// canarySetter is implemented by providers that support gradual canary rollouts.
type canarySetter interface {
	SetCanaryPercent(percent int)
}

// fullAssetSyncSetter is implemented by providers that skip unchanged
// assets from a record of the last sync and can be told to check them all.
type fullAssetSyncSetter interface {
	SetFullAssetSync(full bool)
}

// resourceStateSyncer is implemented by providers that reconcile local state
// with the cloud before deploying.
type resourceStateSyncer interface {
	SyncResourceState(ctx context.Context, cfg *config.NextDeployConfig) error
}

// smokePathsProvider is implemented by providers whose build names routes
// worth probing after the deploy (Cloudflare: pages loading a stubbed Node
// built-in).
type smokePathsProvider interface {
	SmokePaths() []string
}

// smokeURLResolver is implemented by providers that know the URL a fresh
// deploy answers on (e.g. a *.workers.dev preview URL).
type smokeURLResolver interface {
	ResolveSmokeURL(cfg *config.NextDeployConfig) string
}

// hintCloudflarePermissions augments a raw Cloudflare auth failure with the
// missing-token-scope guidance users actually need.
func hintCloudflarePermissions(err error) error {
	msg := err.Error()
	if strings.Contains(msg, "403") || strings.Contains(msg, "Authentication error") ||
		strings.Contains(msg, `"code":10000`) {
		return fmt.Errorf("%w\n  → the Cloudflare API token is likely missing a permission for the resource above "+
			"(e.g. Hyperdrive:Edit, Workers KV Storage:Edit, D1:Edit, Workers AI:Read). "+
			"Add it at https://dash.cloudflare.com/profile/api-tokens", err)
	}

	return err
}

// provisionResources reconciles declared infra before deploying, when the
// provider supports it. Idempotent — existing resources are skipped — so it's
// safe to run on every ship.
func provisionResources(
	ctx context.Context, provider Provider, cfg *config.NextDeployConfig, log *shared.Logger,
) error {
	provisioner, ok := provider.(resourceProvisioner)
	if !ok {
		return nil
	}

	log.Info("Reconciling declared Cloudflare resources...")

	err := provisioner.ProvisionResources(ctx, cfg)
	if err != nil {
		return fmt.Errorf("provisioning declared resources failed "+
			"(pass --no-provision to skip, or `nextdeploy apply` to review the plan): %w",
			hintCloudflarePermissions(err))
	}

	return nil
}

// DeployResult summarizes live endpoints produced by a serverless deployment.
type DeployResult struct {
	WorkerName string
	WorkerURL  string
	LiveURL    string
}

// DeployOptions controls optional serverless deploy behaviors.
type DeployOptions struct {
	Verbose       bool
	Provision     bool
	Verify        bool
	CanaryPercent int // 1..99 for gradual canary rollout (Cloudflare).
	// FullAssetSync HEAD-checks every uploaded asset instead of trusting the
	// provider's record of the last sync (Cloudflare R2 sync manifest).
	FullAssetSync bool
	// Preflighted, from Preflight, carries the provider and the secret set
	// the pre-build checks already set up, so the deploy reuses them.
	Preflighted *Preflighted
	// DryRun makes the provider read-only before it logs in (ship
	// --dry-run): Preflight then PlanShip, never a deploy.
	DryRun bool
}

// Deploy orchestrates the full serverless deployment pipeline.
func Deploy(
	ctx context.Context, cfg *config.NextDeployConfig, meta *nextcore.NextCorePayload,
	verbose, provision, verify bool,
) error {
	_, err := DeployWithResult(ctx, cfg, meta, verbose, provision, verify)

	return err
}

// DeployWithResult orchestrates the full serverless deployment pipeline and
// returns resolved endpoints (such as the real *.workers.dev preview URL).
func DeployWithResult(
	ctx context.Context, cfg *config.NextDeployConfig, meta *nextcore.NextCorePayload,
	verbose, provision, verify bool,
) (*DeployResult, error) {
	return DeployWithOptions(ctx, cfg, meta, DeployOptions{
		Verbose:       verbose,
		Provision:     provision,
		Verify:        verify,
		CanaryPercent: 0,
		FullAssetSync: false,
		Preflighted:   nil,
		DryRun:        false,
	})
}

// DeployWithOptions orchestrates the full serverless deployment pipeline with
// full option support (including gradual canary rollouts).
func DeployWithOptions(
	ctx context.Context, cfg *config.NextDeployConfig, meta *nextcore.NextCorePayload, opts DeployOptions,
) (*DeployResult, error) {
	if opts.DryRun || (opts.Preflighted != nil && opts.Preflighted.dryRun) {
		return nil, errDryRunDeploy
	}

	if opts.Preflighted != nil {
		return deployWithProvider(ctx, opts.Preflighted.provider, cfg, meta, opts)
	}

	err := validateProviderConsistency(cfg)
	if err != nil {
		return nil, err
	}

	// ── 1. Resolve provider ──────────────────────────────────────────────────.
	provider, err := New(cfg.Serverless.Provider, opts.Verbose)
	if err != nil {
		return nil, err
	}

	return deployWithProvider(ctx, provider, cfg, meta, opts)
}

// deployWithProvider runs every deploy step against an already-resolved provider.
func deployWithProvider(
	ctx context.Context, provider Provider, cfg *config.NextDeployConfig,
	meta *nextcore.NextCorePayload, opts DeployOptions,
) (*DeployResult, error) {
	log := shared.PackageLogger(logPackage, logDisplay)

	var preloaded map[string]string

	if opts.Preflighted == nil {
		err := initProvider(ctx, provider, cfg, opts)
		if err != nil {
			return nil, err
		}
	} else {
		preloaded = opts.Preflighted.secrets
	}

	err := prepareProvider(ctx, provider, cfg, opts, log)
	if err != nil {
		return nil, err
	}

	// ── 2. Run Packaging ───────────────────────────────────────────────────.
	pkgResult, cleanup, err := packageProject(cfg, meta, log)
	if err != nil {
		return nil, err
	}
	defer cleanup()

	// ── 3. Push secrets (always before compute) ──────────────────────────────.
	err = pushSecrets(ctx, provider, cfg, preloaded, log)
	if err != nil {
		return nil, err
	}

	err = deployArtifacts(ctx, provider, pkgResult, cfg, meta, stepTimer{log: log, verbose: opts.Verbose})
	if err != nil {
		return nil, err
	}

	log.Info("Serverless deployment complete — verifying...")

	liveURL, err := runSmokeVerify(ctx, provider, cfg, meta, opts.Verify, log)
	if err != nil {
		return nil, err
	}

	log.Info("Application is live.")

	// ── 7. Generate Visual Report ───────────────────────────────────────────.
	return reportDeployment(ctx, provider, cfg, liveURL, log), nil
}

// initProvider configures the canary split and initializes the provider,
// which checks its credentials.
func initProvider(ctx context.Context, provider Provider, cfg *config.NextDeployConfig, opts DeployOptions) error {
	if opts.DryRun {
		dry, ok := provider.(dryRunner)
		if !ok {
			return fmt.Errorf("%w %s yet", errDryRunUnsupported, cfg.Serverless.Provider)
		}

		// Before Initialize: it builds the clients, read-only from here on.
		dry.EnableDryRun()
	}

	if opts.CanaryPercent > 0 {
		setter, ok := provider.(canarySetter)
		if !ok {
			return errCanaryUnsupported
		}

		setter.SetCanaryPercent(opts.CanaryPercent)
	}

	if syncer, ok := provider.(fullAssetSyncSetter); ok {
		syncer.SetFullAssetSync(opts.FullAssetSync)
	}

	err := provider.Initialize(ctx, cfg)
	if err != nil {
		return fmt.Errorf("provider initialization failed: %w", err)
	}

	return nil
}

// prepareProvider syncs an initialized provider's state and (unless opted
// out) provisions declared resources.
func prepareProvider(
	ctx context.Context, provider Provider, cfg *config.NextDeployConfig, opts DeployOptions, log *shared.Logger,
) error {
	if syncer, ok := provider.(resourceStateSyncer); ok {
		err := syncer.SyncResourceState(ctx, cfg)
		if err != nil {
			return fmt.Errorf("synchronize provider state: %w", err)
		}
	}

	// ── 1b. Provision declared resources (idempotent; --no-provision opts out) ─.
	if !opts.Provision {
		return nil
	}

	return provisionResources(ctx, provider, cfg, log)
}

// packageProject splits the Next.js build in the working directory into
// static assets and the compute artifact. The returned cleanup removes the
// packager's temp files and must be called once the artifacts are deployed.
func packageProject(
	cfg *config.NextDeployConfig, meta *nextcore.NextCorePayload, log *shared.Logger,
) (*packaging.PackageResult, func(), error) {
	projectDir, err := os.Getwd()
	if err != nil {
		return nil, nil, fmt.Errorf("failed to get project root: %w", err)
	}

	packager, err := packaging.NewPackager(projectDir, meta)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to initialize packager: %w", err)
	}

	log.Info("Splitting assets for optimized Serverless deployment...")
	// find deployment target and skip size checks for Cloudflare (no Lambda ZIP, no size limits).

	target := cfg.Serverless.Provider
	if target == "" {
		log.Warn("serverless.provider is required for target_type: serverless (one of: aws, cloudflare)")
	}

	pkgResult, err := packager.Package(target)
	if err != nil {
		packager.Cleanup()

		return nil, nil, fmt.Errorf("packaging failed: %w", err)
	}

	if pkgResult.SizeWarning != "" {
		log.Warn("%s", pkgResult.SizeWarning)
	}

	logPackageSplit(log, target, pkgResult)

	return pkgResult, packager.Cleanup, nil
}

// logPackageSplit reports how the build was split for the target provider.
func logPackageSplit(log *shared.Logger, target string, pkgResult *packaging.PackageResult) {
	if target == providerCloudflare {
		log.Info("Package split: %d static assets for R2 (Worker bundle is built at deploy)", len(pkgResult.S3Assets))

		return
	}

	log.Info("Package split: %dMB Lambda zip, %d S3 assets", pkgResult.LambdaZipSize/bytesPerMB, len(pkgResult.S3Assets))
}

// pushSecrets loads the local secret set and pushes it to the provider.
//
// AWS: secrets must land in Secrets Manager BEFORE DeployCompute because
// the allow_secrets_in_env fallback reads them at deploy time to bake into
// Lambda env vars.
// Cloudflare: UpdateSecrets stashes the set onto the provider; the stash is
// then folded into the script upload as secret_text bindings during
// DeployCompute. This avoids the per-secret PUT rate limit (CF error 10013).
func pushSecrets(
	ctx context.Context, provider Provider, cfg *config.NextDeployConfig, preloaded map[string]string, log *shared.Logger,
) error {
	appSecrets := preloaded
	if appSecrets == nil {
		var err error

		appSecrets, err = loadSecrets(ctx, cfg, log)
		if err != nil {
			return err
		}
	}

	err := provider.UpdateSecrets(ctx, cfg.App.Name, appSecrets)
	if err != nil {
		return fmt.Errorf("failed to push secrets to cloud provider: %w", err)
	}

	return nil
}

// loadSecrets loads the local secret set, registers every value for log
// scrubbing and logs secret-hygiene warnings.
func loadSecrets(ctx context.Context, cfg *config.NextDeployConfig, log *shared.Logger) (map[string]string, error) {
	appSecrets, err := core.LoadLocalSecrets(ctx, cfg)
	if err != nil {
		// Only tolerable when nothing was declared. If the project references
		// secret sources, a load failure must abort — shipping an empty set
		// strips every live secret (CF upload is replace-not-merge).
		if core.SecretsDeclared(cfg) {
			return nil, fmt.Errorf("refusing to deploy: secrets are declared but failed to load "+
				"(would strip all live Worker secrets): %w", err)
		}

		log.Warn("No secrets loaded (none declared): %v", err)

		appSecrets = map[string]string{}
	}

	// Register every secret value so it is scrubbed from any subsequent log
	// output (deploy summaries, errors, smoke probes). Must happen before
	// anything touches the values.
	secenv.RegisterSecrets(appSecrets)

	for _, warn := range secretsPreflight(ctx, cfg) {
		log.Warn("secret hygiene: %s", warn)
	}

	return appSecrets, nil
}

// deployArtifacts uploads static assets, deploys the compute layer and
// invalidates the CDN cache.
func deployArtifacts(
	ctx context.Context, provider Provider, pkgResult *packaging.PackageResult,
	cfg *config.NextDeployConfig, meta *nextcore.NextCorePayload, timer stepTimer,
) error {
	// ── 4. Deploy static assets ──────────────────────────────────────────────.
	started := time.Now()

	err := provider.DeployStatic(ctx, pkgResult, cfg, meta)
	if err != nil {
		return fmt.Errorf("failed to deploy static assets: %w", err)
	}

	timer.done("  Static upload completed in %s", started)

	// ── 5. Deploy compute layer ──────────────────────────────────────────────.
	started = time.Now()

	err = provider.DeployCompute(ctx, pkgResult, cfg, meta)
	if err != nil {
		return fmt.Errorf("failed to deploy compute layer: %w", err)
	}

	timer.done("  deployment completed in %s", started)

	invalidateCDN(ctx, provider, cfg, timer)

	return nil
}

// invalidateCDN clears the CDN cache for providers whose compute deploy does
// not. AWS DeployCompute already triggers an invalidation immediately after
// the distribution is created/updated, so the orchestration-level call is
// skipped for AWS to avoid double-billing and double latency. Failures are
// logged, never fatal.
func invalidateCDN(ctx context.Context, provider Provider, cfg *config.NextDeployConfig, timer stepTimer) {
	if cfg.Serverless.Provider == providerAWS {
		return
	}

	started := time.Now()

	err := provider.InvalidateCache(ctx, cfg)
	if err != nil {
		timer.log.Error("Cache invalidation failed (non-fatal): %v", err)

		return
	}

	timer.done("  CDN invalidation completed in %s", started)
}

// stepTimer logs how long deploy steps took, only in verbose mode.
type stepTimer struct {
	log     *shared.Logger
	verbose bool
}

// done logs format with the time elapsed since started.
func (timer stepTimer) done(format string, started time.Time) {
	if !timer.verbose {
		return
	}

	timer.log.Info(format, time.Since(started).Round(time.Millisecond))
}

// runSmokeVerify probes the fresh deploy. Non-fatal by default; verify=true
// (`--verify`) gates the deploy on the smoke check for CI. Domain-less
// deploys (no custom domain, workers.dev only) probe the provider's resolved
// preview URL when available. It returns that resolved URL ("" if none).
func runSmokeVerify(
	ctx context.Context, provider Provider, cfg *config.NextDeployConfig,
	meta *nextcore.NextCorePayload, verify bool, log *shared.Logger,
) (string, error) {
	smokeOpts := SmokeOpts{
		MaxAttempts: 0,
		Delay:       0,
		Timeout:     0,
		FailOnError: verify,
		BaseURL:     "",
		ExtraPaths:  nil,
	}
	if resolver, ok := provider.(smokeURLResolver); ok {
		smokeOpts.BaseURL = resolver.ResolveSmokeURL(cfg)
	}

	if extra, ok := provider.(smokePathsProvider); ok {
		smokeOpts.ExtraPaths = extra.SmokePaths()
	}

	_, err := SmokeVerify(ctx, log, cfg, meta, smokeOpts)
	if err != nil {
		// 5xx fails the deploy even without --verify: the new version is
		// live and broken, so "Application is live" and exit 0 would lie.
		if smokeFailsDeploy(err, smokeOpts.FailOnError) {
			return "", fmt.Errorf("post-deploy smoke verify failed: %w", err)
		}

		log.Warn("Smoke verify returned error (non-fatal): %v", err)
	}

	return smokeOpts.BaseURL, nil
}

// liveURLFor picks the URL to report as live: the smoke-verified URL first,
// then the custom domain, then the workers.dev URL.
func liveURLFor(smokeURL string, resMap *ServerlessResourceMap) string {
	switch {
	case smokeURL != "":
		return smokeURL
	case resMap.CustomDomain != "":
		return httpsURL(resMap.CustomDomain)
	default:
		return resMap.WorkerURL
	}
}

// reportDeployment fetches the provider's resource map, writes the visual
// report and returns the resolved endpoints. Failures only produce warnings:
// the deploy itself already succeeded.
func reportDeployment(
	ctx context.Context, provider Provider, cfg *config.NextDeployConfig, smokeURL string, log *shared.Logger,
) *DeployResult {
	out := &DeployResult{WorkerName: "", WorkerURL: "", LiveURL: smokeURL}

	resMap, err := provider.GetResourceMap(ctx, cfg)
	if err != nil {
		log.Warn("Failed to fetch resource map for report: %v", err)

		return out
	}

	out.WorkerName = resMap.WorkerName
	out.WorkerURL = resMap.WorkerURL
	out.LiveURL = liveURLFor(smokeURL, &resMap)

	reportPath, err := GenerateResourceView(&resMap)
	if err != nil {
		log.Warn("Failed to generate visual report: %v", err)

		return out
	}

	logReportBox(log, reportPath)

	return out
}

// logReportBox prints the "report ready" banner pointing at reportPath.
func logReportBox(log *shared.Logger, reportPath string) {
	absPath, err := filepath.Abs(reportPath)
	if err != nil {
		// Abs only fails when the working directory is gone; the relative
		// path is still the best pointer we have.
		absPath = reportPath
	}

	log.Info("┌────────────────────────────────────────────────────────────┐")
	log.Success("│  🚀 DEPLOYMENT REPORT READY                                │")
	log.Info("├────────────────────────────────────────────────────────────┤")
	log.Info("│  Report: file://%s", absPath)
	log.Info("│                                                            │")
	log.Info("│  DNS: the report lists the exact records needed for       │")
	log.Info("│  your custom domain.                                       │")
	log.Info("└────────────────────────────────────────────────────────────┘")
}

// Rollback orchestrates the serverless rollback process. Opts forwards
// --steps / --to <commit> from the CLI down to the provider implementation.
func Rollback(ctx context.Context, cfg *config.NextDeployConfig, opts RollbackOptions) error {
	// ── 1. Resolve provider ──────────────────────────────────────────────────.
	provider, err := New(cfg.Serverless.Provider, false)
	if err != nil {
		return err
	}

	return rollbackWithProvider(ctx, provider, cfg, opts)
}

// rollbackWithProvider initializes provider and triggers its rollback.
func rollbackWithProvider(
	ctx context.Context, provider Provider, cfg *config.NextDeployConfig, opts RollbackOptions,
) error {
	log := shared.PackageLogger(logPackage, logDisplay)

	err := provider.Initialize(ctx, cfg)
	if err != nil {
		return fmt.Errorf("provider initialization failed: %w", err)
	}

	// ── 2. Trigger Rollback ──────────────────────────────────────────────────.
	err = provider.Rollback(ctx, cfg, opts)
	if err != nil {
		return fmt.Errorf("serverless rollback failed: %w", err)
	}

	log.Info(" Serverless rollback complete!")

	return nil
}

// LoadLocalSecrets is the exported alias for core.LoadLocalSecrets, used by
// CLI commands outside this package (e.g. `nextdeploy secrets prune`)
// that need to compute the canonical local secret set.
func LoadLocalSecrets(ctx context.Context, cfg *config.NextDeployConfig) (map[string]string, error) {
	secrets, err := core.LoadLocalSecrets(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("read secret sources: %w", err)
	}

	return secrets, nil
}

// SecretSourcesPresent is the exported alias for core.SecretSourcesPresent:
// whether the project has any local secret source for LoadLocalSecrets.
func SecretSourcesPresent(cfg *config.NextDeployConfig) bool {
	return core.SecretSourcesPresent(cfg)
}

// validateProviderConsistency rejects configurations where the legacy
// CloudProvider.name disagrees with serverless.provider. It's an easy
// foot-gun: an old AWS yaml that grew a new `serverless: { provider:
// cloudflare }` block would silently load AWS creds from CloudProvider
// and try to ship them to Cloudflare. We'd rather fail loud than have
// access keys leak across providers.
func validateProviderConsistency(cfg *config.NextDeployConfig) error {
	if cfg == nil || cfg.Serverless == nil {
		return nil
	}

	want := cfg.Serverless.Provider
	if want == "" {
		return errProviderRequired
	}

	if cfg.CloudProvider == nil {
		return nil
	}

	// An empty CloudProvider.name is compatible with any serverless provider.
	got := cfg.CloudProvider.Name
	if got == "" || got == want {
		return nil
	}

	return fmt.Errorf(
		"%w: CloudProvider.name=%q but serverless.provider=%q — "+
			"set them to the same value, or remove CloudProvider entirely if you only deploy via serverless",
		errProviderMismatch, got, want,
	)
}
