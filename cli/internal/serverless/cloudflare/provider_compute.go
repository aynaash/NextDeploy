package cloudflare

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/cloudflare/cloudflare-go/v6"
	"github.com/cloudflare/cloudflare-go/v6/workers"

	"github.com/aynaash/nextdeploy/v3/cli/internal/serverless/cloudflare/adapter"
	"github.com/aynaash/nextdeploy/v3/cli/internal/serverless/core"
	"github.com/aynaash/nextdeploy/v3/internal/packaging"
	"github.com/aynaash/nextdeploy/v3/shared"
	"github.com/aynaash/nextdeploy/v3/shared/config"
	"github.com/aynaash/nextdeploy/v3/shared/nextcore"
)

const (
	// deployHashTagPrefix marks Worker tags managed by nextdeploy. Anything
	// with this prefix is owned by us; anything without is left alone so user
	// tags set via dashboard / wrangler survive.
	deployHashTagPrefix = "nextdeploy-deploy-hash:"

	// workerBundleEntryName is the module name of the uploaded Worker bundle.
	workerBundleEntryName = "worker.mjs"

	// providerFullTrafficPercent is a deployment version serving all traffic.
	providerFullTrafficPercent = 100.0

	// canaryPercentCeiling is the exclusive upper bound of a canary split.
	canaryPercentCeiling = 100

	// deployHashLogPrefixLen is how much of a deploy hash is logged.
	deployHashLogPrefixLen = 12

	// progressBytesPerKB converts byte counts to KB for logs and reports.
	progressBytesPerKB = 1024

	// progressPercentScale turns a ratio into a percentage.
	progressPercentScale = 100
)

var (
	errCFCommitPrefixRequired   = errors.New("commit prefix is required")
	errCFNoDeploymentForCommit  = errors.New("no Cloudflare Worker deployment found for commit")
	errCFSecretWipeRefused      = errors.New("refusing to upload a Worker that would delete live secrets")
	errCFSecretGuardUnavailable = errors.New("could not list the live Worker secrets, so an upload " +
		"might strip them; fix the API access or set serverless.cloudflare.allow_secret_wipe: true to override")
)

// workerBundleArtifact is a built Worker bundle plus what the upload needs.
type workerBundleArtifact struct {
	path      string
	sum       [sha256.Size]byte
	size      int64
	wasmPaths []string
}

// skipComputeForStaticExport handles a static-export build, which has no
// server runtime: staged secrets are dropped with a warning.
func (p *CloudflareProvider) skipComputeForStaticExport() {
	if len(p.pendingSecrets) > 0 {
		p.log.Warn("Static-export build has no server runtime — %d staged secret(s) "+
			"will NOT be deployed. Move runtime logic to SSR, or drop them from config.",
			len(p.pendingSecrets))
		p.pendingSecrets = nil
	}

	p.log.Info("Static-export build detected; skipping Worker deploy.")
}

// buildWorkerBundleArtifact runs the adapter and fingerprints its output.
func (p *CloudflareProvider) buildWorkerBundleArtifact(
	ctx context.Context,
	standaloneDir string,
	cfg *config.NextDeployConfig,
	meta *nextcore.NextCorePayload,
) (workerBundleArtifact, error) {
	bundlePath, err := adapter.BuildWorkerBundle(ctx, standaloneDir, meta, cfg, p.log)
	if err != nil {
		return workerBundleArtifact{}, fmt.Errorf("worker bundle build failed: %w", err)
	}

	p.stubSmokePaths = adapter.StubRouteSmokePaths(bundlePath)

	return p.fingerprintWorkerBundle(bundlePath)
}

// fingerprintWorkerBundle streams the bundle through SHA-256 — never reading
// the (multi-MB, esbuild-bundled) worker.mjs into memory — and records its
// raw/gzip sizes for the deployment report.
func (p *CloudflareProvider) fingerprintWorkerBundle(bundlePath string) (workerBundleArtifact, error) {
	bundleSum, err := sha256OfFile(bundlePath)
	if err != nil {
		return workerBundleArtifact{}, fmt.Errorf("failed to fingerprint worker bundle: %w", err)
	}

	bundleInfo, err := os.Stat(bundlePath)
	if err != nil {
		return workerBundleArtifact{}, fmt.Errorf("failed to stat worker bundle: %w", err)
	}

	p.bundleSizeKB, p.bundleGzipKB = measureBundleSizes(bundlePath)

	return workerBundleArtifact{
		path:      bundlePath,
		sum:       bundleSum,
		size:      bundleInfo.Size(),
		wasmPaths: nil,
	}, nil
}

