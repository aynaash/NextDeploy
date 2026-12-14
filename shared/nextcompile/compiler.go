package nextcompile

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"time"
)

// compileLogHashPrefixLen is how many hex chars of the content hash the
// completion log line prints. The full hash is in CompileStats.
const compileLogHashPrefixLen = 12

// errRSCVendoringSkipped is returned by maybeVendorRSC when no React edge
// build was vendored and that is fine: the target resolves npm packages at
// runtime, or the app does not use RSC (stubs were written instead).
var errRSCVendoringSkipped = errors.New("RSC vendoring skipped")

// compileAnalysis is what the read-only phases (1-5) learn about the
// standalone tree before anything is written.
type compileAnalysis struct {
	nextVer        NextVersion
	reactVer       ReactVersion
	actionManifest *ActionManifest
	hints          []BindingHint
	kept           []ModuleRef
	elided         int
	middleware     MiddlewareBuild
}

// compileArtifacts collects every path the emit phases (6-13) wrote, plus
// the in-memory manifest that hashBundle folds into the content hash.
type compileArtifacts struct {
	manifest           Manifest
	manifestPath       string
	dispatchPath       string
	actionManifestPath string
	protectionPath     string
	entryPath          string
	vfsPath            string
	chunksPath         string
	runtimeFiles       []string
	vendored           *VendoredPackage
}

// Compile runs the full build-side pipeline against a Next.js standalone
// tree and produces a CompiledBundle ready for the adapter's esbuild step.
//
// This is the single public entry point; callers should not invoke the
// phase functions directly. Phase ordering and error policy are documented
// inline — deviations will break reproducibility guarantees.
//
// Contract:
//   - On error, no guarantee that OutDir has been cleaned. The adapter's
//     build-bundle step should treat OutDir as disposable (blow it away
//     and re-run on retry) rather than expect partial success.
//   - On success, every path in the returned CompiledBundle exists.
//   - CompileStats.ContentHash is deterministic for identical input.
//   - request is not modified: defaults are filled in on a local copy.
func Compile(ctx context.Context, request *CompileOpts) (*CompiledBundle, error) {
	opts := *request
	normalizeOpts(&opts)

	start := time.Now()
	distDir := payloadDistDir(&opts.Payload)
	resolvedEngine := ResolveEngine(opts.Engine, opts.StandaloneDir, distDir)
	opts.Log.Debug("nextcompile: starting (target=%s, engine=%s, standalone=%s)",
		opts.Target, resolvedEngine, opts.StandaloneDir)

	analysis, err := analyzeStandalone(ctx, &opts)
	if err != nil {
		return nil, err
	}

	analysis.middleware, err = detectLoadableMiddleware(&opts, resolvedEngine, distDir)
	if err != nil {
		return nil, err
	}

	engineWarnings, err := engineAdvisories(resolvedEngine, analysis.nextVer, installedNextDir(opts.StandaloneDir))
	if err != nil {
		return nil, err
	}

	artifacts, err := emitCompileArtifacts(&opts, resolvedEngine, distDir, analysis)
	if err != nil {
		return nil, err
	}

	// Phase 14 — compute content hash over every generated/extracted file in
	// deterministic order. Adapter uses this to skip no-op redeploys.
	contentHash, totalBytes, err := hashBundle(opts.OutDir, &artifacts.manifest, collectHashInputs(artifacts))
	if err != nil {
		return nil, fmt.Errorf("hash bundle: %w", err)
	}

	stats := CompileStats{
		RouteCount:       len(analysis.kept),
		ActionCount:      actionManifestCount(analysis.actionManifest),
		DeadRoutesElided: analysis.elided,
		BundleBytes:      totalBytes,
		Duration:         time.Since(start),
		ContentHash:      contentHash,
	}
	logCompileComplete(opts.Log, &stats)

	bundle := newCompiledBundle(&opts, resolvedEngine, analysis, artifacts, &stats,
		securityWarnings(engineWarnings, artifacts.vendored))

	for _, warning := range bundle.SecurityWarnings {
		opts.Log.Warn("nextcompile: %s", warning)
	}

	return bundle, nil
}

