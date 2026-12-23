// Package cloudflare implements the Cloudflare Workers and R2 serverless provider.
package cloudflare

import (
	"context"
	"fmt"
	"maps"
	"strings"

	"github.com/aynaash/nextdeploy/v3/cli/internal/serverless/core"
	"github.com/aynaash/nextdeploy/v3/internal/packaging"
	"github.com/aynaash/nextdeploy/v3/shared"
	"github.com/aynaash/nextdeploy/v3/shared/config"
	"github.com/aynaash/nextdeploy/v3/shared/nextcore"
	"github.com/aynaash/nextdeploy/v3/shared/sensitive"

	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/cloudflare/cloudflare-go/v6"
	"github.com/cloudflare/cloudflare-go/v6/workers"
)

// CloudflareProvider implements Provider for Cloudflare Workers + R2.
//
// IMPORTANT — Next.js compatibility status:
//
// Cloudflare Workers do not run vanilla Node.js, so a Next.js standalone
// build cannot be uploaded as-is. Production deployments require the
// build to be adapted into a Worker-compatible bundle (see the cloudflare
// adapter step in the packager). Until that lands, DeployCompute will log
// a loud warning when given a non-static-export build.
//
// SDK usage:
//   - Management plane (workers, secrets, routes, R2 buckets, zone, cache):
//     github.com/cloudflare/cloudflare-go/v6
//   - R2 object plane (PUT/GET/DELETE objects): the SDK does not cover this;
//     we use the AWS S3 SDK pointed at R2's S3-compatible endpoint
//     (https://<account>.r2.cloudflarestorage.com).
//
// Credentials (resolved in this order — first non-empty wins):
//  1. Environment variables (CI-friendly, ephemeral)
//  2. Encrypted credstore at ~/.nextdeploy/credstore (per-machine, mode 0600)
//  3. Plaintext nextdeploy.yml (LEGACY — emits a loud WARN; prefer 1 or 2)
//
// Field map:
//   - CF API token:    CLOUDFLARE_API_TOKEN     | credstore[cloudflare].api_token         | cloudprovider.access_key
//   - CF account ID:   CLOUDFLARE_ACCOUNT_ID    | credstore[cloudflare].account_id        | cloudprovider.account_id
//   - R2 access key:   R2_ACCESS_KEY_ID         | credstore[cloudflare].r2_access_key_id  | (no yaml fallback)
//   - R2 secret key:   R2_SECRET_ACCESS_KEY     | credstore[cloudflare].r2_secret_key     | (no yaml fallback)
//
// Every resolved value is registered with the sensitive scrubber so it never
// leaks into log lines or error messages.
type CloudflareProvider struct {
	log              *shared.Logger
	cf               *cloudflare.Client // Management plane: 30s timeout, MaxRetries(3).
	cfUpload         *cloudflare.Client // Script/Version multipart uploads: 15m timeout, MaxRetries(0).
	r2s3             *s3.Client         // S3-compat client for R2 objects (lazy: built on first DeployStatic).
	accountID        string
	workersSubdomain string // resolved via GET /accounts/:id/workers/subdomain.
	apiToken         string // raw token value, kept so we can derive R2 creds from it.
	apiTokenID       string // populated by verifyToken; the access-key-id half of derived R2 creds.
	r2AccessKey      string
	r2SecretKey      string
	// r2ParentKeyID, when set, lets DeployStatic mint short-lived temp R2
	// credentials via /accounts/:id/r2/temp-access-credentials instead of
	// using a long-lived R2_SECRET_ACCESS_KEY. The parent key authorizes
	// the scope; the temp creds expire in ~1 hour.
	r2ParentKeyID       string
	environment         string            // populated in Initialize.
	provisioned         *resourceMap      // standalone resource name → CF UUID, populated by ProvisionResources.
	consumersWired      bool              // queue consumers are recorded in provisioned (set after wireQueueConsumers).
	bundleSizeKB        int64             // populated after BuildWorkerBundle for reports.
	bundleGzipKB        int64             // populated after BuildWorkerBundle for reports.
	assetsCompletionJWT string            // populated when static_assets.mode == "workers_assets".
	assetsBasePath      string            // next.config basePath of the Workers Static Assets upload.
	canaryPercent       int               // 1..99 for gradual canary rollouts; 0 for standard 100% deploy.
	pendingRelease      *pendingR2Release // asset version awaiting a live Worker before index/prune.
	fullAssetSync       bool              // ship --full-sync: HEAD-check every R2 object, ignore the sync manifest.
	stubSmokePaths      []string          // pages loading a stubbed Node built-in, probed by the smoke check.

	// pendingSecrets holds secrets staged via UpdateSecrets() that have not
	// yet been folded into a Worker upload. DeployCompute reads them, emits
	// them as secret_text bindings in the script metadata, and clears them
	// on success. This avoids the per-secret PUT loop (which is rate-
	// limited to ~13 req/s by CF, error code 10013) — instead the entire
	// secret set lands atomically in one Workers.Scripts.Update call.
	//
	// Standalone rotation paths (SetSecret/UnsetSecret) still use the
	// per-secret API and bypass this stash.
	pendingSecrets map[string]string

	// staleSecretsChecked is set once checkStaleSecrets has compared the
	// pushed set with the live Worker (in the preflight, or in DeployCompute).
	staleSecretsChecked bool
	// staleSecretsToDelete are the live secrets delete_stale_secrets removes
	// after the upload.
	staleSecretsToDelete []string

	// readOnly, set by EnableDryRun, is the transport every client of a
	// dry-run provider sends through: reads go out, writes are refused.
	readOnly *readOnlyTransport
}