// companionWasmPaths returns the .wasm modules next to the bundle when the
// cloudflare.bundle.wasm_modules opt-in is set.
func companionWasmPaths(cfBlock *config.CloudflareConfig, bundlePath string) []string {
	if cfBlock == nil || cfBlock.Bundle == nil || !cfBlock.Bundle.WasmModules {
		return nil
	}

	return discoverCompanionWasmFiles(filepath.Dir(bundlePath))
}

// guardAgainstSecretWipe refuses an upload that would strip live secrets.
// A Worker upload is replace-not-merge: if the incoming set omits a secret
// currently live on the Worker, abort unless the operator opted into a wipe.
// GetSecrets lists live names (CF never returns values). The guard fails
// closed: only a 404 (the Worker does not exist yet, so nothing can be
// wiped) lets the upload go ahead without the list. Any other failure (a
// 5xx, a token without Workers Scripts read, a network error) refuses,
// because proceeding blind is exactly the wipe the guard exists to stop.
func (p *CloudflareProvider) guardAgainstSecretWipe(
	ctx context.Context,
	appName string,
	cfBlock *config.CloudflareConfig,
) error {
	if cfBlock != nil && cfBlock.AllowSecretWipe {
		return nil
	}

	live, listErr := p.GetSecrets(ctx, appName)
	if isCFNotFound(listErr) {
		p.log.Info("No live Worker for %s yet: no secrets to protect", appName)

		return nil
	}

	if listErr != nil {
		return fmt.Errorf("%w: %w", errCFSecretGuardUnavailable, listErr)
	}

	return refuseSecretWipe(p.pendingSecrets, live)
}

// prepareScriptMetadata builds the upload metadata and the deploy hash. The
// hash is taken before the commit annotation is added, so redeploying the
// same build from a new commit is still recognized as unchanged.
func (p *CloudflareProvider) prepareScriptMetadata(
	ctx context.Context,
	cfBlock *config.CloudflareConfig,
	bucketName string,
	bundleSum [sha256.Size]byte,
	meta *nextcore.NextCorePayload,
) (scriptMeta workers.ScriptUpdateParamsMetadata, deployHash string, err error) {
	// Resolve ref: bindings — try the in-memory provisioned map first, then
	// fall back to the encrypted cf-state manifest. This lets `ship --no-provision`
	// (the CI path: apply in one process, ship in another) resolve refs without
	// re-running ProvisionResources.
	resolve := p.refResolverWithFallback(ctx)

	scriptMeta, err = buildScriptMetadata(cfBlock, bucketName, resolve, p.pendingSecrets)
	if err != nil {
		return scriptMeta, "", fmt.Errorf("build script metadata: %w", err)
	}

	err = p.attachPendingAssets(&scriptMeta, cfBlock)
	if err != nil {
		return scriptMeta, "", err
	}

	if len(p.pendingSecrets) > 0 {
		p.log.Info("Folding %d secret_text bindings into Worker upload", len(p.pendingSecrets))
	}

	deployHash = computeDeployHash(bundleSum, &scriptMeta, p.pendingSecrets)
	annotateScriptCommit(&scriptMeta, meta)

	return scriptMeta, deployHash, nil
}

// attachPendingAssets folds the Workers Static Assets completion token from
// DeployStatic into the script metadata, consuming it, and adds the assets
// binding typegen declares. Without a token (no workers_assets upload) the
// metadata is left alone.
func (p *CloudflareProvider) attachPendingAssets(
	scriptMeta *workers.ScriptUpdateParamsMetadata,
	cfBlock *config.CloudflareConfig,
) error {
	if p.assetsCompletionJWT == "" {
		return nil
	}

	var assetsCfg *config.CFStaticAssets
	if cfBlock != nil {
		assetsCfg = cfBlock.StaticAssets
	}

	bindings := append(slices.Clone(scriptMeta.Bindings.Value), workersAssetsBinding(assetsCfg))

	err := checkDuplicateWorkerBindingNames(bindings)
	if err != nil {
		return fmt.Errorf("static_assets.binding: %w", err)
	}

	scriptMeta.Bindings = cloudflare.F(bindings)
	scriptMeta.Assets = cloudflare.F(buildWorkersAssetsMetadata(p.assetsCompletionJWT, assetsCfg, p.assetsBasePath))
	p.assetsCompletionJWT = ""

	return nil
}