// detectLoadableMiddleware reads the middleware / proxy the build compiled
// from Next's manifests and, for the nextserver engine, fails the build when
// the Worker could not run it: deploying would leave every path it matches
// without its auth checks, rewrites and headers. The legacy engine refuses
// Edge middleware in the adapter (legacyEdgeMiddlewareError) and runs a Node
// one from the scanned server/middleware.js.
func detectLoadableMiddleware(opts *CompileOpts, engine Engine, distDir string) (MiddlewareBuild, error) {
	build, err := DetectMiddlewareBuild(opts.StandaloneDir, distDir)
	if err != nil {
		return noMiddlewareBuild(), err
	}

	if !build.Present() {
		if source := sourceInterceptorPath(&opts.Payload); source != "" && engine == EngineNextServer {
			return noMiddlewareBuild(), fmt.Errorf("%w: %s exists, but Next's build manifests "+
				"(server/%s, server/%s) list no middleware or proxy, so the Worker would never run it. "+
				"Rebuild with `next build`; if it persists, report it to NextDeploy with your Next.js version",
				ErrMiddlewareNotLoadable, source, edgeMiddlewareManifestName, functionsConfigManifestName)
		}

		return build, nil
	}

	if engine == EngineNextServer {
		err = build.VerifyLoadable(opts.StandaloneDir, distDir)
		if err != nil {
			return noMiddlewareBuild(), err
		}
	}

	opts.Log.Debug("nextcompile: %s-runtime middleware detected (%d file(s) from Next's manifest)",
		build.Runtime, len(build.Files))

	return build, nil
}

// sourceInterceptorPath is the app's middleware.ts / proxy.ts source the
// project scan found, or "" when it has neither.
func sourceInterceptorPath(payload *Payload) string {
	for _, cfg := range []*MiddlewareConfig{payload.Middleware, payload.Proxy} {
		if cfg == nil {
			continue
		}

		if cfg.Path != "" {
			return cfg.Path
		}

		return "middleware.ts / proxy.ts"
	}

	return ""
}

// engineAdvisories applies the tiered advisory gate to the Next release:
// the Next advisories whose code runs under engine (rsc_advisories.json
// "next", by "engines"), and the React build Next compiled in (see
// checkCompiledReact). Both engines run it: nextserver decodes Server Action
// bodies with it, and under legacy the app's server chunks still run Next's
// app-page runtime, whose Flight server encodes `use cache` results. The
// legacy engine's own decoder is judged when it is vendored (VendorRSC).
// nextDir is the installed next package, "" when none was found.
func engineAdvisories(engine Engine, next NextVersion, nextDir string) ([]string, error) {
	warnings, err := checkNextAdvisories(engine, next.Raw)
	if err != nil {
		return nil, err
	}

	react, err := checkCompiledReact(next.Raw, nextDir)
	if err != nil {
		return nil, err
	}

	return append(warnings, react...), nil
}

// installedNextDir is the next package installed for the standalone tree,
// or "" when there is none.
func installedNextDir(standaloneDir string) string {
	_, pkgJSON := installedVersion(standaloneDir, "next")
	if pkgJSON == "" {
		return ""
	}

	return filepath.Dir(pkgJSON)
}

// securityWarnings joins the engine's and the vendored decoder's banners,
// once each: a vendored copy of Next's own compiled decoder is judged by both.
func securityWarnings(engine []string, vendored *VendoredPackage) []string {
	out := append([]string(nil), engine...)
	if vendored != nil {
		out = appendUnique(out, vendored.SecurityWarnings...)
	}

	return out
}

// analyzeStandalone runs the read-only phases 1-5: version detection, the
// compiled-server scan, Server Action discovery, binding hints and route
// elision.
func analyzeStandalone(ctx context.Context, opts *CompileOpts) (*compileAnalysis, error) {
	// Phase 1 — detect Next + React versions.
	nextVer, reactVer, err := DetectVersions(opts.StandaloneDir)
	if err != nil {
		return nil, fmt.Errorf("detect versions: %w", err)
	}

	opts.Log.Debug("nextcompile: detected next=%s react=%s variant=%s",
		nextVer.Raw, reactVer.Raw, nextVer.RuntimeVariant())

	// Phase 2 — scan compiled server tree in parallel.
	refs, err := ScanCompiledServer(ctx, opts.StandaloneDir, &opts.Payload)
	if err != nil {
		return nil, fmt.Errorf("scan compiled server: %w", err)
	}

	opts.Log.Debug("nextcompile: scanned %d compiled modules", len(refs))

	// Phase 3 — server actions.
	actionManifest := detectActionManifestOrWarn(opts)

	// Phase 4 — binding hints (stub until bindings.go lands).
	hints := deriveBindingsStub(refs)

	// Phase 5 — elide dead routes. Deliberately a no-op; see the function doc.
	kept, elided := elideDeadRoutes(refs, &opts.Payload.Routes)

	return &compileAnalysis{
		nextVer:        nextVer,
		reactVer:       reactVer,
		actionManifest: actionManifest,
		hints:          hints,
		kept:           kept,
		elided:         elided,
		middleware:     noMiddlewareBuild(),
	}, nil
}