// Compile-time check that CloudflareProvider satisfies the provider contract.
var _ core.Provider = (*CloudflareProvider)(nil)

const (
	// cfProductionEnvironment is the environment name "" resolves to.
	cfProductionEnvironment = "production"

	// cfResourceNameMaxLen caps Worker script and R2 bucket names.
	cfResourceNameMaxLen = 63
)

// NewCloudflareProvider returns an uninitialized provider; call Initialize.
func NewCloudflareProvider() *CloudflareProvider {
	return &CloudflareProvider{
		log:                 shared.PackageLogger("cloudflare", "☁️  CF::"),
		cf:                  nil,
		cfUpload:            nil,
		r2s3:                nil,
		accountID:           "",
		workersSubdomain:    "",
		apiToken:            "",
		apiTokenID:          "",
		r2AccessKey:         "",
		r2SecretKey:         "",
		r2ParentKeyID:       "",
		environment:         "",
		provisioned:         nil,
		consumersWired:      false,
		bundleSizeKB:        0,
		bundleGzipKB:        0,
		assetsCompletionJWT: "",
		assetsBasePath:      "",
		canaryPercent:       0,
		pendingRelease:      nil,
		fullAssetSync:       false,
		stubSmokePaths:      nil,
		pendingSecrets:      nil,

		staleSecretsChecked:  false,
		staleSecretsToDelete: nil,
		readOnly:             nil,
	}
}

// sanitizeCFName coerces s into a valid Cloudflare resource name (Worker script
// or R2 bucket): lowercase, only [a-z0-9-], no leading/trailing or repeated
// hyphens, capped at 63 chars. R2 rejects anything else with error 10005 ("The
// specified bucket name is not valid"), and Worker script names share the same
// constraint — so an app named e.g. "NextDeploy" must be folded to "nextdeploy".
func sanitizeCFName(s string) string {
	var builder strings.Builder

	lastHyphen := false

	for _, r := range strings.ToLower(s) {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'):
			builder.WriteRune(r)

			lastHyphen = false
		case builder.Len() > 0 && !lastHyphen:
			builder.WriteByte('-')

			lastHyphen = true
		default:
			// A run of invalid characters collapses into the one hyphen above.
		}
	}

	out := strings.Trim(builder.String(), "-")
	if len(out) > cfResourceNameMaxLen {
		out = strings.Trim(out[:cfResourceNameMaxLen], "-")
	}

	return out
}

// CloudflareWorkerName returns the Worker script name for an app+environment.
// Exported so the CLI can print it (preview-URL composition) and tests can
// assert it without constructing a provider.
//
// The environment IS the namespace: "" (→ production) yields <app>-production,
// "pr-42" yields <app>-pr-42 — a completely separate Worker script. That's what
// makes per-PR preview stacks, and their teardown, safe by construction.
func CloudflareWorkerName(appName, environment string) string {
	if environment == "" {
		environment = cfProductionEnvironment
	}

	return sanitizeCFName(fmt.Sprintf("%s-%s", appName, environment))
}

