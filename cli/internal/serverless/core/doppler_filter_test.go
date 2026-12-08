package core

import (
	"context"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/aynaash/nextdeploy/v2/shared/config"
)

func TestMatchKeyGlob(t *testing.T) {
	t.Parallel()

	tests := []struct {
		pattern, name string
		want          bool
	}{
		{"API_KEY", "API_KEY", true},
		{"API_KEY", "API_KEY_2", false},
		{"api_key", "API_KEY", false}, // Case-sensitive.
		{"STRIPE_*", "STRIPE_SECRET_KEY", true},
		{"STRIPE_*", "STRIPE_", true},
		{"STRIPE_*", "XSTRIPE_KEY", false},
		{"*_TOKEN", "GITHUB_TOKEN", true},
		{"*_TOKEN", "GITHUB_TOKEN_2", false},
		{"A*B*C", "AxxBxxC", true},
		{"A*B*C", "AxxCxxB", false},
		{"*", "ANYTHING", true},
		{"**", "", true},
		{"", "", true},
		{"", "X", false},
		{"A?B", "AXB", false}, // Only * is special.
		{"A?B", "A?B", true},
		{"A[B]", "A[B]", true},
	}

	for _, test := range tests {
		if got := matchKeyGlob(test.pattern, test.name); got != test.want {
			t.Errorf("matchKeyGlob(%q, %q) = %v, want %v", test.pattern, test.name, got, test.want)
		}
	}
}

func TestDefaultDopplerExcludesCoverDeployCredentials(t *testing.T) {
	t.Parallel()

	for _, name := range []string{
		"CLOUDFLARE_API_TOKEN", "CLOUDFLARE_API_KEY", "CLOUDFLARE_EMAIL", "CLOUDFLARE_ACCOUNT_ID",
		"CF_API_TOKEN", "R2_ACCESS_KEY_ID", "R2_SECRET_ACCESS_KEY", "R2_PARENT_ACCESS_KEY_ID",
		"AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "AWS_SESSION_TOKEN", "AWS_PROFILE",
		"GITHUB_TOKEN", "GH_TOKEN", "NPM_TOKEN", "NODE_AUTH_TOKEN", "VERCEL_TOKEN",
		"NEXTDEPLOY_CF_STATE_KEY", "NEXTDEPLOY_ANYTHING", "DOPPLER_TOKEN", "DOPPLER_PROJECT",
		"SSH_PRIVATE_KEY", "SSH_KEY_PASSPHRASE", "VPS_HOST", "VPS_HOST_PRODUCTION",
		"VPS_USER", "VPS_USERNAME", "VPS_KEY_PATH", "VPS_SSH_KEY_PATH",
		"NEXT_PUBLIC_SITE_URL",
	} {
		if _, ok := defaultExcludeReason(name); !ok {
			t.Errorf("%s is not in DefaultDopplerExcludes()", name)
		}
	}

	for _, name := range []string{"STRIPE_SECRET_KEY", "DATABASE_URL", "AUTH_SECRET", "AWS_REGION", "NEXTAUTH_URL"} {
		if _, ok := defaultExcludeReason(name); ok {
			t.Errorf("%s must not be excluded by default", name)
		}
	}
}