// detectActionManifestOrWarn parses Next's server-reference-manifest.json
// from the standalone tree. A missing manifest means no actions (fine).
// A PARSE failure must NOT abort the whole deploy — it degrades to "actions
// unavailable" so a manifest-shape drift in a new Next version doesn't
// brick deploys that don't use actions.
func detectActionManifestOrWarn(opts *CompileOpts) *ActionManifest {
	actionManifest, err := DetectServerActions(opts.StandaloneDir, opts.Payload.DistDir)
	if err != nil && !errors.Is(err, ErrNoActionManifest) {
		opts.Log.Warn("nextcompile: server-reference-manifest parse failed (%v); "+
			"Server Actions will be unavailable in this deploy", err)

		return nil
	}

	if count := actionManifestCount(actionManifest); count > 0 {
		opts.Log.Debug("nextcompile: detected %d Server Actions", count)
	}

	return actionManifest
}

// actionManifestCount is the number of actions in m, treating nil as empty.
func actionManifestCount(m *ActionManifest) int {
	if m == nil {
		return 0
	}

	return len(m.Actions)
}

// emitCompileArtifacts runs the write phases 6-13 in their fixed order and
// returns every path they produced.
func emitCompileArtifacts(
	opts *CompileOpts, engine Engine, distDir string, analysis *compileAnalysis,
) (*compileArtifacts, error) {
	// Phase 6 — ensure OutDir exists. Every emit below writes under
	// <OutDir>/_nextdeploy/ so this covers them all.
	err := ensureOutDir(opts.OutDir)
	if err != nil {
		return nil, fmt.Errorf("prepare out dir: %w", err)
	}

	artifacts := new(compileArtifacts)

	err = emitManifestAndDispatch(opts, distDir, analysis, artifacts)
	if err != nil {
		return nil, err
	}

	err = emitRuntimeAndVendor(opts, engine, analysis, artifacts)
	if err != nil {
		return nil, err
	}

	err = emitPolicyFiles(opts, analysis, artifacts)
	if err != nil {
		return nil, err
	}

	err = emitEngineEntry(opts, engine, distDir, artifacts)
	if err != nil {
		return nil, err
	}

	return artifacts, nil
}

