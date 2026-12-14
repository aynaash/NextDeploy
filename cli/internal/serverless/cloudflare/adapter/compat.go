package adapter

import (
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/aynaash/nextdeploy/v3/shared"
	"github.com/aynaash/nextdeploy/v3/shared/config"
	"github.com/aynaash/nextdeploy/v3/shared/nextcompile"
)

// errEmptyBundle reports a worker.mjs with no bytes.
var errEmptyBundle = errors.New("is empty (0 bytes)")

// errLegacyEdgeMiddleware stops a legacy-engine build whose middleware.ts was
// compiled for the Edge runtime.
var errLegacyEdgeMiddleware = errors.New("middleware cannot run on NextDeploy's legacy Cloudflare engine")

// Cloudflare Worker compressed script size thresholds (gzipped).
const (
	cfWorkerFreeGzipLimitBytes = 3 * 1024 * 1024  // 3 MiB free-tier limit.
	cfWorkerPaidGzipLimitBytes = 10 * 1024 * 1024 // 10 MiB paid-tier limit.

	// Minimum Cloudflare compatibility_date required when the Worker uses
	// NextServer or modern nodejs_compat built-ins (e.g. node:process, node:fs).
	minNextServerCompatDate = "2025-09-01"
	minLegacyCompatDate     = "2025-04-01"

	compatReportDirPerm = 0o750
	compatReportPerm    = 0o600

	categoryStubbedBuiltin = "stubbed_builtin"
	categoryTrimmedPackage = "trimmed_package"
)

// CapabilityStatus distinguishes detected app usage from actual adapter support.
type CapabilityStatus string

const (
	CapabilityUnused      CapabilityStatus = "unused"
	CapabilitySupported   CapabilityStatus = "supported"
	CapabilityConditional CapabilityStatus = "conditional"
	CapabilityUnsupported CapabilityStatus = "unsupported"
)

// FeatureCapability describes one Next.js capability for a given engine build.
type FeatureCapability struct {
	Feature  string           `json:"feature"`
	Detected bool             `json:"detected"`
	Status   CapabilityStatus `json:"status"`
	Note     string           `json:"note,omitempty"`
}

// ModuleClassification records how a Node built-in or trimmed package was
// handled during bundling so operators have full visibility into compatibility.
type ModuleClassification struct {
	Specifier         string   `json:"specifier"`
	Category          string   `json:"category"` // "native_builtin", "stubbed_builtin", "trimmed_package".
	FrameworkInternal bool     `json:"framework_internal"`
	Importers         []string `json:"importers,omitempty"`
	// Routes are the app routes whose server code loads one of Importers
	// (stubbed built-ins only; see stubRouteIndex). Empty when no route
	// entry lists the chunk, e.g. code only a dynamic import() loads.
	Routes []string `json:"routes,omitempty"`
}

// CompatibilityReport is written to <outDir>/_nextdeploy/compat-report.json
// after bundling so CI, CLI diagnostics, and agents can inspect exact runtime
// requirements, stubbed dependencies, capability statuses, and bundle metrics.
type CompatibilityReport struct {
	Engine                  string                 `json:"engine"`
	NextVersion             string                 `json:"next_version,omitempty"`
	ReactVersion            string                 `json:"react_version,omitempty"`
	MinCompatibilityDate    string                 `json:"min_compatibility_date"`
	ConfiguredCompatDate    string                 `json:"configured_compatibility_date,omitempty"`
	RequiredCompatFlags     []string               `json:"required_compatibility_flags"`
	BundleSHA256            string                 `json:"bundle_sha256"`
	BundleBytes             int64                  `json:"bundle_bytes"`
	BundleGzipBytes         int64                  `json:"bundle_gzip_bytes"`
	CompileDurationMS       int64                  `json:"compile_duration_ms"`
	EsbuildDurationMS       int64                  `json:"esbuild_duration_ms"`
	TotalDurationMS         int64                  `json:"total_duration_ms"`
	Features                []FeatureCapability    `json:"features"`
	NativeBuiltins          []string               `json:"native_builtins,omitempty"`
	PartialBuiltins         []string               `json:"partial_builtins,omitempty"`
	StubbedAppModules       []ModuleClassification `json:"stubbed_app_modules,omitempty"`
	StubbedFrameworkModules []ModuleClassification `json:"stubbed_framework_modules,omitempty"`
	TrimmedPackages         []ModuleClassification `json:"trimmed_packages,omitempty"`
	// StubRouteSmokePaths are the page routes without dynamic segments among
	// StubbedAppModules' routes: ship's post-deploy smoke check GETs them.
	// API routes and route handlers are listed in Routes but never requested.
	StubRouteSmokePaths []string `json:"stub_route_smoke_paths,omitempty"`
	Warnings            []string `json:"warnings,omitempty"`
}

