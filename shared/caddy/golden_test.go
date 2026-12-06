package caddy

import (
	"io/fs"
	"os"
	"testing"

	"github.com/aynaash/nextdeploy/v2/shared/nextcore"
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
		"standalone": GenerateCaddyfile(&SiteSpec{
			Domain:      "example.com",
			OutputMode:  "standalone",
			AppDir:      testAppDir,
			ExportDir:   "out",
			Features:    nil,
			Port:        3000,
			SidecarPort: 0,
		}),
		"sidecar_release": GenerateCaddyfile(&SiteSpec{
			Domain:      "https://www.example.com/",
			OutputMode:  "standalone",
			AppDir:      "/opt/nextdeploy/apps/demo/releases/42",
			ExportDir:   "out",
			Features:    &features,
			Port:        3100,
			SidecarPort: 4000,
		}),
		"export_default_dir": GenerateCaddyfile(&SiteSpec{
			Domain:      "localhost",
			OutputMode:  "export",
			AppDir:      testAppDir,
			ExportDir:   "",
			Features:    nil,
			Port:        3000,
			SidecarPort: 0,
		}),
		"default_empty": GenerateCaddyfile(&SiteSpec{
			Domain:      "",
			OutputMode:  "default",
			AppDir:      testAppDir,
			ExportDir:   "out",
			Features:    &features,
			Port:        3000,
			SidecarPort: 0,
		}),
		"global_options": GlobalOptions(),
		"sidecar_nil_features": GenerateCaddyfile(&SiteSpec{
			Domain:      "app.example.org",
			OutputMode:  "standalone",
			AppDir:      "/srv/apps/demo/current",
			ExportDir:   "out",
			Features:    nil,
			Port:        3000,
			SidecarPort: 4000,
		}),
		"export_custom_dir": GenerateCaddyfile(&SiteSpec{
			Domain:      "http://127.0.0.1/",
			OutputMode:  "export",
			AppDir:      testAppDir,
			ExportDir:   "dist",
			Features:    &all,
			Port:        3000,
			SidecarPort: 4000,
		}),
		"multi_sidecar": GenerateCaddyfile(&SiteSpec{
			Domain:      "www.shop.test",
			OutputMode:  "standalone",
			AppDir:      "/opt/nextdeploy/apps/shop/releases/7",
			ExportDir:   "",
			Features:    &all,
			Port:        3200,
			SidecarPort: 4100,
		}),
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