// annotateScriptCommit stamps the git commit on the deployment so rollback
// --to <commit> can find it, and the R2 release (asset version) the Worker
// serves so rollback can refuse a version whose release was pruned.
func annotateScriptCommit(scriptMeta *workers.ScriptUpdateParamsMetadata, meta *nextcore.NextCorePayload) {
	if meta == nil || (meta.GitCommit == "" && meta.AssetVersion == "") {
		return
	}

	var fields []string
	if meta.GitCommit != "" {
		fields = append(fields, deployMessageCommit+meta.GitCommit)
	}

	if meta.AssetVersion != "" {
		// A prefix: Cloudflare caps the message at 100 characters.
		fields = append(fields, deployMessageAssets+meta.AssetVersion[:min(deployMessageAssetsLen, len(meta.AssetVersion))])
	}

	annotations := workers.ScriptUpdateParamsMetadataAnnotations{
		WorkersMessage: cloudflare.F(strings.Join(fields, " ")),
	}
	if meta.GitCommit != "" {
		annotations.WorkersTag = cloudflare.F(meta.GitCommit)
	}

	scriptMeta.Annotations = cloudflare.F(annotations)
}

// rolloutWorker ships the bundle as a canary split when requested, and
// otherwise as a full upload unless the live Worker already runs this hash.
func (p *CloudflareProvider) rolloutWorker(
	ctx context.Context,
	workerName string,
	bundle *workerBundleArtifact,
	scriptMeta *workers.ScriptUpdateParamsMetadata,
	deployHash string,
) error {
	if p.canaryPercent > 0 && p.canaryPercent < canaryPercentCeiling {
		fallback, err := p.deployCanaryVersion(ctx, workerName, bundle.path, bundle.wasmPaths,
			scriptMeta, p.canaryPercent)
		if err != nil {
			return err
		}

		if !fallback {
			p.pendingSecrets = nil

			return nil
		}
	}

	if p.workerAlreadyAtHash(ctx, workerName, deployHash) {
		p.log.Info("Worker bundle and bindings unchanged (hash %s) — skipping upload",
			deployHash[:deployHashLogPrefixLen])
		// Still drop the secret stash even on skip — the deployed worker
		// already carries them, and keeping pendingSecrets around would
		// fold them again on the next call.
		p.pendingSecrets = nil

		return nil
	}

	err := p.uploadWorkerScript(ctx, workerName, bundle, scriptMeta)
	if err != nil {
		return err
	}

	p.log.Info("Worker deployed: %s", workerName)
	// Stamp the deployed hash on the worker so the next deploy can
	// compare without re-uploading.
	tagErr := p.tagWorkerDeployHash(ctx, workerName, deployHash)
	if tagErr != nil {
		// Non-fatal: failure here just means next deploy can't skip,
		// it has to re-upload. The deploy itself succeeded.
		p.log.Warn("Failed to stamp deploy-hash tag (non-fatal — next deploy won't be able to skip): %v", tagErr)
	}

	p.pendingSecrets = nil

	return nil
}

// uploadWorkerScript streams the bundle (and any companion wasm modules) to
// Workers.Scripts.Update. The bundle is wrapped with a progress tracker so the
// operator sees live byte-counts during the multipart upload — without it the
// CLI looks hung, and we've watched 3MB Worker uploads run for several minutes
// on residential connections.
func (p *CloudflareProvider) uploadWorkerScript(
	ctx context.Context,
	workerName string,
	bundle *workerBundleArtifact,
	scriptMeta *workers.ScriptUpdateParamsMetadata,
) (err error) {
	bundleFile, err := os.Open(bundle.path) // #nosec G304 — packager output path
	if err != nil {
		return fmt.Errorf("failed to open worker bundle: %w", err)
	}
	defer func() { err = joinProviderCloseErr(err, bundleFile, bundle.path) }()

	tracked := newProgressReader(bundleFile, bundle.size, p.log, "worker upload")
	files := []io.Reader{newNamedFile(tracked, workerBundleEntryName, "application/javascript+module")}

	wasmFiles, err := openCompanionWasmFiles(bundle.wasmPaths)
	defer func() {
		closeErr := closeCompanionWasmFiles(wasmFiles)
		if closeErr != nil {
			err = errors.Join(err, closeErr)
		}
	}()

	if err != nil {
		return err
	}

	for i, wasmFile := range wasmFiles {
		files = append(files, newNamedFile(wasmFile, filepath.Base(bundle.wasmPaths[i]), "application/wasm"))
	}

	params := workers.ScriptUpdateParams{
		AccountID: cloudflare.F(p.accountID),
		Metadata:  cloudflare.F(*scriptMeta),
		Files:     cloudflare.F(files),
	}

	_, err = p.uploadClient().Workers.Scripts.Update(ctx, workerName, params)
	if err != nil {
		return fmt.Errorf("worker upload failed: %w", err)
	}

	return nil
}

