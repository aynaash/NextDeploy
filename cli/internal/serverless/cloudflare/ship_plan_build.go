package cloudflare

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"sync"

	"github.com/cloudflare/cloudflare-go/v6"
	"github.com/cloudflare/cloudflare-go/v6/r2"
	"github.com/cloudflare/cloudflare-go/v6/workers"

	"github.com/aynaash/nextdeploy/v3/cli/internal/serverless/core"
	"github.com/aynaash/nextdeploy/v3/internal/packaging"
	"github.com/aynaash/nextdeploy/v3/shared/config"
	"github.com/aynaash/nextdeploy/v3/shared/nextcore"
)

const (
	// shipPlanUploadKeysShown caps AssetPlan.Upload; UploadCount has them all.
	shipPlanUploadKeysShown = 50
	// shipPlanLiveScriptMaxBytes caps how much of the live script is read to
	// size it. Cloudflare's paid-plan limit is 10 MB compressed.
	shipPlanLiveScriptMaxBytes = 128 << 20
	// shipPlanPendingRef stands in for the id of a resource ship creates.
	shipPlanPendingRef = "created-on-ship"
)

// liveAssetSource tells a dry run which assets the bucket already holds
// with the same content, keyed by S3 key. The R2 sync reads a HEAD per key
// (r2HeadSource); a manifest of the last upload can answer instead by
// returning its own implementation from liveAssets.
type liveAssetSource interface {
	unchangedAssets(ctx context.Context, bucket string, assets []packaging.S3Asset) (map[string]bool, error)
}

// liveAssets returns where a dry run reads the bucket's current assets from.
func (p *CloudflareProvider) liveAssets() liveAssetSource { //nolint:ireturn // the seam a sync manifest plugs into.
	return r2HeadSource{provider: p}
}

// r2HeadSource compares each asset's MD5 with the object's ETag, the same
// check uploadToR2IfChanged makes before it skips a PUT, so the plan
// uploads exactly what ship uploads.
type r2HeadSource struct {
	provider *CloudflareProvider
}

func (src r2HeadSource) unchangedAssets(
	ctx context.Context, bucket string, assets []packaging.S3Asset,
) (map[string]bool, error) {
	var (
		resultsMu sync.Mutex
		group     sync.WaitGroup
		firstErr  error
	)

	unchanged := make(map[string]bool, len(assets))
	sem := make(chan struct{}, cfR2UploadConcurrency)

	for _, asset := range assets {
		sem <- struct{}{}

		group.Go(func() {
			defer func() { <-sem }()

			local, err := md5OfFile(asset.LocalPath)
			remote, found := "", false

			if err == nil {
				remote, found = src.provider.headR2ETag(ctx, bucket, asset.S3Key)
			}

			resultsMu.Lock()
			defer resultsMu.Unlock()

			if err != nil && firstErr == nil {
				firstErr = fmt.Errorf("hash %s: %w", asset.LocalPath, err)
			}

			unchanged[asset.S3Key] = found && remote == local
		})
	}

	group.Wait()

	if firstErr != nil {
		return nil, firstErr
	}

	return unchanged, nil
}

// unknownAssets is an asset plan whose live side wasn't read.
func unknownAssets(note string) core.AssetPlan {
	return core.AssetPlan{
		Release: "", Total: 0, UploadCount: 0, Unchanged: 0,
		Upload: []string{}, PruneReleases: []string{}, Known: false, Note: note,
	}
}

