package adapter

import (
	"strings"
	"testing"
	"time"

	"github.com/aynaash/nextdeploy/shared/nextcompile"
)

func TestLegacyEngineNotice(t *testing.T) {
	features := nextcompile.ManifestFeatures{Middleware: true, I18n: true}

	if got := legacyEngineNotice(nextcompile.EngineNextServer, "auto", features); got != "" {
		t.Fatalf("Turbopack/nextserver builds must not get an upgrade notice, got %q", got)
	}

	auto := legacyEngineNotice(nextcompile.EngineLegacy, "auto", features)
	for _, want := range []string{"built with webpack", "middleware will not run", "i18n locale routing is ignored", "Next.js 16", "next build --turbopack"} {
		if !strings.Contains(auto, want) {
			t.Errorf("auto-detected webpack notice missing %q:\n%s", want, auto)
		}
	}

	forced := legacyEngineNotice(nextcompile.EngineLegacy, "legacy", nextcompile.ManifestFeatures{})
	for _, want := range []string{`cloudflare.engine is set to "legacy"`, "Pages Router", "next build --turbopack"} {
		if !strings.Contains(forced, want) {
			t.Errorf("forced-legacy notice missing %q:\n%s", want, forced)
		}
	}
}

func TestEvaluateFeatureCapabilities_LegacyRoutingIsUnsupported(t *testing.T) {
	features := nextcompile.ManifestFeatures{Middleware: true, Proxy: true, I18n: true}

	status := func(engine nextcompile.Engine, name string) CapabilityStatus {
		for _, c := range evaluateFeatureCapabilities(engine, features, nil) {
			if c.Feature == name {
				return c.Status
			}
		}

		return ""
	}
	for _, name := range []string{"middleware", "proxy", "i18n"} {
		if got := status(nextcompile.EngineLegacy, name); got != CapabilityUnsupported {
			t.Errorf("legacy %s = %q, want unsupported", name, got)
		}

		if got := status(nextcompile.EngineNextServer, name); got != CapabilitySupported {
			t.Errorf("nextserver %s = %q, want supported", name, got)
		}
	}
}

func TestBuildCompatibilityReport_LegacyBuildCarriesUpgradeNotice(t *testing.T) {
	report := func(engine nextcompile.Engine) CompatibilityReport {
		return buildCompatibilityReport(
			&nextcompile.CompiledBundle{ResolvedEngine: engine},
			nextcompile.ManifestFeatures{Middleware: true}, nil, newCompatibilityTracker(),
			1024, 512, "sha", time.Millisecond, time.Millisecond, time.Millisecond,
		)
	}

	legacy := report(nextcompile.EngineLegacy)
	if len(legacy.Warnings) == 0 || !strings.Contains(legacy.Warnings[0], "next build --turbopack") {
		t.Fatalf("legacy build must lead its warnings with the upgrade notice, got %q", legacy.Warnings)
	}

	for _, w := range report(nextcompile.EngineNextServer).Warnings {
		if strings.Contains(w, "Turbopack by default") {
			t.Fatalf("nextserver build must not get the upgrade notice: %q", w)
		}
	}
}