// CloudflareAssetBucketName is the env-scoped R2 asset bucket for an app.
// Same namespacing rule as CloudflareWorkerName.
func CloudflareAssetBucketName(appName, environment string) string {
	if environment == "" {
		environment = cfProductionEnvironment
	}

	return sanitizeCFName(fmt.Sprintf("nextdeploy-%s-%s-assets", appName, environment))
}

// Initialize wires up the Cloudflare SDK client and verifies the API token.
//
// The deploy is designed around a single-token UX: the user sets
// CLOUDFLARE_API_TOKEN and everything else (account ID, optionally R2
// credentials) is derived. If they want explicit overrides, env or
// credstore wins.
func (p *CloudflareProvider) Initialize(ctx context.Context, cfg *config.NextDeployConfig) error {
	p.log.Info("Initializing Cloudflare deployment session...")

	p.environment = cfg.App.Environment

	creds := loadCloudflareCreds(cfg, p.log)
	if creds.apiToken == "" {
		return errCFProviderTokenMissing
	}

	sensitive.Register(creds.apiToken, creds.r2AccessKey, creds.r2SecretKey, creds.r2ParentKeyID)
	p.apiToken = creds.apiToken
	p.r2AccessKey = creds.r2AccessKey
	p.r2SecretKey = creds.r2SecretKey
	p.r2ParentKeyID = creds.r2ParentKeyID

	p.cf, p.cfUpload = p.newCloudflareClients(creds.apiToken)

	err := p.verifyToken(ctx)
	if err != nil {
		return err
	}

	p.accountID, err = p.resolveAccountID(ctx, creds.accountID)
	if err != nil {
		return err
	}

	p.workersSubdomain = p.resolveWorkersSubdomain(ctx)

	// Long-lived R2 keys take precedence (preserves existing CI configs).
	// Otherwise the s3 client is built lazily in DeployStatic, after we
	// mint short-lived creds from the parent key.
	if p.r2AccessKey != "" && p.r2SecretKey != "" {
		p.r2s3 = p.guardR2(newR2S3Client(p.accountID, p.r2AccessKey, p.r2SecretKey, ""))
	}

	p.log.Info("Cloudflare session initialized (account: %s)", p.accountID)

	return nil
}

// DeployStatic uploads the package's static assets to an R2 bucket via the
// S3-compatible endpoint. R2 management (bucket creation) goes through the
// official SDK.
//
// R2 object PUTs use S3-protocol HMAC auth, not Bearer; cloudflare-go
// doesn't expose object operations. Credential resolution order, designed
// so the zero-config path is the default:
//
//  1. Explicit long-lived pair (R2_ACCESS_KEY_ID + R2_SECRET_ACCESS_KEY in
//     env / credstore). Used as-is. Preserves existing CI configs.
//  2. **Auto-derived from the CF API token.** Per CF's R2 docs, the access
//     key id is the API token's `id` (captured in verifyToken via
//     /user/tokens/verify) and the secret access key is SHA-256 of the
//     token's `value`. No dashboard click, no extra scope beyond
//     "Workers R2 Storage: Edit", no minting endpoint. This is the
//     intended one-token-end-to-end path.
//  3. Parent-key fallback (R2_PARENT_ACCESS_KEY_ID set): mint a 1-hour
//     scoped child via /accounts/:id/r2/temp-access-credentials.
//     Useful when the API token deliberately doesn't have R2 scope but a
//     dedicated R2 parent key does.
//  4. None of the above — fail with dashboard URL.
func (p *CloudflareProvider) DeployStatic(
	ctx context.Context,
	pkg *packaging.PackageResult,
	cfg *config.NextDeployConfig,
	meta *nextcore.NextCorePayload,
) error {
	// R2 always gets the full set: the Worker reads page output, public
	// files and its own internal files from env.ASSETS in every mode.
	err := p.deployStaticToR2(ctx, pkg, cfg, meta)
	if err != nil {
		return err
	}

	if staticAssetsUseWorkers(providerCloudflareBlock(cfg)) {
		return p.deployStaticViaWorkersAssets(ctx, pkg, cfg, meta)
	}

	return nil
}

