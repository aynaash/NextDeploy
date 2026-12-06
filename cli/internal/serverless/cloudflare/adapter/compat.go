package adapter

import (
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/aynaash/nextdeploy/shared"
	"github.com/aynaash/nextdeploy/shared/config"
	"github.com/aynaash/nextdeploy/shared/nextcompile"
)

// Cloudflare Worker compressed script size thresholds (gzipped).
const (
	cfWorkerFreeGzipLimitBytes = 3 * 1024 * 1024  // 3 MiB free-tier limit
	cfWorkerPaidGzipLimitBytes = 10 * 1024 * 1024 // 10 MiB paid-tier limit

	// Minimum Cloudflare compatibility_date required when the Worker uses
	// NextServer or modern nodejs_compat built-ins (e.g. node:process, node:fs).
	minNextServerCompatDate = "2025-09-01"
	minLegacyCompatDate     = "2025-04-01"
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
	Category          string   `json:"category"` // "native_builtin", "stubbed_builtin", "trimmed_package"
	FrameworkInternal bool     `json:"framework_internal"`
	Importers         []string `json:"importers,omitempty"`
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
	Warnings                []string               `json:"warnings,omitempty"`
}

// partialCompatBuiltins lists Node.js built-ins that Cloudflare Workers
// exposes under nodejs_compat with partial/restricted semantics (e.g. outbound
// sockets only, no listening servers, DoH-only DNS).
var partialCompatBuiltins = map[string]bool{
	"net":          true,
	"tls":          true,
	"dns":          true,
	"dns/promises": true,
	"module":       true,
}

// compatibilityTracker collects thread-safe module resolution events across
// esbuild's concurrent OnResolve callbacks.
type compatibilityTracker struct {
	mu               sync.Mutex
	nativeBuiltins   map[string]struct{}
	stubbedApp       map[string]map[string]struct{}
	stubbedFramework map[string]map[string]struct{}
	trimmed          map[string]map[string]struct{}
}

