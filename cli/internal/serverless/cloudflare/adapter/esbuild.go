package adapter

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/evanw/esbuild/pkg/api"

	"github.com/aynaash/nextdeploy/v2/shared"
	"github.com/aynaash/nextdeploy/v2/shared/config"
)

var (
	errEsbuildFailed = errors.New("esbuild failed")
	errEsbuildInit   = errors.New("esbuild context init failed")
)

const (
	esbuildErrorWidth   = 80
	esbuildWarningWidth = 100

	metafileDirPerm = 0o750
	metafilePerm    = 0o600

	otelAPISpecifier   = "@opentelemetry/api"
	otelCompiledAPI    = "next/dist/compiled/@opentelemetry/api"
	reactDOMSpecifier  = "react-dom"
	standaloneDirName  = "standalone"
	condWorkerd        = "workerd"
	condWorker         = "worker"
	condNode           = "node"
	nodeModulesDirName = "node_modules"
)

// esbuildJob carries the inputs shared by both engines' esbuild runs.
type esbuildJob struct {
	entry    string // Compiled worker entrypoint.
	out      string // Bundle output path (worker.mjs).
	metaPath string // Where the esbuild metafile is written.
	outDir   string // Nextcompile output dir (holds _nextdeploy/runtime).
	cwd      string // Standalone dir; esbuild's working directory.
	cfCfg    *config.CloudflareConfig
	tracker  *compatibilityTracker
	log      *shared.Logger
}

func (j *esbuildJob) runtimeRoot() string {
	return filepath.Join(j.outDir, "_nextdeploy", "runtime")
}

// optionalExternalPackages lists modules Next.js conditionally requires
// at runtime via try/catch'd `require()` calls. Each is loaded only when
// the host app opts in (e.g. by installing the peer dep). esbuild can't
// see the surrounding try/catch and errors out on the unresolved import,
// so we mark them external. The Worker runtime never resolves them
// (because they aren't installed); the require call throws inside Next's
// catch block and the fallback path runs.
//
// Keep this list narrow — every entry is a Worker that won't try to use
// the package's real implementation. If we ever need one of these to
// actually work, the fix is to install it as a real dependency, not
// remove it from this list. auditNextRuntimeRequires (nextserver engine)
// fails the build for any other require a Next server runtime leaves
// external.
func optionalExternalPackages() []string {
	return []string{
		"critters", // CSS inlining; only required when experimental.optimizeCss is on.
		"next/dist/compiled/@ampproject/toolbox-optimizer", // AMP optimizer; only for AMP pages.
		// Next 16.5+ sharp alternative; only required when experimental.imgOptSafeMode is on.
		// Externalizing the root also keeps esbuild out of its native.js/wasm.js
		// platform-package requires, which no Worker could load anyway.
		"@next/safe-image-optimization",
	}
}

// legacyOnlyExternalPackages are external in the legacy engine only.
//
// react-dom/server.edge is required by Next's Pages Router runtime
// (pages[-turbo].runtime.prod.js), which the legacy engine never runs: its
// own SSR layer imports the vendored copy by relative path
// (vendor/react-dom/server.edge.mjs), a distinct module path this external
// does not shadow. The nextserver engine runs Next's Pages runtime for every
// pages/ route, /404, /500 and the error page, so there it must be bundled.
func legacyOnlyExternalPackages() []string {
	return []string{"react-dom/server.edge"}
}

// workerExternals lists specifiers esbuild leaves unresolved: Node and
// Cloudflare runtime modules, optional Next.js peers, and user externals.
func workerExternals(cfCfg *config.CloudflareConfig) []string {
	externals := append([]string{"node:*", "cloudflare:*"}, optionalExternalPackages()...)

	return append(externals, userExternals(cfCfg)...)
}

