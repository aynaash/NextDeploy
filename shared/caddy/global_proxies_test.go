package caddy

import (
	"strings"
	"testing"

	"github.com/aynaash/nextdeploy/v2/shared/config"
)

func proxies(list ...string) ClientIP {
	return ClientIP{Source: ClientIPProxies, Proxies: list, ProxyProtocol: false}
}

func TestProxiesBlockTrustsOnlyTheLoadBalancer(t *testing.T) {
	t.Parallel()

	block := GlobalOptionsForClientIP(proxies("10.0.0.0/16", "2001:db8::/48"))
	for _, want := range []string{
		"order coraza_waf first",
		"\t\ttrusted_proxies static 10.0.0.0/16 2001:db8::/48\n",
		// The right-most untrusted entry: what a visitor wrote into the
		// header themselves sits to the left of what the load balancer
		// appended, and is ignored.
		"\t\ttrusted_proxies_strict\n",
		"\t\tclient_ip_headers X-Forwarded-For\n",
		// prepare's seeded check looks for the marker; hostsec must not
		// read the block as trusting Cloudflare.
		"\t# " + GlobalOptionsMarker,
	} {
		if !strings.Contains(block, want) {
			t.Errorf("missing %q:\n%s", want, block)
		}
	}

	for _, unwanted := range []string{"173.245.48.0/20", "\t\tclient_ip_headers CF-Connecting-IP", "proxy_protocol"} {
		if strings.Contains(block, unwanted) {
			t.Errorf("must not contain %q:\n%s", unwanted, block)
		}
	}

	if strings.Count(block, "{") != strings.Count(block, "}") {
		t.Errorf("unbalanced braces:\n%s", block)
	}
}

func TestProxyProtocolBlockAllowsOnlyTheLoadBalancer(t *testing.T) {
	t.Parallel()

	clientIP := proxies("10.0.0.0/16")
	clientIP.ProxyProtocol = true

	block := GlobalOptionsForClientIP(clientIP)

	// proxy_protocol must come before tls, or Caddy would look for the
	// PROXY header inside the TLS stream.
	wrapper := "\t\tlistener_wrappers {\n\t\t\tproxy_protocol {\n\t\t\t\ttimeout 5s\n\t\t\t\tallow 10.0.0.0/16\n" +
		"\t\t\t}\n\t\t\ttls\n\t\t}\n"
	if !strings.Contains(block, wrapper) {
		t.Fatalf("want the PROXY listener wrapper, allowed from the load balancer only:\n%s", block)
	}

	if strings.Contains(block, "X-Forwarded-For") || strings.Contains(block, "\t\ttrusted_proxies") {
		t.Errorf("with the PROXY protocol no header is trusted:\n%s", block)
	}
}

func TestProxiesWithoutAListTrustsNothing(t *testing.T) {
	t.Parallel()

	if got := GlobalOptionsForClientIP(proxies()); got != GlobalOptionsFor(ClientIPDirect) {
		t.Fatalf("no proxies must fall back to the direct block, got:\n%s", got)
	}
}

func TestConvergeClientIPSwitchesEveryWay(t *testing.T) {
	t.Parallel()

	tail := "import /etc/caddy/nextdeploy.d/*.caddy\n"
	withProtocol := proxies("10.0.0.0/16")
	withProtocol.ProxyProtocol = true

	modes := []ClientIP{
		{Source: ClientIPDirect, Proxies: nil, ProxyProtocol: false},
		{Source: ClientIPCloudflare, Proxies: nil, ProxyProtocol: false},
		proxies("10.0.0.0/16"),
		proxies("192.168.0.0/24", "2001:db8::/48"),
		withProtocol,
	}

	starts := make([]string, 0, 2+len(modes))
	starts = append(starts, "{\n\torder coraza_waf first\n}\n", v130Global())

	for _, mode := range modes {
		starts = append(starts, GlobalOptionsForClientIP(mode))
	}

	for _, start := range starts {
		for _, mode := range modes {
			got, _ := ConvergeClientIP(start+tail, mode)
			if got != GlobalOptionsForClientIP(mode)+tail {
				t.Fatalf("to %+v from\n%s\ngot\n%s", mode, start, got)
			}
		}
	}

	current := GlobalOptionsForClientIP(proxies("10.0.0.0/16")) + tail
	if got, changed := ConvergeClientIP(current, proxies("10.0.0.0/16")); changed || got != current {
		t.Errorf("an up-to-date block is not a change:\n%s", got)
	}

	custom := "{\n\torder coraza_waf first\n\tservers {\n\t\ttrusted_proxies static 10.9.0.0/16\n\t}\n}\n" + tail
	if got, changed := ConvergeClientIP(custom, proxies("10.0.0.0/16")); changed || got != custom {
		t.Errorf("a hand-edited block is the operator's:\n%s", got)
	}
}

