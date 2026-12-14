package adapter

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aynaash/nextdeploy/v3/shared/nextcompile"
)

// routingFeatures returns manifest features with only the given routing
// flags set.
func routingFeatures(middleware, proxy, i18n bool) nextcompile.ManifestFeatures {
	var features nextcompile.ManifestFeatures

	features.Middleware = middleware
	features.Proxy = proxy
	features.I18n = i18n

	return features
}

func TestLegacyEngineNotice(t *testing.T) {
	features := routingFeatures(true, false, true)

	got := legacyEngineNotice(nextcompile.EngineNextServer, "auto", features)
	if got != "" {
		t.Fatalf("Turbopack/nextserver builds must not get an upgrade notice, got %q", got)
	}

	auto := legacyEngineNotice(nextcompile.EngineLegacy, "auto", features)
	for _, want := range []string{
		"built with webpack", "middleware runs only on the Node.js runtime", "i18n locale routing is ignored", "Next.js 16",
		"next build --turbopack",
	} {
		if !strings.Contains(auto, want) {
			t.Errorf("auto-detected webpack notice missing %q:\n%s", want, auto)
		}
	}

	forced := legacyEngineNotice(nextcompile.EngineLegacy, "legacy", routingFeatures(false, false, false))
	for _, want := range []string{`cloudflare.engine is set to "legacy"`, "Pages Router", "next build --turbopack"} {
		if !strings.Contains(forced, want) {
			t.Errorf("forced-legacy notice missing %q:\n%s", want, forced)
		}
	}
}

func TestLegacyEngineNotice_ExactText(t *testing.T) {
	t.Parallel()

	features := routingFeatures(true, true, true)
	features.PPR = true

	// Round 6 #9: Node-runtime middleware and proxy.ts do run on the legacy
	// engine (an Edge-runtime middleware fails the build instead), so the
	// notice no longer claims they "will not run".
	want := "This app was built with webpack, so it runs on NextDeploy's legacy Cloudflare engine, " +
		"which is maintenance-only. In this app: middleware runs only on the Node.js runtime " +
		"(Edge-runtime middleware is refused); i18n locale routing is ignored; Partial Prerendering is " +
		"unsupported. Pages Router and " +
		"next.config redirects/rewrites/headers are not supported either. Upgrade to Next.js 16 " +
		"(Turbopack by default) or build with `next build --turbopack` (Next.js 15.5+)."

	got := legacyEngineNotice(nextcompile.EngineLegacy, "auto", features)
	if got != want {
		t.Fatalf("notice text changed:\ngot  %q\nwant %q", got, want)
	}
}

// Round 6 #9: the legacy engine runs Node-runtime middleware and proxy.ts
// (an Edge-runtime middleware.ts fails the build), and still ignores i18n
// locale routing. The report says exactly that.
func TestEvaluateFeatureCapabilities_LegacyRouting(t *testing.T) {
	features := routingFeatures(true, true, true)

	capabilityOf := func(engine nextcompile.Engine, name string) FeatureCapability {
		for _, capability := range evaluateFeatureCapabilities(engine, features, nil) {
			if capability.Feature == name {
				return capability
			}
		}

		return FeatureCapability{Feature: name, Detected: false, Status: "", Note: ""}
	}

	want := map[string]CapabilityStatus{
		"middleware": CapabilityConditional,
		"proxy":      CapabilitySupported,
		"i18n":       CapabilityUnsupported,
	}
	for name, status := range want {
		got := capabilityOf(nextcompile.EngineLegacy, name)
		if got.Status != status {
			t.Errorf("legacy %s = %q, want %q", name, got.Status, status)
		}

		if strings.Contains(got.Note, "Not run") || strings.Contains(got.Note, "will not run") {
			t.Errorf("legacy %s note claims it does not run: %q", name, got.Note)
		}

		if nextServer := capabilityOf(nextcompile.EngineNextServer, name); nextServer.Status != CapabilitySupported {
			t.Errorf("nextserver %s = %q, want supported", name, nextServer.Status)
		}
	}

	if note := capabilityOf(nextcompile.EngineLegacy, "middleware").Note; !strings.Contains(note, "Edge-runtime middleware") {
		t.Errorf("legacy middleware note must name the Edge refusal: %q", note)
	}
}

func TestBuildCompatibilityReport_LegacyBuildCarriesUpgradeNotice(t *testing.T) {
	report := func(engine nextcompile.Engine) CompatibilityReport {
		bundle := new(nextcompile.CompiledBundle)
		bundle.ResolvedEngine = engine

		return buildCompatibilityReport(
			bundle, routingFeatures(true, false, false), nil, newCompatibilityTracker(), nil,
			bundleMetrics{
				output:     bundleOutput{rawBytes: 1024, gzipBytes: 512, sha256: "sha"},
				compileDur: time.Millisecond,
				esbuildDur: time.Millisecond,
				totalDur:   time.Millisecond,
			},
		)
	}

	legacy := report(nextcompile.EngineLegacy)
	if len(legacy.Warnings) == 0 || !strings.Contains(legacy.Warnings[0], "next build --turbopack") {
		t.Fatalf("legacy build must lead its warnings with the upgrade notice, got %q", legacy.Warnings)
	}

	for _, warning := range report(nextcompile.EngineNextServer).Warnings {
		if strings.Contains(warning, "Turbopack by default") {
			t.Fatalf("nextserver build must not get the upgrade notice: %q", warning)
		}
	}
}

// A webpack build with Edge-runtime middleware must not deploy on the legacy
// engine: its middleware.js only registers on self._ENTRIES, so the Worker
// would 500 every matched request. The build fails with the upgrade notice.
func TestLegacyEdgeMiddlewareFailsTheBuild(t *testing.T) {
	t.Parallel()

	standalone := t.TempDir()
	server := filepath.Join(standalone, ".next", "server")

	err := os.MkdirAll(server, 0o750)
	if err != nil {
		t.Fatal(err)
	}

	// The middleware-manifest.json shape Next writes for an Edge middleware.ts.
	edge := `{"version": 3, "middleware": {"/": {"files": ["server/edge-runtime-webpack.js", "server/middleware.js"],` +
		` "name": "middleware", "page": "/", "matchers": [{"regexp": "^\\/admin(?:\\/.*)?$", "originalSource": "/admin/:path*"}],` +
		` "wasm": [], "assets": [], "env": {}}}, "functions": {}, "sortedMiddleware": ["/"]}`

	err = os.WriteFile(filepath.Join(server, "middleware-manifest.json"), []byte(edge), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	var features nextcompile.ManifestFeatures

	got := legacyEdgeMiddlewareError(nextcompile.EngineLegacy, "auto", features, standalone, "")
	if !errors.Is(got, errLegacyEdgeMiddleware) {
		t.Fatalf("legacy + edge middleware: err = %v, want errLegacyEdgeMiddleware", got)
	}

	for _, want := range []string{"_ENTRIES", "Edge-runtime middleware is refused", "next build --turbopack"} {
		if !strings.Contains(got.Error(), want) {
			t.Errorf("error missing %q:\n%s", want, got)
		}
	}

	err = legacyEdgeMiddlewareError(nextcompile.EngineNextServer, "auto", features, standalone, "")
	if err != nil {
		t.Errorf("nextserver runs edge middleware; got %v", err)
	}

	err = legacyEdgeMiddlewareError(nextcompile.EngineLegacy, "auto", features, t.TempDir(), "")
	if err != nil {
		t.Errorf("no edge middleware: got %v", err)
	}
}