// workerLoaders maps file extensions to esbuild loaders. dispatch.mjs imports
// manifest.json; .wasm is loaded only when bundle.wasm_modules is on.
func workerLoaders(cfCfg *config.CloudflareConfig) map[string]api.Loader {
	loaders := map[string]api.Loader{
		".json": api.LoaderJSON,
	}
	if cfCfg != nil && cfCfg.Bundle != nil && cfCfg.Bundle.WasmModules {
		loaders[".wasm"] = api.LoaderFile
	}

	return loaders
}

// workerDefines are the compile-time constants both engines inline.
func workerDefines() map[string]string {
	return map[string]string{
		"process.env.NODE_ENV": `"production"`,
		// Next.js 16.4+ guards dev-only requires (e.g. hot-reloader-app,
		// debug-channel) behind process.env.__NEXT_DEV_SERVER instead of
		// NODE_ENV; Next's own define-env.js sets it to '' in production so
		// dead-code elimination drops stripped next/dist/dev/* imports.
		"process.env.__NEXT_DEV_SERVER": `""`,
	}
}

// workerBuildOptions holds the esbuild options common to both engines.
func workerBuildOptions(job *esbuildJob, nodePaths []string) api.BuildOptions {
	return api.BuildOptions{
		EntryPoints:      []string{job.entry},
		Bundle:           true,
		Platform:         api.PlatformNode,
		Format:           api.FormatESModule,
		Target:           api.ESNext,
		MainFields:       []string{"module", "main"},
		External:         workerExternals(job.cfCfg),
		NodePaths:        nodePaths,
		Define:           workerDefines(),
		Loader:           workerLoaders(job.cfCfg),
		MinifySyntax:     true,
		MinifyWhitespace: true,
		LegalComments:    api.LegalCommentsNone,
		Metafile:         true,
		AbsWorkingDir:    job.cwd,
		Outfile:          job.out,
		Write:            true,
	}
}

// runEsbuild invokes the in-process esbuild Go API against the generated
// entrypoint for the legacy Worker engine. Options are tuned for Cloudflare Workers:
//
//   - FormatESModule      Workers require ESM
//   - Bundle: true        resolve all transitively-imported modules
//   - PlatformNode        use Node-style resolution (import "node:*")
//   - Conditions: workerd, worker, node — prefer "workerd" then "worker"
//     exports where present. The "workerd" condition is required for
//     packages like pg-cloudflare and cloudflare:sockets consumers that
//     ship runtime-specific entrypoints; without it they resolve to
//     empty stubs at bundle time and fail at runtime with cryptic
//     "X is not a constructor" errors.
//   - External: node:*, cloudflare:* — let the Worker runtime provide Node polyfills
//   - Loader: .json=json  dispatch.mjs imports manifest.json with JSON assertion
//   - MinifySyntax + MinifyWhitespace + LegalCommentsNone:
//     shrink the output without renaming identifiers. Keeping names
//     readable matters because the same bundle is what shows up in
//     Worker stack traces; a 3–5× byte reduction is worth the slight
//     LOC cost vs. full minification, which would mangle identifiers and
//     make tail-time debugging miserable.
//   - Metafile: true      dropped beside the bundle so we can report which
//     modules contributed the most bytes (logBundleTopContributors).
//
// cwd is the standalone dir so relative imports in the compiled Next tree
// resolve correctly.
func runEsbuild(ctx context.Context, job *esbuildJob) error {
	// Aliases redirect Next's public module specifiers to our runtime
	// shims. Use absolute path to ensure esbuild resolves regardless of cwd.
	runtimeRoot := job.runtimeRoot()
	nodePaths := collectNodePaths(job.cwd)
	alias := legacyShimAliases(runtimeRoot)
	reactServerPath := addLegacyPackageAliases(alias, nodePaths)

	job.log.Info("Bundling Worker via in-process esbuild (entry: %s)...", filepath.Base(job.entry))

	opts := workerBuildOptions(job, nodePaths)
	opts.External = append(opts.External, legacyOnlyExternalPackages()...)
	opts.Conditions = []string{"react-server", condWorkerd, condWorker, condNode}
	opts.Alias = alias
	opts.Banner = map[string]string{"js": legacyBannerJS}
	opts.Plugins = []api.Plugin{
		nativeAddonRejectPlugin(),
		reactConditionPlugin(runtimeRoot, reactServerPath),
		nodeBuiltinsPlugin(job.tracker, supportsNativeNodeHTTP(job.cfCfg)),
	}

	_, err := runWorkerBuild(ctx, job, &opts)

	return err
}