// emitManifestAndDispatch runs phase 7 (manifest.json) and phase 8
// (dispatch.mjs).
func emitManifestAndDispatch(
	opts *CompileOpts, distDir string, analysis *compileAnalysis, artifacts *compileArtifacts,
) error {
	// Phase 7 — build + emit manifest.json.
	artifacts.manifest = BuildManifest(&opts.Payload, analysis.nextVer, analysis.reactVer, analysis.kept, time.Now())
	applyMiddlewareFeatures(&artifacts.manifest.Features, &analysis.middleware, &opts.Payload)
	// Next's resolved images config is exact for the installed version; the
	// evaluated next.config (payload) is a best effort that can fail or miss
	// version defaults, so it only stands when the build has none.
	if resolved := ResolvedImageConfig(opts.StandaloneDir, opts.Payload.DistDir); resolved != nil {
		artifacts.manifest.Images = convertImageConfig(resolved)
	}

	if at := PrerenderedAt(opts.StandaloneDir, opts.Payload.DistDir); !at.IsZero() {
		artifacts.manifest.PrerenderedAt = at.Format(time.RFC3339Nano)
	}
	// Draft mode needs the build's previewModeId; no payload carries it.
	if artifacts.manifest.PreviewModeID == "" {
		artifacts.manifest.PreviewModeID = DetectPreviewModeID(opts.StandaloneDir, opts.Payload.DistDir)
	}
	// Next's compiled matcher regexps (basePath and locale folded in) beat
	// the matchers parsed from the middleware source.
	applyCompiledMatchers(&artifacts.manifest, DetectCompiledMatchers(opts.StandaloneDir, opts.Payload.DistDir))
	// The per-module marker scan misses Turbopack chunks; Next's own
	// server-reference-manifest is authoritative for whether actions exist.
	if actionManifestCount(analysis.actionManifest) > 0 {
		artifacts.manifest.Features.ServerActions = true
	}

	manifestPath, err := EmitManifest(&artifacts.manifest, opts.OutDir)
	if err != nil {
		return fmt.Errorf("emit manifest: %w", err)
	}

	artifacts.manifestPath = manifestPath

	// Phase 8 — emit dispatch.mjs (build-time route table + action loaders).
	// The compiled paths in `kept` are relative to opts.StandaloneDir, and
	// dispatch.mjs lives at <opts.OutDir>/_nextdeploy/dispatch.mjs; when
	// OutDir is nested inside StandaloneDir (as the cloudflare adapter
	// does for isolation), the import-prefix has to walk back through the
	// nesting to reach the standalone root.
	dispatchPath, err := EmitDispatchTable(
		analysis.kept, analysis.actionManifest, opts.OutDir, opts.StandaloneDir, distDir)
	if err != nil {
		return fmt.Errorf("emit dispatch: %w", err)
	}

	artifacts.dispatchPath = dispatchPath

	return nil
}

// emitRuntimeAndVendor runs phase 9 (embedded JS runtime) and phase 10
// (vendored React edge builds, legacy engine only; nextserver runs
// Next.js's own NextNodeServer + compiled page runtimes directly).
func emitRuntimeAndVendor(
	opts *CompileOpts, engine Engine, analysis *compileAnalysis, artifacts *compileArtifacts,
) error {
	// Phase 9 — extract embedded JS runtime (dispatcher + serve + route_match + errors + context + rsc).
	runtimeFiles, err := ExtractRuntime(opts.OutDir)
	if err != nil {
		return fmt.Errorf("extract runtime: %w", err)
	}

	artifacts.runtimeFiles = runtimeFiles
	opts.Log.Debug("nextcompile: extracted %d runtime files", len(runtimeFiles))

	// Phase 10 — vendor RSC runtime.
	if engine != EngineLegacy {
		return nil
	}

	vendored, err := maybeVendorRSC(opts, artifacts.manifest.Features, analysis.reactVer, opts.Log)
	if err != nil && !errors.Is(err, errRSCVendoringSkipped) {
		return err
	}

	artifacts.vendored = vendored

	return nil
}

// emitPolicyFiles runs phase 11 (action_manifest.json) and phase 12
// (protection.json).
func emitPolicyFiles(opts *CompileOpts, analysis *compileAnalysis, artifacts *compileArtifacts) error {
	// Phase 11 — emit action_manifest.json. Always emitted (empty when app
	// has no actions) so the runtime's import is never missing.
	actionManifestPath, err := EmitActionManifest(analysis.actionManifest, opts.OutDir)
	if err != nil {
		return fmt.Errorf("emit action manifest: %w", err)
	}

	artifacts.actionManifestPath = actionManifestPath

	// Phase 12 — emit protection.json (edge-guard policy; `null` when unset).
	protectionPath, err := EmitProtectionConfig(opts.Protection, opts.OutDir)
	if err != nil {
		return fmt.Errorf("emit protection config: %w", err)
	}

	artifacts.protectionPath = protectionPath

	return nil
}

// emitEngineEntry runs phase 13: the engine-specific Worker entrypoint
// (+ VFS & chunk registry for nextserver).
func emitEngineEntry(opts *CompileOpts, engine Engine, distDir string, artifacts *compileArtifacts) error {
	if engine != EngineNextServer {
		entryPath, err := EmitWorkerEntry(opts.OutDir, opts.Extensions...)
		if err != nil {
			return fmt.Errorf("emit worker entry: %w", err)
		}

		artifacts.entryPath = entryPath

		return nil
	}

	vfsPath, err := EmitVirtualFS(opts.StandaloneDir, distDir, opts.OutDir)
	if err != nil {
		return fmt.Errorf("emit virtual fs: %w", err)
	}

	chunksPath, err := EmitChunkRegistry(opts.StandaloneDir, distDir, opts.OutDir)
	if err != nil {
		return fmt.Errorf("emit chunk registry: %w", err)
	}

	entryPath, err := EmitNextServerEntry(opts.OutDir, opts.Extensions...)
	if err != nil {
		return fmt.Errorf("emit nextserver entry: %w", err)
	}

	artifacts.vfsPath = vfsPath
	artifacts.chunksPath = chunksPath
	artifacts.entryPath = entryPath

	return nil
}

