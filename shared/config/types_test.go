package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestResolveEngine(t *testing.T) {
	tests := []struct {
		name   string
		env    string
		engine string
		nilCfg bool
		want   string
	}{
		{name: "default", env: "", engine: "", nilCfg: false, want: "auto"},
		{name: "nil config", env: "", engine: "", nilCfg: true, want: "auto"},
		{name: "config value normalized", env: "", engine: " Legacy ", nilCfg: false, want: "legacy"},
		{name: "unknown config value ignored", env: "", engine: "turbo", nilCfg: false, want: "auto"},
		{name: "env overrides config", env: "NEXTSERVER", engine: "legacy", nilCfg: false, want: "nextserver"},
		{name: "unknown env ignored", env: "bogus", engine: "legacy", nilCfg: false, want: "legacy"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("NEXTDEPLOY_CF_ENGINE", test.env)

			var cloudflare *CloudflareConfig
			if !test.nilCfg {
				cloudflare = new(CloudflareConfig)
				cloudflare.Engine = test.engine
			}

			if got := cloudflare.ResolveEngine(); got != test.want {
				t.Fatalf("ResolveEngine() = %q, want %q", got, test.want)
			}
		})
	}
}

func TestResourceLimitsValidate(t *testing.T) {
	var nilLimits *ResourceLimits

	nilErr := nilLimits.Validate()
	if nilErr != nil {
		t.Fatalf("nil limits = %v", nilErr)
	}

	tests := []struct {
		name   string
		limits ResourceLimits
		want   string
	}{
		{name: "valid", limits: ResourceLimits{CPUQuota: "150%", MemoryMax: "1.5G", MemoryHigh: "800M"}, want: ""},
		{name: "empty", limits: ResourceLimits{CPUQuota: "", MemoryMax: "", MemoryHigh: ""}, want: ""},
		{
			name:   "cpu",
			limits: ResourceLimits{CPUQuota: "80", MemoryMax: "", MemoryHigh: ""},
			want:   `resources.cpu_quota "80" invalid: want a percentage like "80%"`,
		},
		{
			name:   "memory max injection",
			limits: ResourceLimits{CPUQuota: "", MemoryMax: "1G\nExecStart=/bin/sh", MemoryHigh: ""},
			want:   `resources.memory_max "1G\nExecStart=/bin/sh" invalid: want a size like "1G" or "512M"`,
		},
		{
			name:   "memory high",
			limits: ResourceLimits{CPUQuota: "", MemoryMax: "", MemoryHigh: "lots"},
			want:   `resources.memory_high "lots" invalid: want a size like "800M"`,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := test.limits.Validate()
			if test.want == "" {
				if err != nil {
					t.Fatalf("Validate() = %v, want nil", err)
				}

				return
			}

			if err == nil || err.Error() != test.want {
				t.Fatalf("Validate() = %v, want %q", err, test.want)
			}

			if !errors.Is(err, ErrInvalidResourceLimits) {
				t.Fatalf("error %v does not wrap ErrInvalidResourceLimits", err)
			}
		})
	}
}

func TestResolveTargetType(t *testing.T) {
	explicit := new(NextDeployConfig)
	explicit.TargetType = "vps"
	explicit.Target = "serverless"

	alias := new(NextDeployConfig)
	alias.Target = "serverless"

	implied := new(NextDeployConfig)
	implied.Serverless = new(ServerlessConfig)

	tests := []struct {
		name string
		cfg  *NextDeployConfig
		meta string
		want string
	}{
		{name: "explicit target_type wins", cfg: explicit, meta: "x", want: "vps"},
		{name: "target alias", cfg: alias, meta: "x", want: "serverless"},
		{name: "serverless block implies serverless", cfg: implied, meta: "vps", want: "serverless"},
		{name: "metadata fallback", cfg: new(NextDeployConfig), meta: "serverless", want: "serverless"},
		{name: "default vps", cfg: new(NextDeployConfig), meta: "", want: "vps"},
	}

	for _, test := range tests {
		if got := test.cfg.ResolveTargetType(test.meta); got != test.want {
			t.Errorf("%s: ResolveTargetType = %q, want %q", test.name, got, test.want)
		}
	}
}

func TestGoSidecarDefaults(t *testing.T) {
	var nilSidecar *GoSidecarConfig
	if nilSidecar.ISRCacheEnabled() || nilSidecar.ImageOptEnabled() || nilSidecar.Workers() != defaultImageWorkers {
		t.Fatal("nil sidecar must be disabled with default workers")
	}

	disabled := new(GoSidecarConfig)
	if disabled.ISRCacheEnabled() || disabled.ImageOptEnabled() {
		t.Fatal("disabled sidecar must not report features")
	}

	big := new(GoSidecarConfig)
	big.MaxImageWorkers = 1000

	if got := big.Workers(); got != maxImageWorkers {
		t.Fatalf("Workers() = %d, want clamp to %d", got, maxImageWorkers)
	}

	var nilCfg *NextDeployConfig
	if nilCfg.ResolveGoSidecar() != nil {
		t.Fatal("nil config must resolve no sidecar")
	}
}