// DeployCompute adapts the Next.js standalone build into a Worker bundle
// (using esbuild + the embedded shim) and uploads it via the SDK.
//
// For static-export sites, no compute deploy is needed — DeployStatic + a
// catch-all R2 worker is sufficient. We skip in that case.
func (p *CloudflareProvider) DeployCompute(
	ctx context.Context,
	pkg *packaging.PackageResult,
	cfg *config.NextDeployConfig,
	meta *nextcore.NextCorePayload,
) error {
	if meta != nil && meta.OutputMode == nextcore.OutputModeExport {
		p.skipComputeForStaticExport()

		return nil
	}

	// ship's preflight checked the secret set before the build. A deploy that
	// skipped it checks here, still before the slow bundle build.
	if !p.staleSecretsChecked {
		err := p.checkStaleSecrets(ctx, cfg, p.pendingSecrets)
		if err != nil {
			return err
		}
	}

	p.log.Info("Adapting Next.js standalone build for Cloudflare Workers...")

	standaloneDir, cleanup, err := resolveStandaloneDir(pkg, meta, p.log)
	if err != nil {
		return err
	}
	defer cleanup()

	bundle, err := p.buildWorkerBundleArtifact(ctx, standaloneDir, cfg, meta)
	if err != nil {
		return err
	}

	workerName := p.getWorkerName(cfg)
	cfBlock := providerCloudflareBlock(cfg)
	bundle.wasmPaths = companionWasmPaths(cfBlock, bundle.path)

	scriptMeta, deployHash, err := p.prepareScriptMetadata(ctx, cfBlock, p.getBucketName(cfg), bundle.sum, meta)
	if err != nil {
		return err
	}

	err = p.rolloutWorker(ctx, workerName, &bundle, &scriptMeta, deployHash)
	if err != nil {
		return err
	}

	return p.finishComputeDeploy(ctx, workerName, cfg, cfBlock)
}

// UpdateSecrets stashes a batch of secrets onto the provider so DeployCompute
// can fold them into the next Workers.Scripts.Update call as secret_text
// bindings. This bypasses CF's per-secret PUT endpoint (rate-limited at ~13
// req/s, error 10013) and lands every secret atomically in a single upload.
//
// Trade-off: secret rotation requires a Worker re-upload. That re-upload is
// cheap because the bundle is content-hashed and reused — only the metadata
// changes — but it does mean `nextdeploy secrets set FOO=bar` outside of a
// full deploy uses the per-secret path (SetSecret/UnsetSecret) instead of
// going through here.
//
// Calling UpdateSecrets with an empty map clears the staged set.
func (p *CloudflareProvider) UpdateSecrets(_ context.Context, _ string, secrets map[string]string) error {
	if len(secrets) == 0 {
		p.pendingSecrets = nil

		return nil
	}

	staged := make(map[string]string, len(secrets))
	maps.Copy(staged, secrets)
	p.pendingSecrets = staged
	p.log.Info("Staged %d secrets to fold into the next Worker upload", len(staged))

	// The preflight already warned about this set, before the build.
	if !p.staleSecretsChecked {
		p.warnDeployCredentialSecrets(staged)
	}

	return nil
}

// GetSecrets lists secret names. The CF API never returns secret values.
func (p *CloudflareProvider) GetSecrets(ctx context.Context, appName string) (map[string]string, error) {
	workerName := p.workerName(appName)
	iter := p.cf.Workers.Scripts.Secrets.ListAutoPaging(ctx, workerName, workers.ScriptSecretListParams{
		AccountID: cloudflare.F(p.accountID),
	})

	out := map[string]string{}
	for iter.Next() {
		out[iter.Current().Name] = "[secret]"
	}

	err := iter.Err()
	if err != nil {
		return nil, fmt.Errorf("list secrets for %s: %w", workerName, err)
	}

	return out, nil
}

// SetSecret writes one secret directly on the live Worker.
func (p *CloudflareProvider) SetSecret(ctx context.Context, appName, key, value string) error {
	return p.putWorkerSecret(ctx, p.workerName(appName), key, value)
}

// UnsetSecret deletes one secret from the live Worker.
func (p *CloudflareProvider) UnsetSecret(ctx context.Context, appName, key string) error {
	workerName := p.workerName(appName)

	_, err := p.cf.Workers.Scripts.Secrets.Delete(ctx, workerName, key, workers.ScriptSecretDeleteParams{
		AccountID: cloudflare.F(p.accountID),
	})
	if err != nil {
		return fmt.Errorf("delete secret %s on %s: %w", key, workerName, err)
	}

	return nil
}

