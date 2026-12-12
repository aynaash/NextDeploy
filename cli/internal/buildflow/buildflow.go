// Package buildflow is the single entry point for "prepare a Next.js.
package buildflow

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/aynaash/nextdeploy/v2/cli/internal/cachehandler"
	"github.com/aynaash/nextdeploy/v2/internal/packaging"
	"github.com/aynaash/nextdeploy/v2/shared"
	"github.com/aynaash/nextdeploy/v2/shared/config"
	"github.com/aynaash/nextdeploy/v2/shared/nextbuild"
	"github.com/aynaash/nextdeploy/v2/shared/nextcompile"
	"github.com/aynaash/nextdeploy/v2/shared/nextcore"
	"github.com/aynaash/nextdeploy/v2/shared/releasepack"
)

const (
	targetVPS          = "vps"
	targetServerless   = "serverless"
	providerCloudflare = "cloudflare"
	engineLegacy       = "legacy"

	// projectRoot is where every build step runs: buildflow works on the
	// current working directory (see announceProjectDir).
	projectRoot      = "."
	standaloneSubdir = "standalone"
	// defaultDistDir is Next's distDir when next.config sets none.
	defaultDistDir = ".next"
	// buildIDFile is written at the root of the distDir by every successful
	// `next build`, whatever the output mode; the metadata step reads it too.
	buildIDFile    = "BUILD_ID"
	publicDir      = "public"
	metadataSource = ".nextdeploy/metadata.json"
	metadataFile   = "metadata.json"
	tarballName    = "app.tar.gz"

	// AWS Lambda's 250MB limit is the strictest of the three targets; the
	// audit warns at 200MB and flags 250MB regardless of target, so a
	// CF-bound build can still flag a future AWS switch as risky.
	lambdaBundleLimitMB = 250
	lambdaBundleWarnMB  = 200
)

var (
	errCfgRequired               = errors.New("buildflow: Cfg is required")
	errLogRequired               = errors.New("buildflow: Log is required")
	errServerlessNeedsStandalone = errors.New(
		"serverless deployments require 'output: \"standalone\"' in next.config — set it and rebuild")
	errServerActionsOnExport = errors.New(
		"server actions detected with OutputMode=export — change Next.js config to a runtime-enabled mode")
)

// Opts configures a single Run invocation.
type Opts struct {
	ProjectDir string
	Cfg        *config.NextDeployConfig
	Force      bool
	Log        *shared.Logger
}

// Result is the artifact set produced by a Run.
type Result struct {
	Payload nextcore.NextCorePayload
	// "serverless" or "vps". Resolved from Cfg + payload.
	EffectiveTarget string
	StandaloneDir   string

	// ReleaseDir / TarballPath are populated only on the VPS path —
	// the artifact `nextdeploy ship` uploads to the remote daemon.
	ReleaseDir  string
	TarballPath string

	// Skipped is true when the incremental check matched and no rebuild
	// was attempted. `nextdeploy build` treats this as "exit success";
	// ship treats it as "use the existing artifacts".
	Skipped bool

	// ActionsKeyPinned is true only when the build in .next was made with
	// the NEXT_SERVER_ACTIONS_ENCRYPTION_KEY set now. Ship calls the key
	// pinned only then.
	ActionsKeyPinned bool
}

// deps is the expensive or project-reading work Run delegates to other
// packages, gathered so tests can substitute fakes. File copies and the
// tarball stay real: tests run them inside a temp project directory.
type deps struct {
	validateBuildState func(cfg *config.NextDeployConfig) error
	generateMetadata   func() (nextcore.NextCorePayload, error)
	refreshMetadata    func() (nextcore.NextCorePayload, error)
	runNextBuild       func(ctx context.Context, opts nextbuild.Opts) error
	judgeNext          func(standaloneDir string) ([]string, error)
}

func defaultDeps() deps {
	return deps{
		validateBuildState: nextcore.ValidateBuildState,
		generateMetadata:   nextcore.GenerateMetadata,
		refreshMetadata:    nextcore.RefreshMetadata,
		runNextBuild:       nextbuild.Run,
		judgeNext:          nextcompile.JudgeInstalledNext,
	}
}

