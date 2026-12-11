package config

import (
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// ingressYAML is an ingress block parsed from YAML (JSON is YAML), as
// nextdeploy.yml would give it.
func ingressYAML(t *testing.T, src string) *IngressConfig {
	t.Helper()

	var ingress *IngressConfig

	err := yaml.Unmarshal([]byte(src), &ingress)
	if err != nil {
		t.Fatalf("parse %s: %v", src, err)
	}

	return ingress
}

func ingressConfig(behindCloudflare bool, ingress *IngressConfig) *NextDeployConfig {
	cfg := new(NextDeployConfig)
	cfg.Ingress = ingress
	cfg.App.Name = "shop"
	cfg.App.Domain.Name = "shop.example.com"
	cfg.App.BehindCloudflare = behindCloudflare

	return cfg
}

func TestValidateIngressAccepts(t *testing.T) {
	tests := []struct {
		name   string
		cf     bool
		in     *IngressConfig
		domain string
	}{
		{name: "no block", cf: false, in: nil, domain: ""},
		{name: "empty block", cf: false, in: ingressYAML(t, `{}`), domain: ""},
		{name: "caddy", cf: false, in: ingressYAML(t, `{"type": "caddy"}`), domain: ""},
		{name: "cloudflare_lb minimal", cf: true, in: ingressYAML(t, `{"type": "cloudflare_lb"}`), domain: ""},
		{name: "cloudflare_lb full", cf: true, in: ingressYAML(t, `{"type": "cloudflare_lb", "health_path": "/api/health", "session_affinity": "cookie", "drain_seconds": 30, "tls_challenge": "origin_ca", "zone_id": "z", "account_id": "a"}`), domain: ""},
		{name: "cloudflare_lb http challenge", cf: true, in: ingressYAML(t, `{"type": "cloudflare_lb", "tls_challenge": "http"}`), domain: ""},
		{name: "external", cf: false, in: ingressYAML(t, `{"type": "external", "trusted_proxies": ["10.0.0.0/16"]}`), domain: ""},
		{name: "external ip and v6", cf: false, in: ingressYAML(t, `{"type": "external", "trusted_proxies": ["10.0.0.5", "2001:db8::/48"], "proxy_protocol": true, "health_path": "/healthz"}`), domain: ""},
		{name: "external without a domain", cf: false, in: ingressYAML(t, `{"type": "external", "trusted_proxies": ["10.0.0.0/8"]}`), domain: "-"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			cfg := ingressConfig(test.cf, test.in)
			if test.domain == "-" {
				cfg.App.Domain.Name = ""
			}

			err := ValidateIngress(cfg)
			if err != nil {
				t.Fatalf("want valid, got %v", err)
			}
		})
	}
}

func TestValidateIngressRefuses(t *testing.T) {
	tests := []struct {
		name string
		cf   bool
		in   *IngressConfig
		want string
	}{
		{name: "unknown type", cf: false, in: ingressYAML(t, `{"type": "nginx"}`), want: `ingress.type must be`},
		{name: "proxies without type", cf: false, in: ingressYAML(t, `{"trusted_proxies": ["10.0.0.0/8"]}`), want: "ingress.trusted_proxies needs ingress.type: external"},
		{name: "drain without type", cf: false, in: ingressYAML(t, `{"drain_seconds": 5}`), want: "ingress.drain_seconds needs ingress.type: cloudflare_lb"},
		{name: "affinity without type", cf: false, in: ingressYAML(t, `{"session_affinity": "cookie"}`), want: "ingress.session_affinity needs ingress.type: cloudflare_lb"},
		{name: "challenge on caddy", cf: false, in: ingressYAML(t, `{"type": "caddy", "tls_challenge": "origin_ca"}`), want: "ingress.tls_challenge needs ingress.type: cloudflare_lb"},
		{name: "account without type", cf: false, in: ingressYAML(t, `{"account_id": "a"}`), want: "ingress.account_id needs ingress.type: cloudflare_lb"},
		{name: "proxy protocol without type", cf: false, in: ingressYAML(t, `{"proxy_protocol": true}`), want: "ingress.proxy_protocol needs ingress.type: external"},
		{name: "health path on caddy", cf: false, in: ingressYAML(t, `{"type": "caddy", "health_path": "/x"}`), want: "ingress.health_path needs"},
		{name: "lb without behind_cloudflare", cf: false, in: ingressYAML(t, `{"type": "cloudflare_lb"}`), want: "app.behind_cloudflare: true"},
		{name: "lb with proxies", cf: true, in: ingressYAML(t, `{"type": "cloudflare_lb", "trusted_proxies": ["10.0.0.0/8"]}`), want: "ingress.trusted_proxies is for ingress.type: external"},
		{name: "lb bad health path", cf: true, in: ingressYAML(t, `{"type": "cloudflare_lb", "health_path": "api"}`), want: "must start with a single /"},
		{name: "lb bad affinity", cf: true, in: ingressYAML(t, `{"type": "cloudflare_lb", "session_affinity": "ip"}`), want: "session_affinity"},
		{name: "lb drain too long", cf: true, in: ingressYAML(t, `{"type": "cloudflare_lb", "drain_seconds": 601}`), want: "between 0 and 600"},
		{name: "lb negative drain", cf: true, in: ingressYAML(t, `{"type": "cloudflare_lb", "drain_seconds": -1}`), want: "between 0 and 600"},
		{name: "lb bad challenge", cf: true, in: ingressYAML(t, `{"type": "cloudflare_lb", "tls_challenge": "dns"}`), want: "tls_challenge"},
		{name: "external without proxies", cf: false, in: ingressYAML(t, `{"type": "external"}`), want: "needs ingress.trusted_proxies"},
		{name: "external behind cloudflare", cf: true, in: ingressYAML(t, `{"type": "external", "trusted_proxies": ["10.0.0.0/8"]}`), want: "cannot be combined with app.behind_cloudflare"},
		{name: "external bad cidr", cf: false, in: ingressYAML(t, `{"type": "external", "trusted_proxies": ["10.0.0.0/33"]}`), want: "not an IP or CIDR"},
		{name: "external hostname", cf: false, in: ingressYAML(t, `{"type": "external", "trusted_proxies": ["lb.example.com"]}`), want: "not an IP or CIDR"},
		{name: "external trusts everyone", cf: false, in: ingressYAML(t, `{"type": "external", "trusted_proxies": ["0.0.0.0/0"]}`), want: "trusts every address"},
		{name: "external trusts every v6", cf: false, in: ingressYAML(t, `{"type": "external", "trusted_proxies": ["::/0"]}`), want: "trusts every address"},
		{name: "external with zone", cf: false, in: ingressYAML(t, `{"type": "external", "trusted_proxies": ["10.0.0.0/8"], "zone_id": "z"}`), want: "ingress.zone_id is for ingress.type: cloudflare_lb"},
		{name: "external bad health path", cf: false, in: ingressYAML(t, `{"type": "external", "trusted_proxies": ["10.0.0.0/8"], "health_path": "x"}`), want: "must start with a single /"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := ValidateIngress(ingressConfig(test.cf, test.in))
			if err == nil {
				t.Fatal("want an error")
			}

			if !errors.Is(err, ErrInvalidIngress) {
				t.Errorf("%v does not wrap ErrInvalidIngress", err)
			}

			if !strings.Contains(err.Error(), test.want) {
				t.Errorf("error %q does not contain %q", err, test.want)
			}
		})
	}
}

