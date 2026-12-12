package caddy

import (
	"io/fs"
	"net/netip"
	"os"
	"testing"

	"github.com/aynaash/nextdeploy/v2/shared/nextcore"
)

// The golden files in testdata pin the generator's exact output: Caddy reads
// these bytes, so the Go may change shape but the output must not drift
// unnoticed. Their release dirs do not exist, so they show the conservative
// shape (no build manifests: everything goes to Next, /_next/static Node
// first). Regenerate with UPDATE_GOLDEN=1 after an intended change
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
			Domain:       "example.com",
			OutputMode:   "standalone",
			AppDir:       testAppDir,
			ExportDir:    "out",
			Features:     nil,
			Port:         3000,
			SidecarPort:  0,
			DistDir:      "",
			HSTS:         HSTS{IncludeSubdomains: false, Preload: false},
			WAF:          WAFDetect,
			CSP:          CSP{Enforce: false, Allow: nil},
			DNSProvider:  "",
			DNSTokenFile: "",
		}),
		// standalone with app.waf.mode: block and off; standalone itself is
		// the detect default.
		"standalone_waf_block": GenerateCaddyfile(&SiteSpec{
			Domain:       "example.com",
			OutputMode:   "standalone",
			AppDir:       testAppDir,
			ExportDir:    "out",
			Features:     nil,
			Port:         3000,
			SidecarPort:  0,
			DistDir:      "",
			HSTS:         HSTS{IncludeSubdomains: false, Preload: false},
			WAF:          WAFBlock,
			CSP:          CSP{Enforce: false, Allow: nil},
			DNSProvider:  "",
			DNSTokenFile: "",
		}),
		// standalone with app.csp.mode: enforce and extra sources.
		"standalone_csp_enforce": GenerateCaddyfile(&SiteSpec{
			Domain:      "example.com",
			OutputMode:  "standalone",
			AppDir:      testAppDir,
			ExportDir:   "out",
			Features:    nil,
			Port:        3000,
			SidecarPort: 0,
			DistDir:     "",
			HSTS:        HSTS{IncludeSubdomains: false, Preload: false},
			WAF:         WAFDetect,
			CSP: CSP{Enforce: true, Allow: map[string][]string{
				"script-src": {"https://plausible.io"},
				"frame-src":  {"https://player.vimeo.com"},
			}},
			DNSProvider:  "",
			DNSTokenFile: "",
		}),
		"standalone_waf_off": GenerateCaddyfile(&SiteSpec{
			Domain:       "example.com",
			OutputMode:   "standalone",
			AppDir:       testAppDir,
			ExportDir:    "out",
			Features:     nil,
			Port:         3000,
			SidecarPort:  0,
			DistDir:      "",
			HSTS:         HSTS{IncludeSubdomains: false, Preload: false},
			WAF:          WAFOff,
			CSP:          CSP{Enforce: false, Allow: nil},
			DNSProvider:  "",
			DNSTokenFile: "",
		}),
		"sidecar_release": GenerateCaddyfile(&SiteSpec{
			Domain:       "https://www.example.com/",
			OutputMode:   "standalone",
			AppDir:       "/opt/nextdeploy/apps/demo/releases/42",
			ExportDir:    "out",
			Features:     &features,
			Port:         3100,
			SidecarPort:  4000,
			DistDir:      "",
			HSTS:         HSTS{IncludeSubdomains: false, Preload: false},
			WAF:          WAFDetect,
			CSP:          CSP{Enforce: false, Allow: nil},
			DNSProvider:  "",
			DNSTokenFile: "",
		}),
		"export_default_dir": GenerateCaddyfile(&SiteSpec{
			Domain:       "localhost",
			OutputMode:   "export",
			AppDir:       testAppDir,
			ExportDir:    "",
			Features:     nil,
			Port:         3000,
			SidecarPort:  0,
			DistDir:      "",
			HSTS:         HSTS{IncludeSubdomains: false, Preload: false},
			WAF:          WAFDetect,
			CSP:          CSP{Enforce: false, Allow: nil},
			DNSProvider:  "",
			DNSTokenFile: "",
		}),
		"default_empty": GenerateCaddyfile(&SiteSpec{
			Domain:       "",
			OutputMode:   "default",
			AppDir:       testAppDir,
			ExportDir:    "out",
			Features:     &features,
			Port:         3000,
			SidecarPort:  0,
			DistDir:      "",
			HSTS:         HSTS{IncludeSubdomains: false, Preload: false},
			WAF:          WAFDetect,
			CSP:          CSP{Enforce: false, Allow: nil},
			DNSProvider:  "",
			DNSTokenFile: "",
		}),
		"global_options":            GlobalOptions(),
		"global_options_cloudflare": GlobalOptionsFor(ClientIPCloudflare),
		"global_options_proxies": GlobalOptionsForClientIP(ClientIP{
			Source: ClientIPProxies, Proxies: []string{"10.0.0.0/16", "2001:db8::/48"}, ProxyProtocol: false,
		}),
		"global_options_proxy_protocol": GlobalOptionsForClientIP(ClientIP{
			Source: ClientIPProxies, Proxies: []string{"10.0.0.0/16"}, ProxyProtocol: true,
		}),
		"bans_empty": BanSnippet(nil),
		"bans_two": BanSnippet([]netip.Addr{
			netip.MustParseAddr("2001:db8::7"),
			netip.MustParseAddr("203.0.113.9"),
		}),
		"sidecar_nil_features": GenerateCaddyfile(&SiteSpec{
			Domain:       "app.example.org",
			OutputMode:   "standalone",
			AppDir:       "/srv/apps/demo/current",
			ExportDir:    "out",
			Features:     nil,
			Port:         3000,
			SidecarPort:  4000,
			DistDir:      "",
			HSTS:         HSTS{IncludeSubdomains: false, Preload: false},
			WAF:          WAFDetect,
			CSP:          CSP{Enforce: false, Allow: nil},
			DNSProvider:  "",
			DNSTokenFile: "",
		}),
		"export_custom_dir": GenerateCaddyfile(&SiteSpec{
			Domain:       "http://127.0.0.1/",
			OutputMode:   "export",
			AppDir:       testAppDir,
			ExportDir:    "dist",
			Features:     &all,
			Port:         3000,
			SidecarPort:  4000,
			DistDir:      "",
			HSTS:         HSTS{IncludeSubdomains: false, Preload: false},
			WAF:          WAFDetect,
			CSP:          CSP{Enforce: false, Allow: nil},
			DNSProvider:  "",
			DNSTokenFile: "",
		}),
		"multi_sidecar": GenerateCaddyfile(&SiteSpec{
			Domain:       "www.shop.test",
			OutputMode:   "standalone",
			AppDir:       "/opt/nextdeploy/apps/shop/releases/7",
			ExportDir:    "",
			Features:     &all,
			Port:         3200,
			SidecarPort:  4100,
			DistDir:      "",
			HSTS:         HSTS{IncludeSubdomains: false, Preload: false},
			WAF:          WAFDetect,
			CSP:          CSP{Enforce: false, Allow: nil},
			DNSProvider:  "",
			DNSTokenFile: "",
		}),
	}
	for name, got := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			if os.Getenv("UPDATE_GOLDEN") == "1" {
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