// Run executes the unified build flow:
//
//  1. Incremental skip (unless Force): if the git commit AND the config
//     fingerprint are unchanged, skip `next build` — but still regenerate
//     metadata and repackage the VPS artifact, so what ships always matches
//     the current config.
//  2. Generate metadata (nextcore.GenerateMetadata) — reads next.config
//     and the routes/prerender manifests.
//  3. Validate output mode + features against the resolved target.
//  4. Decide whether `next build` needs to run, and with which flags
//     (the legacy Cloudflare engine requires --webpack; the nextserver
//     engine, AWS and VPS take the user's default bundler).
//  5. For VPS: copy public/ + static/ + metadata.json into the release
//     directory and create app.tar.gz.
//  6. Audit the standalone tree — informational warnings for size.
func Run(ctx context.Context, opts Opts) (*Result, error) {
	dep := defaultDeps()

	return dep.run(ctx, opts)
}

func (d *deps) run(ctx context.Context, opts Opts) (*Result, error) {
	if opts.Cfg == nil {
		return nil, errCfgRequired
	}

	if opts.Log == nil {
		return nil, errLogRequired
	}

	err := announceProjectDir(opts.ProjectDir)
	if err != nil {
		return nil, err
	}

	res, skipped, err := d.incrementalSkip(opts)
	if err != nil {
		return nil, err
	}

	if !skipped {
		res, err = d.fullBuild(ctx, opts)
		if err != nil {
			return nil, err
		}
	}

	err = d.gateNextAdvisories(res, opts.Cfg, opts.Log)
	if err != nil {
		return nil, err
	}

	res.ActionsKeyPinned = builtWithPinnedKey(res.Payload.DistDir)

	return res, nil
}

// gateNextAdvisories applies the tiered CVE gate to the Next release a
// target that runs Next's own server will deploy (AWS Lambda, VPS), before
// anything leaves the machine: a remote code execution advisory refuses the
// build, any other hit or a version that cannot be judged prints a
// VULNERABLE banner. Cloudflare is judged inside nextcompile.Compile.
func (d *deps) gateNextAdvisories(res *Result, cfg *config.NextDeployConfig, log *shared.Logger) error {
	if res.EffectiveTarget == targetServerless && isCloudflare(cfg) {
		return nil
	}

	warnings, err := d.judgeNext(res.StandaloneDir)
	if err != nil {
		return fmt.Errorf("refusing to deploy to %s: %w", res.EffectiveTarget, err)
	}

	for _, warning := range warnings {
		log.Warn("%s", warning)
	}

	return nil
}

// announceProjectDir reports the working directory when ProjectDir is unset.
// Every step works relative to the current directory either way.
func announceProjectDir(projectDir string) error {
	if projectDir != "" {
		return nil
	}

	cwd, err := os.Getwd()
	if err != nil {
		return fmt.Errorf("get working directory: %w", err)
	}

	fmt.Printf("ProjectDir not set — using current working directory: %s\n", cwd)

	return nil
}

// skipAllowed reports whether the incremental check may run at all. A legacy
// Cloudflare engine sitting on Turbopack output must always rebuild.
func skipAllowed(opts Opts) bool {
	if opts.Force {
		return false
	}

	return !requiresLegacyWebpackRebuild(opts.Cfg) || !nextcompile.IsTurbopackTree(projectRoot, lastBuildDistDir())
}

// lastBuildDistDir is the distDir the previous build recorded in
// .nextdeploy/metadata.json, or "" (Next's default .next) when there is none.
// skipAllowed runs before metadata is regenerated, so this is the only
// distDir it can know; a custom one (next.config `distDir: 'build'`) made a
// Turbopack build look like Webpack when .next was assumed.
func lastBuildDistDir() string {
	payload, err := nextcore.LoadMetadata()
	if err != nil {
		return ""
	}

	return payload.DistDir
}

