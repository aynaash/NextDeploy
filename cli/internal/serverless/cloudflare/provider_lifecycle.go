package cloudflare

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/cloudflare/cloudflare-go/v6"
	"github.com/cloudflare/cloudflare-go/v6/r2"
	"github.com/cloudflare/cloudflare-go/v6/workers"

	"github.com/aynaash/nextdeploy/v2/cli/internal/serverless/core"
	"github.com/aynaash/nextdeploy/v2/shared/config"
)

const (
	// rollbackDeploymentMessage prefixes the annotation NextDeploy puts on the
	// deployments it creates for a rollback.
	rollbackDeploymentMessage = "nextdeploy:rollback to "

	// Resource map status values shown by `nextdeploy status`.
	resourceStatusUnknown     = "Unknown"
	resourceStatusOnline      = "Online"
	resourceStatusNotDeployed = "Not Deployed"

	// cfScriptNotFoundCode is the Workers API error code for a missing script.
	cfScriptNotFoundCode = "10007"

	// The deploy message is "commit:<sha> assets:<asset version prefix>".
	deployMessageCommit    = "commit:"
	deployMessageAssets    = "assets:"
	deployMessageAssetsLen = 16
)

var (
	errCFRollbackTargetEmpty  = errors.New("rollback target deployment has no versions")
	errCFNoActiveDeployment   = errors.New("worker has no active deployment to roll back from")
	errCFNotEnoughHistory     = errors.New("not enough deployment history to roll back")
	errCFRollbackAssetsPruned = errors.New("the build assets of the rollback target were pruned from R2")
	errCFDestroyIncompleteRun = errors.New("destroy incomplete — these still exist and need manual cleanup " +
		"(check the Cloudflare dashboard — they may still bill)")
)

// rollbackTargetVersion resolves the version a rollback activates: the
// deployment stamped with opts.ToCommit, or the version opts.Steps distinct
// versions back (default 1).
func rollbackTargetVersion(deployments []workers.Deployment, opts core.RollbackOptions) (string, error) {
	if opts.ToCommit != "" {
		matched, err := findDeploymentByCommit(deployments, opts.ToCommit)
		if err != nil {
			return "", err
		}

		if len(matched.Versions) == 0 {
			return "", fmt.Errorf("%w: %s", errCFRollbackTargetEmpty, matched.ID)
		}

		return pickActiveVersion(matched.Versions), nil
	}

	steps := opts.Steps
	if steps <= 0 {
		steps = 1
	}

	return selectRollbackVersion(deployments, steps)
}

// activateRollbackVersion sends 100% of traffic to versionID, annotated as a
// rollback so later rollbacks skip past it.
func (p *CloudflareProvider) activateRollbackVersion(ctx context.Context, workerName, versionID string) error {
	_, err := p.cf.Workers.Scripts.Deployments.New(ctx, workerName, workers.ScriptDeploymentNewParams{
		AccountID: cloudflare.F(p.accountID),
		Deployment: workers.DeploymentParam{
			Strategy: cloudflare.F(workers.DeploymentStrategyPercentage),
			Versions: cloudflare.F([]workers.DeploymentVersionParam{
				{
					VersionID:  cloudflare.F(versionID),
					Percentage: cloudflare.F(providerFullTrafficPercent),
				},
			}),
			// Marks this deployment as a rollback so later rollbacks skip it
			// (see selectRollbackVersion).
			Annotations: cloudflare.F(workers.DeploymentAnnotationsParam{
				WorkersMessage: cloudflare.F(rollbackDeploymentMessage + versionID),
			}),
		},
	})
	if err != nil {
		return fmt.Errorf("failed to activate previous deployment: %w", err)
	}

	return nil
}

// isRollbackDeployment reports whether a deployment was itself a rollback:
// one NextDeploy created, or one Cloudflare marks as triggered by a rollback
// (dashboard / wrangler).
func isRollbackDeployment(d *workers.Deployment) bool {
	return strings.HasPrefix(d.Annotations.WorkersMessage, rollbackDeploymentMessage) ||
		d.Annotations.WorkersTriggeredBy == "rollback"
}

// selectRollbackVersion walks deployment history (newest first) back `steps`
// distinct versions from the one currently live.
//
// Counting raw deployments was wrong because rollbacks are deployments too:
// ship v1, ship v2 (bad), rollback (→ v1), rollback again picked deployments[1]
// = v2 and re-activated the bad build. Here the walk is over distinct live
// versions, and every version a rollback moved away from is excluded, so
// repeated rollbacks keep moving further back instead of undoing each other.
// A rollback's target still counts as a previously-live version: after
// "rollback to v0, ship v3", rolling back v3 returns to v0.
func selectRollbackVersion(deployments []workers.Deployment, steps int) (string, error) {
	if len(deployments) == 0 || len(deployments[0].Versions) == 0 {
		return "", errCFNoActiveDeployment
	}

	current := pickActiveVersion(deployments[0].Versions)
	candidates := rollbackCandidates(deployments, current, rolledBackFromVersions(deployments))

	if len(candidates) < steps {
		return "", fmt.Errorf("%w %d step(s): found %d earlier version(s) "+
			"(versions already rolled back from are skipped)", errCFNotEnoughHistory, steps, len(candidates))
	}

	return candidates[steps-1], nil
}