// isPartialCompatBuiltin reports whether Cloudflare Workers exposes the
// Node.js built-in under nodejs_compat with partial/restricted semantics
// (e.g. outbound sockets only, no listening servers, DoH-only DNS).
func isPartialCompatBuiltin(specifier string) bool {
	switch specifier {
	case nodeNet, nodeTLS, nodeDNS, nodeDNSPromises, nodeModule:
		return true
	default:
		return false
	}
}

// requiresNextServerCompatDate reports whether a native built-in needs the
// newer compatibility_date (minNextServerCompatDate).
func requiresNextServerCompatDate(specifier string) bool {
	switch specifier {
	case nodeProcess, nodeDNS, nodeDNSPromises, nodeTimersPromises:
		return true
	default:
		return false
	}
}

// compatibilityTracker collects thread-safe module resolution events across
// esbuild's concurrent OnResolve callbacks.
type compatibilityTracker struct {
	mu               sync.Mutex
	nativeBuiltins   map[string]struct{}
	stubbedApp       map[string]map[string]struct{}
	stubbedFramework map[string]map[string]struct{}
	trimmed          map[string]map[string]struct{}
	// trimmedApp is the part of trimmed imported from outside Next.js
	// internals: code that can really run and get the stub.
	trimmedApp map[string]map[string]struct{}
}

func newCompatibilityTracker() *compatibilityTracker {
	return &compatibilityTracker{
		mu:               sync.Mutex{},
		nativeBuiltins:   make(map[string]struct{}),
		stubbedApp:       make(map[string]map[string]struct{}),
		stubbedFramework: make(map[string]map[string]struct{}),
		trimmed:          make(map[string]map[string]struct{}),
		trimmedApp:       make(map[string]map[string]struct{}),
	}
}

func (t *compatibilityTracker) recordNativeBuiltin(specifier string) {
	if t == nil {
		return
	}

	t.mu.Lock()
	t.nativeBuiltins[specifier] = struct{}{}
	t.mu.Unlock()
}

// recordStubbedAppBuiltin records a stubbed built-in imported by application
// code (the compatibility report warns about it).
func (t *compatibilityTracker) recordStubbedAppBuiltin(specifier, importer string) {
	if t == nil {
		return
	}

	t.mu.Lock()
	addImporter(t.stubbedApp, specifier, importer)
	t.mu.Unlock()
}

// recordStubbedFrameworkBuiltin records a stubbed built-in imported by
// Next.js / Turbopack / NextDeploy internals (expected dead-code requires).
func (t *compatibilityTracker) recordStubbedFrameworkBuiltin(specifier, importer string) {
	if t == nil {
		return
	}

	t.mu.Lock()
	addImporter(t.stubbedFramework, specifier, importer)
	t.mu.Unlock()
}

func (t *compatibilityTracker) recordTrimmedPackage(specifier, importer string) {
	if t == nil {
		return
	}

	t.mu.Lock()
	addImporter(t.trimmed, specifier, importer)

	if !isFrameworkInternalImporter(importer) {
		addImporter(t.trimmedApp, specifier, importer)
	}
	t.mu.Unlock()
}

// addImporter records specifier (and, when known, who imported it) in target.
func addImporter(target map[string]map[string]struct{}, specifier, importer string) {
	if _, ok := target[specifier]; !ok {
		target[specifier] = make(map[string]struct{})
	}

	if importer != "" {
		target[specifier][shortenImporter(importer)] = struct{}{}
	}
}