// incrementalSkip reuses the existing build when compile inputs are
// unchanged. It still refreshes metadata and, for VPS, repackages: skipping
// `next build` (expensive) is the point; skipping the repackage (cheap — a
// copy and a tar) is what shipped a tarball whose metadata.json predated the
// config edit. Leaving TarballPath empty also made `ship` fall back to
// whatever app.tar.gz happened to be on disk. The invariant: the artifact
// uploaded is always a function of the CURRENT config plus code.
func (d *deps) incrementalSkip(opts Opts) (res *Result, skipped bool, err error) {
	if !skipAllowed(opts) || !d.inputsUnchanged(opts.Cfg) {
		return nil, false, nil
	}

	// The commit and config say nothing about the Server Actions key.
	if !builtWithCurrentKey(lastBuildDistDir()) {
		logActionsKeyRebuild(opts.Log)

		return nil, false, nil
	}

	opts.Log.Info("Compile inputs unchanged — reusing build, refreshing artifact metadata.")

	payload, err := d.refreshMetadata()
	if err != nil {
		return nil, false, fmt.Errorf("regenerate metadata after incremental skip: %w", err)
	}

	res = newResult(&payload, opts.Cfg.ResolveTargetType(payload.Config.TargetType))
	res.Skipped = true

	if res.EffectiveTarget == targetVPS {
		err = attachVPSArtifact(res, releaseOptsFor(opts.Cfg), opts.Log)
		if err != nil {
			return nil, false, fmt.Errorf("repackage on incremental skip: %w", err)
		}
	}

	return res, true, nil
}

// inputsUnchanged reports whether the git commit and config fingerprint
// match the last build. Any validation failure just means "rebuild".
func (d *deps) inputsUnchanged(cfg *config.NextDeployConfig) bool {
	return d.validateBuildState(cfg) == nil
}

func (d *deps) fullBuild(ctx context.Context, opts Opts) (*Result, error) {
	payload, err := d.buildForMetadata(opts.Log)
	if err != nil {
		return nil, err
	}

	target := opts.Cfg.ResolveTargetType(payload.Config.TargetType)
	opts.Log.Info("Build target: %s", target)

	err = validateForTarget(target, &payload, opts.Cfg, opts.Log)
	if err != nil {
		return nil, err
	}

	rebuilt, err := d.ensureNextBuild(ctx, target, payload.OutputMode, payload.DistDir, opts.Cfg, opts.Log)
	if err != nil {
		return nil, err
	}

	if rebuilt {
		// Manifests changed underneath us — refresh without re-running `next build`.
		payload, err = d.refreshMetadata()
		if err != nil {
			return nil, fmt.Errorf("regenerate metadata after build: %w", err)
		}
	}

	result := newResult(&payload, target)

	if target == targetVPS {
		err = attachVPSArtifact(result, releaseOptsFor(opts.Cfg), opts.Log)
		if err != nil {
			return nil, err
		}
	}

	auditBundle(&payload, result.StandaloneDir, opts.Log)

	return result, nil
}

// buildForMetadata runs the metadata step, which always runs the project's
// build script with this process's environment, the pinned Server Actions
// key included, and stamps that build like runBuild stamps its own. Without
// the stamp, ensureNextBuild saw an unstamped build under a pinned key and
// built again: every cold ship with a pinned key ran `next build` twice.
//
// The distDir is only known once metadata exists, so the old stamp is cleared
// where the previous build recorded it, and the new one goes where this
// build put its output.
func (d *deps) buildForMetadata(log *shared.Logger) (nextcore.NextCorePayload, error) {
	err := clearActionsKeyStamp(lastBuildDistDir())
	if err != nil {
		return nextcore.NextCorePayload{}, err
	}

	payload, err := d.generateMetadata()
	if err != nil {
		return nextcore.NextCorePayload{}, fmt.Errorf("generate metadata: %w", err)
	}

	stampActionsKey(payload.DistDir, log)

	return payload, nil
}

func newResult(payload *nextcore.NextCorePayload, target string) *Result {
	return &Result{
		Payload:          *payload,
		EffectiveTarget:  target,
		StandaloneDir:    filepath.Join(payload.DistDir, standaloneSubdir),
		ReleaseDir:       "",
		TarballPath:      "",
		Skipped:          false,
		ActionsKeyPinned: false,
	}
}

