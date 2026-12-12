package caddy

import (
	"strings"
	"testing"
)

func crsSite(waf WAFMode) string {
	return GenerateCaddyfile(&SiteSpec{
		Domain: "example.com", OutputMode: "standalone", Port: 3000,
		AppDir: "", ExportDir: "", Features: nil, SidecarPort: 0, DistDir: "",
		HSTS: HSTS{IncludeSubdomains: false, Preload: false}, WAF: waf, CSP: CSP{Enforce: false, Allow: nil},
		DNSProvider: "", DNSTokenFile: "",
	})
}

// Next.js posts Server Actions called from client code as
// text/plain;charset=UTF-8. CRS rejects content types outside
// tx.allowed_request_content_type (rule 920420), so a site with the WAF on
// (detect or block) must set it, with text/plain, after crs-setup and before
// the rules load. Block would answer every Server Action 403; detect would
// log each one as an attack.
func TestSiteAllowsServerActionContentType(t *testing.T) {
	t.Parallel()

	for _, waf := range []WAFMode{WAFDetect, WAFBlock} {
		site := crsSite(waf)

		setup := strings.Index(site, "Include @crs-setup.conf.example")
		allow := strings.Index(site, "tx.allowed_request_content_type=")
		rules := strings.Index(site, "Include @owasp_crs/*.conf")

		if setup < 0 || allow < 0 || rules < 0 {
			t.Fatalf("waf %v: site block lacks crs-setup, the content-type setting or the rules:\n%s", waf, site)
		}

		if setup >= allow || allow >= rules {
			t.Errorf("waf %v: content-type setting must sit between crs-setup (%d) and the rules (%d), got %d",
				waf, setup, rules, allow)
		}

		line, _, _ := strings.Cut(site[allow:], "\n")

		for _, want := range []string{"|text/plain|", "|multipart/form-data|", "|application/json|"} {
			if !strings.Contains(line, want) {
				t.Errorf("waf %v: allowed content types %q lack %s", waf, line, want)
			}
		}
	}
}

// With the WAF off there is no coraza_waf block, so no CRS setting either.
func TestSiteWAFOffHasNoCRSSetting(t *testing.T) {
	t.Parallel()

	if site := crsSite(WAFOff); strings.Contains(site, "tx.allowed_request_content_type") {
		t.Errorf("waf off still sets CRS content types:\n%s", site)
	}
}