// legacyShimAliases maps Next's public module specifiers onto the legacy
// engine's runtime shims.
func legacyShimAliases(runtimeRoot string) map[string]string {
	shimDir := filepath.Join(runtimeRoot, "next_shims")
	asyncStorageShim := filepath.Join(shimDir, "async_storages.mjs")
	fastSetImmediateShim := filepath.Join(shimDir, "fast_set_immediate.mjs")

	const (
		appRender = "next/dist/server/app-render/"
		nodeExt   = "next/dist/server/node-environment-extensions/"
	)

	return map[string]string{
		"next/cache":   filepath.Join(shimDir, "cache.mjs"),
		"next/headers": filepath.Join(shimDir, "headers.mjs"),
		"next/server":  filepath.Join(shimDir, "server.mjs"),
		appRender + "work-async-storage.external.js":       asyncStorageShim,
		appRender + "work-async-storage.external":          asyncStorageShim,
		appRender + "action-async-storage.external.js":     asyncStorageShim,
		appRender + "action-async-storage.external":        asyncStorageShim,
		appRender + "after-task-async-storage.external.js": asyncStorageShim,
		appRender + "after-task-async-storage.external":    asyncStorageShim,
		nodeExt + "fast-set-immediate.external.js":         fastSetImmediateShim,
		nodeExt + "fast-set-immediate.external":            fastSetImmediateShim,
	}
}

// addLegacyPackageAliases points react-dom and @opentelemetry/api at the
// first copy found in nodePaths and returns the react.react-server build
// path ("" when none exists).
func addLegacyPackageAliases(alias map[string]string, nodePaths []string) string {
	var reactServerPath string

	for _, nodePath := range nodePaths {
		if reactServerPath == "" {
			reactServerPath = findReactServerBuild(nodePath)
		}

		aliasFirstExisting(alias, reactDOMSpecifier,
			filepath.Join(nodePath, reactDOMSpecifier),
			filepath.Join(nodePath, "next", "dist", "compiled", reactDOMSpecifier))
		aliasFirstExisting(alias, otelAPISpecifier, filepath.Join(nodePath, "@opentelemetry", "api"))
	}

	if reactDOM, ok := alias[reactDOMSpecifier]; ok {
		alias["next/dist/compiled/react-dom"] = reactDOM
	}

	if _, ok := alias[otelAPISpecifier]; !ok {
		alias[otelAPISpecifier] = otelCompiledAPI
	}

	return reactServerPath
}

// aliasFirstExisting sets alias[key] to the first candidate that exists,
// unless key is already aliased.
func aliasFirstExisting(alias map[string]string, key string, candidates ...string) {
	if _, ok := alias[key]; ok {
		return
	}

	for _, candidate := range candidates {
		if fileOrDirExists(candidate) {
			alias[key] = candidate

			return
		}
	}
}

// findReactServerBuild returns the react.react-server build under nodePath
// (standalone react first, then Next's compiled copy), or "".
func findReactServerBuild(nodePath string) string {
	for _, rel := range []string{
		filepath.Join("react", "react.react-server.js"),
		filepath.Join("react", "cjs", "react.react-server.production.js"),
		filepath.Join("next", "dist", "compiled", "react", "react.react-server.js"),
		filepath.Join("next", "dist", "compiled", "react", "cjs", "react.react-server.production.js"),
	} {
		candidate := filepath.Join(nodePath, rel)
		if isFile(candidate) {
			return candidate
		}
	}

	return ""
}