func shortenImporter(importer string) string {
	slash := filepath.ToSlash(importer)
	for _, marker := range []string{"/.next/", "/node_modules/", "/.nextdeploy-cf/"} {
		if idx := strings.Index(slash, marker); idx >= 0 {
			return slash[idx+1:]
		}
	}

	return filepath.Base(slash)
}

// trackerSnapshot is a sorted copy of everything a tracker recorded.
type trackerSnapshot struct {
	native   []string
	partial  []string
	stubApp  []ModuleClassification
	stubFw   []ModuleClassification
	trimmed  []ModuleClassification
	trimApp  []ModuleClassification
	needsNew bool // A native built-in requires minNextServerCompatDate.
}

func (t *compatibilityTracker) snapshot() trackerSnapshot {
	t.mu.Lock()
	defer t.mu.Unlock()

	snap := trackerSnapshot{
		native:   make([]string, 0, len(t.nativeBuiltins)),
		partial:  nil,
		stubApp:  mapToClassifications(t.stubbedApp, categoryStubbedBuiltin, false),
		stubFw:   mapToClassifications(t.stubbedFramework, categoryStubbedBuiltin, true),
		trimmed:  mapToClassifications(t.trimmed, categoryTrimmedPackage, false),
		trimApp:  mapToClassifications(t.trimmedApp, categoryTrimmedPackage, false),
		needsNew: false,
	}

	for specifier := range t.nativeBuiltins {
		snap.native = append(snap.native, specifier)
		if isPartialCompatBuiltin(specifier) {
			snap.partial = append(snap.partial, specifier)
		}

		if requiresNextServerCompatDate(specifier) {
			snap.needsNew = true
		}
	}

	slices.Sort(snap.native)
	slices.Sort(snap.partial)

	return snap
}

func mapToClassifications(
	importersBySpec map[string]map[string]struct{}, category string, frameworkInternal bool,
) []ModuleClassification {
	if len(importersBySpec) == 0 {
		return nil
	}

	specs := make([]string, 0, len(importersBySpec))
	for spec := range importersBySpec {
		specs = append(specs, spec)
	}

	slices.Sort(specs)

	out := make([]ModuleClassification, 0, len(specs))
	for _, spec := range specs {
		importers := make([]string, 0, len(importersBySpec[spec]))
		for imp := range importersBySpec[spec] {
			importers = append(importers, imp)
		}

		slices.Sort(importers)
		out = append(out, ModuleClassification{
			Specifier:         spec,
			Category:          category,
			FrameworkInternal: frameworkInternal,
			Importers:         importers,
			Routes:            nil,
		})
	}

	return out
}

// hasKVBinding reports whether any KV namespace binding is configured.
func hasKVBinding(cfg *config.NextDeployConfig) bool {
	cfCfg := cloudflareConfig(cfg)

	return cfCfg != nil && cfCfg.Bindings != nil && len(cfCfg.Bindings.KV) > 0
}

