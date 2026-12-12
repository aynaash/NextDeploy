package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// loadTargetConfig loads a config with body appended to a valid app block.
func loadTargetConfig(t *testing.T, body string) (*NextDeployConfig, error) {
	t.Helper()

	path := filepath.Join(t.TempDir(), ConfigFile)

	err := os.WriteFile(path, []byte("app:\n  name: target-app\n"+body), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	return LoadFromPath(path)
}

func TestLoadRefusesUnknownTarget(t *testing.T) {
	cases := map[string]string{
		"target_type: vsp\n":                 `target_type "vsp" is not valid: use vps or serverless`,
		"target: lambda\n":                   `target "lambda" is not valid: use vps or serverless`,
		"serverless:\n  provider: gcp\n":     `serverless.provider "gcp" is not valid: use aws or cloudflare`,
		"serverless:\n  provider: workers\n": `serverless.provider "workers" is not valid: use aws or cloudflare`,
	}

	for body, want := range cases {
		_, err := loadTargetConfig(t, body)
		if !errors.Is(err, ErrInvalidTarget) {
			t.Errorf("%q: err = %v, want ErrInvalidTarget", body, err)

			continue
		}

		if !strings.Contains(err.Error(), want) {
			t.Errorf("%q: message %q does not say %q", body, err.Error(), want)
		}
	}
}

func TestLoadNormalizesTarget(t *testing.T) {
	cfg, err := loadTargetConfig(t, "target_type: \" VPS \"\ntarget: Serverless\nserverless:\n  provider: CloudFlare\n")
	if err != nil {
		t.Fatal(err)
	}

	if cfg.TargetType != TargetVPS || cfg.Target != TargetServerless || cfg.Serverless.Provider != ProviderCloudflare {
		t.Errorf("got target_type %q, target %q, provider %q", cfg.TargetType, cfg.Target, cfg.Serverless.Provider)
	}
}

func TestLoadKeepsEmptyTarget(t *testing.T) {
	cfg, err := loadTargetConfig(t, "target_type: \"  \"\nserverless:\n  region: us-east-1\n")
	if err != nil {
		t.Fatal(err)
	}

	if cfg.TargetType != "" || cfg.Serverless.Provider != "" {
		t.Errorf("got target_type %q, provider %q", cfg.TargetType, cfg.Serverless.Provider)
	}

	if got := cfg.ResolveTargetType(""); got != TargetServerless {
		t.Errorf("ResolveTargetType = %q, want serverless from the serverless block", got)
	}
}

func TestTargetSets(t *testing.T) {
	if got := strings.Join(TargetTypes(), ","); got != "vps,serverless" {
		t.Errorf("TargetTypes = %s", got)
	}

	if got := strings.Join(ServerlessProviders(), ","); got != "aws,cloudflare" {
		t.Errorf("ServerlessProviders = %s", got)
	}
}