// runEsbuildNextServer bundles the NextNodeServer-backed Worker entrypoint
// (supports both Turbopack and Webpack Next.js standalone outputs).
func runEsbuildNextServer(ctx context.Context, job *esbuildJob) error {
	runtimeRoot := job.runtimeRoot()
	nodePaths := collectNodePaths(job.cwd)

	job.log.Info("Bundling NextServer Worker via in-process esbuild (entry: %s)...", filepath.Base(job.entry))

	opts := workerBuildOptions(job, nodePaths)
	opts.Conditions = []string{condWorkerd, condWorker, condNode, "default"}
	opts.Alias = map[string]string{otelAPISpecifier: otelAPIAlias(nodePaths)}
	opts.Banner = map[string]string{"js": nextServerBannerJS}
	opts.Plugins = []api.Plugin{
		nativeAddonRejectPlugin(),
		vfsFsPlugin(runtimeRoot),
		nextServerTrimPlugin(runtimeRoot, nodePaths, job.tracker),
		dynamicRequirePatchPlugin(),
		nodeBuiltinsPlugin(job.tracker, supportsNativeNodeHTTP(job.cfCfg)),
	}

	metafile, err := runWorkerBuild(ctx, job, &opts)
	if err != nil {
		return err
	}

	return auditNextRuntimeRequires(metafile, userExternals(job.cfCfg))
}

// userExternals returns serverless.cloudflare.bundle.external, or nil.
func userExternals(cfCfg *config.CloudflareConfig) []string {
	if cfCfg == nil || cfCfg.Bundle == nil {
		return nil
	}

	return cfCfg.Bundle.External
}

// otelAPIAlias resolves @opentelemetry/api to the first installed copy in
// nodePaths, falling back to Next.js's compiled copy.
func otelAPIAlias(nodePaths []string) string {
	for _, nodePath := range nodePaths {
		if candidate := filepath.Join(nodePath, "@opentelemetry", "api"); fileOrDirExists(candidate) {
			return candidate
		}
	}

	return otelCompiledAPI
}

// runWorkerBuild runs esbuild, reports warnings and errors, and writes the
// metafile beside the bundle for the size report. It returns the metafile.
func runWorkerBuild(ctx context.Context, job *esbuildJob, opts *api.BuildOptions) (string, error) {
	result, err := buildWithContext(ctx, opts)
	if err != nil {
		return "", err
	}

	logEsbuildWarnings(job.log, result.Warnings)

	if len(result.Errors) > 0 {
		return "", fmt.Errorf("%w:\n%s", errEsbuildFailed, formatEsbuildErrors(result.Errors))
	}

	writeMetafile(job.log, job.metaPath, result.Metafile)

	return result.Metafile, nil
}

// writeMetafile stores esbuild's metafile. Failures only cost the bundle
// size report, so they are logged and never fail the build.
func writeMetafile(log *shared.Logger, metaPath, metafile string) {
	if metafile == "" {
		return
	}

	err := os.MkdirAll(filepath.Dir(metaPath), metafileDirPerm)
	if err != nil {
		log.Debug("Could not create metafile directory (%v) — continuing without bundle size report", err)

		return
	}

	err = os.WriteFile(metaPath, []byte(metafile), metafilePerm)
	if err != nil {
		log.Debug("Could not write esbuild metafile (%v) — continuing without bundle size report", err)
	}
}

func formatEsbuildErrors(messages []api.Message) string {
	formatted := api.FormatMessages(messages, api.FormatMessagesOptions{
		Kind:          api.ErrorMessage,
		Color:         false,
		TerminalWidth: esbuildErrorWidth,
	})

	return strings.Join(formatted, "\n")
}