// planAssets works out which assets ship uploads to the R2 bucket and which
// old releases it prunes, the way deployStaticToR2 and commitPendingRelease
// do, reading the bucket only.
func (p *CloudflareProvider) planAssets(
	ctx context.Context, bucket string, pkg *packaging.PackageResult, meta *nextcore.NextCorePayload,
) core.AssetPlan {
	if pkg == nil {
		return unknownAssets("no packaged assets")
	}

	immutable, mutable := partitionAssets(workerAssets(pkg.S3Assets))

	mutable, err := p.versionMutableForRelease(mutable, meta)
	if err != nil {
		return unknownAssets(err.Error())
	}

	assets := slices.Concat(immutable, mutable)
	plan := unknownAssets("")
	plan.Total = len(assets)

	if meta != nil {
		plan.Release = meta.AssetVersion
	}

	note := p.assetBucketUnreadable(ctx, bucket)
	if note != "" {
		plan.Note = note
		setAssetUploads(&plan, assets, nil)
		// A bucket that doesn't exist yet is known: everything uploads.
		plan.Known = note == noteBucketCreated

		return plan
	}

	unchanged, err := p.liveAssets().unchangedAssets(ctx, bucket, assets)
	if err != nil {
		plan.Note = err.Error()

		return plan
	}

	setAssetUploads(&plan, assets, unchanged)
	plan.Known = true

	if plan.Release != "" {
		_, prune := nextR2ReleaseIndex(p.readR2ReleaseIndex(ctx, bucket), plan.Release, r2ReleasesRetained)
		plan.PruneReleases = append(plan.PruneReleases, prune...)
	}

	return plan
}

// noteBucketCreated is the asset note when the bucket doesn't exist yet.
const noteBucketCreated = "the bucket doesn't exist yet: ship creates it and uploads every asset"

// assetBucketUnreadable returns "" when the bucket's objects can be read,
// and otherwise why not: the bucket doesn't exist yet (noteBucketCreated),
// or reading it would need a write (minting R2 credentials).
func (p *CloudflareProvider) assetBucketUnreadable(ctx context.Context, bucket string) string {
	_, err := p.cf.R2.Buckets.Get(ctx, bucket, r2.BucketGetParams{
		AccountID: cloudflare.F(p.accountID),
	})
	if isCFNotFound(err) {
		return noteBucketCreated
	}

	if err != nil {
		return fmt.Sprintf("could not read the bucket: %v", err)
	}

	if p.r2s3 == nil && p.r2ParentKeyID != "" {
		return "R2_PARENT_ACCESS_KEY_ID is set: ship mints R2 credentials, which a dry run doesn't, " +
			"so the bucket's objects weren't compared"
	}

	err = p.ensureR2Client(ctx, bucket)
	if err != nil {
		return err.Error()
	}

	return ""
}

// setAssetUploads fills the upload counts and keys: every asset not marked
// unchanged is uploaded.
func setAssetUploads(plan *core.AssetPlan, assets []packaging.S3Asset, unchanged map[string]bool) {
	for _, asset := range assets {
		if unchanged[asset.S3Key] {
			plan.Unchanged++

			continue
		}

		plan.UploadCount++
		if len(plan.Upload) < shipPlanUploadKeysShown {
			plan.Upload = append(plan.Upload, asset.S3Key)
		}
	}
}

// buildPlanBundle builds the Worker bundle locally, the way DeployCompute
// does. The bundle file is removed again; its fingerprint is kept.
func (p *CloudflareProvider) buildPlanBundle(
	ctx context.Context, cfg *config.NextDeployConfig, input *ShipPlanInput,
) (*workerBundleArtifact, error) {
	standaloneDir, cleanup, err := resolveStandaloneDir(input.Package, input.Meta, p.log)
	if err != nil {
		return nil, err
	}
	defer cleanup()

	built, err := p.buildWorkerBundleArtifact(ctx, standaloneDir, cfg, input.Meta)
	if err != nil {
		return nil, err
	}

	return &built, nil
}

// compareBundle compares the built bundle with the live Worker: deploy hash
// and script size. It returns the upload's bindings for the binding diff,
// or nil when the upload metadata could not be built.
func (p *CloudflareProvider) compareBundle(
	ctx context.Context, cfg *config.NextDeployConfig, bundle *workerBundleArtifact,
	secrets map[string]string, out *core.BundlePlan,
) []liveBinding {
	out.Built = true
	out.SizeKB = bytesToKBRoundedUp(bundle.size)
	out.GzipKB = p.bundleGzipKB

	workerName := p.getWorkerName(cfg)
	out.LiveSizeKB, out.LiveKnown = p.liveScriptSizeKB(ctx, workerName)

	cfBlock := providerCloudflareBlock(cfg)

	scriptMeta, err := buildScriptMetadata(cfBlock, p.getBucketName(cfg), p.dryRunRefResolver(ctx), secrets)
	if err != nil {
		out.Note = fmt.Sprintf("could not build the upload's bindings: %v", err)

		return nil
	}

	out.DeployHash = computeDeployHash(bundle.sum, &scriptMeta, secrets)
	out.Unchanged = p.workerAlreadyAtHash(ctx, workerName, out.DeployHash)

	if staticAssetsUseWorkers(cfBlock) {
		out.Unchanged = false
		out.Note = "static_assets.mode workers_assets: ship also uploads the edge assets to Workers Static " +
			"Assets (deduplicated by hash), so the Worker is always uploaded"
	}

	return scriptBindings(&scriptMeta)
}