// attachVPSArtifact builds the VPS release tarball and records it on res.
func attachVPSArtifact(res *Result, rel releaseOpts, log *shared.Logger) error {
	releaseDir, tarballPath, err := buildVPSArtifact(&res.Payload, rel, log)
	if err != nil {
		return err
	}

	res.ReleaseDir = releaseDir
	res.TarballPath = tarballPath

	return nil
}

// auditBundle logs the size of a standalone tree. It is informational: an
// audit failure is ignored and never fails the build.
func auditBundle(payload *nextcore.NextCorePayload, standaloneDir string, log *shared.Logger) {
	if payload.OutputMode != nextcore.OutputModeStandalone {
		return
	}

	report, err := packaging.AuditStandaloneSize(standaloneDir)
	if err != nil {
		return
	}

	log.Info("Bundle audit: %.2fMB total (node_modules: %.2fMB)", report.TotalMB, report.NodeModulesMB)

	if len(report.TopOffenders) > 0 {
		top := report.TopOffenders[0]
		log.Info("  Top offender: %s (%.2fMB)", top.Package, top.SizeMB)
	}

	warnBundleSize(report.TotalMB, log)
}

func warnBundleSize(totalMB float64, log *shared.Logger) {
	switch {
	case totalMB > lambdaBundleLimitMB:
		log.Warn("Bundle %.2fMB exceeds AWS Lambda's 250MB limit.", totalMB)
	case totalMB > lambdaBundleWarnMB:
		log.Warn("Bundle %.2fMB approaching AWS Lambda's 250MB limit.", totalMB)
	default:
		// Comfortably under the limit: nothing to say.
	}
}

// validateForTarget enforces output-mode / feature constraints that fail
// early in the build, not deep inside a packager. Errors are fatal;
// warnings let the deploy continue.
func validateForTarget(
	target string, payload *nextcore.NextCorePayload, cfg *config.NextDeployConfig, log *shared.Logger,
) error {
	if target == targetServerless && payload.OutputMode != nextcore.OutputModeStandalone {
		return errServerlessNeedsStandalone
	}

	if target == targetVPS && payload.OutputMode == nextcore.OutputModeStandalone {
		log.Warn("Targeting 'vps' with 'output: standalone' — works, but the default mode is often preferred for VPS.")
	}

	features := payload.DetectedFeatures
	if features != nil && features.HasServerActions && payload.OutputMode == nextcore.OutputModeExport {
		return errServerActionsOnExport
	}

	if target == targetServerless {
		warnServerlessFeatures(payload, cfg, log)
	}

	return nil
}

func warnServerlessFeatures(payload *nextcore.NextCorePayload, cfg *config.NextDeployConfig, log *shared.Logger) {
	if payload.DetectedFeatures == nil {
		return
	}

	if len(payload.RouteInfo.ISRRoutes) > 0 && !cfg.App.CDNEnabled {
		log.Warn("ISR routes detected but CDN is not enabled — revalidation may not work correctly.")
	}

	if payload.DetectedFeatures.HasStripe && os.Getenv("STRIPE_SECRET_KEY") == "" {
		log.Warn("Stripe detected but STRIPE_SECRET_KEY is not set in environment.")
	}
}