func TestFilterDopplerKeys(t *testing.T) {
	t.Parallel()

	keys := []string{
		"STRIPE_SECRET_KEY", "DATABASE_URL", "CLOUDFLARE_API_TOKEN", "AWS_SECRET_ACCESS_KEY",
		"GITHUB_TOKEN", "NEXT_PUBLIC_SITE_URL", "DOPPLER_PROJECT", "DEBUG_TOKEN",
	}

	tests := []struct {
		name     string
		include  []string
		exclude  []string
		wantKept []string
		wantDrop map[string]string // Key → reason substring.
	}{
		{
			name:     "defaults only",
			include:  nil,
			exclude:  nil,
			wantKept: []string{"DATABASE_URL", "DEBUG_TOKEN", "STRIPE_SECRET_KEY"},
			wantDrop: map[string]string{
				"AWS_SECRET_ACCESS_KEY": "default deploy-credential exclude",
				"CLOUDFLARE_API_TOKEN":  "default deploy-credential exclude",
				"GITHUB_TOKEN":          "default deploy-credential exclude",
				"NEXT_PUBLIC_SITE_URL":  "inlined at build time",
			},
		},
		{
			name:     "user exclude",
			include:  nil,
			exclude:  []string{"DEBUG_*"},
			wantKept: []string{"DATABASE_URL", "STRIPE_SECRET_KEY"},
			wantDrop: map[string]string{
				"DEBUG_TOKEN":          "secrets.doppler.exclude",
				"CLOUDFLARE_API_TOKEN": "default deploy-credential exclude",
			},
		},
		{
			name:     "include narrows candidates",
			exclude:  nil,
			include:  []string{"STRIPE_*"},
			wantKept: []string{"STRIPE_SECRET_KEY"},
			wantDrop: map[string]string{
				"DATABASE_URL":         "not in secrets.doppler.include",
				"CLOUDFLARE_API_TOKEN": "not in secrets.doppler.include",
			},
		},
		{
			name:     "exact include overrides a default exclude",
			exclude:  nil,
			include:  []string{"STRIPE_*", "GITHUB_TOKEN", "NEXT_PUBLIC_SITE_URL"},
			wantKept: []string{"GITHUB_TOKEN", "NEXT_PUBLIC_SITE_URL", "STRIPE_SECRET_KEY"},
			wantDrop: map[string]string{"DATABASE_URL": "not in secrets.doppler.include"},
		},
		{
			name:     "pattern include does not override a default exclude",
			exclude:  nil,
			include:  []string{"*"},
			wantKept: []string{"DATABASE_URL", "DEBUG_TOKEN", "STRIPE_SECRET_KEY"},
			wantDrop: map[string]string{"GITHUB_TOKEN": "default deploy-credential exclude"},
		},
		{
			name:     "user exclude beats exact include",
			include:  []string{"GITHUB_TOKEN", "STRIPE_SECRET_KEY"},
			exclude:  []string{"GITHUB_TOKEN"},
			wantKept: []string{"STRIPE_SECRET_KEY"},
			wantDrop: map[string]string{"GITHUB_TOKEN": "secrets.doppler.exclude"},
		},
		{
			name:     "DOPPLER_* is never pushed, even by exact include",
			exclude:  nil,
			wantDrop: nil,
			include:  []string{"DOPPLER_PROJECT", "DATABASE_URL"},
			wantKept: []string{"DATABASE_URL"},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			kept, dropped := filterDopplerKeys(keys, test.include, test.exclude)
			if !slices.Equal(kept, test.wantKept) {
				t.Errorf("kept = %v, want %v", kept, test.wantKept)
			}

			reasons := map[string]string{}
			for _, drop := range dropped {
				reasons[drop.name] = drop.reason
			}

			for name, want := range test.wantDrop {
				if !strings.Contains(reasons[name], want) {
					t.Errorf("drop reason for %s = %q, want it to mention %q", name, reasons[name], want)
				}
			}

			if _, warned := reasons["DOPPLER_PROJECT"]; warned {
				t.Error("DOPPLER_* bookkeeping keys must be dropped silently, not warned about")
			}

			if !slices.IsSortedFunc(dropped, func(a, b droppedKey) int { return strings.Compare(a.name, b.name) }) {
				t.Errorf("dropped keys are not sorted: %v", dropped)
			}
		})
	}
}

// harvestFixture runs harvestDopplerEnv under a fake `doppler run` that
// lists a deploy credential, a NEXT_PUBLIC_ key and two app secrets.
func harvestFixture(t *testing.T, cfg *config.NextDeployConfig) (harvested map[string]string, logged string) {
	t.Helper()

	clearDopplerEnv(t)
	t.Setenv("DOPPLER_PROJECT", "shop")
	t.Setenv("DOPPLER_CONFIG", "prd")
	t.Setenv("DOPPLER_TOKEN", "dp.st.value-doppler-token")
	t.Setenv("STRIPE_SECRET_KEY", "value-stripe")
	t.Setenv("DATABASE_URL", "value-database")
	t.Setenv("CLOUDFLARE_API_TOKEN", "value-cloudflare-token")
	t.Setenv("NEXT_PUBLIC_SITE_URL", "value-site-url")
	t.Setenv("LEGACY_FLAG", "value-legacy")
	fakeDoppler(t, `{"STRIPE_SECRET_KEY":{},"DATABASE_URL":{},"CLOUDFLARE_API_TOKEN":{},`+
		`"NEXT_PUBLIC_SITE_URL":{},"LEGACY_FLAG":{},"DOPPLER_PROJECT":{},"DOPPLER_CONFIG":{}}`, 0)

	log, buf := testLogger()

	harvested, _ = harvestDopplerEnv(context.Background(), cfg, log)

	return harvested, buf.String()
}

