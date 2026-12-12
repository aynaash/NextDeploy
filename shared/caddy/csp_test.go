package caddy

import (
	"strings"
	"testing"

	"github.com/aynaash/nextdeploy/v2/shared/config"
	"github.com/aynaash/nextdeploy/v2/shared/nextcore"
)

func cspSite(policy CSP, features *nextcore.DetectedFeatures) string {
	return GenerateCaddyfile(&SiteSpec{
		Domain: "example.com", OutputMode: "standalone", Port: 3000,
		AppDir: "", ExportDir: "", Features: features, SidecarPort: 0, DistDir: "",
		HSTS: HSTS{IncludeSubdomains: false, Preload: false}, WAF: WAFDetect, CSP: policy,
		DNSProvider: "", DNSTokenFile: "",
	})
}

// headerLine returns the site's line for header name (as a `?name` default),
// or "" when there is none.
func headerLine(site, name string) string {
	for line := range strings.SplitSeq(site, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "?"+name+" ") {
			return line
		}
	}

	return ""
}

// TestCSPDefaultIsReportOnly: with app.csp unset the generated policy is
// sent as Content-Security-Policy-Report-Only, so nothing is blocked.
func TestCSPDefaultIsReportOnly(t *testing.T) {
	t.Parallel()

	site := cspSite(CSPFromConfig(nil), nil)

	if headerLine(site, "Content-Security-Policy-Report-Only") == "" {
		t.Errorf("default site has no report-only CSP:\n%s", site)
	}

	if line := headerLine(site, "Content-Security-Policy"); line != "" {
		t.Errorf("default site enforces a CSP: %s", line)
	}

	// Browsers ignore it in report-only and warn on every page.
	if line := headerLine(site, "Content-Security-Policy-Report-Only"); strings.Contains(line, "upgrade-insecure-requests") {
		t.Errorf("report-only CSP carries upgrade-insecure-requests: %s", line)
	}
}

// TestCSPEnforceAndAllow: app.csp.mode enforce sends Content-Security-Policy,
// and app.csp.allow sources land in their directives.
func TestCSPEnforceAndAllow(t *testing.T) {
	t.Parallel()

	site := cspSite(CSPFromConfig(&config.CSPConfig{
		Mode: config.CSPModeEnforce,
		Allow: map[string][]string{
			"script-src": {"https://plausible.io"},
			"frame-src":  {"https://player.vimeo.com"},
		},
	}), nil)

	line := headerLine(site, "Content-Security-Policy")
	if line == "" {
		t.Fatalf("enforce site has no Content-Security-Policy:\n%s", site)
	}

	for _, want := range []string{"script-src 'self' 'unsafe-inline' https://plausible.io;", "frame-src 'self' https://player.vimeo.com;"} {
		if !strings.Contains(line, want) {
			t.Errorf("CSP %s lacks %q", line, want)
		}
	}

	if headerLine(site, "Content-Security-Policy-Report-Only") != "" {
		t.Errorf("enforce site also sends a report-only CSP:\n%s", site)
	}
}

// TestCSPUserDefinedStillWins: an app that sets its own CSP in next.config
// headers() gets no generated policy in either mode.
func TestCSPUserDefinedStillWins(t *testing.T) {
	t.Parallel()

	features := nextcore.DetectFeatures(nil)
	features.UserDefinedCSP = true

	for _, policy := range []CSP{{Enforce: false, Allow: nil}, {Enforce: true, Allow: map[string][]string{"img-src": {"https:"}}}} {
		if site := cspSite(policy, features); strings.Contains(site, "Content-Security-Policy") {
			t.Errorf("policy %+v: site adds a CSP over the app's own:\n%s", policy, site)
		}
	}
}
