package caddy

import (
	"io/fs"
	"os"
	"testing"

	"github.com/aynaash/nextdeploy/shared/nextcore"
)

// The golden files in testdata were captured from the generator BEFORE the
// lint cleanup that split long Caddyfile lines and rebuilt the sidecar
// upstream from parts. Caddy reads these bytes, so the Go may change shape but
// the output must not change by a single byte.
func TestGeneratedCaddyfileMatchesGolden(t *testing.T) {
	t.Parallel()

	var features nextcore.DetectedFeatures

	features.HasStripe = true

	var all nextcore.DetectedFeatures

	all.HasStripe = true
	all.HasYouTube = true
	all.HasGoogleFonts = true

	cases := map[string]string{
		"standalone": GenerateCaddyfile("demo", "example.com", "standalone", 3000, testAppDir, nil, ".next", "out"),
		"sidecar_release": GenerateCaddyfile("demo", "https://www.example.com/", "standalone", 3100,
			"/opt/nextdeploy/apps/demo/releases/42", &features, ".next", "out", 4000),
		"export_default_dir": GenerateCaddyfile("demo", "localhost", "export", 3000, testAppDir, nil, ".next", ""),
		"default_empty":      GenerateCaddyfile("demo", "", "default", 3000, testAppDir, &features, ".next", "out", 0),
		"global_options":     GlobalOptions(),
		"sidecar_nil_features": GenerateCaddyfile("demo", "app.example.org", "standalone", 3000,
			"/srv/apps/demo/current", nil, ".next", "out", 4000),
		"export_custom_dir": GenerateCaddyfile("demo", "http://127.0.0.1/", "export", 3000, testAppDir, &all,
			"build", "dist", 4000),
		"multi_sidecar": GenerateCaddyfile("other", "www.shop.test", "standalone", 3200,
			"/opt/nextdeploy/apps/shop/releases/7", &all, "", "", 4100, 4200),
	}
	for name, got := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			want, err := fs.ReadFile(os.DirFS("testdata"), name+".golden")
			if err != nil {
				t.Fatal(err)
			}

			if got != string(want) {
				t.Fatalf("output drifted from testdata/%s.golden\n--- got ---\n%s\n--- want ---\n%s", name, got, want)
			}
		})
	}
}