func TestHarvestDopplerEnv_DropsDeployCredentialsByDefault(t *testing.T) {
	got, logged := harvestFixture(t, configWithFiles())

	want := map[string]string{"STRIPE_SECRET_KEY": "value-stripe", "DATABASE_URL": "value-database", "LEGACY_FLAG": "value-legacy"}
	if len(got) != len(want) {
		t.Fatalf("harvested %v, want %v", keysOf(got), keysOf(want))
	}

	for name, value := range want {
		if got[name] != value {
			t.Errorf("%s = %q, want %q", name, got[name], value)
		}
	}

	if !strings.Contains(logged, "Doppler keys pushed to the runtime (3): DATABASE_URL, LEGACY_FLAG, STRIPE_SECRET_KEY") {
		t.Errorf("log does not list the pushed names on one sorted line:\n%s", logged)
	}

	for _, line := range []string{
		"Doppler key CLOUDFLARE_API_TOKEN not pushed: default deploy-credential exclude",
		"Doppler key NEXT_PUBLIC_SITE_URL not pushed: default exclude",
	} {
		if !strings.Contains(logged, line) {
			t.Errorf("log missing %q:\n%s", line, logged)
		}
	}

	// The build still sees NEXT_PUBLIC_* (and everything else): harvesting
	// only chooses runtime secrets, it never edits the process environment.
	if os.Getenv("NEXT_PUBLIC_SITE_URL") != "value-site-url" || os.Getenv("CLOUDFLARE_API_TOKEN") != "value-cloudflare-token" {
		t.Error("harvestDopplerEnv changed the process environment the build inherits")
	}
}

func TestHarvestDopplerEnv_IncludeExcludeFromConfig(t *testing.T) {
	cfg := configWithFiles()
	cfg.Secrets.Doppler = dopplerFilterConfig(
		[]string{"STRIPE_*", "DATABASE_URL", "CLOUDFLARE_API_TOKEN"}, []string{"DATABASE_*"})

	got, logged := harvestFixture(t, cfg)

	if len(got) != 2 || got["STRIPE_SECRET_KEY"] != "value-stripe" || got["CLOUDFLARE_API_TOKEN"] != "value-cloudflare-token" {
		t.Fatalf("harvested %v, want STRIPE_SECRET_KEY and the explicitly included CLOUDFLARE_API_TOKEN", keysOf(got))
	}

	for _, line := range []string{
		"Doppler key DATABASE_URL not pushed: matches secrets.doppler.exclude",
		"Doppler key LEGACY_FLAG not pushed: not in secrets.doppler.include",
	} {
		if !strings.Contains(logged, line) {
			t.Errorf("log missing %q:\n%s", line, logged)
		}
	}
}

// Key names may be logged; values never.
func TestHarvestDopplerEnv_NeverLogsValues(t *testing.T) {
	filtered := configWithFiles()
	filtered.Secrets.Doppler = dopplerFilterConfig([]string{"STRIPE_*"}, []string{"LEGACY_*"})

	for _, cfg := range []*config.NextDeployConfig{configWithFiles(), filtered} {
		_, logged := harvestFixture(t, cfg)

		if strings.Contains(logged, "value-") || strings.Contains(logged, "dp.st.") {
			t.Fatalf("a secret value reached the log:\n%s", logged)
		}
	}
}

// dopplerFilterConfig is a secrets.doppler block with only include/exclude set.
func dopplerFilterConfig(include, exclude []string) *config.DopplerConfig {
	return &config.DopplerConfig{Project: "", Config: "", Token: "", InjectEnv: false, Include: include, Exclude: exclude}
}

func keysOf(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for name := range m {
		out = append(out, name)
	}

	slices.Sort(out)

	return out
}