// InvalidateCache purges the Cloudflare zone cache for the configured domain.
// Supports scoped purge modes via `serverless.cloudflare.cache_purge`:
// `hosts`, `prefixes`, `tags`, `everything`, or `none`. When a plan-gated
// scoped purge (hosts/prefixes/tags) is rejected by Cloudflare (error 1107 /
// plan entitlement), it automatically falls back to purge_everything.
func (p *CloudflareProvider) InvalidateCache(ctx context.Context, cfg *config.NextDeployConfig) error {
	// A non-production deploy must never purge the production zone cache —
	// that would nuke every cached asset for the live domain.
	if !p.isProductionEnv() {
		p.log.Info("Skipping cache purge — non-production environment %q", p.environment)

		return nil
	}

	purgeCfg := cachePurgeConfig(cfg)
	if purgeCfg != nil && strings.EqualFold(strings.TrimSpace(purgeCfg.Strategy), cachePurgeModeNone) {
		p.log.Info("Skipping cache purge (cache_purge.strategy=none)")

		return nil
	}

	domain := cachePurgeDomain(cfg)
	if domain == "" {
		p.log.Info("No domain configured, skipping cache purge.")

		return nil
	}

	zone, err := p.zoneForHost(ctx, domain)
	if err != nil {
		return fmt.Errorf("failed to find zone for %s: %w", domain, err)
	}

	zoneID := zone.ID

	modeLabel, err := p.purgeZoneCache(ctx, zoneID, purgeCfg, domain)
	if err != nil {
		return fmt.Errorf("cache purge failed: %w", explainPurgeDenied(err, zoneNameFromHostname(domain)))
	}

	p.log.Info("Cloudflare cache purged for zone %s (mode=%s)", zoneID, modeLabel)

	return nil
}

// Rollback reverts the Worker to a previous deployment version, either by
// git commit prefix (--to <commit>, matched against workers/message
// annotations stamped during deploy) or by step count (--steps N).
func (p *CloudflareProvider) Rollback(
	ctx context.Context,
	cfg *config.NextDeployConfig,
	opts core.RollbackOptions,
) error {
	workerName := p.getWorkerName(cfg)
	p.log.Info("Fetching deployment history for worker: %s...", workerName)

	list, err := p.cf.Workers.Scripts.Deployments.List(ctx, workerName, workers.ScriptDeploymentListParams{
		AccountID: cloudflare.F(p.accountID),
	})
	if err != nil {
		return fmt.Errorf("failed to list deployments: %w", err)
	}

	previousVersionID, err := rollbackTargetVersion(list.Deployments, opts)
	if err != nil {
		return err
	}

	err = p.checkRollbackAssets(ctx, cfg, list.Deployments, previousVersionID)
	if err != nil {
		return err
	}

	p.log.Info("Rolling back to version: %s", previousVersionID)

	err = p.activateRollbackVersion(ctx, workerName, previousVersionID)
	if err != nil {
		return err
	}

	p.invalidateDeployHash(ctx, workerName, "rollback")

	// Purge the edge cache so the rolled-back version is served immediately
	// (the Provider contract promises this). Non-fatal — the version swap
	// already took effect.
	cacheErr := p.InvalidateCache(ctx, cfg)
	if cacheErr != nil {
		p.log.Warn("Rollback: cache invalidation failed (edge may serve stale HTML): %v", cacheErr)
	}

	p.log.Info("Rollback complete. Worker is now running version %s with its matching build assets",
		previousVersionID)

	return nil
}

// Destroy tears down everything nextdeploy created for this app: the Worker
// (its routes + secrets go with it), the R2 bucket (objects swept first, since
// CF refuses to delete a non-empty bucket), every provisioned resource recorded
// in the cfstate manifest (D1/KV/Hyperdrive/Queues/Vectorize/AI Gateway), and
// the DNS records it added. Anything that can't be deleted is reported and makes
// Destroy return an error, so the operator is never told "done" while resources
// (and billing) survive. 404s are treated as already-gone.
func (p *CloudflareProvider) Destroy(ctx context.Context, cfg *config.NextDeployConfig) error {
	workerName := p.getWorkerName(cfg)
	bucketName := p.getBucketName(cfg)

	err := p.SyncResourceState(ctx, cfg)
	if err != nil {
		return fmt.Errorf("synchronize resource state before destroy: %w", err)
	}

	problems := p.deleteWorkerScript(ctx, workerName)
	problems = append(problems, p.teardownEnvScopedResources(ctx, cfg)...)

	// Delete the asset bucket last. If any earlier cleanup failed, keep it so
	// the encrypted remote state remains available for a retry.
	if len(problems) == 0 {
		problems = p.deleteAssetBucket(ctx, bucketName)
	} else {
		p.log.Warn("Keeping R2 bucket %s so remote state is available for cleanup retry", bucketName)
	}

	if len(problems) > 0 {
		return fmt.Errorf("%w: %s", errCFDestroyIncompleteRun, strings.Join(problems, ", "))
	}

	p.log.Info("Cloudflare resources destroyed.")

	return nil
}