func TestValidateIngressLBNeedsADomain(t *testing.T) {
	cfg := ingressConfig(true, ingressYAML(t, `{"type": "cloudflare_lb"}`))
	cfg.App.Domain.Name = " "

	err := ValidateIngress(cfg)
	if err == nil || !strings.Contains(err.Error(), "needs app.domain") {
		t.Fatalf("want the domain error, got %v", err)
	}
}

func TestIngressHelpers(t *testing.T) {
	var none *IngressConfig
	if none.LoadBalanced() || none.External() || none.OriginCA() || none.Proxies() != nil {
		t.Error("a nil block is plain Caddy")
	}

	if none.Health() != "/" || none.Drain() != 10 || none.Affinity() != IngressAffinityNone {
		t.Errorf("nil defaults: %q %d %q", none.Health(), none.Drain(), none.Affinity())
	}

	lb := ingressYAML(t, `{"type": "cloudflare_lb", "health_path": "/api/health", "drain_seconds": 3, "session_affinity": "cookie", "tls_challenge": "origin_ca"}`)
	if !lb.LoadBalanced() || lb.External() || !lb.OriginCA() || lb.Health() != "/api/health" || lb.Drain() != 3 ||
		lb.Affinity() != IngressAffinityCookie {
		t.Errorf("cloudflare_lb helpers: %+v", lb)
	}

	if ingressYAML(t, `{"type": "cloudflare_lb"}`).OriginCA() {
		t.Error("origin_ca is opt-in")
	}

	external := ingressYAML(t, `{"type": "external", "trusted_proxies": ["10.0.0.5", " 10.1.2.3/16 ", "2001:db8::1", "bad"]}`)
	if !external.External() || external.LoadBalanced() {
		t.Error("external helpers")
	}

	want := []string{"10.0.0.5", "10.1.0.0/16", "2001:db8::1"}
	if got := external.Proxies(); !slices.Equal(got, want) {
		t.Errorf("Proxies() = %v, want %v", got, want)
	}

	if ingressYAML(t, `{"type": "caddy", "trusted_proxies": ["10.0.0.0/8"]}`).Proxies() != nil {
		t.Error("only type external trusts proxies")
	}
}

func TestLoadFromPathValidatesIngress(t *testing.T) {
	dir := t.TempDir()
	writeConfigFile(t, dir, "app:\n  name: shop\n  domain: shop.example.com\ningress:\n  type: external\n")

	_, err := LoadFromPath(filepath.Join(dir, ConfigFile))
	if !errors.Is(err, ErrInvalidIngress) {
		t.Fatalf("want ErrInvalidIngress, got %v", err)
	}

	writeConfigFile(t, dir, "app:\n  name: shop\n  domain: shop.example.com\n"+
		"ingress:\n  type: external\n  trusted_proxies: [10.0.0.0/16]\n  proxy_protocol: true\n")

	cfg, err := LoadFromPath(filepath.Join(dir, ConfigFile))
	if err != nil {
		t.Fatal(err)
	}

	if !cfg.Ingress.External() || !cfg.Ingress.ProxyProtocol || cfg.Ingress.Proxies()[0] != "10.0.0.0/16" {
		t.Errorf("ingress = %+v", cfg.Ingress)
	}
}
