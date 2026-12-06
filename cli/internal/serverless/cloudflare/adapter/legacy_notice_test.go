package adapter

import (
	"strings"
	"testing"
	"time"

	"github.com/aynaash/nextdeploy/v2/shared/nextcompile"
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
		"built with webpack", "middleware will not run", "i18n locale routing is ignored", "Next.js 16",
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

	want := "This app was built with webpack, so it runs on NextDeploy's legacy Cloudflare engine, " +
		"which is maintenance-only. In this app: middleware will not run; proxy.ts will not run; " +
		"i18n locale routing is ignored; Partial Prerendering is unsupported. Pages Router and " +
		"next.config redirects/rewrites/headers are not supported either. Upgrade to Next.js 16 " +
		"(Turbopack by default) or build with `next build --turbopack` (Next.js 15.5+)."

	got := legacyEngineNotice(nextcompile.EngineLegacy, "auto", features)
	if got != want {
		t.Fatalf("notice text changed:\ngot  %q\nwant %q", got, want)
	}
}

func TestEvaluateFeatureCapabilities_LegacyRoutingIsUnsupported(t *testing.T) {
	features := routingFeatures(true, true, true)

	status := func(engine nextcompile.Engine, name string) CapabilityStatus {
		for _, capability := range evaluateFeatureCapabilities(engine, features, nil) {
			if capability.Feature == name {
				return capability.Status
			}
		}

		return ""
	}
	for _, name := range []string{"middleware", "proxy", "i18n"} {
		got := status(nextcompile.EngineLegacy, name)
		if got != CapabilityUnsupported {
			t.Errorf("legacy %s = %q, want unsupported", name, got)
		}

		got = status(nextcompile.EngineNextServer, name)
		if got != CapabilitySupported {
			t.Errorf("nextserver %s = %q, want supported", name, got)
		}
	}
}

func TestBuildCompatibilityReport_LegacyBuildCarriesUpgradeNotice(t *testing.T) {
	report := func(engine nextcompile.Engine) CompatibilityReport {
		bundle := new(nextcompile.CompiledBundle)
		bundle.ResolvedEngine = engine

		return buildCompatibilityReport(
			bundle, routingFeatures(true, false, false), nil, newCompatibilityTracker(),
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
