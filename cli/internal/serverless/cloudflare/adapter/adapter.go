// Package adapter compiles and bundles Next.js standalone builds for Cloudflare Workers.
package adapter

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/aynaash/nextdeploy/v3/shared"
	"github.com/aynaash/nextdeploy/v3/shared/config"
	"github.com/aynaash/nextdeploy/v3/shared/nextcompile"
	"github.com/aynaash/nextdeploy/v3/shared/nextcore"
)

// errBundleTooLarge reports a gzipped Worker bundle over the configured limit.
var errBundleTooLarge = errors.New("exceeds limit")

const (
	// defaultMaxGzipMiB is Cloudflare's Workers Paid compressed script limit;
	// override with serverless.cloudflare.bundle.max_gzip_mb.
	defaultMaxGzipMiB = 10.0

	bytesPerKiB = 1024
	bytesPerMiB = 1024 * 1024

	// shortHashLen is how many hex digits of a hash the logs show.
	shortHashLen = 12

	// topContributorsN is how many modules the bundle size report lists.
	topContributorsN = 10

	buildOutputDirName = ".nextdeploy-cf"
	workerBundleName   = "worker.mjs"
	internalDirName    = "_nextdeploy"
	esbuildMetaName    = "esbuild-meta.json"
	compatReportName   = "compat-report.json"
	// projectStateDir is the project's .nextdeploy dir (build.lock lives
	// there too); a copy of compat-report.json is kept in it.
	projectStateDir = ".nextdeploy"
)

// BuildWorkerBundle adapts a Next.js standalone build into a single
// Cloudflare Worker module bundle.
//
// Pipeline:
//  1. Run nextcompile.Compile against the standalone tree + nextcore payload.
//     This produces <standaloneDir>/.nextdeploy-cf/_nextdeploy/{manifest.json,
//     dispatch.mjs, action_manifest.json, worker_entry.mjs}, extracts the
//     embedded JS runtime, and (when RSC is used) vendors
//     react-server-dom-webpack.
//  2. Log the capability summary so operators see what the bundle supports
//     before it deploys.
//  3. Invoke the in-process esbuild Go API (`api.Context` / `Rebuild`) to
//     bundle worker_entry.mjs + all compiled Next modules it transitively
//     imports into a single ESM Worker bundle.
//  4. Return the final bundle path.
//
// Everything runs in-process in Go (no Node or npx subprocess required).
//
// `meta` may be nil for the static-export path (DeployCompute skips early in
// that case), but every Worker-deploy call path supplies it.
func BuildWorkerBundle(
	ctx context.Context,
	standaloneDir string,
	meta *nextcore.NextCorePayload,
	cfg *config.NextDeployConfig,
	log *shared.Logger,
) (string, error) {
	if log == nil {
		log = shared.PackageLogger("cloudflare-adapter", "CF-ADAPTER")
	}

	build, err := newWorkerBuild(ctx, standaloneDir, meta, cfg, log)
	if err != nil {
		return "", err
	}

	warnImgOptSafeMode(log, build.standaloneDir, build.compile.Payload.DistDir)

	return build.run(ctx)
}

// workerBuild holds the validated inputs of one BuildWorkerBundle run.
type workerBuild struct {
	standaloneDir string // Absolute.
	cfg           *config.NextDeployConfig
	cfCfg         *config.CloudflareConfig
	compile       nextcompile.CompileOpts // OutDir is filled per staging dir.
	log           *shared.Logger
}