// WebServer's SSL fields were renamed (SSL_Enabled → SSLEnabled, …) for Go
// naming; the YAML keys are the public contract and must not change.
func TestWebServerYAMLKeysUnchanged(t *testing.T) {
	doc := "name: box\nhost: 203.0.113.1\nweb_server:\n  type: caddy\n  config_path: /etc/caddy\n" +
		"  ssl_enabled: true\n  ssl_cert_path: /c.pem\n  ssl_key_path: /k.pem\n"

	var srv ServerConfig

	err := yaml.Unmarshal([]byte(doc), &srv)
	if err != nil {
		t.Fatal(err)
	}

	web := srv.WebServer
	if web == nil || !web.SSLEnabled || web.SSLCertPath != "/c.pem" || web.SSLKeyPath != "/k.pem" {
		t.Fatalf("web_server = %+v", web)
	}

	out, err := yaml.Marshal(web)
	if err != nil {
		t.Fatal(err)
	}

	for _, key := range []string{"ssl_enabled: true", "ssl_cert_path: /c.pem", "ssl_key_path: /k.pem"} {
		if !strings.Contains(string(out), key) {
			t.Errorf("marshaled web_server missing %q:\n%s", key, out)
		}
	}
}

// SSLConfig.SSL moved from an anonymous struct to SSLSettings; the nested
// ssl_config.ssl keys must decode exactly as before.
func TestSSLConfigNestedKeysUnchanged(t *testing.T) {
	doc := "ssl_config:\n  domain: example.com\n  ssl:\n    enabled: true\n    provider: letsencrypt\n" +
		"    email: ops@example.com\n    auto_renew: true\n"

	var cfg NextDeployConfig

	err := yaml.Unmarshal([]byte(doc), &cfg)
	if err != nil {
		t.Fatal(err)
	}

	want := SSLSettings{Enabled: true, Provider: "letsencrypt", Email: "ops@example.com", AutoRenew: true}
	if cfg.SSLConfig == nil || cfg.SSLConfig.SSL != want {
		t.Fatalf("ssl_config = %+v, want ssl %+v", cfg.SSLConfig, want)
	}
}

func TestGenerateSampleConfig(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)

	err := GenerateSampleConfig()
	if err != nil {
		t.Fatalf("GenerateSampleConfig: %v", err)
	}

	if got := readTestFile(t, filepath.Join(dir, ConfigFile)); got != GetSampleConfigTemplate("vps") {
		t.Fatal("sample config differs from the VPS template")
	}

	// A directory squatting on the path makes the write fail.
	t.Chdir(t.TempDir())

	err = os.Mkdir(ConfigFile, 0o700)
	if err != nil {
		t.Fatal(err)
	}

	err = GenerateSampleConfig()
	if err == nil || !strings.Contains(err.Error(), "write sample config") {
		t.Fatalf("GenerateSampleConfig over a directory = %v, want write error", err)
	}
}

// The Go fields were renamed to CloudFrontID / KMSKeyID; the nextdeploy.yml
// keys must stay cloudfront_id / kms_key_id in both directions.
func TestServerlessConfigYAMLKeysUnchanged(t *testing.T) {
	t.Parallel()

	input := []byte("serverless:\n  provider: aws\n  cloudfront_id: E2ABCDEFGHIJ\n  kms_key_id: alias/prod-secrets\n")

	var cfg NextDeployConfig

	err := yaml.Unmarshal(input, &cfg)
	if err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	if cfg.Serverless == nil || cfg.Serverless.CloudFrontID != "E2ABCDEFGHIJ" ||
		cfg.Serverless.KMSKeyID != "alias/prod-secrets" {
		t.Fatalf("yaml keys did not decode into the renamed fields: %+v", cfg.Serverless)
	}

	out, err := yaml.Marshal(cfg.Serverless)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}

	for _, key := range []string{"cloudfront_id: E2ABCDEFGHIJ", "kms_key_id: alias/prod-secrets"} {
		if !strings.Contains(string(out), key) {
			t.Errorf("marshaled yaml missing %q:\n%s", key, out)
		}
	}
}

// TestDNSProviderName reads ssl_config.dns_provider first and falls back to
// the older ssl.dns_provider block.
func TestDNSProviderName(t *testing.T) {
	tests := []struct {
		name string
		yml  string
		want string
	}{
		{name: "none", yml: `app: {name: shop}`, want: ""},
		{name: "ssl_config", yml: `ssl_config: {dns_provider: cloudflare}`, want: "cloudflare"},
		{name: "legacy ssl", yml: `ssl: {dns_provider: route53}`, want: "route53"},
		{name: "ssl_config wins", yml: "ssl_config: {dns_provider: cloudflare}\nssl: {dns_provider: route53}", want: "cloudflare"},
		{name: "ssl_config without a provider", yml: "ssl_config: {email: ops@example.com}\nssl: {dns_provider: route53}", want: ""},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var cfg NextDeployConfig

			err := yaml.Unmarshal([]byte(test.yml), &cfg)
			if err != nil {
				t.Fatal(err)
			}

			if got := cfg.DNSProviderName(); got != test.want {
				t.Errorf("DNSProviderName() = %q, want %q", got, test.want)
			}
		})
	}
}

func TestValidateRunWorkerFirstAllowsNoRules(t *testing.T) {
	for _, rules := range [][]string{nil, {}} {
		err := validateRunWorkerFirst(rules)
		if err != nil {
			t.Errorf("validateRunWorkerFirst(%q) = %v, want nil: no rules means the default routing", rules, err)
		}
	}

	err := validateRunWorkerFirst([]string{"!/static/*", "/api/*"})
	if err != nil {
		t.Errorf("a negated rule with a positive one = %v, want nil", err)
	}
}