func TestUpgradeLeavesTheProxiesBlockAlone(t *testing.T) {
	t.Parallel()

	block := GlobalOptionsForClientIP(proxies("10.0.0.0/16")) + "import /etc/caddy/nextdeploy.d/*.caddy\n"
	if got, changed := UpgradeGlobalOptions(block); changed || got != block {
		t.Fatalf("daemon startup must not undo ingress.type external:\n%s", got)
	}
}

func TestClientIPFromConfig(t *testing.T) {
	t.Parallel()

	safe := config.SafeConfig{
		AppName: "", Domain: "", Port: 0, Environment: "", TargetType: "", HSTS: nil, BehindCloudflare: false,
		TrustedProxies: nil, ProxyProtocol: false, OriginCA: false, WAF: nil, CSP: nil, DNSProvider: "",
	}

	if got := ClientIPFromConfig(nil); got.Source != ClientIPDirect {
		t.Errorf("no config: %+v", got)
	}

	if got := ClientIPFromConfig(&safe); got.Source != ClientIPDirect || got.Proxies != nil {
		t.Errorf("plain config: %+v", got)
	}

	safe.TrustedProxies, safe.ProxyProtocol = []string{"10.0.0.0/16"}, true
	if got := ClientIPFromConfig(&safe); got.Source != ClientIPProxies || got.Proxies[0] != "10.0.0.0/16" || !got.ProxyProtocol {
		t.Errorf("external: %+v", got)
	}

	safe.BehindCloudflare = true
	if got := ClientIPFromConfig(&safe); got.Source != ClientIPCloudflare || got.Proxies != nil {
		t.Errorf("behind_cloudflare: %+v", got)
	}
}

func TestWithTLSFiles(t *testing.T) {
	t.Parallel()

	site := GenerateCaddyfile(&SiteSpec{
		Domain: "shop.example.com", OutputMode: "standalone", AppDir: "/opt/nextdeploy/apps/shop/current",
		ExportDir: "out", Features: nil, Port: 3000, SidecarPort: 0, DistDir: ".next",
		HSTS: HSTS{IncludeSubdomains: false, Preload: false}, WAF: WAFDetect, CSP: CSP{Enforce: false, Allow: nil},
		DNSProvider: "", DNSTokenFile: "",
	})
	got := WithTLSFiles(site, "/etc/nextdeploy/tls/shop.crt", "/etc/nextdeploy/tls/shop.key")

	lines := strings.SplitN(got, "\n", 3)
	if !strings.HasSuffix(lines[0], "{") || lines[1] != "\ttls /etc/nextdeploy/tls/shop.crt /etc/nextdeploy/tls/shop.key" {
		t.Fatalf("tls must be the first directive of the site block, got:\n%s\n%s", lines[0], lines[1])
	}

	if strings.Count(got, "\ttls ") != 1 || strings.Replace(got, lines[1]+"\n", "", 1) != site {
		t.Error("exactly one tls directive expected")
	}

	if again := WithTLSFiles(got, "/a", "/b"); again != got {
		t.Error("a fragment that already has tls must be left alone")
	}

	if WithTLSFiles(site, "", "") != site || WithTLSFiles("no block", "/a", "/b") != "no block" {
		t.Error("no certificate or no site block: unchanged")
	}
}