// rolledBackFromVersions returns every version a rollback deployment moved
// traffic away from (the live version of the deployment just before it).
func rolledBackFromVersions(deployments []workers.Deployment) map[string]bool {
	excluded := map[string]bool{}

	for idx := range deployments {
		if !isRollbackDeployment(&deployments[idx]) || idx+1 >= len(deployments) {
			continue
		}

		if len(deployments[idx+1].Versions) > 0 {
			excluded[pickActiveVersion(deployments[idx+1].Versions)] = true
		}
	}

	return excluded
}

// rollbackCandidates lists distinct earlier live versions, newest first,
// skipping the current version and any excluded ones.
func rollbackCandidates(deployments []workers.Deployment, current string, excluded map[string]bool) []string {
	seen := map[string]bool{current: true}

	var candidates []string

	for i := 1; i < len(deployments); i++ {
		if len(deployments[i].Versions) == 0 {
			continue
		}

		version := pickActiveVersion(deployments[i].Versions)
		if seen[version] || excluded[version] {
			continue
		}

		seen[version] = true
		candidates = append(candidates, version)
	}

	return candidates
}

// pickActiveVersion returns the VersionID that was actually receiving traffic in
// a deployment — the one with the highest rollout percentage. Falls back to the
// first version. A single-version deployment (the common case) is unaffected;
// this only matters for a gradual/percentage rollout where Versions[0] was
// arbitrary.
func pickActiveVersion(versions []workers.DeploymentVersion) string {
	best := 0
	for i := 1; i < len(versions); i++ {
		if versions[i].Percentage > versions[best].Percentage {
			best = i
		}
	}

	return versions[best].VersionID
}

// deleteWorkerScript deletes the Worker (its routes and secret_text bindings
// go with it). Returns the problems to report; a 404 is already-gone.
func (p *CloudflareProvider) deleteWorkerScript(ctx context.Context, workerName string) []string {
	p.log.Info("Deleting Worker: %s...", workerName)

	_, err := p.cf.Workers.Scripts.Delete(ctx, workerName, workers.ScriptDeleteParams{
		AccountID: cloudflare.F(p.accountID),
	})
	if err != nil && !isCFNotFound(err) {
		p.log.Warn("Worker delete failed: %v", err)

		return []string{"worker " + workerName}
	}

	return nil
}

// teardownEnvScopedResources removes provisioned resources and DNS records,
// production only.
//
// Non-production environments skip this: shared stateful resources (D1, KV,
// Hyperdrive, Queues, Vectorize) are account-scoped, not env-scoped. A
// preview apply may have recorded a production resource's ID in the
// env-scoped manifest (because ensure* found it already existed and
// returned its ID), and deleting it would destroy production data.
func (p *CloudflareProvider) teardownEnvScopedResources(ctx context.Context, cfg *config.NextDeployConfig) []string {
	if !p.isProductionEnv() {
		p.log.Info("Skipping provisioned resource teardown — non-production environment %q", p.environment)
		p.log.Info("Skipping DNS record teardown — non-production environment %q", p.environment)

		return nil
	}

	// Provisioned resources recorded in the state manifest (incl. orphans).
	problems := p.teardownProvisionedResources(ctx, cfg)

	// DNS records nextdeploy added (matched by value; siblings untouched).
	return append(problems, p.teardownDeclaredDNS(ctx, cfg)...)
}

// deleteAssetBucket empties then deletes the env's R2 asset bucket. Returns
// the problems to report; a 404 is already-gone.
func (p *CloudflareProvider) deleteAssetBucket(ctx context.Context, bucketName string) []string {
	p.log.Info("Emptying + deleting R2 bucket: %s...", bucketName)

	err := p.sweepR2Bucket(ctx, bucketName)
	if err != nil {
		p.log.Warn("R2 sweep failed (bucket not deleted, still holds objects): %v", err)

		return []string{"r2 bucket " + bucketName + " (objects remain)"}
	}

	_, err = p.cf.R2.Buckets.Delete(ctx, bucketName, r2.BucketDeleteParams{
		AccountID: cloudflare.F(p.accountID),
	})
	if err != nil && !isCFNotFound(err) {
		p.log.Warn("R2 bucket delete failed: %v", err)

		return []string{"r2 bucket " + bucketName}
	}

	return nil
}