// openCompanionWasmFiles opens each wasm module in order. On failure it
// returns the files opened so far alongside the error so they can be closed.
func openCompanionWasmFiles(paths []string) ([]*os.File, error) {
	opened := make([]*os.File, 0, len(paths))

	for _, wasmPath := range paths {
		wasmFile, err := os.Open(wasmPath) // #nosec G304 — build output
		if err != nil {
			return opened, fmt.Errorf("open companion wasm module %s: %w", wasmPath, err)
		}

		opened = append(opened, wasmFile)
	}

	return opened, nil
}

// closeCompanionWasmFiles closes every opened wasm module, joining failures.
func closeCompanionWasmFiles(files []*os.File) error {
	var closeErrs []error

	for _, wasmFile := range files {
		closeErr := wasmFile.Close()
		if closeErr != nil {
			closeErrs = append(closeErrs, fmt.Errorf("close %s: %w", wasmFile.Name(), closeErr))
		}
	}

	return errors.Join(closeErrs...)
}

// finishComputeDeploy runs the post-upload reconciliation: release
// bookkeeping, subdomain flags, triggers, queue consumers, workflows, state
// persistence and edge routes.
func (p *CloudflareProvider) finishComputeDeploy(
	ctx context.Context,
	workerName string,
	cfg *config.NextDeployConfig,
	cfBlock *config.CloudflareConfig,
) error {
	// The new Worker (full upload, canary, or unchanged) now serves this asset
	// version, so it's safe to record it and prune old releases.
	p.commitPendingRelease(ctx)

	p.reconcileWorkerSubdomain(ctx, workerName, cfBlock)

	err := p.applyWorkerTriggers(ctx, workerName, cfBlock)
	if err != nil {
		return err
	}

	err = p.wireQueueConsumers(ctx, workerName, cfBlock)
	if err != nil {
		return err
	}

	p.consumersWired = true
	p.reconcileRemovedQueueConsumers(ctx, workerName, cfBlock)

	err = p.reconcileWorkflows(ctx, workerName, cfBlock)
	if err != nil {
		return err
	}

	if p.provisioned != nil {
		persistErr := p.persistResourceState(ctx, cfg)
		if persistErr != nil {
			p.log.Warn("Failed to persist post-deploy resource state (non-fatal): %v", persistErr)
		}
	}

	p.attachEdgeRoutes(ctx, workerName, cfg, cfBlock)

	return nil
}

// computeDeployHash returns a hex SHA-256 over everything that would
// change the running Worker: the bundle digest (bundleSum, computed by the
// caller — streamed from disk in prod so the worker.mjs is never buffered
// whole into memory), the binding metadata, and the secret values. If any of
// these change, the hash changes; if the hash matches the deployed one,
// re-uploading is a no-op and we skip.
//
// The metadata hash uses the SDK's JSON marshaling — same bytes the SDK
// would send to /scripts/{name}, modulo field ordering which Stainless
// emits deterministically. Secrets are hashed separately so the secret
// values don't end up in the metadata JSON before we hash it (they're
// already in scriptMeta as secret_text bindings, but we double-hash them
// to make the dependency explicit and keep tests deterministic).
func computeDeployHash(bundleSum [32]byte, meta *workers.ScriptUpdateParamsMetadata, secrets map[string]string) string {
	hasher := sha256.New()
	hasher.Write([]byte("nextdeploy-deploy-hash/v1\n"))

	hasher.Write([]byte("bundle="))
	hasher.Write([]byte(hex.EncodeToString(bundleSum[:])))
	hasher.Write([]byte{'\n'})

	metaJSON, err := meta.MarshalJSON()
	if err == nil {
		metaSum := sha256.Sum256(metaJSON)

		hasher.Write([]byte("meta="))
		hasher.Write([]byte(hex.EncodeToString(metaSum[:])))
		hasher.Write([]byte{'\n'})
	}

	hasher.Write([]byte("secrets=\n"))

	for _, k := range sortedKeys(secrets) {
		hasher.Write([]byte(k))
		hasher.Write([]byte{'='})

		valSum := sha256.Sum256([]byte(secrets[k]))
		hasher.Write([]byte(hex.EncodeToString(valSum[:])))
		hasher.Write([]byte{'\n'})
	}

	return hex.EncodeToString(hasher.Sum(nil))
}