// evaluateFeatureCapabilities converts detected manifest flags into
// engine-aware capability statuses (unused / supported / conditional / unsupported).
func evaluateFeatureCapabilities(
	engine nextcompile.Engine, features nextcompile.ManifestFeatures, cfg *config.NextDeployConfig,
) []FeatureCapability {
	isNextServer := engine == nextcompile.EngineNextServer

	// capabilityEntry reports one feature: unused when not detected, otherwise
	// the engine-specific status and note.
	capabilityEntry := func(name string, detected bool, supportedStatus CapabilityStatus, note string) FeatureCapability {
		if !detected {
			return FeatureCapability{Feature: name, Detected: false, Status: CapabilityUnused, Note: ""}
		}

		return FeatureCapability{Feature: name, Detected: true, Status: supportedStatus, Note: note}
	}

	pprStatus := CapabilityUnsupported
	pprNote := "PPR requires the nextserver engine on Cloudflare Workers"

	if isNextServer {
		pprStatus = CapabilityConditional
		pprNote = "Supported via NextNodeServer + R2 CacheHandler"
	}

	isrNote := "Backed by R2 CacheHandler (add KV binding NEXTCOMPILE_CACHE for cross-isolate tag revalidation)"
	if hasKVBinding(cfg) {
		isrNote = "Backed by R2 CacheHandler + KV tag index"
	}

	// The legacy engine (webpack builds) runs a Node.js-runtime middleware.ts
	// and proxy.ts through Next's own compiled adapter; an Edge-runtime
	// middleware.ts fails the build there (legacyEdgeMiddlewareError). It
	// ignores i18n locale routing. It is maintenance-only, so report exactly
	// that instead of claiming full support.
	middlewareStatus, proxyStatus, i18nStatus := CapabilitySupported, CapabilitySupported, CapabilitySupported
	middlewareNote, proxyNote, i18nNote := "Edge Middleware", "Next.js Proxy", "Locale routing"

	if !isNextServer {
		middlewareStatus, i18nStatus = CapabilityConditional, CapabilityUnsupported
		middlewareNote = "Node.js-runtime middleware runs on the legacy (webpack) engine; " +
			"Edge-runtime middleware is refused at build. " + upgradeHint
		proxyNote = "Next.js Proxy (Node.js runtime) runs on the legacy (webpack) engine."
		i18nNote = "Locale routing is ignored by the legacy (webpack) engine; middleware rewrites are " +
			"routed without their locale prefix. " + upgradeHint
	}

	return []FeatureCapability{
		capabilityEntry("rsc", features.RSC, CapabilitySupported, "React Server Components"),
		capabilityEntry("serverActions", features.ServerActions, CapabilitySupported, "Server Actions"),
		capabilityEntry("middleware", features.Middleware, middlewareStatus, middlewareNote),
		capabilityEntry("proxy", features.Proxy, proxyStatus, proxyNote),
		capabilityEntry("isr", features.ISR, CapabilityConditional, isrNote),
		capabilityEntry("imageOptimization", features.ImageOptimize, CapabilityConditional,
			"Served via /_next/image edge handler (R2 / CF Images)"),
		capabilityEntry("i18n", features.I18n, i18nStatus, i18nNote),
		capabilityEntry("ppr", features.PPR, pprStatus, pprNote),
		capabilityEntry("after", features.After, CapabilitySupported, "Runs via ctx.waitUntil"),
	}
}

// bundleOutput describes the final worker.mjs artifact.
type bundleOutput struct {
	rawBytes  int64
	gzipBytes int64
	sha256    string // Hex.
}

// inspectWorkerOutput validates the final worker.mjs artifact and returns its
// uncompressed size, gzipped size, and deterministic SHA-256 fingerprint.
func inspectWorkerOutput(workerPath string) (_ bundleOutput, err error) {
	file, err := os.Open(workerPath) // #nosec G304 — reading our own bundle output
	if err != nil {
		return bundleOutput{}, fmt.Errorf("open worker bundle: %w", err)
	}

	defer func() {
		closeErr := file.Close()
		if closeErr != nil && err == nil {
			err = fmt.Errorf("close worker bundle: %w", closeErr)
		}
	}()

	hasher := sha256.New()
	counter := &countingWriter{n: 0}
	gzipWriter := gzip.NewWriter(counter)

	size, copyErr := io.Copy(io.MultiWriter(hasher, gzipWriter), file)
	if copyErr != nil {
		return bundleOutput{}, errors.Join(fmt.Errorf("hash/gzip worker bundle: %w", copyErr), gzipWriter.Close())
	}

	closeErr := gzipWriter.Close()
	if closeErr != nil {
		return bundleOutput{}, fmt.Errorf("finalize gzip worker bundle: %w", closeErr)
	}

	if size == 0 {
		return bundleOutput{}, fmt.Errorf("worker bundle %s %w", workerPath, errEmptyBundle)
	}

	return bundleOutput{rawBytes: size, gzipBytes: counter.n, sha256: hex.EncodeToString(hasher.Sum(nil))}, nil
}

type countingWriter struct{ n int64 }

func (w *countingWriter) Write(p []byte) (int, error) {
	w.n += int64(len(p))

	return len(p), nil
}

