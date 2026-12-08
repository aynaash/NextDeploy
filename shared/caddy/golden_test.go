package caddy

import (
	"io/fs"
	"os"
	"testing"

	"github.com/aynaash/nextdeploy/v2/shared/nextcore"
)

// The golden files in testdata pin the generator's exact output: Caddy reads
// these bytes, so the Go may change shape but the output must not drift
// unnoticed. Their release dirs do not exist, so they show the conservative
// shape (no build manifests: everything goes to Next, /_next/static Node
// first). Regenerate with NEXTDEPLOY_UPDATE_GOLDEN=1 after an intended change
// and review the diff.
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
			DistDir:     "",
			HSTS:        HSTS{IncludeSubdomains: false, Preload: false},
		}),
		"sidecar_release": GenerateCaddyfile(&SiteSpec{
			Domain:      "https://www.example.com/",
			OutputMode:  "standalone",
			AppDir:      "/opt/nextdeploy/apps/demo/releases/42",
			ExportDir:   "out",
			Features:    &features,
			Port:        3100,
			SidecarPort: 4000,
			DistDir:     "",
			HSTS:        HSTS{IncludeSubdomains: false, Preload: false},
		}),
		"export_default_dir": GenerateCaddyfile(&SiteSpec{
			Domain:      "localhost",
			OutputMode:  "export",
			AppDir:      testAppDir,
			ExportDir:   "",
			Features:    nil,
			Port:        3000,
			SidecarPort: 0,
			DistDir:     "",
			HSTS:        HSTS{IncludeSubdomains: false, Preload: false},
		}),
		"default_empty": GenerateCaddyfile(&SiteSpec{
			Domain:      "",
			OutputMode:  "default",
			AppDir:      testAppDir,
			ExportDir:   "out",
			Features:    &features,
			Port:        3000,
			SidecarPort: 0,
			DistDir:     "",
			HSTS:        HSTS{IncludeSubdomains: false, Preload: false},
		}),
		"global_options":            GlobalOptions(),
		"global_options_cloudflare": GlobalOptionsFor(ClientIPCloudflare),
		"sidecar_nil_features": GenerateCaddyfile(&SiteSpec{
			Domain:      "app.example.org",
			OutputMode:  "standalone",
			AppDir:      "/srv/apps/demo/current",
			ExportDir:   "out",
			Features:    nil,
			Port:        3000,
			SidecarPort: 4000,
			DistDir:     "",
			HSTS:        HSTS{IncludeSubdomains: false, Preload: false},
		}),
		"export_custom_dir": GenerateCaddyfile(&SiteSpec{
			Domain:      "http://127.0.0.1/",
			OutputMode:  "export",
			AppDir:      testAppDir,
			ExportDir:   "dist",
			Features:    &all,
			Port:        3000,
			SidecarPort: 4000,
			DistDir:     "",
			HSTS:        HSTS{IncludeSubdomains: false, Preload: false},
		}),
		"multi_sidecar": GenerateCaddyfile(&SiteSpec{
			Domain:      "www.shop.test",
			OutputMode:  "standalone",
			AppDir:      "/opt/nextdeploy/apps/shop/releases/7",
			ExportDir:   "",
			Features:    &all,
			Port:        3200,
			SidecarPort: 4100,
			DistDir:     "",
			HSTS:        HSTS{IncludeSubdomains: false, Preload: false},
		}),
	}
	for name, got := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			if os.Getenv("NEXTDEPLOY_UPDATE_GOLDEN") == "1" {
				err := os.WriteFile("testdata/"+name+".golden", []byte(got), 0o600)
				if err != nil {
					t.Fatal(err)
				}
			}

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