// workerAlreadyAtHash returns true when the named Worker's tags include
// `nextdeploy-deploy-hash:<hash>` AND all traffic goes to a single version.
// The tag is written only by a full upload; a split (canary) deployment means
// the live state no longer matches it. Returns false on any read error
// (script doesn't exist yet, permission issue, etc.) — safer to upload
// when in doubt than to skip and serve stale code.
func (p *CloudflareProvider) workerAlreadyAtHash(ctx context.Context, workerName, hash string) bool {
	settings, err := p.cf.Workers.Scripts.Settings.Get(ctx, workerName, workers.ScriptSettingGetParams{
		AccountID: cloudflare.F(p.accountID),
	})
	if err != nil || settings == nil {
		return false
	}

	if !slices.Contains(settings.Tags, deployHashTagPrefix+hash) {
		return false
	}

	list, err := p.cf.Workers.Scripts.Deployments.List(ctx, workerName, workers.ScriptDeploymentListParams{
		AccountID: cloudflare.F(p.accountID),
	})
	if err != nil || list == nil || len(list.Deployments) == 0 {
		return false
	}

	live := list.Deployments[0].Versions

	return len(live) == 1 && live[0].Percentage >= providerFullTrafficPercent
}

// tagWorkerDeployHash writes our deploy-hash tag onto the Worker,
// preserving any user tags. Called after a successful upload so the next
// deploy can skip when nothing relevant changed.
func (p *CloudflareProvider) tagWorkerDeployHash(ctx context.Context, workerName, hash string) error {
	return p.setDeployHashTag(ctx, workerName, hash)
}

// invalidateDeployHash removes the deploy-hash tag after an operation that
// changes the live version without a full upload (canary, promote, rollback).
// Otherwise re-shipping the build the tag describes would be skipped as
// "unchanged" while a different version keeps serving.
func (p *CloudflareProvider) invalidateDeployHash(ctx context.Context, workerName, reason string) {
	err := p.setDeployHashTag(ctx, workerName, "")
	if err != nil {
		p.log.Warn("%s: could not clear the deploy-hash tag on %s (%v). "+
			"The next `ship` of an unchanged build may be skipped; "+
			"pass a code or config change, or re-run after fixing permissions.", reason, workerName, err)
	}
}

// setDeployHashTag replaces any `nextdeploy-deploy-hash:` tag on the Worker
// with one for hash, or removes it when hash is empty. User tags are kept.
func (p *CloudflareProvider) setDeployHashTag(ctx context.Context, workerName, hash string) error {
	current, err := p.cf.Workers.Scripts.Settings.Get(ctx, workerName, workers.ScriptSettingGetParams{
		AccountID: cloudflare.F(p.accountID),
	})
	if err != nil {
		return fmt.Errorf("read script settings: %w", err)
	}

	tags := make([]string, 0, len(current.Tags)+1)
	for _, t := range current.Tags {
		if !strings.HasPrefix(t, deployHashTagPrefix) {
			tags = append(tags, t)
		}
	}

	if hash != "" {
		tags = append(tags, deployHashTagPrefix+hash)
	}

	_, err = p.cf.Workers.Scripts.Settings.Edit(ctx, workerName, workers.ScriptSettingEditParams{
		AccountID: cloudflare.F(p.accountID),
		ScriptSetting: workers.ScriptSettingParam{
			Tags: cloudflare.F(tags),
		},
	})
	if err != nil {
		return fmt.Errorf("write script settings: %w", err)
	}

	return nil
}

// resolveStandaloneDir returns a path the Cloudflare adapter can read the
// raw Next.js standalone tree from, plus a cleanup closure.
//
// Preferred path: pkg.StandaloneTarPath is the target-agnostic artifact the
// packager produces — extract it to a temp dir so we work from a pristine
// copy and can't accidentally pollute the user's .next/standalone (the
// adapter writes _nextdeploy_worker.mjs into it). Fallback: the live
// standalone directory on disk, which is what older builds and non-Package
// callers hand us.
func resolveStandaloneDir(
	pkg *packaging.PackageResult,
	meta *nextcore.NextCorePayload,
	log *shared.Logger,
) (dir string, cleanup func(), err error) {
	if pkg != nil && pkg.StandaloneTarPath != "" {
		return extractStandaloneTarball(pkg, log)
	}

	return liveStandaloneDir(meta, log)
}