// ensureNextBuild decides whether `next build` needs to run for the
// resolved target and runs it if so. Returns (rebuilt, err): rebuilt is
// true when the build actually executed (so the caller knows to refresh
// any cached metadata).
//
// Decision matrix:
//
//	target=serverless, provider=cloudflare, engine=legacy:
//	    no standalone           → run with --webpack
//	    standalone is Turbopack → re-run with --webpack (overwrite)
//	    standalone is Webpack   → no-op
//	target=serverless, provider=cloudflare, engine=nextserver/auto:
//	    no standalone     → run vanilla `next build` (Turbopack or Webpack)
//	    standalone exists → no-op
//	target=serverless (AWS) / target=vps, output standalone:
//	    no standalone → run vanilla `next build`
//	    standalone exists → no-op (trust the user)
//	target=vps, output default or export:
//	    no .next/BUILD_ID → run vanilla `next build`
//	    BUILD_ID exists → no-op (that build is what ships)
//
// Every reuse also needs the build's Server Actions key stamp to match the
// key set now.
//
// Only the legacy Cloudflare engine forces the Webpack path: it scans
// <distDir>/server/app/*.js and dynamic-imports each compiled page from a
// dispatch table, and Turbopack's runtime-resolved chunks crash once esbuild
// bundles them. The nextserver engine runs Next's own server on either
// bundler's output, and AWS and VPS ship the full standalone server.js, so
// either bundler works there.
//
// distDir is next.config `distDir` ("" means .next); Turbopack detection
// looks under it.
func (d *deps) ensureNextBuild(
	ctx context.Context, target string, mode nextcore.OutputMode, distDir string,
	cfg *config.NextDeployConfig, log *shared.Logger,
) (bool, error) {
	if target == targetServerless && isCloudflare(cfg) {
		return d.ensureCloudflareBuild(ctx, cfg, distDir, log)
	}

	if target == targetVPS && mode != nextcore.OutputModeStandalone {
		if buildReusable(distDir, log) {
			log.Info("Existing %s build detected — skipping rebuild.", mode)

			return false, nil
		}
	} else if standaloneReusable(distDir, log) {
		log.Info("Existing standalone build detected — skipping rebuild.")

		return false, nil
	}

	return d.runBuild(ctx, nextbuildTargetFor(target), distDir, log)
}

// standaloneReusable reports whether a standalone build exists and was made
// with the Server Actions key a build would use now, and says why not.
func standaloneReusable(distDir string, log *shared.Logger) bool {
	switch {
	case !hasStandaloneBuild(distDir):
		log.Info("No standalone build found — running `next build`.")

		return false
	case !builtWithCurrentKey(distDir):
		logActionsKeyRebuild(log)

		return false
	default:
		return true
	}
}

// buildReusable is standaloneReusable for a VPS app that does not use
// output: standalone: there the release is .next (or the export dir) itself,
// so any finished build made with the current key is the one to ship.
func buildReusable(distDir string, log *shared.Logger) bool {
	switch {
	case !hasFinishedBuild(distDir):
		log.Info("No build found — running `next build`.")

		return false
	case !builtWithCurrentKey(distDir):
		logActionsKeyRebuild(log)

		return false
	default:
		return true
	}
}

func (d *deps) ensureCloudflareBuild(
	ctx context.Context, cfg *config.NextDeployConfig, distDir string, log *shared.Logger,
) (bool, error) {
	if requiresLegacyWebpackRebuild(cfg) {
		return d.ensureLegacyWebpackBuild(ctx, distDir, log)
	}

	if standaloneReusable(distDir, log) {
		if nextcompile.IsTurbopackTree(projectRoot, distDir) {
			log.Info("Existing Turbopack standalone detected — using NextServer Worker engine.")
		} else {
			log.Info("Existing Webpack standalone detected — skipping rebuild.")
		}

		return false, nil
	}

	return d.runBuild(ctx, nextbuild.TargetGeneric, distDir, log)
}

func (d *deps) ensureLegacyWebpackBuild(ctx context.Context, distDir string, log *shared.Logger) (bool, error) {
	switch {
	case !hasStandaloneBuild(distDir):
		log.Info("No standalone build found — running `next build --webpack` (legacy engine).")
	case !builtWithCurrentKey(distDir):
		logActionsKeyRebuild(log)
	case !nextcompile.IsTurbopackTree(projectRoot, distDir):
		log.Info("Existing Webpack standalone detected — skipping rebuild.")

		return false, nil
	default:
		log.Warn("Turbopack standalone detected — legacy Cloudflare engine requires Webpack output.")
		log.Info("Re-running `next build --webpack` (this overwrites .next/).")
	}

	return d.runBuild(ctx, nextbuild.TargetCloudflareWorker, distDir, log)
}