// bundleMetrics carries the size and timing measurements of one build.
type bundleMetrics struct {
	output     bundleOutput
	compileDur time.Duration
	esbuildDur time.Duration
	totalDur   time.Duration
}

// minCompatDate returns the oldest compatibility_date the bundle can run on.
func minCompatDate(engine nextcompile.Engine, snap *trackerSnapshot) string {
	if engine == nextcompile.EngineNextServer || snap.needsNew {
		return minNextServerCompatDate
	}

	return minLegacyCompatDate
}

// configuredCompatDate returns serverless.cloudflare.compatibility_date.
func configuredCompatDate(cfg *config.NextDeployConfig) string {
	cfCfg := cloudflareConfig(cfg)
	if cfCfg == nil {
		return ""
	}

	return cfCfg.CompatibilityDate
}

// gzipSizeWarning warns when the compressed bundle exceeds a Workers plan
// limit, or returns "".
func gzipSizeWarning(gzipBytes int64) string {
	switch {
	case gzipBytes > cfWorkerPaidGzipLimitBytes:
		return fmt.Sprintf(
			"compressed worker bundle is %s, exceeding Cloudflare Workers paid-tier 10 MiB compressed limit",
			humanBytes(gzipBytes),
		)
	case gzipBytes > cfWorkerFreeGzipLimitBytes:
		return fmt.Sprintf(
			"compressed worker bundle is %s, exceeding Cloudflare Workers free-tier 3 MiB limit "+
				"(requires Workers Paid plan)",
			humanBytes(gzipBytes),
		)
	default:
		return ""
	}
}

// compatWarnings collects the report's operator-facing warnings, the legacy
// engine upgrade notice first.
func compatWarnings(
	engine nextcompile.Engine, requested string, features nextcompile.ManifestFeatures,
	configuredDate, minDate string, gzipBytes int64, stubApp, trimApp []ModuleClassification,
) []string {
	var warnings []string

	appendIf := func(warning string) {
		if warning != "" {
			warnings = append(warnings, warning)
		}
	}

	appendIf(legacyEngineNotice(engine, requested, features))

	appendIf(config.CFCompatDateAdvice(configuredDate))

	if configuredDate != "" && configuredDate < minDate {
		appendIf(fmt.Sprintf(
			"cloudflare.compatibility_date is %q, which is older than %q recommended for engine=%s "+
				"(node:* built-ins may fail at runtime)",
			configuredDate, minDate, engine,
		))
	}

	appendIf(gzipSizeWarning(gzipBytes))

	appendIf(stubbedModulesWarning(stubApp))

	appendIf(trimmedPackagesWarning(trimApp))

	return warnings
}

// trimmedPackagesWarning names every package the nextserver engine replaces
// with an inert stub (sharp, typescript, webpack, @babel/*, ...) that code
// outside Next.js internals imports: there the stub can really be called.
func trimmedPackagesWarning(trimApp []ModuleClassification) string {
	if len(trimApp) == 0 {
		return ""
	}

	parts := make([]string, 0, len(trimApp))
	for i := range trimApp {
		trimmed := &trimApp[i]
		parts = append(parts, fmt.Sprintf("%s (%s)", trimmed.Specifier, fileCount(len(trimmed.Importers))))
	}

	return "Packages NextDeploy leaves out of the Worker (build tools and native binaries) are imported " +
		"by your code and replaced with an inert stub, so what they return is not real: " +
		strings.Join(parts, ", ") +
		". compat-report.json (trimmed_packages) lists the files, so you know which pages to test"
}

// maxWarningRoutes caps how many routes the stub warning names per module;
// compat-report.json lists them all.
const maxWarningRoutes = 5