// extractStandaloneTarball unpacks pkg.StandaloneTarPath into a fresh temp
// dir, strips macOS metadata files, and returns a cleanup that removes it.
func extractStandaloneTarball(
	pkg *packaging.PackageResult,
	log *shared.Logger,
) (dir string, cleanup func(), err error) {
	noop := func() {}

	tmp, err := os.MkdirTemp("", "nextdeploy-cf-standalone-*")
	if err != nil {
		return "", noop, fmt.Errorf("create temp dir for standalone extract: %w", err)
	}

	cleanup = func() { removeStandaloneTemp(tmp, log) }

	err = shared.ExtractTarGz(pkg.StandaloneTarPath, tmp)
	if err != nil {
		cleanup()

		return "", noop, fmt.Errorf("extract %s: %w", pkg.StandaloneTarPath, err)
	}

	removeAppleMetadataFiles(tmp, log)
	log.Debug("Extracted standalone tarball to %s (%d bytes)", tmp, pkg.StandaloneTarSize)

	return tmp, cleanup, nil
}

// liveStandaloneDir points at <cwd>/<distDir>/standalone for builds that did
// not produce a standalone tarball.
func liveStandaloneDir(meta *nextcore.NextCorePayload, log *shared.Logger) (dir string, cleanup func(), err error) {
	noop := func() {}

	projectDir, err := os.Getwd()
	if err != nil {
		return "", noop, fmt.Errorf("get project dir: %w", err)
	}

	distDir := defaultDistDir
	if meta != nil {
		distDir = buildDistDir(meta)
	}

	standaloneDir := filepath.Join(projectDir, distDir, "standalone")
	log.Debug("Using live standalone dir: %s (no tarball in PackageResult)", standaloneDir)

	return standaloneDir, noop, nil
}

// removeStandaloneTemp deletes an extracted standalone tree. Failure only
// leaves a temp dir behind, so it is logged rather than returned.
func removeStandaloneTemp(dir string, log *shared.Logger) {
	err := os.RemoveAll(dir)
	if err != nil {
		log.Debug("Could not remove temp standalone dir %s: %v", dir, err)
	}
}

// isAppleMetadataFile reports AppleDouble (._*) and .DS_Store files that tar
// archives built on macOS carry and the Worker bundle must not include.
func isAppleMetadataFile(name string) bool {
	return strings.HasPrefix(name, "._") || name == ".DS_Store"
}

// removeAppleMetadataFiles deletes macOS metadata files under dir. It walks
// and removes through an os.Root so a symlink planted in the extracted tree
// cannot redirect a removal outside dir. Best-effort: failures are logged.
func removeAppleMetadataFiles(dir string, log *shared.Logger) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		log.Debug("Could not open %s to strip macOS metadata files: %v", dir, err)

		return
	}

	defer func() {
		closeErr := root.Close()
		if closeErr != nil {
			log.Debug("Closing %s: %v", dir, closeErr)
		}
	}()

	walkErr := fs.WalkDir(root.FS(), ".", func(path string, entry fs.DirEntry, entryErr error) error {
		if entryErr == nil && !entry.IsDir() && isAppleMetadataFile(entry.Name()) {
			removeErr := root.Remove(path)
			if removeErr != nil {
				log.Debug("Could not remove %s: %v", path, removeErr)
			}
		}

		return nil
	})
	if walkErr != nil {
		log.Debug("Walking %s for macOS metadata files: %v", dir, walkErr)
	}
}

// applyWorkerTriggers applies cron schedules declared under the cloudflare
// block. Nil means "leave whatever's in the dashboard alone".
func (p *CloudflareProvider) applyWorkerTriggers(
	ctx context.Context,
	workerName string,
	cfBlock *config.CloudflareConfig,
) error {
	if cfBlock == nil || cfBlock.Triggers == nil {
		return nil
	}

	err := p.applyCronTriggers(ctx, workerName, cfBlock.Triggers.Crons)
	if err != nil {
		return fmt.Errorf("apply cron triggers: %w", err)
	}

	return nil
}

func findDeploymentByCommit(deployments []workers.Deployment, commitPrefix string) (*workers.Deployment, error) {
	prefix := strings.ToLower(strings.TrimSpace(commitPrefix))
	if prefix == "" {
		return nil, errCFCommitPrefixRequired
	}

	for i := range deployments {
		sha, _ := parseDeployMessage(deployments[i].Annotations.WorkersMessage)
		if sha != "" && strings.HasPrefix(sha, prefix) {
			return &deployments[i], nil
		}
	}

	return nil, fmt.Errorf("%w %q", errCFNoDeploymentForCommit, commitPrefix)
}