// collectHashInputs lists every emitted file that must feed the content
// hash, sorted for determinism.
//
// manifestPath is intentionally excluded — its on-disk bytes embed the
// wall-clock GeneratedAt; hashBundle folds in a normalized (timestamp-zeroed)
// manifest instead so identical input hashes identically.
func collectHashInputs(artifacts *compileArtifacts) []string {
	hashInputs := append([]string{
		artifacts.dispatchPath, artifacts.actionManifestPath, artifacts.protectionPath, artifacts.entryPath,
	}, artifacts.runtimeFiles...)

	if artifacts.vfsPath != "" {
		hashInputs = append(hashInputs, artifacts.vfsPath)
	}

	if artifacts.chunksPath != "" {
		hashInputs = append(hashInputs, artifacts.chunksPath)
	}

	hashInputs = append(hashInputs, vendoredHashInputs(artifacts.vendored)...)
	slices.Sort(hashInputs)

	return hashInputs
}

// vendoredHashInputs lists the vendored files (primary, shims and every SSR
// companion) for the content hash. Every byte that ships must be in the
// hash: if a companion were omitted, bumping react-dom 19.0 → 19.1 would
// leave the hash unchanged, the adapter would skip the redeploy, and the
// Worker would keep serving the old React.
func vendoredHashInputs(vendored *VendoredPackage) []string {
	if vendored == nil {
		return nil
	}

	paths := []string{vendored.TargetPath}
	if vendored.ShimPath != "" {
		paths = append(paths, vendored.ShimPath)
	}

	for i := range vendored.Extra {
		companion := &vendored.Extra[i]

		paths = append(paths, companion.TargetPath)
		if companion.ShimPath != "" {
			paths = append(paths, companion.ShimPath)
		}
	}

	return paths
}

// shortContentHash truncates a content hash for log output.
func shortContentHash(hash string) string {
	if len(hash) > compileLogHashPrefixLen {
		return hash[:compileLogHashPrefixLen]
	}

	return hash
}

// logCompileComplete prints the one-line run summary.
func logCompileComplete(log Logger, stats *CompileStats) {
	log.Info("nextcompile: complete in %s (routes=%d actions=%d elided=%d bytes=%d hash=%s)",
		stats.Duration.Round(time.Millisecond),
		stats.RouteCount, stats.ActionCount, stats.DeadRoutesElided,
		stats.BundleBytes, shortContentHash(stats.ContentHash))
}

// newCompiledBundle assembles Compile's result from the phase outputs.
func newCompiledBundle(
	opts *CompileOpts, engine Engine, analysis *compileAnalysis, artifacts *compileArtifacts, stats *CompileStats,
	warnings []string,
) *CompiledBundle {
	return &CompiledBundle{
		BundleDir:         opts.OutDir,
		EntryPath:         artifacts.entryPath,
		ManifestPath:      artifacts.manifestPath,
		DispatchPath:      artifacts.dispatchPath,
		ActionManifest:    artifacts.actionManifestPath,
		VFSPath:           artifacts.vfsPath,
		ChunksPath:        artifacts.chunksPath,
		ResolvedEngine:    engine,
		DetectedVersion:   analysis.nextVer,
		DetectedReact:     analysis.reactVer,
		SuggestedBindings: analysis.hints,
		VendoredRSC:       artifacts.vendored,
		Stats:             *stats,
		SecurityWarnings:  warnings,
	}
}

