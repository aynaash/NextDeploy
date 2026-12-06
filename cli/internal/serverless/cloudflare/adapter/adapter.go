// Package adapter compiles and bundles Next.js standalone builds for Cloudflare Workers.
package adapter

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/evanw/esbuild/pkg/api"

	"github.com/aynaash/nextdeploy/shared"
	"github.com/aynaash/nextdeploy/shared/config"
	"github.com/aynaash/nextdeploy/shared/nextcompile"
	"github.com/aynaash/nextdeploy/shared/nextcore"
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

	if err := ctx.Err(); err != nil {
		return "", fmt.Errorf("build canceled: %w", err)
	}

	if _, err := os.Stat(standaloneDir); err != nil {
		return "", fmt.Errorf("standalone dir not found: %w", err)
	}

	absStandaloneDir, err := filepath.Abs(standaloneDir)
	if err != nil {
		return "", fmt.Errorf("resolve standalone dir: %w", err)
	}

	standaloneDir = absStandaloneDir

	// Validate configuration and inputs BEFORE creating or touching any output
	// directory so invalid config never destroys a prior known-good bundle.
	payload := toCompilePayload(meta, cfg)

	prot, err := buildProtectionRuntime(cfg)
	if err != nil {
		return "", fmt.Errorf("protection config: %w", err)
	}

	var cfCfg *config.CloudflareConfig
	if cfg != nil && cfg.Serverless != nil {
		cfCfg = cfg.Serverless.Cloudflare
	}

	engine := nextcompile.Engine(cfCfg.ResolveEngine())

	extensions, err := resolveExtensionPaths(standaloneDir, cfCfg)
	if err != nil {
		return "", fmt.Errorf("cloudflare extensions: %w", err)
	}

	var vfsInclude []string
	if cfCfg != nil && cfCfg.Bundle != nil {
		vfsInclude = cfCfg.Bundle.VFSInclude
	}

	// Build into an isolated staging directory and atomically promote into
	// `.nextdeploy-cf` only after compilation, esbuild, and bundle validation
	// all succeed. Concurrent builds never collide on staging dirs, and a failed
	// build leaves the previous `.nextdeploy-cf` intact.
	outDir := filepath.Join(standaloneDir, ".nextdeploy-cf")

	stagingDir, err := os.MkdirTemp(standaloneDir, ".nextdeploy-cf-staging-*")
	if err != nil {
		return "", fmt.Errorf("create staging build dir: %w", err)
	}

	promoted := false
	defer func() {
		if !promoted {
			_ = os.RemoveAll(stagingDir)
		}
	}()

	buildStart := time.Now()
	compileStart := time.Now()

	bundle, err := nextcompile.Compile(ctx, nextcompile.CompileOpts{
		StandaloneDir: standaloneDir,
		Payload:       payload,
		OutDir:        stagingDir,
		Target:        nextcompile.TargetCloudflareWorker,
		Engine:        engine,
		Protection:    prot,
		Extensions:    extensions,
		VFSInclude:    vfsInclude,
		Log:           log,
	})
	if err != nil {
		return "", fmt.Errorf("nextcompile: %w", err)
	}

	compileDur := time.Since(compileStart)
	features := logBundleSummary(log, bundle)

	tracker := newCompatibilityTracker()
	stagingBundleOut := filepath.Join(stagingDir, "worker.mjs")
	stagingMetaPath := filepath.Join(stagingDir, "_nextdeploy", "esbuild-meta.json")
	esbuildStart := time.Now()

	if bundle.ResolvedEngine == nextcompile.EngineNextServer {
		err = runEsbuildNextServer(ctx, bundle.EntryPath, stagingBundleOut, stagingMetaPath, stagingDir, standaloneDir, cfCfg, tracker, log)
		if err != nil {
			return "", fmt.Errorf("esbuild (nextserver): %w", err)
		}
	} else {
		err = runEsbuild(ctx, bundle.EntryPath, stagingBundleOut, stagingMetaPath, stagingDir, standaloneDir, cfCfg, tracker, log)
		if err != nil {
			return "", fmt.Errorf("esbuild: %w", err)
		}
	}

	esbuildDur := time.Since(esbuildStart)

	if err := verifyWorkerClassExports(stagingMetaPath, cfCfg); err != nil {
		return "", err
	}

	rawBytes, gzipBytes, bundleSHA, err := inspectWorkerOutput(stagingBundleOut)
	if err != nil {
		return "", fmt.Errorf("bundle output validation failed: %w", err)
	}

	// Pre-upload gzipped bundle size gate (Cloudflare Paid limit is 10 MiB;
	// configurable via serverless.cloudflare.bundle.max_gzip_mb).
	maxGzipMB := 10.0
	if cfCfg != nil && cfCfg.Bundle != nil && cfCfg.Bundle.MaxGzipMB > 0 {
		maxGzipMB = cfCfg.Bundle.MaxGzipMB
	}

	gzipMB := float64(gzipBytes) / (1024 * 1024)
	if gzipMB > maxGzipMB {
		logBundleTopContributors(log, stagingMetaPath, stagingBundleOut)

		return "", fmt.Errorf(
			"worker bundle %.2f MiB gzipped exceeds limit %.1f MiB — externalize heavy packages via serverless.cloudflare.bundle.external",
			gzipMB, maxGzipMB,
		)
	}

	report := buildCompatibilityReport(
		bundle, features, cfg, tracker,
		rawBytes, gzipBytes, bundleSHA,
		compileDur, esbuildDur, time.Since(buildStart),
	)
	emitCompatibilityReport(report, filepath.Join(stagingDir, "_nextdeploy", "compat-report.json"), log)

	for _, w := range report.Warnings {
		log.Warn("Compatibility: %s", w)
	}

	if err := promoteBuildDir(stagingDir, outDir); err != nil {
		return "", fmt.Errorf("promote worker build dir: %w", err)
	}

	promoted = true

	esbuildOut := filepath.Join(outDir, "worker.mjs")
	metaPath := filepath.Join(outDir, "_nextdeploy", "esbuild-meta.json")

	shortSHA := bundleSHA
	if len(shortSHA) > 12 {
		shortSHA = shortSHA[:12]
	}

	log.Info("Worker bundle ready: %s (%s raw, %s gzip, sha256=%s, %s)",
		esbuildOut, humanBytes(rawBytes), humanBytes(gzipBytes), shortSHA, time.Since(buildStart).Round(time.Millisecond))

	logBundleTopContributors(log, metaPath, esbuildOut)

	return esbuildOut, nil
}