// newWorkerBuild validates configuration and inputs BEFORE any output
// directory is created or touched, so invalid config never destroys a prior
// known-good bundle.
func newWorkerBuild(
	ctx context.Context,
	standaloneDir string,
	meta *nextcore.NextCorePayload,
	cfg *config.NextDeployConfig,
	log *shared.Logger,
) (*workerBuild, error) {
	err := ctx.Err()
	if err != nil {
		return nil, fmt.Errorf("build canceled: %w", err)
	}

	_, err = os.Stat(standaloneDir)
	if err != nil {
		return nil, fmt.Errorf("standalone dir not found: %w", err)
	}

	absStandaloneDir, err := filepath.Abs(standaloneDir)
	if err != nil {
		return nil, fmt.Errorf("resolve standalone dir: %w", err)
	}

	absStandaloneDir, err = standaloneAppDir(absStandaloneDir, meta, log)
	if err != nil {
		return nil, err
	}

	payload := toCompilePayload(meta, cfg)

	prot, err := buildProtectionRuntime(cfg)
	if err != nil && !errors.Is(err, errNoProtection) {
		return nil, err
	}

	cfCfg := cloudflareConfig(cfg)

	extensions, err := resolveExtensionPaths(absStandaloneDir, cfCfg)
	if err != nil {
		return nil, fmt.Errorf("cloudflare extensions: %w", err)
	}

	return &workerBuild{
		standaloneDir: absStandaloneDir,
		cfg:           cfg,
		cfCfg:         cfCfg,
		compile: nextcompile.CompileOpts{
			StandaloneDir: absStandaloneDir,
			Payload:       payload,
			OutDir:        "",
			Target:        nextcompile.TargetCloudflareWorker,
			Engine:        nextcompile.Engine(cfCfg.ResolveEngine()),
			Protection:    prot,
			Extensions:    extensions,
			VFSInclude:    vfsIncludes(cfCfg),
			Verbose:       false,
			Log:           log,
		},
		log: log,
	}, nil
}

// standaloneAppDir returns the app directory inside the standalone tree,
// where every later step works. The project root is the working directory,
// the one that holds nextdeploy.yml; its build records where Next placed the
// app (standalone/<subdir> in a monorepo).
func standaloneAppDir(absStandaloneDir string, meta *nextcore.NextCorePayload, log *shared.Logger) (string, error) {
	projectDir, err := os.Getwd()
	if err != nil {
		return "", fmt.Errorf("get project dir: %w", err)
	}

	distDir := ""
	if meta != nil {
		distDir = meta.DistDir
	}

	app, err := nextcore.ResolveStandaloneAppIn(absStandaloneDir, projectDir, distDir)
	if err != nil {
		return "", fmt.Errorf("locate app in standalone tree: %w", err)
	}

	if app.Nested() {
		log.Info("%s", app.Describe())
	}

	return app.Dir, nil
}

// cloudflareConfig returns serverless.cloudflare, or nil when unset.
func cloudflareConfig(cfg *config.NextDeployConfig) *config.CloudflareConfig {
	if cfg == nil || cfg.Serverless == nil {
		return nil
	}

	return cfg.Serverless.Cloudflare
}

// vfsIncludes returns serverless.cloudflare.bundle.vfs_include, or nil.
func vfsIncludes(cfCfg *config.CloudflareConfig) []string {
	if cfCfg == nil || cfCfg.Bundle == nil {
		return nil
	}

	return cfCfg.Bundle.VFSInclude
}

// run builds into an isolated staging directory and atomically promotes it
// into `.nextdeploy-cf` only after compilation, esbuild, and bundle
// validation all succeed. Concurrent builds never collide on staging dirs,
// and a failed build leaves the previous `.nextdeploy-cf` intact.
func (b *workerBuild) run(ctx context.Context) (string, error) {
	outDir := filepath.Join(b.standaloneDir, buildOutputDirName)

	stagingDir, err := os.MkdirTemp(b.standaloneDir, buildOutputDirName+"-staging-*")
	if err != nil {
		return "", fmt.Errorf("create staging build dir: %w", err)
	}

	promoted := false
	defer func() {
		if !promoted {
			removeDirBestEffort(b.log, stagingDir)
		}
	}()

	buildStart := time.Now()

	output, err := b.buildInto(ctx, stagingDir, buildStart)
	if err != nil {
		return "", err
	}

	err = promoteBuildDir(stagingDir, outDir, b.log)
	if err != nil {
		return "", fmt.Errorf("promote worker build dir: %w", err)
	}

	promoted = true

	esbuildOut := filepath.Join(outDir, workerBundleName)
	metaPath := filepath.Join(outDir, internalDirName, esbuildMetaName)

	b.log.Info("Worker bundle ready: %s (%s raw, %s gzip, sha256=%s, %s)",
		esbuildOut, humanBytes(output.rawBytes), humanBytes(output.gzipBytes), shortHash(output.sha256),
		time.Since(buildStart).Round(time.Millisecond))

	logBundleTopContributors(b.log, shared.LevelDebug, metaPath, esbuildOut)

	return esbuildOut, nil
}