// scriptBindings reads the bindings (name and type) of upload metadata
// from its JSON, the bytes ship sends.
func scriptBindings(scriptMeta *workers.ScriptUpdateParamsMetadata) []liveBinding {
	var decoded liveBindingList

	data, err := scriptMeta.MarshalJSON()
	if err == nil {
		err = json.Unmarshal(data, &decoded)
	}

	if err != nil || decoded.Bindings == nil {
		return []liveBinding{}
	}

	return decoded.Bindings
}

// dryRunRefResolver resolves ref: bindings like a deploy, and stands in a
// placeholder for a resource that doesn't exist yet (ship creates it first).
func (p *CloudflareProvider) dryRunRefResolver(ctx context.Context) refResolver {
	resolve := p.refResolverWithFallback(ctx)

	return func(kind, name string) (string, bool) {
		id, ok := resolve(kind, name)
		if ok {
			return id, true
		}

		return shipPlanPendingRef, true
	}
}

// liveScriptSizeKB reads the live Worker's script and returns its size.
// ok is false when there is no live Worker or it can't be read.
func (p *CloudflareProvider) liveScriptSizeKB(ctx context.Context, workerName string) (sizeKB int64, ok bool) {
	resp, err := p.cf.Workers.Scripts.Content.Get(ctx, workerName, workers.ScriptContentGetParams{
		AccountID: cloudflare.F(p.accountID),
	})
	if err != nil || resp == nil {
		return 0, false
	}

	size, err := io.Copy(io.Discard, io.LimitReader(resp.Body, shipPlanLiveScriptMaxBytes))

	closeErr := resp.Body.Close()
	if err != nil || closeErr != nil {
		return 0, false
	}

	return bytesToKBRoundedUp(size), true
}

// planD1Migrations lists, per declared D1 database with a migrations dir,
// the migrations ship applies. A database that doesn't exist yet gets
// every file.
func (p *CloudflareProvider) planD1Migrations(
	ctx context.Context, cfg *config.NextDeployConfig, input *ShipPlanInput,
) []core.D1MigrationPlan {
	cfBlock := providerCloudflareBlock(cfg)
	if cfBlock == nil || cfBlock.Resources == nil {
		return []core.D1MigrationPlan{}
	}

	plans := []core.D1MigrationPlan{}

	for i := range cfBlock.Resources.D1 {
		decl := &cfBlock.Resources.D1[i]
		if decl.MigrationsDir == "" {
			continue
		}

		entry := p.planD1Database(ctx, decl)
		if !input.Provision {
			entry.Note = noteNoProvision + ": these are not applied"
		}

		plans = append(plans, entry)
	}

	return plans
}

// planD1Database lists the pending migrations of one database.
func (p *CloudflareProvider) planD1Database(ctx context.Context, decl *config.CFD1Resource) core.D1MigrationPlan {
	entry := core.D1MigrationPlan{Database: decl.Name, Pending: []string{}, Known: false, Note: ""}

	files, err := sortedMigrationFiles(decl.MigrationsDir)
	if err != nil {
		entry.Note = err.Error()

		return entry
	}

	dbID, err := p.findD1ID(ctx, decl.Name)
	if err != nil {
		entry.Note = fmt.Sprintf("could not look the database up: %v", err)

		return entry
	}

	applied := map[string]bool{}

	if dbID != "" {
		applied, err = p.queryAppliedMigrationsReadOnly(ctx, dbID)
		if err != nil {
			entry.Note = fmt.Sprintf("could not read the applied migrations: %v", err)

			return entry
		}
	}

	for _, file := range pendingMigrations(files, applied) {
		entry.Pending = append(entry.Pending, filepathBase(file))
	}

	entry.Known = true

	return entry
}