// runBuild runs `next build` for target in the project root. The error is
// returned as nextbuild produced it; it already says what failed.
func (d *deps) runBuild(
	ctx context.Context, target nextbuild.Target, distDir string, log *shared.Logger,
) (bool, error) {
	err := clearActionsKeyStamp(distDir)
	if err != nil {
		return false, err
	}

	err = d.runNextBuild(ctx, nextbuild.Opts{
		ProjectDir: projectRoot,
		Target:     target,
		Log:        log,
		ExtraArgs:  nil,
	})
	if err != nil {
		return false, err
	}

	stampActionsKey(distDir, log)

	return true, nil
}

// distDirOrDefault is next.config `distDir`, with "" meaning Next's .next.
func distDirOrDefault(distDir string) string {
	if distDir == "" {
		return defaultDistDir
	}

	return distDir
}

// hasStandaloneBuild reports whether <distDir>/standalone exists. distDir ""
// is .next; a custom distDir (`distDir: 'build'`) puts it under build/.
func hasStandaloneBuild(distDir string) bool {
	info, err := os.Stat(filepath.Join(distDirOrDefault(distDir), standaloneSubdir))

	return err == nil && info.IsDir()
}

// hasFinishedBuild reports whether <distDir>/BUILD_ID exists.
func hasFinishedBuild(distDir string) bool {
	info, err := os.Stat(filepath.Join(distDirOrDefault(distDir), buildIDFile))

	return err == nil && info.Mode().IsRegular()
}

func isCloudflare(cfg *config.NextDeployConfig) bool {
	return cfg != nil && cfg.Serverless != nil && cfg.Serverless.Provider == providerCloudflare
}

func requiresLegacyWebpackRebuild(cfg *config.NextDeployConfig) bool {
	if !isCloudflare(cfg) {
		return false
	}

	return cfg.Serverless.Cloudflare.ResolveEngine() == engineLegacy
}

func nextbuildTargetFor(target string) nextbuild.Target {
	switch target {
	case targetVPS:
		return nextbuild.TargetVPS
	case targetServerless:
		return nextbuild.TargetAWSLambda
	default:
		return nextbuild.TargetGeneric
	}
}

// buildVPSArtifact stages public/ + static/ + metadata.json into the
// release directory and tars it into app.tar.gz. Mirrors what the old
// `nextdeploy build` did for the VPS path.
func buildVPSArtifact(
	payload *nextcore.NextCorePayload, rel releaseOpts, log *shared.Logger,
) (releaseDir, tarballPath string, err error) {
	releaseDir, err = stageRelease(payload, rel, log)
	if err != nil {
		return "", "", err
	}

	log.Info("Release directory: %s", releaseDir)
	log.Info("Creating tarball: %s", tarballName)

	err = releasepack.CreateTarball(releaseDir, tarballName, targetVPS, payload, log)
	if err != nil {
		return "", "", fmt.Errorf("create tarball: %w", err)
	}

	return releaseDir, tarballName, nil
}

// stageRelease copies what the release needs next to the server and returns
// the directory to tar: the standalone tree, the export dir, or the project
// root for the default output mode (and any unrecognized one).
func stageRelease(payload *nextcore.NextCorePayload, rel releaseOpts, log *shared.Logger) (string, error) {
	if payload.OutputMode == nextcore.OutputModeStandalone {
		return stageStandalone(payload, rel, log)
	}

	if rel.sharedCache {
		log.Warn("deployment.shared_cache: redis needs output: 'standalone' in next.config; this %s build "+
			"keeps one cache per server. `ship --all` refuses it (CACHE_NEEDS_STANDALONE).", payload.OutputMode)
	}

	releaseDir := projectRoot
	if payload.OutputMode == nextcore.OutputModeExport {
		releaseDir = payload.ExportDir
	}

	return stageWithMetadata(releaseDir)
}

// stageWithMetadata copies metadata.json into releaseDir and releases it.
func stageWithMetadata(releaseDir string) (string, error) {
	err := copyMetadata(filepath.Join(releaseDir, metadataFile))
	if err != nil {
		return "", err
	}

	return releaseDir, nil
}