// compileBundle runs nextcompile and logs the bundle summary. A legacy-engine
// build with Edge-runtime middleware stops here (legacyEdgeMiddlewareError).
func (b *workerBuild) compileBundle(
	ctx context.Context, opts *nextcompile.CompileOpts,
) (*nextcompile.CompiledBundle, nextcompile.ManifestFeatures, error) {
	bundle, err := nextcompile.Compile(ctx, opts)
	if err != nil {
		return nil, nextcompile.ManifestFeatures{}, fmt.Errorf("nextcompile: %w", err)
	}

	features := logBundleSummary(b.log, bundle)

	err = legacyEdgeMiddlewareError(bundle.ResolvedEngine, requestedEngine(b.cfg), features,
		b.standaloneDir, opts.Payload.DistDir)
	if err != nil {
		return nil, features, err
	}

	return bundle, features, nil
}

// buildInto compiles, bundles, validates and reports into stagingDir.
func (b *workerBuild) buildInto(ctx context.Context, stagingDir string, buildStart time.Time) (bundleOutput, error) {
	opts := b.compile
	opts.OutDir = stagingDir
	compileStart := time.Now()

	bundle, features, err := b.compileBundle(ctx, &opts)
	if err != nil {
		return bundleOutput{}, err
	}

	compileDur := time.Since(compileStart)

	job := &esbuildJob{
		entry:    bundle.EntryPath,
		out:      filepath.Join(stagingDir, workerBundleName),
		metaPath: filepath.Join(stagingDir, internalDirName, esbuildMetaName),
		outDir:   stagingDir,
		cwd:      b.standaloneDir,
		cfCfg:    b.cfCfg,
		tracker:  newCompatibilityTracker(),
		log:      b.log,
	}
	esbuildStart := time.Now()

	err = runEngineEsbuild(ctx, bundle.ResolvedEngine, job)
	if err != nil {
		return bundleOutput{}, err
	}

	esbuildDur := time.Since(esbuildStart)

	err = verifyWorkerClassExports(job.metaPath, b.cfCfg)
	if err != nil {
		return bundleOutput{}, err
	}

	output, err := inspectWorkerOutput(job.out)
	if err != nil {
		return bundleOutput{}, fmt.Errorf("bundle output validation failed: %w", err)
	}

	err = checkGzipLimit(b.log, b.cfCfg, output.gzipBytes, job.metaPath, job.out)
	if err != nil {
		return bundleOutput{}, err
	}

	routes := newStubRouteIndex(b.standaloneDir, b.compile.Payload.DistDir, job.metaPath)
	report := buildCompatibilityReport(bundle, features, b.cfg, job.tracker, routes, bundleMetrics{
		output:     output,
		compileDur: compileDur,
		esbuildDur: esbuildDur,
		totalDur:   time.Since(buildStart),
	})
	b.reportCompatibility(&report, stagingDir, bundle.SecurityWarnings)

	return output, nil
}

// reportCompatibility writes compat-report.json into stagingDir and logs its
// warnings, each once: printed holds the ones nextcompile already logged (the
// VULNERABLE banners), which the report carries too. The files behind each
// stubbed module are -v detail; the report and --json keep them all.
func (b *workerBuild) reportCompatibility(report *CompatibilityReport, stagingDir string, printed []string) {
	emitCompatibilityReport(report, filepath.Join(stagingDir, internalDirName, compatReportName), b.log)
	kept := keepCompatibilityReport(report, b.log)

	for _, warning := range report.Warnings {
		if slices.Contains(printed, warning) {
			continue
		}

		b.log.Warn("Compatibility: %s", warning)
	}

	if len(report.StubbedAppModules) > 0 {
		pointer := kept
		if pointer == "" {
			// The staging dir becomes .nextdeploy-cf once the build succeeds.
			pointer = filepath.Join(b.standaloneDir, buildOutputDirName, internalDirName, compatReportName)
		}

		b.log.Info("Files that import each stubbed module: %s (-v lists them)", pointer)
		logStubImporters(b.log, report.StubbedAppModules)
	}
}