// maybeVendorRSC runs VendorRSC only for targets that can't install npm
// packages at runtime (Workers). Other targets ship node_modules and
// resolve at runtime, so vendoring is unnecessary.
//
// Failure policy:
//   - package missing + features.RSC == true  → fatal, clear error
//   - package missing + features.RSC == false → debug log, write stubs,
//     return errRSCVendoringSkipped
//   - package missing, any other error        → bubble up unchanged
//
// Non-Worker targets also return errRSCVendoringSkipped.
func maybeVendorRSC(
	opts *CompileOpts, features ManifestFeatures, react ReactVersion, log Logger,
) (*VendoredPackage, error) {
	if opts.Target != TargetCloudflareWorker {
		return nil, errRSCVendoringSkipped
	}

	vendored, err := VendorRSC(opts.StandaloneDir, opts.OutDir)
	if err == nil {
		logVendoredPackage(log, vendored)

		return vendored, nil
	}

	if !isMissingReactEdgeBuild(err) {
		return nil, fmt.Errorf("vendor RSC/SSR: %w", err)
	}

	// A missing primary OR SSR companion is fatal only when the app uses RSC.
	// %w on each sentinel keeps errors.Is working for callers above and lets
	// the message name the exact build that's absent.
	if features.RSC {
		return nil, fmt.Errorf(
			"RSC/SSR pages detected but a required React edge build is missing (%w).\n"+
				"Detected React: %[2]s.\n"+
				"Fix: at the app level, run `pnpm add react-dom@%[2]s react-server-dom-webpack@%[2]s`\n"+
				"(matching your React version), or ensure the standalone build includes\n"+
				"react, react-dom and react-server-dom-webpack under node_modules.\n"+
				"See _nextdeploy/runtime/vendor/README.md for details",
			err, react.Raw)
	}

	log.Debug("nextcompile: RSC/SSR edge builds not installed; app does not use RSC, skipping vendoring")

	stubErr := emitVendorStubs(opts.OutDir)
	if stubErr != nil {
		return nil, stubErr
	}

	return nil, errRSCVendoringSkipped
}

// isMissingReactEdgeBuild reports whether err is one of VendorRSC's
// "package or edge build not installed" sentinels.
func isMissingReactEdgeBuild(err error) bool {
	return errors.Is(err, ErrRSCPackageNotFound) ||
		errors.Is(err, ErrRSCServerEdgeNotFound) ||
		errors.Is(err, ErrRSCClientEdgeNotFound) ||
		errors.Is(err, ErrReactDOMPackageNotFound) ||
		errors.Is(err, ErrReactDOMServerNotFound)
}

// logVendoredPackage reports what VendorRSC copied.
func logVendoredPackage(log Logger, vendored *VendoredPackage) {
	log.Debug("nextcompile: vendored %s@%s (%s %s build, %d bytes) + %d SSR companion(s)",
		vendored.Name, vendored.Version, vendored.BuildKind, vendored.Format,
		vendored.Bytes, len(vendored.Extra))

	for i := range vendored.Extra {
		companion := &vendored.Extra[i]
		log.Debug("nextcompile:   companion %s (%s %s, %d bytes)",
			companion.Name, companion.BuildKind, companion.Format, companion.Bytes)
	}
}

// JS stubs written in place of the React edge builds when the app does not
// use RSC, so the runtime's static imports still resolve. Each throws a
// clear error if it is ever called.
const (
	vendorStubRSCPkgDir      = "react-server-dom-webpack"
	vendorStubServerEdgeFile = "server.edge.mjs"

	vendorStubRSCClientEdge = "export function createFromReadableStream() { " +
		"throw new Error(\"react-server-dom-webpack/client.edge not installed\"); }\n"
	vendorStubRSCServerEdge = "export function renderToReadableStream() { " +
		"throw new Error(\"react-server-dom-webpack/server.edge not installed\"); }\n"
	vendorStubReactDOMServerEdge = "export function renderToReadableStream() { " +
		"throw new Error(\"react-dom/server.edge not installed\"); }\n"
)

func emitVendorStubs(outDir string) error {
	vendorDir := filepath.Join(outDir, "_nextdeploy", "runtime", "vendor")
	stubs := []struct {
		pkgDir, file, body string
	}{
		{pkgDir: vendorStubRSCPkgDir, file: "client.edge.mjs", body: vendorStubRSCClientEdge},
		{pkgDir: vendorStubRSCPkgDir, file: vendorStubServerEdgeFile, body: vendorStubRSCServerEdge},
		{pkgDir: "react-dom", file: vendorStubServerEdgeFile, body: vendorStubReactDOMServerEdge},
	}

	for _, stub := range stubs {
		dir := filepath.Join(vendorDir, stub.pkgDir)

		err := os.MkdirAll(dir, compilerOutputDirPerm)
		if err != nil {
			return fmt.Errorf("create vendor stub dir %s: %w", dir, err)
		}

		path := filepath.Join(dir, stub.file)

		err = os.WriteFile(path, []byte(stub.body), compilerOutputFilePerm)
		if err != nil {
			return fmt.Errorf("write vendor stub %s: %w", path, err)
		}
	}

	return nil
}