// promoteBuildDir atomically replaces outDir with stagingDir while preserving
// outDir on error (if moving stagingDir into place fails, the prior outDir is
// restored).
func promoteBuildDir(stagingDir, outDir string) error {
	var backupDir string
	if _, err := os.Stat(outDir); err == nil {
		backupDir = fmt.Sprintf("%s.prev-%d", outDir, time.Now().UnixNano())
		err := os.Rename(outDir, backupDir)
		if err != nil {
			return fmt.Errorf("move prior build aside: %w", err)
		}
	}

	err := os.Rename(stagingDir, outDir)
	if err != nil {
		if backupDir != "" {
			_ = os.Rename(backupDir, outDir)
		}

		return fmt.Errorf("move staging build into place: %w", err)
	}

	if backupDir != "" {
		_ = os.RemoveAll(backupDir)
	}

	return nil
}

// logBundleSummary prints a one-screen capability report. Operators should
// be able to eyeball this and know whether the deploy will serve their app,
// without having to grep the manifest.
func logBundleSummary(log *shared.Logger, bundle *nextcompile.CompiledBundle) nextcompile.ManifestFeatures {
	if log == nil || bundle == nil {
		return nextcompile.ManifestFeatures{}
	}

	f := bundleFeaturesFromManifest(bundle, log)

	hash := bundle.Stats.ContentHash
	if len(hash) > 12 {
		hash = hash[:12]
	}

	log.Info("─────────── nextcompile bundle ───────────")
	log.Info("  Engine:         %s", bundle.ResolvedEngine)
	log.Info("  Next.js:        %s", bundle.DetectedVersion.Raw)
	log.Info("  React:          %s", bundle.DetectedReact.Raw)
	log.Info("  Routes:         %d (elided %d)", bundle.Stats.RouteCount, bundle.Stats.DeadRoutesElided)
	log.Info("  Server Actions: %d", bundle.Stats.ActionCount)
	log.Info("  Features:       %s", featureStatusLine(f))

	if bundle.VendoredRSC != nil {
		log.Info("  RSC runtime:    vendored %s (%s build, %s)",
			bundle.VendoredRSC.Version, bundle.VendoredRSC.BuildKind,
			humanBytes(bundle.VendoredRSC.Bytes))
	}

	log.Info("  Bundle hash:    %s", hash)
	log.Info("  Bundle bytes:   %s (pre-esbuild)", humanBytes(bundle.Stats.BundleBytes))
	log.Info("──────────────────────────────────────────")

	for _, hint := range bundle.SuggestedBindings {
		log.Debug("  binding hint: %s %q — %s", hint.Kind, hint.Name, hint.Reason)
	}

	return f
}

// bundleFeaturesFromManifest re-reads the emitted manifest to get the
// Features struct. Compile doesn't currently return it on the bundle; doing
// it here keeps the adapter independent of internal manifest structure.
func bundleFeaturesFromManifest(bundle *nextcompile.CompiledBundle, log *shared.Logger) nextcompile.ManifestFeatures {
	var m nextcompile.Manifest

	data, err := os.ReadFile(bundle.ManifestPath) // #nosec G304 — reading our own output
	if err != nil {
		if log != nil {
			log.Warn("Could not read manifest %s (%v) — feature summary may be incomplete", bundle.ManifestPath, err)
		}

		return nextcompile.ManifestFeatures{}
	}

	if err := json.Unmarshal(data, &m); err != nil {
		if log != nil {
			log.Warn("Malformed manifest %s (%v) — feature summary may be incomplete", bundle.ManifestPath, err)
		}

		return nextcompile.ManifestFeatures{}
	}

	return m.Features
}

func featureStatusLine(f nextcompile.ManifestFeatures) string {
	tag := func(on bool, label string) string {
		if on {
			return label + ":on"
		}

		return label + ":off"
	}

	return fmt.Sprintf("%s %s %s %s %s %s %s %s %s",
		tag(f.RSC, "rsc"),
		tag(f.ServerActions, "actions"),
		tag(f.Middleware, "middleware"),
		tag(f.Proxy, "proxy"),
		tag(f.ISR, "isr"),
		tag(f.ImageOptimize, "imgopt"),
		tag(f.I18n, "i18n"),
		tag(f.PPR, "ppr"),
		tag(f.After, "after"),
	)
}

func humanBytes(n int64) string {
	switch {
	case n < 1024:
		return fmt.Sprintf("%d B", n)
	case n < 1024*1024:
		return fmt.Sprintf("%.1f KB", float64(n)/1024)
	default:
		return fmt.Sprintf("%.1f MB", float64(n)/(1024*1024))
	}
}

// logBundleTopContributors parses esbuild's --metafile JSON and prints the
// modules contributing the most bytes to the final Worker bundle. This is
// the answer to "why is worker.mjs huge?" — operators get a one-screen
// view without needing to crack open the metafile by hand.
//
// Best-effort: a missing or malformed metafile only suppresses the report;
// it never fails the build. The metafile we read is the same one esbuild
// emits via --metafile in runEsbuild, located relative to the standalone
// dir.
func logBundleTopContributors(log *shared.Logger, metaPath, bundlePath string) {
	const topN = 10

	data, err := os.ReadFile(metaPath) // #nosec G304 — reading our own emitted metafile
	if err != nil {
		log.Debug("esbuild metafile not readable (%v) — skipping size report", err)

		return
	}

	var meta struct {
		Outputs map[string]struct {
			Bytes  int64 `json:"bytes"`
			Inputs map[string]struct {
				BytesInOutput int64 `json:"bytesInOutput"`
			} `json:"inputs"`
		} `json:"outputs"`
	}
	if err := json.Unmarshal(data, &meta); err != nil {
		log.Debug("esbuild metafile parse failed (%v) — skipping size report", err)

		return
	}

	// Find the entry corresponding to the Worker bundle. esbuild keys
	// outputs by path relative to its cwd (standaloneDir); the metafile
	// is loaded after the build, so we match by basename to stay robust
	// against absolute-vs-relative path differences.
	wantBase := filepath.Base(bundlePath)

	var (
		inputs     map[string]int64
		totalBytes int64
	)

	for outPath, out := range meta.Outputs {
		if filepath.Base(outPath) != wantBase {
			continue
		}

		totalBytes = out.Bytes

		inputs = make(map[string]int64, len(out.Inputs))
		for in, info := range out.Inputs {
			inputs[in] = info.BytesInOutput
		}

		break
	}

	if len(inputs) == 0 {
		return
	}

	type pair struct {
		path  string
		bytes int64
	}

	pairs := make([]pair, 0, len(inputs))
	for p, b := range inputs {
		pairs = append(pairs, pair{p, b})
	}

	sort.Slice(pairs, func(i, j int) bool { return pairs[i].bytes > pairs[j].bytes })

	if len(pairs) > topN {
		pairs = pairs[:topN]
	}

	log.Info("─────────── bundle top contributors ───────────")

	for _, p := range pairs {
		pct := 0.0
		if totalBytes > 0 {
			pct = float64(p.bytes) / float64(totalBytes) * 100
		}

		log.Info("  %8s  %5.1f%%  %s", humanBytes(p.bytes), pct, shortenInputPath(p.path))
	}

	log.Info("──────────────────────────────────────────────")
}