// stubbedModulesWarning sums up every Node built-in that code outside
// Next.js internals imports and workerd lacks, in one line: for each module
// the routes that load it ("child_process stubbed. Used by: /api/agent,
// /admin."), or its file count when no route entry lists the code.
// compat-report.json lists the files and routes.
func stubbedModulesWarning(stubApp []ModuleClassification) string {
	if len(stubApp) == 0 {
		return ""
	}

	parts := make([]string, 0, len(stubApp))
	withRoutes := false

	for i := range stubApp {
		stubbed := &stubApp[i]
		if len(stubbed.Routes) == 0 {
			parts = append(parts, fmt.Sprintf("%s stubbed (%s, no route found).",
				stubbed.Specifier, fileCount(len(stubbed.Importers))))

			continue
		}

		withRoutes = true

		parts = append(parts, fmt.Sprintf("%s stubbed. Used by: %s.", stubbed.Specifier, routeList(stubbed.Routes)))
	}

	advice := "compat-report.json (stubbed_app_modules) lists the files, so you know which pages to test"
	if withRoutes {
		advice = "Test these routes after deploy. compat-report.json (stubbed_app_modules) lists the files and routes"
	}

	return "Node built-ins workerd doesn't provide were stubbed, so calling them fails on Workers: " +
		strings.Join(parts, " ") +
		" Usually a dependency's Node-only path the app never runs. " + advice
}

// routeList joins routes, naming at most maxWarningRoutes.
func routeList(routes []string) string {
	if len(routes) <= maxWarningRoutes {
		return strings.Join(routes, ", ")
	}

	return fmt.Sprintf("%s and %d more", strings.Join(routes[:maxWarningRoutes], ", "), len(routes)-maxWarningRoutes)
}

// fileCount is "1 file" or "N files".
func fileCount(n int) string {
	if n == 1 {
		return "1 file"
	}

	return fmt.Sprintf("%d files", n)
}

func buildCompatibilityReport(
	bundle *nextcompile.CompiledBundle,
	features nextcompile.ManifestFeatures,
	cfg *config.NextDeployConfig,
	tracker *compatibilityTracker,
	routes *stubRouteIndex,
	metrics bundleMetrics,
) CompatibilityReport {
	snap := tracker.snapshot()
	smokePaths := routes.withStubRoutes(snap.stubApp)
	minDate := minCompatDate(bundle.ResolvedEngine, &snap)
	configuredDate := configuredCompatDate(cfg)

	return CompatibilityReport{
		Engine:                  string(bundle.ResolvedEngine),
		NextVersion:             bundle.DetectedVersion.Raw,
		ReactVersion:            bundle.DetectedReact.Raw,
		MinCompatibilityDate:    minDate,
		ConfiguredCompatDate:    configuredDate,
		RequiredCompatFlags:     requiredCompatFlags(configuredDate),
		BundleSHA256:            metrics.output.sha256,
		BundleBytes:             metrics.output.rawBytes,
		BundleGzipBytes:         metrics.output.gzipBytes,
		CompileDurationMS:       metrics.compileDur.Milliseconds(),
		EsbuildDurationMS:       metrics.esbuildDur.Milliseconds(),
		TotalDurationMS:         metrics.totalDur.Milliseconds(),
		Features:                evaluateFeatureCapabilities(bundle.ResolvedEngine, features, cfg),
		NativeBuiltins:          snap.native,
		PartialBuiltins:         snap.partial,
		StubbedAppModules:       snap.stubApp,
		StubbedFrameworkModules: snap.stubFw,
		TrimmedPackages:         snap.trimmed,
		StubRouteSmokePaths:     smokePaths,
		// VULNERABLE banners first: they are the ones an operator must act on.
		Warnings: append(append([]string(nil), bundle.SecurityWarnings...),
			compatWarnings(bundle.ResolvedEngine, requestedEngine(cfg), features,
				configuredDate, minDate, metrics.output.gzipBytes, snap.stubApp, snap.trimApp)...),
	}
}

func emitCompatibilityReport(report *CompatibilityReport, reportPath string, log *shared.Logger) {
	data, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		log.Debug("Could not marshal compatibility report (%v)", err)

		return
	}

	data = append(data, '\n')

	err = os.MkdirAll(filepath.Dir(reportPath), compatReportDirPerm)
	if err != nil {
		log.Debug("Could not create compatibility report directory (%v)", err)

		return
	}

	err = os.WriteFile(reportPath, data, compatReportPerm)
	if err != nil {
		log.Debug("Could not write compatibility report (%v)", err)
	}
}