// keepCompatibilityReport writes a copy of the report to
// .nextdeploy/compat-report.json in the project and returns its absolute
// path, or "" when it could not or the working directory is not a project
// (no nextdeploy.yml). The copy in the standalone tree is not enough: a
// deploy builds from a temp extract of the standalone tarball and deletes it
// afterwards, so a path into it would point at nothing by the time anyone
// opens it.
func keepCompatibilityReport(report *CompatibilityReport, log *shared.Logger) string {
	_, err := os.Stat(config.ConfigFile)
	if err != nil {
		return ""
	}

	keepPath := filepath.Join(projectStateDir, compatReportName)

	abs, absErr := filepath.Abs(keepPath)
	if absErr == nil {
		keepPath = abs
	}

	emitCompatibilityReport(report, keepPath, log)

	_, err = os.Stat(keepPath)
	if err != nil {
		return ""
	}

	return keepPath
}

// logStubImporters lists, at debug level, the files that import each stubbed
// module: the detail behind the one grouped compatibility warning.
func logStubImporters(log *shared.Logger, stubbed []ModuleClassification) {
	for i := range stubbed {
		module := &stubbed[i]
		log.Debug("  %s stubbed in %s:", module.Specifier, fileCount(len(module.Importers)))

		for _, importer := range module.Importers {
			log.Debug("    %s", importer)
		}
	}
}

// runEngineEsbuild bundles with the esbuild configuration of the engine
// nextcompile resolved.
func runEngineEsbuild(ctx context.Context, engine nextcompile.Engine, job *esbuildJob) error {
	if engine == nextcompile.EngineNextServer {
		err := runEsbuildNextServer(ctx, job)
		if err != nil {
			return fmt.Errorf("esbuild (nextserver): %w", err)
		}

		return nil
	}

	err := runEsbuild(ctx, job)
	if err != nil {
		return fmt.Errorf("esbuild: %w", err)
	}

	return nil
}

// maxGzipMiB returns the pre-upload gzipped bundle size limit in MiB.
func maxGzipMiB(cfCfg *config.CloudflareConfig) float64 {
	if cfCfg != nil && cfCfg.Bundle != nil && cfCfg.Bundle.MaxGzipMB > 0 {
		return cfCfg.Bundle.MaxGzipMB
	}

	return defaultMaxGzipMiB
}

// checkGzipLimit fails the build when the gzipped bundle exceeds the limit,
// after printing the modules that contribute the most bytes.
func checkGzipLimit(
	log *shared.Logger, cfCfg *config.CloudflareConfig, gzipBytes int64, metaPath, bundlePath string,
) error {
	limit := maxGzipMiB(cfCfg)

	gzipMiB := float64(gzipBytes) / bytesPerMiB
	if gzipMiB <= limit {
		return nil
	}

	// Too big: the list is what the operator needs to act, so it is not -v.
	logBundleTopContributors(log, shared.LevelInfo, metaPath, bundlePath)

	return fmt.Errorf(
		"worker bundle %.2f MiB gzipped %w %.1f MiB — externalize heavy packages via serverless.cloudflare.bundle.external",
		gzipMiB, errBundleTooLarge, limit,
	)
}

// removeDirBestEffort deletes dir, logging (not failing) on error.
func removeDirBestEffort(log *shared.Logger, dir string) {
	err := os.RemoveAll(dir)
	if err != nil {
		log.Warn("Could not remove %s (%v)", dir, err)
	}
}

// promoteBuildDir atomically replaces outDir with stagingDir while preserving
// outDir on error (if moving stagingDir into place fails, the prior outDir is
// restored).
func promoteBuildDir(stagingDir, outDir string, log *shared.Logger) error {
	backupDir := ""

	if fileOrDirExists(outDir) {
		backupDir = fmt.Sprintf("%s.prev-%d", outDir, time.Now().UnixNano())

		err := os.Rename(outDir, backupDir)
		if err != nil {
			return fmt.Errorf("move prior build aside: %w", err)
		}
	}

	err := os.Rename(stagingDir, outDir)
	if err != nil {
		moveErr := fmt.Errorf("move staging build into place: %w", err)
		if backupDir == "" {
			return moveErr
		}

		restoreErr := os.Rename(backupDir, outDir)
		if restoreErr != nil {
			return errors.Join(moveErr, fmt.Errorf("restore prior build: %w", restoreErr))
		}

		return moveErr
	}

	if backupDir != "" {
		removeDirBestEffort(log, backupDir)
	}

	return nil
}