// wireQueueConsumers attaches each declared queue consumer to the worker.
// Producer queues themselves are created by ProvisionResources; consumers
// connect them to the script.
func (p *CloudflareProvider) wireQueueConsumers(
	ctx context.Context,
	workerName string,
	cfBlock *config.CloudflareConfig,
) error {
	if cfBlock == nil || cfBlock.Bindings == nil || cfBlock.Bindings.Queues == nil {
		return nil
	}

	for _, c := range cfBlock.Bindings.Queues.Consumers {
		err := p.ensureQueueConsumer(ctx, workerName, c)
		if err != nil {
			return fmt.Errorf("wire queue consumer for %q: %w", c.Queue, err)
		}
	}

	return nil
}

// applyCronTriggers replaces the worker's full cron schedule with the given
// list. The CF Schedules.Update endpoint is not additive — it overwrites.
// An empty list intentionally clears all crons (this is opt-in: caller must
// have already determined the user explicitly wants schedule management).
func (p *CloudflareProvider) applyCronTriggers(ctx context.Context, workerName string, crons []string) error {
	body := make([]workers.ScriptScheduleUpdateParamsBody, len(crons))
	for i, cron := range crons {
		body[i] = workers.ScriptScheduleUpdateParamsBody{
			Cron: cloudflare.F(cron),
		}
	}

	_, err := p.cf.Workers.Scripts.Schedules.Update(ctx, workerName, workers.ScriptScheduleUpdateParams{
		AccountID: cloudflare.F(p.accountID),
		Body:      body,
	})
	if err != nil {
		return fmt.Errorf("update schedules for %s: %w", workerName, err)
	}

	if len(crons) == 0 {
		p.log.Info("Cleared cron triggers for worker %s", workerName)
	} else {
		p.log.Info("Applied %d cron trigger(s) to worker %s", len(crons), workerName)
	}

	return nil
}

// refuseSecretWipe guards against a Worker upload that would strip live
// secrets. CF uploads are replace-not-merge: uploading `pending` as the full
// secret_text set removes any live secret whose name it omits. If pending drops
// names the live Worker still has, this returns a fatal error naming the
// at-risk secrets. No live secrets makes it a no-op. GetSecrets returns
// map[name]"[secret]" — only the keys matter here. The operator's
// allow_secret_wipe override is handled by guardAgainstSecretWipe, which
// skips this check entirely.
func refuseSecretWipe(pending, live map[string]string) error {
	if len(live) == 0 {
		return nil
	}

	var heldBack, gone []string

	for name := range live {
		if _, keep := pending[name]; keep {
			continue
		}

		if core.DefaultExcluded(name) {
			heldBack = append(heldBack, name)
		} else {
			gone = append(gone, name)
		}
	}

	if len(heldBack)+len(gone) == 0 {
		return nil
	}

	slices.Sort(heldBack)
	slices.Sort(gone)

	return fmt.Errorf("%w: %s", errCFSecretWipeRefused, secretWipeAdvice(heldBack, gone))
}

// secretWipeAdvice explains why each live secret is missing and gives the
// safe fix first: the exact nextdeploy.yml lines that keep it. Deleting them
// on purpose comes last.
func secretWipeAdvice(heldBack, gone []string) string {
	var advice strings.Builder

	fmt.Fprintf(&advice, "%d live secret(s) are missing from this deploy, and an upload replaces the "+
		"whole set.", len(heldBack)+len(gone))

	if len(heldBack) > 0 {
		fmt.Fprintf(&advice, "\n\n%s: held back by the default deploy-credential exclude. To keep "+
			"pushing them, add to nextdeploy.yml:\n\n  secrets:\n    doppler:\n      include: [%s]\n\n"+
			"(Better still: give the app its own narrow token, and keep the deploy token in "+
			"`nextdeploy creds set`.)", strings.Join(heldBack, ", "), strings.Join(heldBack, ", "))
	}

	if len(gone) > 0 {
		fmt.Fprintf(&advice, "\n\n%s: not in this deploy's secrets. Add them back to Doppler or "+
			"secrets.files, or check secrets.doppler.exclude and secrets.doppler.only.", strings.Join(gone, ", "))
	}

	advice.WriteString("\n\nTo delete them on purpose, set serverless.cloudflare.allow_secret_wipe: true " +
		"for one deploy.")

	return advice.String()
}

func (p *CloudflareProvider) putWorkerSecret(ctx context.Context, workerName, key, value string) error {
	body := workers.ScriptSecretUpdateParamsBodyWorkersBindingKindSecretText{
		Name: cloudflare.F(key),
		Text: cloudflare.F(value),
		Type: cloudflare.F(workers.ScriptSecretUpdateParamsBodyWorkersBindingKindSecretTextTypeSecretText),
	}

	_, err := p.cf.Workers.Scripts.Secrets.Update(ctx, workerName, workers.ScriptSecretUpdateParams{
		AccountID: cloudflare.F(p.accountID),
		Body:      body,
	})
	if err != nil {
		return fmt.Errorf("put secret %s on %s: %w", key, workerName, err)
	}

	return nil
}