// collectNodePaths returns a strict, deterministic module resolution boundary
// anchored exclusively to the target application's standalone directory.
//
// It never walks the NextDeploy process working directory or arbitrary parent
// directories, preventing dependency contamination across unrelated projects.
// When standaloneDir is a standard `<project>/<distDir>/standalone` layout,
// `<project>/node_modules` is included as a secondary fallback for build-traced
// peer packages (e.g. @opentelemetry/api, react-dom).
func collectNodePaths(standaloneDir string) []string {
	absStandalone, err := filepath.Abs(standaloneDir)
	if err != nil {
		absStandalone = standaloneDir
	}

	candidates := []string{filepath.Join(absStandalone, nodeModulesDirName)}

	// If standaloneDir is `<project>/<distDir>/standalone` (e.g. `.next/standalone`),
	// allow resolving from `<project>/node_modules` as a bounded project-local fallback.
	if root := standaloneProjectRoot(absStandalone); root != "" {
		candidates = append(candidates, filepath.Join(root, nodeModulesDirName))
	}

	var nodePaths []string

	seen := make(map[string]struct{}, len(candidates))
	for _, candidate := range candidates {
		clean := filepath.Clean(candidate)
		if _, dup := seen[clean]; dup {
			continue
		}

		info, statErr := os.Stat(clean)
		if statErr == nil && info.IsDir() {
			seen[clean] = struct{}{}
			nodePaths = append(nodePaths, clean)
		}
	}

	return nodePaths
}

// standaloneProjectRoot returns <project> for a `<project>/<distDir>/standalone`
// path whose project has a package.json, or "".
func standaloneProjectRoot(absStandalone string) string {
	if filepath.Base(absStandalone) != standaloneDirName {
		return ""
	}

	distParent := filepath.Dir(absStandalone)

	projectRoot := filepath.Dir(distParent)
	if projectRoot == distParent || !fileOrDirExists(filepath.Join(projectRoot, "package.json")) {
		return ""
	}

	return projectRoot
}

// buildWithContext runs an esbuild BuildOptions compilation with cooperative
// context cancellation via api.Context + Cancel().
func buildWithContext(ctx context.Context, opts *api.BuildOptions) (api.BuildResult, error) {
	err := ctx.Err()
	if err != nil {
		return api.BuildResult{}, fmt.Errorf("esbuild canceled before start: %w", err)
	}

	buildCtx, ctxErr := api.Context(*opts)
	if ctxErr != nil {
		return api.BuildResult{}, fmt.Errorf("%w:\n%s", errEsbuildInit, formatEsbuildErrors(ctxErr.Errors))
	}
	defer buildCtx.Dispose()

	done := make(chan struct{})

	go func() {
		select {
		case <-ctx.Done():
			buildCtx.Cancel()
		case <-done:
		}
	}()

	result := buildCtx.Rebuild()

	close(done)

	err = ctx.Err()
	if err != nil {
		return result, fmt.Errorf("esbuild canceled: %w", err)
	}

	return result, nil
}

// logEsbuildWarnings logs esbuild's warnings about the app's own code in
// full and sums up the ones inside node_modules in one line: minified
// dependencies trip "-0" and "duplicate case" checks nobody can act on.
func logEsbuildWarnings(log *shared.Logger, warnings []api.Message) {
	if log == nil || len(warnings) == 0 {
		return
	}

	own := make([]api.Message, 0, len(warnings))
	dependency := 0

	for index := range warnings {
		if isDependencyWarning(&warnings[index]) {
			dependency++

			continue
		}

		own = append(own, warnings[index])
	}

	formatted := api.FormatMessages(own, api.FormatMessagesOptions{
		Kind:          api.WarningMessage,
		Color:         false,
		TerminalWidth: esbuildWarningWidth,
	})
	for _, warning := range formatted {
		trimmed := strings.TrimSpace(warning)
		if trimmed != "" {
			log.Debug("esbuild warning: %s", trimmed)
		}
	}

	if dependency > 0 {
		log.Debug("esbuild: %d warnings inside node_modules not shown (dependency code, nothing to fix in the app)",
			dependency)
	}
}

// isDependencyWarning reports whether an esbuild warning points into
// node_modules.
func isDependencyWarning(warning *api.Message) bool {
	if warning.Location == nil {
		return false
	}

	return strings.Contains("/"+filepath.ToSlash(warning.Location.File), "/node_modules/")
}