// shortHash returns the first shortHashLen characters of hash.
func shortHash(hash string) string {
	if len(hash) > shortHashLen {
		return hash[:shortHashLen]
	}

	return hash
}

// logBundleSummary prints one line about the bundle and, with -v, a
// one-screen capability report. Operators should be able to eyeball it and
// know whether the deploy will serve their app, without having to grep the
// manifest.
func logBundleSummary(log *shared.Logger, bundle *nextcompile.CompiledBundle) nextcompile.ManifestFeatures {
	var features nextcompile.ManifestFeatures
	if log == nil || bundle == nil {
		return features
	}

	features = bundleFeaturesFromManifest(bundle, log)

	log.Info("Worker bundle: engine=%s next=%s react=%s routes=%d actions=%d (-v for detail)",
		bundle.ResolvedEngine, bundle.DetectedVersion.Raw, bundle.DetectedReact.Raw,
		bundle.Stats.RouteCount, bundle.Stats.ActionCount)

	log.Debug("─────────── nextcompile bundle ───────────")
	log.Debug("  Engine:         %s", bundle.ResolvedEngine)
	log.Debug("  Next.js:        %s", bundle.DetectedVersion.Raw)
	log.Debug("  React:          %s", bundle.DetectedReact.Raw)
	log.Debug("  Routes:         %d (elided %d)", bundle.Stats.RouteCount, bundle.Stats.DeadRoutesElided)
	log.Debug("  Server Actions: %d", bundle.Stats.ActionCount)
	log.Debug("  Features:       %s", featureStatusLine(features))

	if bundle.VendoredRSC != nil {
		log.Debug("  RSC runtime:    vendored %s (%s build, %s)",
			bundle.VendoredRSC.Version, bundle.VendoredRSC.BuildKind,
			humanBytes(bundle.VendoredRSC.Bytes))
	}

	log.Debug("  Bundle hash:    %s", shortHash(bundle.Stats.ContentHash))
	log.Debug("  Bundle bytes:   %s (pre-esbuild)", humanBytes(bundle.Stats.BundleBytes))
	log.Debug("──────────────────────────────────────────")

	for _, hint := range bundle.SuggestedBindings {
		log.Debug("  binding hint: %s %q — %s", hint.Kind, hint.Name, hint.Reason)
	}

	return features
}

// bundleFeaturesFromManifest re-reads the emitted manifest to get the
// Features struct. Compile doesn't currently return it on the bundle; doing
// it here keeps the adapter independent of internal manifest structure.
func bundleFeaturesFromManifest(bundle *nextcompile.CompiledBundle, log *shared.Logger) nextcompile.ManifestFeatures {
	var none nextcompile.ManifestFeatures

	data, err := os.ReadFile(bundle.ManifestPath) // #nosec G304 — reading our own output
	if err != nil {
		if log != nil {
			log.Warn("Could not read manifest %s (%v) — feature summary may be incomplete", bundle.ManifestPath, err)
		}

		return none
	}

	var manifest nextcompile.Manifest

	err = json.Unmarshal(data, &manifest)
	if err != nil {
		if log != nil {
			log.Warn("Malformed manifest %s (%v) — feature summary may be incomplete", bundle.ManifestPath, err)
		}

		return none
	}

	return manifest.Features
}

func featureStatusLine(features nextcompile.ManifestFeatures) string {
	tag := func(on bool, label string) string {
		if on {
			return label + ":on"
		}

		return label + ":off"
	}

	return fmt.Sprintf("%s %s %s %s %s %s %s %s %s",
		tag(features.RSC, "rsc"),
		tag(features.ServerActions, "actions"),
		tag(features.Middleware, "middleware"),
		tag(features.Proxy, "proxy"),
		tag(features.ISR, "isr"),
		tag(features.ImageOptimize, "imgopt"),
		tag(features.I18n, "i18n"),
		tag(features.PPR, "ppr"),
		tag(features.After, "after"),
	)
}

func humanBytes(size int64) string {
	switch {
	case size < bytesPerKiB:
		return fmt.Sprintf("%d B", size)
	case size < bytesPerMiB:
		return fmt.Sprintf("%.1f KB", float64(size)/bytesPerKiB)
	default:
		return fmt.Sprintf("%.1f MB", float64(size)/bytesPerMiB)
	}
}