// GetResourceMap summarizes the deployed Worker, its bindings and the
// provisioned resources for `nextdeploy status` and the deployment report.
// Lookup failures degrade the status field instead of returning an error.
func (p *CloudflareProvider) GetResourceMap(
	ctx context.Context,
	cfg *config.NextDeployConfig,
) (core.ServerlessResourceMap, error) {
	workerName := p.getWorkerName(cfg)
	res := p.newCloudflareResourceMap(cfg, workerName)

	applyCloudflareBlockSummary(&res, providerCloudflareBlock(cfg))
	res.ProvisionedResources = p.summarizeProvisionedResources()
	p.applyDeploymentStatus(ctx, workerName, &res)

	if p.workersDevIsOff(ctx, workerName) {
		res.WorkerURL = ""
	}

	return res, nil
}

// WorkersDevURL returns the canonical *.workers.dev URL for workerName when
// the account's workers.dev subdomain has been resolved, or "" otherwise.
func (p *CloudflareProvider) WorkersDevURL(workerName string) string {
	if p.workersSubdomain == "" || workerName == "" {
		return ""
	}

	return fmt.Sprintf("https://%s.%s.workers.dev", workerName, p.workersSubdomain)
}

// SmokePaths returns the pages without dynamic segments whose server code
// loads a stubbed Node built-in, read from the last bundle's compat report,
// so the post-deploy smoke check requests them.
func (p *CloudflareProvider) SmokePaths() []string {
	return p.stubSmokePaths
}

// ResolveSmokeURL returns the environment-appropriate base URL to probe during
// post-deploy SmokeVerify: custom domain when configured for the active
// environment, otherwise the resolved *.workers.dev URL (never falling back to
// a production domain during non-production preview deploys).
func (p *CloudflareProvider) ResolveSmokeURL(cfg *config.NextDeployConfig) string {
	workerName := p.getWorkerName(cfg)
	if p.isProductionEnv() {
		domain := strings.TrimSpace(cfg.App.Domain.Name)
		if domain != "" {
			return domain
		}
	}
	// Non-production: only use custom domain if explicitly configured for this env
	// (applyEnvironmentOverride sets cfg.App.Domain.Name / CustomDomains for env overrides).
	cfBlock := providerCloudflareBlock(cfg)
	if cfBlock != nil && len(cfBlock.CustomDomains) > 0 {
		return strings.TrimSpace(cfBlock.CustomDomains[0].Hostname)
	}

	return p.WorkersDevURL(workerName)
}

// workersDevIsOff reports whether Cloudflare says the Worker's workers.dev
// address is switched off, so reports don't print a dead link. When the
// lookup fails the address is assumed to work.
func (p *CloudflareProvider) workersDevIsOff(ctx context.Context, workerName string) bool {
	sub, err := p.cf.Workers.Scripts.Subdomain.Get(ctx, workerName, workers.ScriptSubdomainGetParams{
		AccountID: cloudflare.F(p.accountID),
	})
	if err != nil {
		p.log.Debug("Could not read the workers.dev setting of %s: %v", workerName, err)

		return false
	}

	return sub != nil && !sub.Enabled
}

func (p *CloudflareProvider) workerName(appName string) string {
	return CloudflareWorkerName(appName, p.environment)
}

func (p *CloudflareProvider) bucketNameFromApp(appName string) string {
	return CloudflareAssetBucketName(appName, p.environment)
}

// isProductionEnv returns true when the current environment is production (the
// empty string or "production"). Non-production environments (e.g. "pr-42",
// "staging") must never mutate production custom domains, routes, DNS records,
// or purge the production zone cache — those mutations would hijack or delete
// live production traffic.
func (p *CloudflareProvider) isProductionEnv() bool {
	return p.environment == "" || p.environment == cfProductionEnvironment
}

func (p *CloudflareProvider) getWorkerName(cfg *config.NextDeployConfig) string {
	return p.workerName(cfg.App.Name)
}

func (p *CloudflareProvider) getBucketName(cfg *config.NextDeployConfig) string {
	return p.bucketNameFromApp(cfg.App.Name)
}