func stageStandalone(payload *nextcore.NextCorePayload, rel releaseOpts, log *shared.Logger) (string, error) {
	releaseDir := filepath.Join(payload.DistDir, standaloneSubdir)

	app, err := nextcore.ResolveStandaloneAppIn(releaseDir, projectRoot, payload.DistDir)
	if err != nil {
		return "", fmt.Errorf("locate app in standalone output: %w", err)
	}

	// public/ and static/ belong beside the app's server.js, which may sit
	// below the release root (standalone/<subdir>) in a monorepo.
	appDir := app.Dir
	if app.Nested() {
		log.Info("%s", app.Describe())
	}

	// public/ is optional in Next.js.
	_, statErr := os.Stat(publicDir)
	if statErr == nil {
		log.Info("Copying public/ → %s/public/", appDir)

		err = releasepack.CopyDir(publicDir, filepath.Join(appDir, publicDir))
		if err != nil {
			return "", fmt.Errorf("copy public/: %w", err)
		}
	}

	log.Info("Copying %s/static/ → %s/%s/static/", payload.DistDir, appDir, payload.DistDir)

	err = releasepack.CopyDir(filepath.Join(payload.DistDir, "static"),
		filepath.Join(appDir, payload.DistDir, "static"))
	if err != nil {
		return "", fmt.Errorf("copy %s/static/: %w", payload.DistDir, err)
	}

	err = writeRootServerShim(app)
	if err != nil {
		return "", err
	}

	err = wireSharedCache(appDir, rel, log)
	if err != nil {
		return "", err
	}

	err = copyMetadata(filepath.Join(releaseDir, metadataFile))
	if err != nil {
		return "", err
	}

	return releaseDir, nil
}

// releaseOpts is what the VPS release needs from nextdeploy.yml beyond the
// build itself.
type releaseOpts struct {
	// sharedCache wires NextDeploy's Redis cache handler into server.js
	// (deployment.shared_cache: redis).
	sharedCache bool
	// namespace keeps this app's cache keys apart from other apps on the
	// same Redis: the app name.
	namespace string
}

// releaseOptsFor reads releaseOpts from cfg.
func releaseOptsFor(cfg *config.NextDeployConfig) releaseOpts {
	return releaseOpts{
		sharedCache: cfg.Deployment.Cache() == config.SharedCacheRedis,
		namespace:   cfg.App.Name,
	}
}

// wireSharedCache adds the shared cache handler to the standalone server.js
// in appDir, or takes it out again when shared_cache is no longer redis: the
// standalone tree is reused between ships, so an old wiring must not linger.
func wireSharedCache(appDir string, rel releaseOpts, log *shared.Logger) error {
	if !rel.sharedCache {
		err := cachehandler.Unwire(appDir)
		if err != nil {
			return fmt.Errorf("remove the shared cache handler: %w", err)
		}

		return nil
	}

	err := cachehandler.Wire(appDir, rel.namespace)
	if err != nil {
		return fmt.Errorf("wire the shared cache (deployment.shared_cache: redis): %w", err)
	}

	log.Info("Shared cache: server.js registers %s (Redis from %s on each server)",
		cachehandler.FileName, cachehandler.RedisURLEnv)

	return nil
}

// rootServerShimPerm is the mode of the release-root server.js shim.
const rootServerShimPerm os.FileMode = 0o644

// writeRootServerShim gives a nested app a server.js at the release root,
// where the daemon runs `node server.js`. Next's own server.js chdirs to its
// directory first, so loading it from the root behaves as if run in place.
func writeRootServerShim(app nextcore.StandaloneApp) error {
	if !app.Nested() {
		return nil
	}

	nested := "./" + filepath.ToSlash(filepath.Join(app.Subdir, "server.js"))
	shim := fmt.Sprintf("// Next.js placed the app at %s; this starts it from the release root.\n"+
		"require(%q);\n", filepath.ToSlash(app.Subdir), nested)

	path := filepath.Join(app.Root, "server.js")

	err := os.WriteFile(path, []byte(shim), rootServerShimPerm)
	if err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}

	return nil
}

func copyMetadata(dst string) error {
	err := releasepack.CopyFile(metadataSource, dst)
	if err != nil {
		return fmt.Errorf("copy metadata.json: %w", err)
	}

	return nil
}
