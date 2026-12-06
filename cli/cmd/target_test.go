package cmd

import (
	"testing"

	"github.com/aynaash/nextdeploy/v2/shared/config"
)

// targetTestConfig builds a config with only the fields resolveCITarget reads.
// provider "" leaves the serverless block out.
func targetTestConfig(targetType, provider string) *config.NextDeployConfig {
	cfg := new(config.NextDeployConfig)
	cfg.TargetType = targetType

	if provider != "" {
		cfg.Serverless = new(config.ServerlessConfig)
		cfg.Serverless.Provider = provider
	}

	return cfg
}

func TestTargetResolution(t *testing.T) {
	tests := []struct {
		name       string
		cfg        *config.NextDeployConfig
		wantDeploy string
	}{
		{
			name:       "vps explicit",
			cfg:        targetTestConfig("vps", ""),
			wantDeploy: "vps",
		},
		{
			name:       "cloudflare serverless",
			cfg:        targetTestConfig("serverless", "cloudflare"),
			wantDeploy: "cloudflare",
		},
		{
			name:       "aws serverless",
			cfg:        targetTestConfig("serverless", "aws"),
			wantDeploy: "aws",
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			if got := targetDeployType(resolveCITarget(testCase.cfg)); got != testCase.wantDeploy {
				t.Errorf("deployment type = %q, want %q", got, testCase.wantDeploy)
			}
		})
	}
}