// shortenInputPath collapses esbuild's input keys to a more readable form.
// esbuild reports paths relative to its cwd, sometimes with "../" prefixes
// or workspace-internal redirects; the head of the path is rarely what an
// operator cares about — they want to know which compiled module / runtime
// piece is dominating.
func shortenInputPath(p string) string {
	// Strip leading "../" climbs — they're noise to a reader.
	for strings.HasPrefix(p, "../") {
		p = p[3:]
	}
	// Inputs outside esbuild's cwd come back as the absolute temp path
	// (minus the leading "/"), e.g. var/folders/…/nextdeploy-cf-standalone-123/node_modules/…
	// Drop everything up to and including the standalone temp dir.
	if i := strings.Index(p, "nextdeploy-cf-standalone-"); i >= 0 {
		if j := strings.IndexByte(p[i:], '/'); j >= 0 {
			p = p[i+j+1:]
		}
	}

	return p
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
// remove it from this list.
var optionalExternalPackages = []string{
	"critters", // CSS inlining; only required when experimental.optimizeCss is on.
	"next/dist/compiled/@ampproject/toolbox-optimizer", // AMP optimizer; only for AMP pages.
	// Required inside Next's *pages* runtime (pages.runtime.prod.js) and its
	// externalized app-page runtime, neither of which executes on Workers.
	//
	// This governs only the BARE specifier. Our own SSR layer imports the
	// vendored copy by relative path (vendor/react-dom/server.edge.mjs), which
	// is a distinct module path, so this external does not shadow it — and
	// removing the entry would pull Next's never-run runtime into the bundle.
	// Safe to keep.
	"react-dom/server.edge",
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
func runEsbuild(ctx context.Context, entry, out, metaPath, outDir, cwd string, cfCfg *config.CloudflareConfig, tracker *compatibilityTracker, log *shared.Logger) error {
	// Aliases redirect Next's public module specifiers to our runtime
	// shims. Use absolute path to ensure esbuild resolves regardless of cwd.
	runtimeRoot := filepath.Join(outDir, "_nextdeploy", "runtime")

	asyncStorageShim := filepath.Join(runtimeRoot, "next_shims", "async_storages.mjs")
	fastSetImmediateShim := filepath.Join(runtimeRoot, "next_shims", "fast_set_immediate.mjs")
	alias := map[string]string{
		"next/cache":   filepath.Join(runtimeRoot, "next_shims", "cache.mjs"),
		"next/headers": filepath.Join(runtimeRoot, "next_shims", "headers.mjs"),
		"next/server":  filepath.Join(runtimeRoot, "next_shims", "server.mjs"),
		"next/dist/server/app-render/work-async-storage.external.js":                  asyncStorageShim,
		"next/dist/server/app-render/work-async-storage.external":                     asyncStorageShim,
		"next/dist/server/app-render/action-async-storage.external.js":                asyncStorageShim,
		"next/dist/server/app-render/action-async-storage.external":                   asyncStorageShim,
		"next/dist/server/app-render/after-task-async-storage.external.js":            asyncStorageShim,
		"next/dist/server/app-render/after-task-async-storage.external":               asyncStorageShim,
		"next/dist/server/node-environment-extensions/fast-set-immediate.external.js": fastSetImmediateShim,
		"next/dist/server/node-environment-extensions/fast-set-immediate.external":    fastSetImmediateShim,
	}

	nodePaths := collectNodePaths(cwd)

	var reactServerPath string
	for _, np := range nodePaths {
		if reactServerPath == "" {
			for _, rel := range []string{
				filepath.Join("react", "react.react-server.js"),
				filepath.Join("react", "cjs", "react.react-server.production.js"),
				filepath.Join("next", "dist", "compiled", "react", "react.react-server.js"),
				filepath.Join("next", "dist", "compiled", "react", "cjs", "react.react-server.production.js"),
			} {
				candidate := filepath.Join(np, rel)
				if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
					reactServerPath = candidate

					break
				}
			}
		}

		if _, ok := alias["react-dom"]; !ok {
			for _, candidate := range []string{
				filepath.Join(np, "react-dom"),
				filepath.Join(np, "next", "dist", "compiled", "react-dom"),
			} {
				if _, err := os.Stat(candidate); err == nil {
					alias["react-dom"] = candidate

					break
				}
			}
		}

		if _, ok := alias["@opentelemetry/api"]; !ok {
			candidate := filepath.Join(np, "@opentelemetry", "api")
			if _, err := os.Stat(candidate); err == nil {
				alias["@opentelemetry/api"] = candidate
			}
		}
	}

	if rd, ok := alias["react-dom"]; ok {
		alias["next/dist/compiled/react-dom"] = rd
	}

	if _, ok := alias["@opentelemetry/api"]; !ok {
		alias["@opentelemetry/api"] = "next/dist/compiled/@opentelemetry/api"
	}

	externals := append([]string{"node:*", "cloudflare:*"}, optionalExternalPackages...)
	if cfCfg != nil && cfCfg.Bundle != nil {
		externals = append(externals, cfCfg.Bundle.External...)
	}

	loaders := map[string]api.Loader{
		".json": api.LoaderJSON,
	}
	if cfCfg != nil && cfCfg.Bundle != nil && cfCfg.Bundle.WasmModules {
		loaders[".wasm"] = api.LoaderFile
	}

	nativeHTTP := supportsNativeNodeHTTP(cfCfg)

	log.Info("Bundling Worker via in-process esbuild (entry: %s)...", filepath.Base(entry))

	result, err := buildWithContext(ctx, api.BuildOptions{
		EntryPoints: []string{entry},
		Bundle:      true,
		Platform:    api.PlatformNode,
		Format:      api.FormatESModule,
		Target:      api.ESNext,
		MainFields:  []string{"module", "main"},
		Conditions:  []string{"react-server", "workerd", "worker", "node"},
		External:    externals,
		NodePaths:   nodePaths,
		Define: map[string]string{
			"process.env.NODE_ENV": `"production"`,
			// Next.js 16.4+ guards dev-only requires (e.g. hot-reloader-app,
			// debug-channel) behind process.env.__NEXT_DEV_SERVER instead of
			// NODE_ENV; Next's own define-env.js sets it to '' in production so
			// dead-code elimination drops stripped next/dist/dev/* imports.
			"process.env.__NEXT_DEV_SERVER": `""`,
		},
		Loader:           loaders,
		MinifySyntax:     true,
		MinifyWhitespace: true,
		LegalComments:    api.LegalCommentsNone,
		Metafile:         true,
		Alias:            alias,
		Banner: map[string]string{
			"js": "var __dirname = \"/\"; var __filename = \"/worker.mjs\"; globalThis.__dirname = \"/\"; globalThis.__filename = \"/worker.mjs\"; process.env.NEXT_RUNTIME = process.env.NEXT_RUNTIME || \"edge\";",
		},
		Plugins: []api.Plugin{
			nativeAddonRejectPlugin(),
			reactConditionPlugin(runtimeRoot, reactServerPath),
			nodeBuiltinsPlugin(tracker, log, nativeHTTP),
		},
		AbsWorkingDir: cwd,
		Outfile:       out,
		Write:         true,
	})
	if err != nil {
		return err
	}

	logEsbuildWarnings(log, result.Warnings)

	if len(result.Errors) > 0 {
		formatted := api.FormatMessages(result.Errors, api.FormatMessagesOptions{
			Kind:          api.ErrorMessage,
			Color:         false,
			TerminalWidth: 80,
		})

		return fmt.Errorf("esbuild failed:\n%s", strings.Join(formatted, "\n"))
	}

	if result.Metafile != "" {
		err := os.MkdirAll(filepath.Dir(metaPath), 0o750)
		if err != nil {
			log.Debug("Could not create metafile directory (%v) — continuing without bundle size report", err)
		} else if err := os.WriteFile(metaPath, []byte(result.Metafile), 0o600); err != nil {
			log.Debug("Could not write esbuild metafile (%v) — continuing without bundle size report", err)
		}
	}

	return nil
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

	var nodePaths []string

	seen := make(map[string]struct{}, 2)
	addIfDir := func(p string) {
		clean := filepath.Clean(p)
		if _, dup := seen[clean]; dup {
			return
		}

		if info, statErr := os.Stat(clean); statErr == nil && info.IsDir() {
			seen[clean] = struct{}{}
			nodePaths = append(nodePaths, clean)
		}
	}

	addIfDir(filepath.Join(absStandalone, "node_modules"))

	// If standaloneDir is `<project>/<distDir>/standalone` (e.g. `.next/standalone`),
	// allow resolving from `<project>/node_modules` as a bounded project-local fallback.
	if filepath.Base(absStandalone) == "standalone" {
		distParent := filepath.Dir(absStandalone)

		projectRoot := filepath.Dir(distParent)
		if projectRoot != distParent && fileOrDirExists(filepath.Join(projectRoot, "package.json")) {
			addIfDir(filepath.Join(projectRoot, "node_modules"))
		}
	}

	return nodePaths
}

// buildWithContext runs an esbuild BuildOptions compilation with cooperative
// context cancellation via api.Context + Cancel().
func buildWithContext(ctx context.Context, opts api.BuildOptions) (api.BuildResult, error) {
	err := ctx.Err()
	if err != nil {
		return api.BuildResult{}, fmt.Errorf("esbuild canceled before start: %w", err)
	}

	buildCtx, ctxErr := api.Context(opts)
	if ctxErr != nil {
		formatted := api.FormatMessages(ctxErr.Errors, api.FormatMessagesOptions{
			Kind:          api.ErrorMessage,
			Color:         false,
			TerminalWidth: 80,
		})

		return api.BuildResult{}, fmt.Errorf("esbuild context init failed:\n%s", strings.Join(formatted, "\n"))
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

func logEsbuildWarnings(log *shared.Logger, warnings []api.Message) {
	if log == nil || len(warnings) == 0 {
		return
	}

	formatted := api.FormatMessages(warnings, api.FormatMessagesOptions{
		Kind:          api.WarningMessage,
		Color:         false,
		TerminalWidth: 100,
	})
	for _, w := range formatted {
		trimmed := strings.TrimSpace(w)
		if trimmed != "" {
			log.Debug("esbuild warning: %s", trimmed)
		}
	}
}

// runEsbuildNextServer bundles the NextNodeServer-backed Worker entrypoint
// (supports both Turbopack and Webpack Next.js standalone outputs).
func runEsbuildNextServer(ctx context.Context, entry, out, metaPath, outDir, cwd string, cfCfg *config.CloudflareConfig, tracker *compatibilityTracker, log *shared.Logger) error {
	runtimeRoot := filepath.Join(outDir, "_nextdeploy", "runtime")
	nodePaths := collectNodePaths(cwd)

	externals := append([]string{"node:*", "cloudflare:*"}, optionalExternalPackages...)
	if cfCfg != nil && cfCfg.Bundle != nil {
		externals = append(externals, cfCfg.Bundle.External...)
	}

	loaders := map[string]api.Loader{
		".json": api.LoaderJSON,
	}
	if cfCfg != nil && cfCfg.Bundle != nil && cfCfg.Bundle.WasmModules {
		loaders[".wasm"] = api.LoaderFile
	}

	nativeHTTP := supportsNativeNodeHTTP(cfCfg)

	alias := map[string]string{
		"@opentelemetry/api": "next/dist/compiled/@opentelemetry/api",
	}

	for _, np := range nodePaths {
		if candidate := filepath.Join(np, "@opentelemetry", "api"); fileOrDirExists(candidate) {
			alias["@opentelemetry/api"] = candidate

			break
		}
	}

	log.Info("Bundling NextServer Worker via in-process esbuild (entry: %s)...", filepath.Base(entry))

	result, err := buildWithContext(ctx, api.BuildOptions{
		EntryPoints: []string{entry},
		Bundle:      true,
		Platform:    api.PlatformNode,
		Format:      api.FormatESModule,
		Target:      api.ESNext,
		MainFields:  []string{"module", "main"},
		Conditions:  []string{"workerd", "worker", "node", "default"},
		External:    externals,
		NodePaths:   nodePaths,
		Alias:       alias,
		Define: map[string]string{
			"process.env.NODE_ENV": `"production"`,
			// Next.js 16.4+ guards dev-only requires (e.g. hot-reloader-app,
			// debug-channel) behind process.env.__NEXT_DEV_SERVER instead of
			// NODE_ENV; Next's own define-env.js sets it to '' in production so
			// dead-code elimination drops stripped next/dist/dev/* imports.
			"process.env.__NEXT_DEV_SERVER": `""`,
		},
		Loader:           loaders,
		MinifySyntax:     true,
		MinifyWhitespace: true,
		LegalComments:    api.LegalCommentsNone,
		Metafile:         true,
		Banner: map[string]string{
			"js": "var __dirname = \"/\"; var __filename = \"/worker.mjs\"; globalThis.__dirname = \"/\"; globalThis.__filename = \"/worker.mjs\"; if (typeof process !== \"undefined\" && process.env) { process.env.NODE_ENV = \"production\"; process.env.NEXT_RUNTIME = process.env.NEXT_RUNTIME || \"nodejs\"; }",
		},
		Plugins: []api.Plugin{
			nativeAddonRejectPlugin(),
			vfsFsPlugin(runtimeRoot),
			nextServerTrimPlugin(runtimeRoot, nodePaths, tracker),
			dynamicRequirePatchPlugin(),
			nodeBuiltinsPlugin(tracker, log, nativeHTTP),
		},
		AbsWorkingDir: cwd,
		Outfile:       out,
		Write:         true,
	})
	if err != nil {
		return err
	}

	logEsbuildWarnings(log, result.Warnings)

	if len(result.Errors) > 0 {
		formatted := api.FormatMessages(result.Errors, api.FormatMessagesOptions{
			Kind:          api.ErrorMessage,
			Color:         false,
			TerminalWidth: 80,
		})

		return fmt.Errorf("esbuild failed:\n%s", strings.Join(formatted, "\n"))
	}

	if result.Metafile != "" {
		err := os.MkdirAll(filepath.Dir(metaPath), 0o750)
		if err != nil {
			log.Debug("Could not create metafile directory (%v) — continuing without bundle size report", err)
		} else if err := os.WriteFile(metaPath, []byte(result.Metafile), 0o600); err != nil {
			log.Debug("Could not write esbuild metafile (%v) — continuing without bundle size report", err)
		}
	}

	return nil
}

// nativeAddonRejectPlugin rejects genuine native `.node` binary addons during
// bundling instead of copying an unexecutable binary alongside worker.mjs.
//
// Hooked on OnLoad (not OnResolve) so extensionless JS modules whose basename
// ends in `.node` — such as Next.js's `require("./react-server.node")` which
// resolves to `react-server.node.js` — are bundled normally, while real `.node`
// files on disk fail with an actionable error.
func nativeAddonRejectPlugin() api.Plugin {
	return api.Plugin{
		Name: "native-addon-reject",
		Setup: func(build api.PluginBuild) {
			build.OnLoad(api.OnLoadOptions{Filter: `\.node$`, Namespace: "file"}, func(args api.OnLoadArgs) (api.OnLoadResult, error) {
				return api.OnLoadResult{
					Errors: []api.Message{
						{
							Text: fmt.Sprintf(
								"native Node addon %q cannot run on Cloudflare Workers — replace with a pure JS/WASM package or move it behind a remote service",
								args.Path,
							),
						},
					},
				}, nil
			})
		},
	}
}

// vfsFsPlugin routes `fs` / `node:fs` and `fs/promises` / `node:fs/promises`
// to our Virtual Filesystem shim so NextNodeServer's manifest reads succeed
// inside Cloudflare Workers without a disk.
func vfsFsPlugin(runtimeRoot string) api.Plugin {
	fsShim := filepath.Join(runtimeRoot, "nextserver", "vfs_fs_shim.mjs")
	fsPromisesShim := filepath.Join(runtimeRoot, "nextserver", "vfs_fs_promises_shim.mjs")

	return api.Plugin{
		Name: "nextserver-vfs-fs",
		Setup: func(build api.PluginBuild) {
			build.OnResolve(api.OnResolveOptions{Filter: `^(node:)?fs$`}, func(_ api.OnResolveArgs) (api.OnResolveResult, error) {
				return api.OnResolveResult{Path: fsShim}, nil
			})
			build.OnResolve(api.OnResolveOptions{Filter: `^(node:)?fs/promises$`}, func(_ api.OnResolveArgs) (api.OnResolveResult, error) {
				return api.OnResolveResult{Path: fsPromisesShim}, nil
			})
		},
	}
}

func fileOrDirExists(p string) bool {
	_, err := os.Stat(p)

	return err == nil
}

// resolveNextCompiledReactServer maps Next.js internal bare requires like
// `react-server-dom-webpack/client` or `react-server-dom-turbopack/server` to
// Next's bundled copies under `next/dist/compiled/...` when present.
func resolveNextCompiledReactServer(spec string, nodePaths []string) string {
	for _, np := range nodePaths {
		base := filepath.Join(np, "next", "dist", "compiled", filepath.FromSlash(spec))
		for _, cand := range []string{base, base + ".js", base + ".edge.js", base + ".node.js"} {
			if info, err := os.Stat(cand); err == nil && !info.IsDir() {
				return cand
			}
		}
	}

	return ""
}

// nextServerTrimPlugin stubs build-time / native-binary packages conditionally
// referenced by NextNodeServer (sharp, swc, webpack, terser, telemetry, etc.)
// and resolves our internal Cloudflare CacheHandler specifier + Next's compiled
// react-server-dom-{webpack,turbopack} modules.
func nextServerTrimPlugin(runtimeRoot string, nodePaths []string, tracker *compatibilityTracker) api.Plugin {
	cacheHandlerPath := filepath.Join(runtimeRoot, "nextserver", "cf_cache_handler.mjs")
	trimFilter := `^(sharp|webpack|webpack/.*|terser|typescript|@next/swc-.*|@babel/.*|styled-jsx/macro|caniuse-lite|caniuse-lite/.*|browserslist|@vercel/og|react-dom/static|next/dist/compiled/webpack/.*|next/dist/compiled/edge-runtime.*|next/dist/compiled/next-server/.*-experimental\.runtime\..*|next/dist/compiled/next-server/.*\.runtime\.dev\.js|next/dist/telemetry/.*|next/dist/trace/.*|next/dist/build/.*)$`

	return api.Plugin{
		Name: "nextserver-trim",
		Setup: func(build api.PluginBuild) {
			build.OnResolve(api.OnResolveOptions{Filter: `^__nextdeploy_cf_cache_handler__$`}, func(_ api.OnResolveArgs) (api.OnResolveResult, error) {
				return api.OnResolveResult{Path: cacheHandlerPath}, nil
			})
			build.OnResolve(api.OnResolveOptions{Filter: `^react-server-dom-(webpack|turbopack)/`}, func(args api.OnResolveArgs) (api.OnResolveResult, error) {
				if resolved := resolveNextCompiledReactServer(args.Path, nodePaths); resolved != "" {
					return api.OnResolveResult{Path: resolved}, nil
				}

				tracker.recordTrimmedPackage(args.Path, args.Importer)

				return api.OnResolveResult{
					Path:      args.Path,
					Namespace: "next-trim-stub",
				}, nil
			})
			// Next.js standalone NFT tracing only copies the active bundler's
			// compiled server runtimes (e.g. `app-page-turbo.runtime.prod.js`
			// for Turbopack, omitting `app-page.runtime.prod.js`). When building
			// from an extracted standalone tarball without project-root
			// node_modules, redirect missing sibling runtimes to the traced
			// counterpart (or stub if unused) so esbuild does not fail on dead
			// bundler branches in module.compiled.js.
			build.OnResolve(api.OnResolveOptions{Filter: `^next/dist/compiled/next-server/.*\.runtime\.prod\.js$`}, func(args api.OnResolveArgs) (api.OnResolveResult, error) {
				if strings.Contains(args.Path, "-experimental.runtime.") {
					tracker.recordTrimmedPackage(args.Path, args.Importer)

					return api.OnResolveResult{
						Path:      args.Path,
						Namespace: "next-trim-stub",
					}, nil
				}

				for _, np := range nodePaths {
					cand := filepath.Join(np, filepath.FromSlash(args.Path))
					if info, err := os.Stat(cand); err == nil && !info.IsDir() {
						return api.OnResolveResult{Path: cand}, nil
					}
				}

				var alt string
				if strings.Contains(args.Path, "-turbo.runtime.prod.js") {
					alt = strings.Replace(args.Path, "-turbo.runtime.prod.js", ".runtime.prod.js", 1)
				} else {
					alt = strings.Replace(args.Path, ".runtime.prod.js", "-turbo.runtime.prod.js", 1)
				}

				for _, np := range nodePaths {
					cand := filepath.Join(np, filepath.FromSlash(alt))
					if info, err := os.Stat(cand); err == nil && !info.IsDir() {
						return api.OnResolveResult{Path: cand}, nil
					}
				}

				tracker.recordTrimmedPackage(args.Path, args.Importer)

				return api.OnResolveResult{
					Path:      args.Path,
					Namespace: "next-trim-stub",
				}, nil
			})
			build.OnResolve(api.OnResolveOptions{Filter: trimFilter}, func(args api.OnResolveArgs) (api.OnResolveResult, error) {
				tracker.recordTrimmedPackage(args.Path, args.Importer)

				return api.OnResolveResult{
					Path:      args.Path,
					Namespace: "next-trim-stub",
				}, nil
			})
			build.OnLoad(api.OnLoadOptions{Filter: `.*`, Namespace: "next-trim-stub"}, func(_ api.OnLoadArgs) (api.OnLoadResult, error) {
				contents := `
const stub = new Proxy(function() {}, {
	get: (_t, prop) => {
		if (prop === "__esModule") return true;
		if (prop === "default") return stub;
		return stub;
	},
	apply: () => stub,
	construct: () => stub,
});
module.exports = stub;
`

				return api.OnLoadResult{
					Contents: &contents,
					Loader:   api.LoaderJS,
				}, nil
			})
		},
	}
}

const dynamicRequireHelper = `
const __ndDynRequire = (spec) => {
  if (typeof spec === "string" && spec.includes("__nextdeploy_cf_cache_handler__") && globalThis.__nextdeployCacheHandler) {
    return globalThis.__nextdeployCacheHandler;
  }
  const loaded = globalThis.__nextdeployLoadModule?.(spec);
  if (loaded !== undefined) return loaded;
  const builtin = globalThis.__nextdeployLoadBuiltin?.(spec);
  if (builtin !== undefined) return builtin;
  if (typeof spec === "string" && spec.endsWith(".json") && globalThis.__nextdeployVFS?.files) {
    const clean = spec.replace(/\\/g, "/").replace(/^\/+/, "");
    const nextIdx = clean.indexOf(".next/");
    const key = nextIdx >= 0 ? clean.slice(nextIdx) : clean;
    if (Object.prototype.hasOwnProperty.call(globalThis.__nextdeployVFS.files, key)) {
      return JSON.parse(globalThis.__nextdeployVFS.files[key]);
    }
  }
  const err = new Error("Cannot find module '" + spec + "'");
  err.code = "MODULE_NOT_FOUND";
  throw err;
};
const __ndDynImport = async (spec) => {
  if (typeof spec === "string" && spec.includes("__nextdeploy_cf_cache_handler__") && globalThis.__nextdeployCacheHandler) {
    return { default: globalThis.__nextdeployCacheHandler };
  }
  const loaded = globalThis.__nextdeployLoadModule?.(spec);
  if (loaded !== undefined) return loaded;
  const builtin = globalThis.__nextdeployLoadBuiltin?.(spec);
  if (builtin !== undefined) return { default: builtin, ...builtin };
  const err = new Error("Cannot find module '" + spec + "' (dynamic runtime import is not supported in Cloudflare Workers)");
  err.code = "MODULE_NOT_FOUND";
  throw err;
};
`

// dynamicRequirePatchPlugin rewrites dynamic `require(expr)` calls inside
// Next.js's server internals and Turbopack's server chunk runtime so they
// resolve synchronously against the build-time static chunk registry.
func dynamicRequirePatchPlugin() api.Plugin {
	return api.Plugin{
		Name: "nextserver-dynamic-require-patch",
		Setup: func(build api.PluginBuild) {
			build.OnLoad(api.OnLoadOptions{Filter: `\.(c?js)$`}, func(args api.OnLoadArgs) (api.OnLoadResult, error) {
				slash := filepath.ToSlash(args.Path)
				// require-hook.js monkey-patches Node's Module.prototype.require
				// which does not exist in Cloudflare Workers / ESM bundles.
				if strings.HasSuffix(slash, "/next/dist/server/require-hook.js") {
					contents := `
const hookPropertyMap = new Map();
const defaultOverrides = {};
function addHookAliases(aliases = []) {
  for (const [k, v] of aliases) hookPropertyMap.set(k, v);
}
module.exports = { addHookAliases, defaultOverrides, hookPropertyMap };
`

					return api.OnLoadResult{
						Contents:   &contents,
						Loader:     api.LoaderJS,
						ResolveDir: filepath.Dir(args.Path),
					}, nil
				}
				// node-environment.js loads Node-only process/console/crypto monkey-patches
				// (e.g. unhandled-rejection.js calling process.listeners, which does not
				// exist in Cloudflare workerd). Keep only the safe AsyncLocalStorage baseline.
				if strings.HasSuffix(slash, "/next/dist/server/node-environment.js") {
					contents := `
if (typeof globalThis.AsyncLocalStorage !== "function") {
  const { AsyncLocalStorage } = require("node:async_hooks");
  globalThis.AsyncLocalStorage = AsyncLocalStorage;
}
module.exports = {};
`

					return api.OnLoadResult{
						Contents:   &contents,
						Loader:     api.LoaderJS,
						ResolveDir: filepath.Dir(args.Path),
					}, nil
				}
				// load-manifest.external.js uses vm.runInNewContext for evalManifest,
				// which is forbidden in Cloudflare Workers. Execute the pre-bundled
				// manifest module directly via our static chunk registry instead.
				if strings.HasSuffix(slash, "/next/dist/server/load-manifest.external.js") {
					contents := `
const fs = require("fs");
const pathMod = require("path");
const sharedCache = new Map();
function loadManifest(manifestPath, shouldCache = true, cache = sharedCache, skipParse = false, handleMissing = false) {
  const cached = shouldCache && cache && cache.get(manifestPath);
  if (cached) return cached;
  let manifest;
  if (handleMissing) {
    try {
      manifest = fs.readFileSync(manifestPath, "utf8");
    } catch {
      if (shouldCache && cache) cache.set(manifestPath, undefined);
      return undefined;
    }
  } else {
    manifest = fs.readFileSync(manifestPath, "utf8");
  }
  if (!skipParse) {
    manifest = JSON.parse(manifest);
  }
  if (shouldCache && cache) cache.set(manifestPath, manifest);
  return manifest;
}
function evalManifest(manifestPath, shouldCache = true, cache = sharedCache, handleMissing = false) {
  const cached = shouldCache && cache && cache.get(manifestPath);
  if (cached) return cached;
  globalThis.__RSC_MANIFEST = globalThis.__RSC_MANIFEST || {};
  const loaded = globalThis.__nextdeployLoadModule?.(manifestPath);
  if (loaded === undefined) {
    if (handleMissing) {
      if (shouldCache && cache) cache.set(manifestPath, undefined);
      return undefined;
    }
    const err = new Error("ENOENT: no such manifest '" + manifestPath + "'");
    err.code = "ENOENT";
    throw err;
  }
  const result = { __RSC_MANIFEST: globalThis.__RSC_MANIFEST };
  if (shouldCache && cache) cache.set(manifestPath, result);
  return result;
}
function evalManifestFromRelativePath({ projectDir, distDir, manifest, shouldCache, cache, handleMissing }) {
  const manifestPath = pathMod.join(projectDir || "/", distDir || ".next", manifest);
  return evalManifest(manifestPath, shouldCache, cache, handleMissing);
}
function loadManifestFromRelativePath({ projectDir, distDir, manifest, shouldCache, cache, skipParse, handleMissing, useEval }) {
  try {
    const manifestPath = pathMod.join(projectDir || "/", distDir || ".next", manifest);
    if (useEval) {
      return evalManifest(manifestPath, shouldCache, cache, handleMissing);
    }
    return loadManifest(manifestPath, shouldCache, cache, skipParse, handleMissing);
  } catch (err) {
    if (handleMissing) return undefined;
    throw err;
  }
}
function clearManifestCache(manifestPath, cache = sharedCache) {
  return cache ? cache.delete(manifestPath) : false;
}
module.exports = { loadManifest, evalManifest, evalManifestFromRelativePath, loadManifestFromRelativePath, clearManifestCache };
`

					return api.OnLoadResult{
						Contents:   &contents,
						Loader:     api.LoaderJS,
						ResolveDir: filepath.Dir(args.Path),
					}, nil
				}
				// fast-set-immediate.external.js calls install() at module load and mutates
				// require("node:timers").setImmediate, which throws on esbuild's read-only
				// ESM namespace wrapper in Cloudflare Workers. Provide safe no-op shims.
				if strings.HasSuffix(slash, "/next/dist/server/node-environment-extensions/fast-set-immediate.external.js") {
					contents := `
const unpatchedSetImmediate = typeof globalThis.setImmediate === "function"
  ? globalThis.setImmediate.bind(globalThis)
  : (fn, ...args) => setTimeout(fn, 0, ...args);
function DANGEROUSLY_runPendingImmediatesAfterCurrentTask() {}
function expectNoPendingImmediates() {}
class ImmediateTracker {
  hasPendingImmediates() { return false; }
  scheduleIdleCheck() {}
  onIdle(callback) {
    let canceled = false;
    const id = setTimeout(() => { if (!canceled) callback(); }, 0);
    return () => { canceled = true; clearTimeout(id); };
  }
}
function runWithNativeImmediateTracking(_tracker, callback, ...args) {
  return callback(...args);
}
module.exports = {
  DANGEROUSLY_runPendingImmediatesAfterCurrentTask,
  expectNoPendingImmediates,
  unpatchedSetImmediate,
  ImmediateTracker,
  runWithNativeImmediateTracking,
};
`

					return api.OnLoadResult{
						Contents:   &contents,
						Loader:     api.LoaderJS,
						ResolveDir: filepath.Dir(args.Path),
					}, nil
				}

				needsPatch := strings.Contains(slash, "/[turbopack]") ||
					(strings.Contains(slash, "/next/dist/server/") && !strings.Contains(slash, "/compiled/"))
				if !needsPatch {
					return api.OnLoadResult{}, nil
				}

				raw, err := os.ReadFile(args.Path) // #nosec G304 — esbuild resolved module path
				if err != nil {
					return api.OnLoadResult{}, err
				}

				src := string(raw)

				patched, patchErr := patchDynamicRequires(src)
				if patchErr != nil {
					return api.OnLoadResult{
						Errors: []api.Message{
							{
								Text: fmt.Sprintf("dynamic require rewrite failed in %s: %v", args.Path, patchErr),
							},
						},
					}, nil
				}

				if patched == src {
					return api.OnLoadResult{}, nil
				}

				contents := dynamicRequireHelper + "\n" + patched

				return api.OnLoadResult{
					Contents:   &contents,
					Loader:     api.LoaderJS,
					ResolveDir: filepath.Dir(args.Path),
				}, nil
			})
		},
	}
}

// reactConditionPlugin resolves bare `react` (and Next's internal
// `next/dist/compiled/react`) imports per importer so a single Worker bundle
// can hold both react.react-server (for RSC encoding) and the standard React
// build (for react-dom/server.edge and Suspense use() streaming).
func reactConditionPlugin(runtimeRoot, reactServerPath string) api.Plugin {
	ssrReact := filepath.Join(runtimeRoot, "vendor", "react", "index.mjs")

	return api.Plugin{
		Name: "react-dual-condition",
		Setup: func(build api.PluginBuild) {
			build.OnResolve(api.OnResolveOptions{Filter: `^(react|next/dist/compiled/react)$`}, func(args api.OnResolveArgs) (api.OnResolveResult, error) {
				imp := filepath.ToSlash(args.Importer)

				isSSRImporter := strings.Contains(imp, "/vendor/react-dom/") ||
					strings.Contains(imp, "/vendor/react-server-dom-webpack/client.edge") ||
					strings.HasSuffix(imp, "/runtime/ssr.mjs")
				if isSSRImporter {
					if info, err := os.Stat(ssrReact); err == nil && !info.IsDir() {
						return api.OnResolveResult{Path: ssrReact}, nil
					}

					if reactServerPath != "" {
						return api.OnResolveResult{
							Errors: []api.Message{
								{
									Text: fmt.Sprintf(
										"SSR module %q requires standard React (vendored at %s), refusing to fall back to react.react-server",
										args.Importer, ssrReact,
									),
								},
							},
						}, nil
					}
				}

				if reactServerPath != "" {
					return api.OnResolveResult{Path: reactServerPath}, nil
				}

				return api.OnResolveResult{}, nil
			})
		},
	}
}

var nativeNodeModules = map[string]bool{
	"_stream_duplex":      true,
	"_stream_passthrough": true,
	"_stream_readable":    true,
	"_stream_transform":   true,
	"_stream_writable":    true,
	"_tls_common":         true,
	"_tls_wrap":           true,
	"assert":              true,
	"assert/strict":       true,
	"async_hooks":         true,
	"buffer":              true,
	"constants":           true,
	"crypto":              true,
	"diagnostics_channel": true,
	"dns":                 true,
	"dns/promises":        true,
	"events":              true,
	"net":                 true,
	"path":                true,
	"path/posix":          true,
	"path/win32":          true,
	"process":             true,
	"querystring":         true,
	"module":              true,
	"stream":              true,
	"stream/consumers":    true,
	"stream/promises":     true,
	"stream/web":          true,
	"string_decoder":      true,
	"sys":                 true,
	"timers":              true,
	"timers/promises":     true,
	"tls":                 true,
	"url":                 true,
	"util":                true,
	"util/types":          true,
	"zlib":                true,
}

var stubNodeModules = map[string]bool{
	"child_process":      true,
	"cluster":            true,
	"console":            true,
	"dgram":              true,
	"domain":             true,
	"fs":                 true,
	"fs/promises":        true,
	"http":               true,
	"http2":              true,
	"https":              true,
	"inspector":          true,
	"inspector/promises": true,
	"os":                 true,
	"perf_hooks":         true,
	"punycode":           true,
	"readline":           true,
	"readline/promises":  true,
	"repl":               true,
	"trace_events":       true,
	"tty":                true,
	"v8":                 true,
	"vm":                 true,
	"wasi":               true,
	"worker_threads":     true,
}

// nodeBuiltinsPlugin handles Node.js built-ins in the Worker bundle:
//  1. Modules natively supported by Cloudflare Workers (workerd) via nodejs_compat
//     (like util, path, crypto, buffer, process) are mapped to ESM bridge modules
//     importing "node:<mod>".
//  2. Modules not available in workerd (like child_process, worker_threads, vm)
//     are stubbed so dead-code / try-catch requires inside Next.js internals do
//     not break Cloudflare's upload validation; when imported outside Next.js
//     internals, a warning is logged so operators know the module is stubbed.
func nodeBuiltinsPlugin(tracker *compatibilityTracker, log *shared.Logger, nativeHTTP ...bool) api.Plugin {
	useNativeHTTP := len(nativeHTTP) > 0 && nativeHTTP[0]

	var warnMu sync.Mutex

	warned := make(map[string]struct{})
	recordStub := func(specifier, importer string) {
		fwInternal := isFrameworkInternalImporter(importer)
		tracker.recordStubbedBuiltin(specifier, importer, fwInternal)

		if log == nil || fwInternal {
			return
		}

		key := specifier + "|" + importer

		warnMu.Lock()

		_, seen := warned[key]
		if !seen {
			warned[key] = struct{}{}
		}
		warnMu.Unlock()

		if !seen {
			log.Warn("Unsupported Node built-in %q imported by %s — stubbed with no-op proxy; runtime calls will not work on Cloudflare Workers", specifier, importer)
		}
	}

	return api.Plugin{
		Name: "node-builtins",
		Setup: func(build api.PluginBuild) {
			build.OnResolve(api.OnResolveOptions{Filter: `^(node:|[a-z0-9_/-]+$)`}, func(args api.OnResolveArgs) (api.OnResolveResult, error) {
				specifier := strings.TrimPrefix(args.Path, "node:")

				isNative := nativeNodeModules[specifier] || (useNativeHTTP && (specifier == "http" || specifier == "https"))
				if isNative {
					tracker.recordNativeBuiltin(specifier)

					prefixed := "node:" + specifier
					if args.Kind == api.ResolveJSRequireCall {
						return api.OnResolveResult{
							Path:      prefixed,
							Namespace: "node-native",
						}, nil
					}

					return api.OnResolveResult{
						Path:     prefixed,
						External: true,
					}, nil
				}

				if stubNodeModules[specifier] {
					recordStub(specifier, args.Importer)

					return api.OnResolveResult{
						Path:      specifier,
						Namespace: "node-stub",
					}, nil
				}
				// Any remaining `require("node:...")` would otherwise match External: "node:*"
				// and compile to esbuild's ESM `__require("node:...")` which always throws
				// "Dynamic require of ... is not supported" at runtime in workerd.
				if strings.HasPrefix(args.Path, "node:") && args.Kind == api.ResolveJSRequireCall {
					recordStub(specifier, args.Importer)

					return api.OnResolveResult{
						Path:      specifier,
						Namespace: "node-stub",
					}, nil
				}

				return api.OnResolveResult{}, nil
			})

			build.OnLoad(api.OnLoadOptions{Filter: `.*`, Namespace: "node-native"}, func(args api.OnLoadArgs) (api.OnLoadResult, error) {
				contents := fmt.Sprintf("import * as mod from %q;\nexport default (mod.default ?? mod);\nexport * from %q;\n", args.Path, args.Path)

				return api.OnLoadResult{
					Contents: &contents,
					Loader:   api.LoaderJS,
				}, nil
			})

			build.OnLoad(api.OnLoadOptions{Filter: `.*`, Namespace: "node-stub"}, func(_ api.OnLoadArgs) (api.OnLoadResult, error) {
				contents := `
const noop = () => {};
const overrides = {
	__esModule: true,
	STATUS_CODES: {},
	METHODS: [],
	isatty: () => false,
	EOL: "\n",
	platform: () => "linux",
	arch: () => "x64",
	tmpdir: () => "/tmp",
	homedir: () => "/",
	hostname: () => "cloudflare-worker",
	cpus: () => [{ model: "workerd", speed: 1000 }],
	totalmem: () => 134217728,
	freemem: () => 67108864,
	networkInterfaces: () => ({}),
	constants: {},
	performance: globalThis.performance,
	PerformanceObserver: globalThis.PerformanceObserver,
	console: globalThis.console,
};
const stub = new Proxy(function() {}, {
	get: (_target, prop) => {
		if (prop === "default") return stub;
		if (Object.prototype.hasOwnProperty.call(overrides, prop)) return overrides[prop];
		return stub;
	},
	apply: () => stub,
	construct: () => stub,
});
module.exports = stub;
`

				return api.OnLoadResult{
					Contents: &contents,
					Loader:   api.LoaderJS,
				}, nil
			})
		},
	}
}

// isFrameworkInternalImporter reports whether importer belongs to Next.js's
// own server internals, Turbopack's chunk runtime, or NextDeploy's runtime
// shims — where conditional dead-code requires of Node-only modules are expected.
func isFrameworkInternalImporter(importer string) bool {
	if importer == "" {
		return true
	}

	slash := filepath.ToSlash(importer)

	return strings.Contains(slash, "/node_modules/next/") ||
		strings.Contains(slash, "/node_modules/@next/") ||
		strings.Contains(slash, "/[turbopack]") ||
		strings.Contains(slash, "/.nextdeploy-cf")
}