// newCloudflareResourceMap returns the report skeleton GetResourceMap fills.
func (p *CloudflareProvider) newCloudflareResourceMap(
	cfg *config.NextDeployConfig,
	workerName string,
) core.ServerlessResourceMap {
	return core.ServerlessResourceMap{
		Provider:             "cloudflare",
		AppName:              cfg.App.Name,
		Environment:          cfg.App.Environment,
		Region:               "global",
		WorkerName:           workerName,
		WorkerURL:            p.WorkersDevURL(workerName),
		ActiveVersion:        "",
		Status:               resourceStatusUnknown,
		BundleSizeKB:         p.bundleSizeKB,
		BundleGzipKB:         p.bundleGzipKB,
		PlacementMode:        "",
		Bindings:             nil,
		ProvisionedResources: nil,
		LambdaARN:            "",
		FunctionURL:          "",
		S3BucketName:         p.getBucketName(cfg),
		CloudFrontID:         "",
		CloudFrontDomain:     "",
		CustomDomain:         cfg.App.Domain.Name,
		CertificateARN:       "",
		CertificateStatus:    "",
		ValidationRecords:    nil,
		DeploymentTime:       time.Now(),
		DNSProvider:          "",
	}
}

// applyCloudflareBlockSummary copies custom domain, placement and bindings
// from the cloudflare block into the report.
func applyCloudflareBlockSummary(res *core.ServerlessResourceMap, cfBlock *config.CloudflareConfig) {
	if cfBlock == nil {
		return
	}

	if len(cfBlock.CustomDomains) > 0 && res.CustomDomain == "" {
		res.CustomDomain = cfBlock.CustomDomains[0].Hostname
	}

	if cfBlock.Placement != nil {
		res.PlacementMode = cfBlock.Placement.Mode
	}

	res.Bindings = summarizeCloudflareBindings(cfBlock, res.S3BucketName)
}

// applyDeploymentStatus sets status, deploy time and active version from the
// newest deployment. A missing script marks the app "Not Deployed"; any other
// lookup error leaves the status Unknown.
func (p *CloudflareProvider) applyDeploymentStatus(
	ctx context.Context,
	workerName string,
	res *core.ServerlessResourceMap,
) {
	list, err := p.cf.Workers.Scripts.Deployments.List(ctx, workerName, workers.ScriptDeploymentListParams{
		AccountID: cloudflare.F(p.accountID),
	})
	if err != nil {
		errStr := err.Error()
		if strings.Contains(errStr, cfScriptNotFoundCode) || strings.Contains(strings.ToLower(errStr), "not found") {
			res.Status = resourceStatusNotDeployed
		}

		return
	}

	if len(list.Deployments) == 0 {
		return
	}

	latest := &list.Deployments[0]
	res.DeploymentTime = latest.CreatedOn

	res.Status = resourceStatusOnline
	if len(latest.Versions) > 0 {
		res.ActiveVersion = pickActiveVersion(latest.Versions)
	}
}

// parseDeployMessage returns the commit and asset version prefix a deploy
// message records, lower-cased, or "" for each that is missing.
func parseDeployMessage(msg string) (commit, assets string) {
	for field := range strings.FieldsSeq(strings.ToLower(msg)) {
		switch {
		case strings.HasPrefix(field, deployMessageCommit):
			commit = strings.TrimPrefix(field, deployMessageCommit)
		case strings.HasPrefix(field, deployMessageAssets):
			assets = strings.TrimPrefix(field, deployMessageAssets)
		default:
		}
	}

	return commit, assets
}

// rollbackTargetAssets returns the asset version prefix recorded on the
// deploy that made versionID live, or "" when no deploy recorded one.
func rollbackTargetAssets(deployments []workers.Deployment, versionID string) string {
	for i := range deployments {
		if len(deployments[i].Versions) == 0 || pickActiveVersion(deployments[i].Versions) != versionID {
			continue
		}

		if _, assets := parseDeployMessage(deployments[i].Annotations.WorkersMessage); assets != "" {
			return assets
		}
	}

	return ""
}

// checkRollbackAssets refuses a rollback to a version whose R2 release was
// pruned (only the latest r2ReleasesRetained builds are kept): the Worker
// would run, but its prerendered pages would be gone. When the release can't
// be checked (an older deploy that didn't record it, no R2 access) it warns
// and lets the rollback go ahead.
func (p *CloudflareProvider) checkRollbackAssets(
	ctx context.Context, cfg *config.NextDeployConfig, deployments []workers.Deployment, versionID string,
) error {
	const unverified = "Rollback: cannot confirm the build assets of version %s are still in R2 (%s); " +
		"only the latest %d builds are kept, so an older version may serve missing pages"

	assets := rollbackTargetAssets(deployments, versionID)
	if assets == "" {
		p.log.Warn(unverified, versionID, "its deploy did not record them", r2ReleasesRetained)

		return nil
	}

	bucket := p.getBucketName(cfg)

	err := p.ensureR2Client(ctx, bucket)
	if err != nil {
		p.log.Warn(unverified, versionID, err.Error(), r2ReleasesRetained)

		return nil
	}

	retained := p.readR2ReleaseIndex(ctx, bucket)
	if len(retained) == 0 {
		p.log.Warn(unverified, versionID, "no release index", r2ReleasesRetained)

		return nil
	}

	for _, release := range retained {
		if strings.HasPrefix(release, assets) {
			return nil
		}
	}

	return fmt.Errorf("%w: version %s serves release %s, and R2 keeps only the latest %d builds. "+
		"Redeploy that commit instead", errCFRollbackAssetsPruned, versionID, assets, r2ReleasesRetained)
}