// contribution is one input module's share of the Worker bundle.
type contribution struct {
	path  string
	bytes int64
}

// esbuildMetafile is the subset of esbuild's --metafile JSON the size report
// reads.
type esbuildMetafile struct {
	Outputs map[string]struct {
		Bytes  int64 `json:"bytes"`
		Inputs map[string]struct {
			BytesInOutput int64 `json:"bytesInOutput"`
		} `json:"inputs"`
	} `json:"outputs"`
}

// topContributors parses an esbuild metafile and returns the topN inputs of
// the output named bundleBase, largest first, plus that output's size.
//
// esbuild keys outputs by path relative to its cwd (standaloneDir); the
// metafile is loaded after the build, so we match by basename to stay robust
// against absolute-vs-relative path differences.
func topContributors(data []byte, bundleBase string, topN int) ([]contribution, int64, error) {
	var meta esbuildMetafile

	err := json.Unmarshal(data, &meta)
	if err != nil {
		return nil, 0, fmt.Errorf("decode esbuild metafile: %w", err)
	}

	for outPath, out := range meta.Outputs {
		if filepath.Base(outPath) != bundleBase {
			continue
		}

		contributions := make([]contribution, 0, len(out.Inputs))
		for input, info := range out.Inputs {
			contributions = append(contributions, contribution{path: input, bytes: info.BytesInOutput})
		}

		slices.SortFunc(contributions, func(left, right contribution) int {
			return cmp.Compare(right.bytes, left.bytes)
		})

		if len(contributions) > topN {
			contributions = contributions[:topN]
		}

		return contributions, out.Bytes, nil
	}

	return nil, 0, nil
}

// sharePercent returns part as a percentage of total (0 when total is 0).
func sharePercent(part, total int64) float64 {
	if total <= 0 {
		return 0
	}

	const percent = 100

	return float64(part) / float64(total) * percent
}

// logBundleTopContributors parses esbuild's --metafile JSON and prints the
// modules contributing the most bytes to the final Worker bundle. This is
// the answer to "why is worker.mjs huge?" — operators get a one-screen
// view without needing to crack open the metafile by hand.
//
// Best-effort: a missing or malformed metafile only suppresses the report;
// it never fails the build. The metafile we read is the same one esbuild
// emits via --metafile in runEsbuild, located relative to the standalone
// dir. The list is written at level: Debug on a normal build, Info when the
// bundle is over the size limit and the list is what to act on.
func logBundleTopContributors(log *shared.Logger, level shared.LogLevel, metaPath, bundlePath string) {
	data, err := os.ReadFile(metaPath) // #nosec G304 — reading our own emitted metafile
	if err != nil {
		log.Debug("esbuild metafile not readable (%v) — skipping size report", err)

		return
	}

	contributions, totalBytes, err := topContributors(data, filepath.Base(bundlePath), topContributorsN)
	if err != nil {
		log.Debug("esbuild metafile parse failed (%v) — skipping size report", err)

		return
	}

	if len(contributions) == 0 {
		return
	}

	log.Log(level, "─────────── bundle top contributors ───────────")

	for _, item := range contributions {
		log.Log(level, "  %8s  %5.1f%%  %s",
			humanBytes(item.bytes), sharePercent(item.bytes, totalBytes), shortenInputPath(item.path))
	}

	log.Log(level, "──────────────────────────────────────────────")
}

// shortenInputPath collapses esbuild's input keys to a more readable form.
// esbuild reports paths relative to its cwd, sometimes with "../" prefixes
// or workspace-internal redirects; the head of the path is rarely what an
// operator cares about — they want to know which compiled module / runtime
// piece is dominating.
func shortenInputPath(input string) string {
	// Strip leading "../" climbs — they're noise to a reader.
	for strings.HasPrefix(input, "../") {
		input = input[len("../"):]
	}
	// Inputs outside esbuild's cwd come back as the absolute temp path
	// (minus the leading "/"), e.g. var/folders/…/nextdeploy-cf-standalone-123/node_modules/…
	// Drop everything up to and including the standalone temp dir.
	if marker := strings.Index(input, "nextdeploy-cf-standalone-"); marker >= 0 {
		if slash := strings.IndexByte(input[marker:], '/'); slash >= 0 {
			input = input[marker+slash+1:]
		}
	}

	return input
}
