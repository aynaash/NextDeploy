package cmd

import (
	"strings"
	"testing"

	"github.com/aynaash/nextdeploy/v2/shared/config"
)

// ciTestConfig builds a config with only the fields target resolution reads.
// provider "" leaves the serverless block out.
func ciTestConfig(targetType, appName, provider string) *config.NextDeployConfig {
	var cfg config.NextDeployConfig

	cfg.TargetType = targetType
	cfg.App.Name = appName

	if provider != "" {
		cfg.Serverless = new(config.ServerlessConfig)
		cfg.Serverless.Provider = provider
	}

	return &cfg
}

func TestResolveCITarget(t *testing.T) {
	tests := []struct {
		name         string
		cfg          *config.NextDeployConfig
		wantTarget   string
		wantProvider string
	}{
		{
			name:         "explicit vps target",
			cfg:          ciTestConfig("vps", "", ""),
			wantTarget:   "vps",
			wantProvider: "",
		},
		{
			name:         "default target is vps",
			cfg:          ciTestConfig("", "my-app", ""),
			wantTarget:   "vps",
			wantProvider: "",
		},
		{
			name:         "serverless cloudflare",
			cfg:          ciTestConfig("serverless", "", "cloudflare"),
			wantTarget:   "serverless",
			wantProvider: "cloudflare",
		},
		{
			name:         "serverless cloudflare inferred without target_type",
			cfg:          ciTestConfig("", "", "cloudflare"),
			wantTarget:   "serverless",
			wantProvider: "cloudflare",
		},
	}

	for _, tcase := range tests {
		t.Run(tcase.name, func(t *testing.T) {
			gotTarget, gotProvider := resolveCITarget(tcase.cfg)
			if gotTarget != tcase.wantTarget {
				t.Errorf("resolveCITarget() target = %q, want %q", gotTarget, tcase.wantTarget)
			}

			if gotProvider != tcase.wantProvider {
				t.Errorf("resolveCITarget() provider = %q, want %q", gotProvider, tcase.wantProvider)
			}
		})
	}
}

func TestSecretsForTarget(t *testing.T) {
	t.Run("vps secrets include SSH key and hardening hints", func(t *testing.T) {
		secrets := secretsForTarget("vps", "")

		joined := strings.Join(secrets, " ")
		for _, required := range []string{"VPS_HOST", "SSH_PRIVATE_KEY", "SSH_KNOWN_HOSTS", "SSH_KEY_PASSPHRASE", "NEXTDEPLOY_STRICT_HOST_KEY"} {
			if !strings.Contains(joined, required) {
				t.Errorf("VPS secrets missing %q: got %v", required, secrets)
			}
		}
	})

	t.Run("cloudflare secrets include token and CF/R2 credentials", func(t *testing.T) {
		secrets := secretsForTarget("serverless", "cloudflare")

		joined := strings.Join(secrets, " ")
		for _, required := range []string{"CLOUDFLARE_API_TOKEN", "CLOUDFLARE_ACCOUNT_ID", "NEXTDEPLOY_CF_STATE_KEY", "R2_ACCESS_KEY_ID"} {
			if !strings.Contains(joined, required) {
				t.Errorf("Cloudflare secrets missing %q: got %v", required, secrets)
			}
		}
	})
}

func TestNormalizeCIProvider(t *testing.T) {
	tests := []struct {
		input     string
		want      string
		wantError bool
	}{
		{"", "github-actions", false},
		{"github-actions", "github-actions", false},
		{"github", "github-actions", false},
		{"GITHUB", "github-actions", false},
		{"gitlab-ci", "gitlab-ci", false},
		{"gitlab", "gitlab-ci", false},
		{"GitLab", "gitlab-ci", false},
		{"circleci", "", true},
		{"travis", "", true},
	}

	for _, tcase := range tests {
		t.Run(tcase.input, func(t *testing.T) {
			got, err := normalizeCIProvider(tcase.input)
			if tcase.wantError && err == nil {
				t.Errorf("normalizeCIProvider(%q) expected error, got nil", tcase.input)
			}

			if !tcase.wantError && err != nil {
				t.Errorf("normalizeCIProvider(%q) unexpected error: %v", tcase.input, err)
			}

			if got != tcase.want {
				t.Errorf("normalizeCIProvider(%q) = %q, want %q", tcase.input, got, tcase.want)
			}
		})
	}
}