// normalizeOpts fills in defensible defaults so the rest of the pipeline
// can assume a fully-populated CompileOpts.
func normalizeOpts(opts *CompileOpts) {
	if opts.Target == "" {
		opts.Target = TargetCloudflareWorker
	}

	if opts.OutDir == "" {
		opts.OutDir = filepath.Join(opts.StandaloneDir, ".nextdeploy-build")
	}

	if opts.Log == nil {
		opts.Log = nopLogger{}
	}
}

// ensureOutDir creates the bundle root with restrictive perms; see
// compilerOutputDirPerm. NOSONAR: chosen intentionally; do not widen to 0o755.
func ensureOutDir(dir string) error {
	err := os.MkdirAll(dir, compilerOutputDirPerm)
	if err != nil {
		return fmt.Errorf("create %s: %w", dir, err)
	}

	return nil
}

// hashBundle computes the deploy-skip digest deterministically for identical
// input: a NORMALIZED manifest (GeneratedAt zeroed — it's a wall-clock stamp)
// plus every other emitted file, each hashed by its baseDir-RELATIVE path
// (never the absolute path, which varies per machine/checkout) and content.
// Also returns the total byte count for CompileStats.BundleBytes.
func hashBundle(baseDir string, manifest *Manifest, paths []string) (hash string, total int64, err error) {
	norm := *manifest
	norm.GeneratedAt = "" // exclude the wall-clock stamp from the digest.

	manifestJSON, err := json.Marshal(norm)
	if err != nil {
		return "", 0, fmt.Errorf("marshal manifest for hash: %w", err)
	}

	hasher := sha256.New()
	hasher.Write([]byte("manifest\x00"))
	hasher.Write(manifestJSON)
	total = int64(len(manifestJSON))

	for _, path := range paths {
		data, readErr := os.ReadFile(path) // #nosec G304 — hashing the compiler's own output
		if readErr != nil {
			return "", 0, fmt.Errorf("read %s: %w", path, readErr)
		}

		rel, relErr := filepath.Rel(baseDir, path)
		if relErr != nil {
			rel = filepath.Base(path)
		}

		hasher.Write([]byte(filepath.ToSlash(rel)))
		hasher.Write([]byte{0})
		hasher.Write(data)
		total += int64(len(data))
	}

	return hex.EncodeToString(hasher.Sum(nil)), total, nil
}

// ── Stub phases (until dedicated files land) ─────────────────────────────────.

func deriveBindingsStub(refs []ModuleRef) []BindingHint {
	seen := map[string]struct{}{}

	var hints []BindingHint

	for i := range refs {
		ref := &refs[i]
		for _, env := range ref.EnvRefs {
			if _, ok := seen[env]; ok {
				continue
			}

			seen[env] = struct{}{}
			hints = append(hints, BindingHint{
				Kind:    "secret",
				Name:    env,
				Reason:  "referenced via process.env in compiled output",
				Sources: []string{ref.CompiledPath},
			})
		}
	}

	return hints
}

// elideDeadRoutes intentionally ships every scanned route.
//
// This is a decision, not an unfinished stub. A "dead route" would be a
// compiled module no request can reach — but the dispatcher resolves routes
// dynamically from the manifest, and dynamic segments, rewrites and middleware
// rewrites all defeat naive static reachability analysis. A wrong elision 404s
// a live route: a correctness bug traded for a few KB of bundle. Bad trade.
//
// The count is retained in the signature because CompileStats reports it, and
// because a future, *provably* safe elision (e.g. a compiled file with no
// exported handler that is absent from every manifest table) could fill it in.
func elideDeadRoutes(refs []ModuleRef, _ *RouteInfo) (kept []ModuleRef, elided int) {
	return refs, 0
}