// upgradeHint is the action NextDeploy recommends to anyone on the legacy
// engine: get onto Turbopack, which runs Next.js's own server on Workers.
const upgradeHint = "Upgrade to Next.js 16 (Turbopack by default) or build with " +
	"`next build --turbopack` (Next.js 15.5+)."

func requestedEngine(cfg *config.NextDeployConfig) string {
	if cfg == nil || cfg.Serverless == nil {
		return "auto"
	}

	return cfg.Serverless.Cloudflare.ResolveEngine() // nil-safe.
}

// legacyEngineNotice tells users on the legacy engine to upgrade. NextDeploy's
// Cloudflare support targets the latest Next.js: Turbopack builds run on the
// nextserver engine (Next.js's own server). Webpack builds fall back to the
// legacy engine, a hand-written runtime that is maintenance-only and lacks
// Edge-runtime middleware, Pages Router, next.config redirects/rewrites/headers
// and i18n.
// Returns "" when the build is on nextserver.
func legacyEngineNotice(resolved nextcompile.Engine, requested string, features nextcompile.ManifestFeatures) string {
	if resolved != nextcompile.EngineLegacy {
		return ""
	}

	impact := "Pages Router, Edge-runtime middleware and next.config redirects/rewrites/headers are not supported there."
	if affected := legacyAffectedFeatures(features); len(affected) > 0 {
		impact = "In this app: " + strings.Join(affected, "; ") +
			". Pages Router and next.config redirects/rewrites/headers are not supported either."
	}

	if requested == string(nextcompile.EngineLegacy) {
		return "cloudflare.engine is set to \"legacy\", a maintenance-only engine. " + impact +
			" Remove the setting (or use \"auto\") once the app builds with Turbopack. " + upgradeHint
	}

	return "This app was built with webpack, so it runs on NextDeploy's legacy Cloudflare engine, " +
		"which is maintenance-only. " + impact + " " + upgradeHint
}

// legacyEdgeMiddlewareError fails a legacy-engine build that has Edge-runtime
// middleware. webpack compiles it to a middleware.js that only registers
// itself on self._ENTRIES for Next's edge sandbox and exports nothing the
// legacy runtime can call: deployed, every request it matches would be a 500
// (the runtime refuses rather than skip the app's auth checks). Nil for
// nextserver builds and for builds without Edge middleware.
func legacyEdgeMiddlewareError(
	resolved nextcompile.Engine, requested string, features nextcompile.ManifestFeatures, standaloneDir, distDir string,
) error {
	if resolved != nextcompile.EngineLegacy || !nextcompile.HasEdgeMiddleware(standaloneDir, distDir) {
		return nil
	}

	features.Middleware = true

	return fmt.Errorf(
		"%w: its Edge-runtime middleware.js registers itself on self._ENTRIES and exports nothing the legacy "+
			"runtime can call, so every request it matches would fail. %s",
		errLegacyEdgeMiddleware, legacyEngineNotice(resolved, requested, features))
}

// legacyAffectedFeatures lists the app features the legacy engine limits or
// drops. Node.js-runtime middleware and proxy.ts run there (an Edge-runtime
// middleware.ts fails the build: legacyEdgeMiddlewareError), so neither is
// listed as not running.
func legacyAffectedFeatures(features nextcompile.ManifestFeatures) []string {
	var affected []string
	if features.Middleware {
		affected = append(affected, "middleware runs only on the Node.js runtime (Edge-runtime middleware is refused)")
	}

	if features.I18n {
		affected = append(affected, "i18n locale routing is ignored")
	}

	if features.PPR {
		affected = append(affected, "Partial Prerendering is unsupported")
	}

	return affected
}

// requiredCompatFlags lists the flags the bundle needs on configuredDate (the
// latest default when unset): none once workerd enables Node.js compatibility
// by default.
func requiredCompatFlags(configuredDate string) []string {
	if configuredDate == "" {
		configuredDate = config.LatestCFCompatDate
	}

	if config.CFNodeCompatIsDefault(configuredDate) {
		return []string{}
	}

	return []string{"nodejs_compat"}
}
