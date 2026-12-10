package caddy

import (
	"testing"

	"github.com/aynaash/nextdeploy/v2/shared/nextcore"
)

// BenchmarkGenerateCaddyfile renders the site block the daemon writes on
// every activation: it reads the release's build manifests (routes,
// middleware, functions config) and emits routing, CSP and WAF directives.
func BenchmarkGenerateCaddyfile(b *testing.B) {
	files := plainBuild()
	files["server/functions-config-manifest.json"] = `{"version":1,"functions":{"/_middleware":` +
		`{"runtime":"nodejs","matchers":[{"regexp":"^/secret(?:/.*)?$"}]}}}`

	var features nextcore.DetectedFeatures

	features.HasStripe = true
	features.HasGoogleFonts = true

	spec := siteFor(releaseDir(b, files))
	spec.Features = &features
	spec.SidecarPort = 3100
	spec.WAF = WAFBlock

	b.ReportAllocs()

	var size int

	for b.Loop() {
		size = len(GenerateCaddyfile(spec))
	}

	if size == 0 {
		b.Fatal("GenerateCaddyfile returned nothing")
	}

	b.ReportMetric(float64(size), "bytes/caddyfile")
}
