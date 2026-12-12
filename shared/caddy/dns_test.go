package caddy

import (
	"slices"
	"strings"
	"testing"
)

func TestDNSProviders(t *testing.T) {
	t.Parallel()

	if !DNSProviderSupported(" Cloudflare ") || DNSProviderSupported("route53") || DNSProviderSupported("") {
		t.Error("DNSProviderSupported: cloudflare only, case and space insensitive")
	}

	if got := SupportedDNSProviders(); !slices.Equal(got, []string{"cloudflare"}) {
		t.Errorf("SupportedDNSProviders = %v", got)
	}

	if got := DNSPlugins(); !slices.Equal(got, []string{"github.com/caddy-dns/cloudflare"}) {
		t.Errorf("DNSPlugins = %v", got)
	}

	if got := DNSModuleIDs(); !slices.Equal(got, []string{"dns.providers.cloudflare"}) {
		t.Errorf("DNSModuleIDs = %v", got)
	}
}

func TestSiteUsesDNS01OnlyWithASupportedProviderAndAToken(t *testing.T) {
	t.Parallel()

	site := func(domain, provider, file string) string {
		return GenerateCaddyfile(&SiteSpec{
			Domain: domain, OutputMode: "standalone", Port: 3000,
			DNSProvider: provider, DNSTokenFile: file,
			AppDir:      "",
			ExportDir:   "",
			Features:    nil,
			SidecarPort: 0,
			DistDir:     "",
			HSTS:        HSTS{IncludeSubdomains: false, Preload: false},
			WAF:         WAFDetect,
			CSP:         CSP{Enforce: false, Allow: nil},
		})
	}

	got := site("shop.example.com", "Cloudflare", "/etc/caddy/nextdeploy-dns/shop.token")
	if !strings.Contains(got, "\ttls {\n\t\tdns cloudflare {file./etc/caddy/nextdeploy-dns/shop.token}\n\t}") {
		t.Errorf("no DNS-01 tls block:\n%s", got)
	}

	if strings.Count(got, "tls {") != 1 {
		t.Errorf("want one tls block per site:\n%s", got)
	}

	for name, out := range map[string]string{
		"no token file":    site("shop.example.com", "cloudflare", ""),
		"unsupported":      site("shop.example.com", "route53", "/x.token"),
		"localhost":        site("localhost", "cloudflare", "/x.token"),
		"no domain (port)": site("", "cloudflare", "/x.token"),
	} {
		if strings.Contains(out, "tls {") {
			t.Errorf("%s: got a tls block:\n%s", name, out)
		}
	}
}