func newCompatibilityTracker() *compatibilityTracker {
	return &compatibilityTracker{
		nativeBuiltins:   make(map[string]struct{}),
		stubbedApp:       make(map[string]map[string]struct{}),
		stubbedFramework: make(map[string]map[string]struct{}),
		trimmed:          make(map[string]map[string]struct{}),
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

func (t *compatibilityTracker) recordStubbedBuiltin(specifier, importer string, frameworkInternal bool) {
	if t == nil {
		return
	}

	t.mu.Lock()

	target := t.stubbedApp
	if frameworkInternal {
		target = t.stubbedFramework
	}

	if _, ok := target[specifier]; !ok {
		target[specifier] = make(map[string]struct{})
	}

	if importer != "" {
		target[specifier][shortenImporter(importer)] = struct{}{}
	}
	t.mu.Unlock()
}

func (t *compatibilityTracker) recordTrimmedPackage(specifier, importer string) {
	if t == nil {
		return
	}

	t.mu.Lock()
	if _, ok := t.trimmed[specifier]; !ok {
		t.trimmed[specifier] = make(map[string]struct{})
	}

	if importer != "" {
		t.trimmed[specifier][shortenImporter(importer)] = struct{}{}
	}
	t.mu.Unlock()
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

func mapToClassifications(m map[string]map[string]struct{}, category string, frameworkInternal bool) []ModuleClassification {
	if len(m) == 0 {
		return nil
	}

	specs := make([]string, 0, len(m))
	for s := range m {
		specs = append(specs, s)
	}

	sort.Strings(specs)

	out := make([]ModuleClassification, 0, len(specs))
	for _, s := range specs {
		importers := make([]string, 0, len(m[s]))
		for imp := range m[s] {
			importers = append(importers, imp)
		}

		sort.Strings(importers)
		out = append(out, ModuleClassification{
			Specifier:         s,
			Category:          category,
			FrameworkInternal: frameworkInternal,
			Importers:         importers,
		})
	}

	return out
}

// evaluateFeatureCapabilities converts detected manifest flags into
// engine-aware capability statuses (unused / supported / conditional / unsupported).
func evaluateFeatureCapabilities(engine nextcompile.Engine, f nextcompile.ManifestFeatures, cfg *config.NextDeployConfig) []FeatureCapability {
	isNextServer := engine == nextcompile.EngineNextServer
	hasKV := cfg != nil && cfg.Serverless != nil && cfg.Serverless.Cloudflare != nil &&
		cfg.Serverless.Cloudflare.Bindings != nil && len(cfg.Serverless.Cloudflare.Bindings.KV) > 0

	capEntry := func(name string, detected bool, supportedStatus CapabilityStatus, note string) FeatureCapability {
		if !detected {
			return FeatureCapability{Feature: name, Detected: false, Status: CapabilityUnused}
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
	if hasKV {
		isrNote = "Backed by R2 CacheHandler + KV tag index"
	}

	// The legacy engine (webpack builds) doesn't load middleware/proxy and
	// ignores i18n routing; it is maintenance-only, so report that honestly
	// instead of claiming support.
	routingStatus, middlewareNote, proxyNote, i18nNote := CapabilitySupported, "Edge Middleware", "Next.js Proxy", "Locale routing"
	if !isNextServer {
		routingStatus = CapabilityUnsupported
		middlewareNote = "Not run by the legacy (webpack) engine. " + upgradeHint
		proxyNote = "Not run by the legacy (webpack) engine. " + upgradeHint
		i18nNote = "Locale routing is ignored by the legacy (webpack) engine. " + upgradeHint
	}

	return []FeatureCapability{
		capEntry("rsc", f.RSC, CapabilitySupported, "React Server Components"),
		capEntry("serverActions", f.ServerActions, CapabilitySupported, "Server Actions"),
		capEntry("middleware", f.Middleware, routingStatus, middlewareNote),
		capEntry("proxy", f.Proxy, routingStatus, proxyNote),
		capEntry("isr", f.ISR, CapabilityConditional, isrNote),
		capEntry("imageOptimization", f.ImageOptimize, CapabilityConditional, "Served via /_next/image edge handler (R2 / CF Images)"),
		capEntry("i18n", f.I18n, routingStatus, i18nNote),
		capEntry("ppr", f.PPR, pprStatus, pprNote),
		capEntry("after", f.After, CapabilitySupported, "Runs via ctx.waitUntil"),
	}
}

// inspectWorkerOutput validates the final worker.mjs artifact and returns its
// uncompressed size, gzipped size, and deterministic SHA-256 fingerprint.
func inspectWorkerOutput(workerPath string) (rawBytes, gzipBytes int64, shaHex string, err error) {
	f, err := os.Open(workerPath) // #nosec G304 — reading our own bundle output
	if err != nil {
		return 0, 0, "", fmt.Errorf("open worker bundle: %w", err)
	}
	defer f.Close()

	hasher := sha256.New()
	cw := &countingWriter{}
	gz := gzip.NewWriter(cw)

	n, copyErr := io.Copy(io.MultiWriter(hasher, gz), f)
	if copyErr != nil {
		_ = gz.Close()

		return 0, 0, "", fmt.Errorf("hash/gzip worker bundle: %w", copyErr)
	}

	closeErr := gz.Close()
	if closeErr != nil {
		return 0, 0, "", fmt.Errorf("finalize gzip worker bundle: %w", closeErr)
	}

	if n == 0 {
		return 0, 0, "", fmt.Errorf("worker bundle %s is empty (0 bytes)", workerPath)
	}

	return n, cw.n, hex.EncodeToString(hasher.Sum(nil)), nil
}

type countingWriter struct{ n int64 }

func (w *countingWriter) Write(p []byte) (int, error) {
	w.n += int64(len(p))

	return len(p), nil
}

func buildCompatibilityReport(
	bundle *nextcompile.CompiledBundle,
	features nextcompile.ManifestFeatures,
	cfg *config.NextDeployConfig,
	tracker *compatibilityTracker,
	rawBytes, gzipBytes int64,
	bundleSHA string,
	compileDur, esbuildDur, totalDur time.Duration,
) CompatibilityReport {
	tracker.mu.Lock()
	native := make([]string, 0, len(tracker.nativeBuiltins))

	var partial []string

	for s := range tracker.nativeBuiltins {
		native = append(native, s)
		if partialCompatBuiltins[s] {
			partial = append(partial, s)
		}
	}

	sort.Strings(native)
	sort.Strings(partial)

	stubApp := mapToClassifications(tracker.stubbedApp, "stubbed_builtin", false)
	stubFw := mapToClassifications(tracker.stubbedFramework, "stubbed_builtin", true)
	trimmed := mapToClassifications(tracker.trimmed, "trimmed_package", false)
	tracker.mu.Unlock()

	minDate := minLegacyCompatDate
	if bundle.ResolvedEngine == nextcompile.EngineNextServer {
		minDate = minNextServerCompatDate
	}

	for _, s := range native {
		if s == "process" || s == "dns" || s == "dns/promises" || s == "timers/promises" {
			minDate = minNextServerCompatDate

			break
		}
	}

	configuredDate := ""
	if cfg != nil && cfg.Serverless != nil && cfg.Serverless.Cloudflare != nil {
		configuredDate = cfg.Serverless.Cloudflare.CompatibilityDate
	}

	var warnings []string
	if notice := legacyEngineNotice(bundle.ResolvedEngine, requestedEngine(cfg), features); notice != "" {
		warnings = append(warnings, notice)
	}

	if configuredDate != "" && configuredDate < minDate {
		warnings = append(warnings, fmt.Sprintf(
			"cloudflare.compatibility_date is %q, which is older than %q recommended for engine=%s (node:* built-ins may fail at runtime)",
			configuredDate, minDate, bundle.ResolvedEngine,
		))
	}

	if gzipBytes > cfWorkerPaidGzipLimitBytes {
		warnings = append(warnings, fmt.Sprintf(
			"compressed worker bundle is %s, exceeding Cloudflare Workers paid-tier 10 MiB compressed limit",
			humanBytes(gzipBytes),
		))
	} else if gzipBytes > cfWorkerFreeGzipLimitBytes {
		warnings = append(warnings, fmt.Sprintf(
			"compressed worker bundle is %s, exceeding Cloudflare Workers free-tier 3 MiB limit (requires Workers Paid plan)",
			humanBytes(gzipBytes),
		))
	}

	for _, s := range stubApp {
		warnings = append(warnings, fmt.Sprintf(
			"unsupported Node built-in %q is imported outside Next.js internals (%v) and was stubbed",
			s.Specifier, s.Importers,
		))
	}

	return CompatibilityReport{
		Engine:                  string(bundle.ResolvedEngine),
		NextVersion:             bundle.DetectedVersion.Raw,
		ReactVersion:            bundle.DetectedReact.Raw,
		MinCompatibilityDate:    minDate,
		ConfiguredCompatDate:    configuredDate,
		RequiredCompatFlags:     []string{"nodejs_compat"},
		BundleSHA256:            bundleSHA,
		BundleBytes:             rawBytes,
		BundleGzipBytes:         gzipBytes,
		CompileDurationMS:       compileDur.Milliseconds(),
		EsbuildDurationMS:       esbuildDur.Milliseconds(),
		TotalDurationMS:         totalDur.Milliseconds(),
		Features:                evaluateFeatureCapabilities(bundle.ResolvedEngine, features, cfg),
		NativeBuiltins:          native,
		PartialBuiltins:         partial,
		StubbedAppModules:       stubApp,
		StubbedFrameworkModules: stubFw,
		TrimmedPackages:         trimmed,
		Warnings:                warnings,
	}
}

func emitCompatibilityReport(report CompatibilityReport, reportPath string, log *shared.Logger) {
	data, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		log.Debug("Could not marshal compatibility report (%v)", err)

		return
	}

	data = append(data, '\n')

	if err := os.MkdirAll(filepath.Dir(reportPath), 0o750); err != nil {
		log.Debug("Could not create compatibility report directory (%v)", err)

		return
	}

	if err := os.WriteFile(reportPath, data, 0o600); err != nil {
		log.Debug("Could not write compatibility report (%v)", err)
	}
}

// upgradeHint is the action NextDeploy recommends to anyone on the legacy
// engine: get onto Turbopack, which runs Next.js's own server on Workers.
const upgradeHint = "Upgrade to Next.js 16 (Turbopack by default) or build with `next build --turbopack` (Next.js 15.5+)."

func requestedEngine(cfg *config.NextDeployConfig) string {
	if cfg == nil || cfg.Serverless == nil {
		return "auto"
	}

	return cfg.Serverless.Cloudflare.ResolveEngine() // nil-safe
}

// legacyEngineNotice tells users on the legacy engine to upgrade. NextDeploy's
// Cloudflare support targets the latest Next.js: Turbopack builds run on the
// nextserver engine (Next.js's own server). Webpack builds fall back to the
// legacy engine, a hand-written runtime that is maintenance-only and lacks
// middleware, Pages Router, next.config redirects/rewrites/headers and i18n.
// Returns "" when the build is on nextserver.
func legacyEngineNotice(resolved nextcompile.Engine, requested string, f nextcompile.ManifestFeatures) string {
	if resolved != nextcompile.EngineLegacy {
		return ""
	}

	var affected []string
	if f.Middleware {
		affected = append(affected, "middleware will not run")
	}

	if f.Proxy {
		affected = append(affected, "proxy.ts will not run")
	}

	if f.I18n {
		affected = append(affected, "i18n locale routing is ignored")
	}

	if f.PPR {
		affected = append(affected, "Partial Prerendering is unsupported")
	}

	impact := "Pages Router, middleware and next.config redirects/rewrites/headers are not supported there."
	if len(affected) > 0 {
		impact = "In this app: " + strings.Join(affected, "; ") + ". Pages Router and next.config redirects/rewrites/headers are not supported either."
	}

	if requested == string(nextcompile.EngineLegacy) {
		return "cloudflare.engine is set to \"legacy\", a maintenance-only engine. " + impact +
			" Remove the setting (or use \"auto\") once the app builds with Turbopack. " + upgradeHint
	}

	return "This app was built with webpack, so it runs on NextDeploy's legacy Cloudflare engine, which is maintenance-only. " +
		impact + " " + upgradeHint
}