// reconcileWorkerSubdomain sets the Worker's *.workers.dev route via
// POST /accounts/:id/workers/scripts/:name/subdomain after upload.
//
// An unset `workers_dev` means enabled, as in wrangler. Cloudflare creates a
// Worker uploaded through the API with that route switched off, so skipping
// the call would leave a first deploy answering every request with error
// 1042 while the report still prints its workers.dev URL. `workers_dev:
// false` turns the route off. `preview_urls` is sent only when it is set.
func (p *CloudflareProvider) reconcileWorkerSubdomain(
	ctx context.Context,
	workerName string,
	cfBlock *config.CloudflareConfig,
) {
	enabled := true
	if cfBlock != nil && cfBlock.WorkersDev != nil {
		enabled = *cfBlock.WorkersDev
	}

	params := workers.ScriptSubdomainNewParams{
		AccountID: cloudflare.F(p.accountID),
		Enabled:   cloudflare.F(enabled),
	}
	if cfBlock != nil && cfBlock.PreviewURLs != nil {
		params.PreviewsEnabled = cloudflare.F(*cfBlock.PreviewURLs)
	}

	_, err := p.cf.Workers.Scripts.Subdomain.New(ctx, workerName, params)
	if err != nil {
		p.log.Warn("Failed to update workers.dev/preview_urls settings on %s (non-fatal): %v", workerName, err)

		return
	}

	p.log.Info("Worker subdomain updated: workers_dev=%v", enabled)
}

// bytesToKBRoundedUp converts a byte count to whole KB, rounding up.
func bytesToKBRoundedUp(n int64) int64 {
	return (n + progressBytesPerKB - 1) / progressBytesPerKB
}

func measureBundleSizes(path string) (rawKB, gzipKB int64) {
	file, err := os.Open(path) // #nosec G304 — build output
	if err != nil {
		return 0, 0
	}

	var gzBuf bytes.Buffer

	gzWriter := gzip.NewWriter(&gzBuf)
	written, copyErr := io.Copy(gzWriter, file)
	gzCloseErr := gzWriter.Close()
	fileCloseErr := file.Close()

	if copyErr != nil || gzCloseErr != nil || fileCloseErr != nil {
		return 0, 0
	}

	return bytesToKBRoundedUp(written), bytesToKBRoundedUp(int64(gzBuf.Len()))
}

func discoverCompanionWasmFiles(dir string) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}

	var out []string

	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(strings.ToLower(e.Name()), ".wasm") {
			out = append(out, filepath.Join(dir, e.Name()))
		}
	}

	return out
}

// progressReader wraps an io.Reader and logs cumulative bytes-read at
// regular intervals. Used to give the operator visibility into a
// long-running multipart upload that would otherwise look indistinguishable
// from a hung connection.
//
// Logging is throttled to one line per second + final summary, so a fast
// upload doesn't spam the terminal and a slow one doesn't go silent.
type progressReader struct {
	r       io.Reader
	total   int64
	read    int64
	lastLog time.Time
	log     *shared.Logger
	label   string
}

func newProgressReader(r io.Reader, total int64, log *shared.Logger, label string) *progressReader {
	return &progressReader{r: r, total: total, read: 0, log: log, label: label, lastLog: time.Now()}
}

func (pr *progressReader) Read(p []byte) (int, error) {
	bytesRead, err := pr.r.Read(p)

	pr.read += int64(bytesRead)
	if errors.Is(err, io.EOF) || time.Since(pr.lastLog) >= time.Second {
		pct := 0
		if pr.total > 0 {
			pct = int(pr.read * progressPercentScale / pr.total)
		}

		pr.log.Info("  %s: %d/%d KB (%d%%)", pr.label, pr.read/progressBytesPerKB, pr.total/progressBytesPerKB, pct)
		pr.lastLog = time.Now()
	}

	return bytesRead, err //nolint:wrapcheck // io.Reader contract: io.EOF must be returned unwrapped.
}

// namedFile is an io.Reader that the CF SDK's multipart marshaller can name.
// The SDK reflects on Filename() / ContentType() when assembling form parts.
type namedFile struct {
	io.Reader

	filename    string
	contentType string
}

func newNamedFile(r io.Reader, filename, contentType string) *namedFile {
	return &namedFile{Reader: r, filename: filename, contentType: contentType}
}

func (f *namedFile) Filename() string    { return f.filename }
func (f *namedFile) ContentType() string { return f.contentType }
