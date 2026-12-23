package adapter

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/aynaash/nextdeploy/v3/shared/config"
)

func TestBuildProtectionRuntime_NoProtectionWhenAbsent(t *testing.T) {
	t.Parallel()

	withServerless := new(config.NextDeployConfig)
	withServerless.Serverless = new(config.ServerlessConfig)

	cases := map[string]*config.NextDeployConfig{
		"nil config":               nil,
		"empty config":             new(config.NextDeployConfig),
		"serverless without cf":    withServerless,
		"cloudflare without block": newCloudflareTestConfig("app", new(config.CloudflareConfig)),
	}
	for name, cfg := range cases {
		runtime, err := buildProtectionRuntime(cfg)
		if !errors.Is(err, errNoProtection) {
			t.Fatalf("%s: err = %v, want errNoProtection", name, err)
		}

		if runtime != nil {
			t.Errorf("%s: expected nil runtime, got %+v", name, runtime)
		}
	}
}

func TestBuildProtectionRuntime_MapsAllFields(t *testing.T) {
	t.Parallel()

	prot := new(config.CFProtection)
	prot.Enabled = true
	prot.PublicPaths = []string{"/marketing/*"}
	prot.Deny = []string{"6.6.6.6"}
	prot.Auth = new(config.CFAuth)
	prot.Auth.SecretEnv = "SESSION_KEY"
	prot.Auth.CookieName = "sid"
	prot.Auth.LoginPath = "/signin"
	prot.Auth.ProtectedPaths = []string{"/app/*"}
	prot.RateLimit = new(config.CFRateLimit)
	prot.RateLimit.KVBinding = "RL"
	prot.RateLimit.RequestsPerMinute = 30
	prot.RateLimit.Paths = []string{"/api/*"}

	cfCfg := new(config.CloudflareConfig)
	cfCfg.Protection = prot

	runtime, err := buildProtectionRuntime(newCloudflareTestConfig("app", cfCfg))
	if err != nil {
		t.Fatalf("buildProtectionRuntime: %v", err)
	}

	if runtime == nil {
		t.Fatal("expected non-nil runtime")
	}

	auth := runtime.Auth
	if auth == nil || auth.SecretEnv != "SESSION_KEY" || auth.CookieName != "sid" || auth.LoginPath != "/signin" {
		t.Errorf("auth mapping wrong: %+v", auth)
	}

	if runtime.RateLimit == nil || runtime.RateLimit.KVBinding != "RL" || runtime.RateLimit.RequestsPerMinute != 30 {
		t.Errorf("rate-limit mapping wrong: %+v", runtime.RateLimit)
	}

	if len(runtime.Deny) != 1 || runtime.Deny[0] != "6.6.6.6" {
		t.Errorf("deny mapping wrong: %v", runtime.Deny)
	}

	if !slices.Contains(runtime.PublicPaths, "/marketing/*") || slices.Contains(runtime.PublicPaths, "/signin") {
		t.Errorf("public paths must hold the custom entry and not the login path: %v", runtime.PublicPaths)
	}
}

func TestBuildProtectionRuntime_DisabledReturnsNoProtection(t *testing.T) {
	t.Parallel()

	cfCfg := new(config.CloudflareConfig)
	cfCfg.Protection = new(config.CFProtection)
	cfCfg.Protection.Auth = new(config.CFAuth)

	runtime, err := buildProtectionRuntime(newCloudflareTestConfig("app", cfCfg))
	if !errors.Is(err, errNoProtection) {
		t.Fatalf("err = %v, want errNoProtection", err)
	}

	if runtime != nil {
		t.Errorf("disabled protection should yield nil runtime, got %+v", runtime)
	}
}

func TestBuildProtectionRuntime_EnabledWithoutRulesKeepsErrorText(t *testing.T) {
	t.Parallel()

	cfCfg := new(config.CloudflareConfig)
	cfCfg.Protection = new(config.CFProtection)
	cfCfg.Protection.Enabled = true

	_, err := buildProtectionRuntime(newCloudflareTestConfig("app", cfCfg))
	if err == nil || errors.Is(err, errNoProtection) {
		t.Fatalf("expected a configuration error, got %v", err)
	}

	if !strings.HasPrefix(err.Error(), "protection config: ") || !strings.Contains(err.Error(), "no rules set") {
		t.Fatalf("unexpected error text: %v", err)
	}
}

func TestToProtectionConfig_CopiesOptionalBlocks(t *testing.T) {
	t.Parallel()

	prot := new(config.CFProtection)
	prot.Allow = []string{"10.0.0.0/8"}
	prot.TrustForwardedFor = true

	out := toProtectionConfig(prot)
	if out.Auth != nil || out.RateLimit != nil {
		t.Fatalf("absent blocks must stay nil: %+v", out)
	}

	if !out.TrustForwardedFor || len(out.Allow) != 1 {
		t.Fatalf("fields not copied: %+v", out)
	}

	prot.RateLimit = new(config.CFRateLimit)
	prot.RateLimit.Binding = "RATE"

	out = toProtectionConfig(prot)
	if out.RateLimit == nil || out.RateLimit.Binding != "RATE" {
		t.Fatalf("rate limit binding not copied: %+v", out.RateLimit)
	}
}

func TestGuardPublicPaths(t *testing.T) {
	t.Parallel()

	paths, guarded, err := GuardPublicPaths(new(config.NextDeployConfig))
	if err != nil || guarded || paths != nil {
		t.Fatalf("no protection: paths = %v, guarded = %v, err = %v", paths, guarded, err)
	}

	prot := new(config.CFProtection)
	prot.Enabled = true
	prot.PublicPaths = []string{"/docs/*"}
	prot.Auth = new(config.CFAuth)

	cfCfg := new(config.CloudflareConfig)
	cfCfg.Protection = prot

	paths, guarded, err = GuardPublicPaths(newCloudflareTestConfig("app", cfCfg))
	if err != nil || !guarded {
		t.Fatalf("guarded = %v, err = %v", guarded, err)
	}

	for _, want := range []string{"/_next/*", "/robots.txt", "/docs/*"} {
		if !slices.Contains(paths, want) {
			t.Errorf("public paths %v missing %s", paths, want)
		}
	}

	// The Worker must see every login request, so its files are not served
	// ahead of it.
	if slices.Contains(paths, "/login") {
		t.Errorf("the login path must not be public: %v", paths)
	}

	prot.Auth = nil

	_, guarded, err = GuardPublicPaths(newCloudflareTestConfig("app", cfCfg))
	if err == nil || !guarded {
		t.Fatalf("rule-less protection must be an error and count as guarded: guarded = %v, err = %v", guarded, err)
	}
}
