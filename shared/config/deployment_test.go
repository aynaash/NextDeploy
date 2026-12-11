package config

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

// deploymentBlock is a deployment: block with every field set.
func deploymentBlock(batch int, onFailure, sharedCache, healthPath string) *DeploymentConfig {
	return &DeploymentConfig{BatchSize: batch, OnFailure: onFailure, SharedCache: sharedCache, HealthPath: healthPath}
}

func TestValidateDeployment(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		deployment *DeploymentConfig
		wantErr    string
	}{
		{name: "absent block", deployment: nil, wantErr: ""},
		{name: "empty block", deployment: deploymentBlock(0, "", "", ""), wantErr: ""},
		{name: "halt", deployment: deploymentBlock(2, OnFailureHalt, "", ""), wantErr: ""},
		{name: "rollback_fleet", deployment: deploymentBlock(1, OnFailureRollbackFleet, "", ""), wantErr: ""},
		{
			name:       "negative batch",
			deployment: deploymentBlock(-1, "", "", ""),
			wantErr:    "deployment.batch_size must be 1 or more (got -1)",
		},
		{
			name:       "unknown on_failure",
			deployment: deploymentBlock(1, "yolo", "", ""),
			wantErr:    `deployment.on_failure must be "rollback_fleet" or "halt" (got "yolo")`,
		},
		{name: "shared_cache redis", deployment: deploymentBlock(1, "", SharedCacheRedis, ""), wantErr: ""},
		{name: "shared_cache none", deployment: deploymentBlock(1, "", SharedCacheNone, ""), wantErr: ""},
		{
			name:       "unknown shared_cache",
			deployment: deploymentBlock(1, "", "memcached", ""),
			wantErr:    `deployment.shared_cache must be "redis" or "none" (got "memcached")`,
		},
		{name: "health_path", deployment: deploymentBlock(1, "", "", "/api/health"), wantErr: ""},
		{name: "health_path with a query", deployment: deploymentBlock(1, "", "", "/healthz?full=1"), wantErr: ""},
		{name: "health_path root", deployment: deploymentBlock(1, "", "", "/"), wantErr: ""},
		{
			name:       "relative health_path",
			deployment: deploymentBlock(1, "", "", "api/health"),
			wantErr: `deployment.health_path must start with a single / (got "api/health"); ` +
				"use a path like /api/health",
		},
		{
			name:       "protocol-relative health_path",
			deployment: deploymentBlock(1, "", "", "//evil.example/x"),
			wantErr: `deployment.health_path must start with a single / (got "//evil.example/x"); ` +
				"use a path like /api/health",
		},
		{
			name:       "health_path with a space",
			deployment: deploymentBlock(1, "", "", "/api health"),
			wantErr: `deployment.health_path must not contain spaces or control characters (got "/api health"); ` +
				"use a path like /api/health",
		},
		{
			name:       "health_path with a fragment",
			deployment: deploymentBlock(1, "", "", "/x#y"),
			wantErr:    `deployment.health_path must not contain a #fragment (got "/x#y"); use a path like /api/health`,
		},
		{
			name:       "health_path too long",
			deployment: deploymentBlock(1, "", "", "/"+strings.Repeat("a", maxHealthPathLen)),
			wantErr: `deployment.health_path is too long (got "/` + strings.Repeat("a", maxHealthPathLen) +
				`"); use a path like /api/health`,
		},
		{
			name:       "health_path that does not parse",
			deployment: deploymentBlock(1, "", "", "/%zz"),
			wantErr:    `deployment.health_path must be a path on the app, not a URL (got "/%zz"); use a path like /api/health`,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			err := ValidateDeployment(test.deployment)
			if test.wantErr == "" {
				if err != nil {
					t.Fatalf("ValidateDeployment() = %v, want nil", err)
				}

				return
			}

			if err == nil || err.Error() != test.wantErr || !errors.Is(err, ErrInvalidDeployment) {
				t.Fatalf("ValidateDeployment() = %v, want %q wrapping ErrInvalidDeployment", err, test.wantErr)
			}
		})
	}
}

func TestDeploymentDefaults(t *testing.T) {
	t.Parallel()

	var absent *DeploymentConfig
	if absent.Batch() != 1 || absent.Failure() != OnFailureRollbackFleet || absent.Cache() != "" ||
		absent.Health() != "" {
		t.Errorf("nil block: Batch() = %d, Failure() = %q, Cache() = %q, Health() = %q",
			absent.Batch(), absent.Failure(), absent.Cache(), absent.Health())
	}

	set := deploymentBlock(3, OnFailureHalt, SharedCacheRedis, "/up")
	if set.Batch() != 3 || set.Failure() != OnFailureHalt || set.Cache() != SharedCacheRedis ||
		set.Health() != "/up" {
		t.Errorf("set block: %+v", set)
	}
}

func TestLoadRejectsInvalidDeploymentBlock(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	writeConfigFile(t, dir, "version: \"1.0\"\ntarget_type: vps\napp:\n  name: shop\n"+
		"deployment:\n  batch_size: 1\n  on_failure: yolo\n")

	_, err := LoadFromPath(filepath.Join(dir, ConfigFile))
	if err == nil || !strings.Contains(err.Error(), "deployment.on_failure") {
		t.Fatalf("LoadFromPath() = %v, want the on_failure error at load time", err)
	}
}

func TestLoadReadsDeploymentBlock(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	writeConfigFile(t, dir, "version: \"1.0\"\ntarget_type: vps\napp:\n  name: shop\n"+
		"deployment:\n  batch_size: 2\n  on_failure: halt\n  shared_cache: redis\n  health_path: /api/health\n")

	cfg, err := LoadFromPath(filepath.Join(dir, ConfigFile))
	if err != nil {
		t.Fatal(err)
	}

	if cfg.Deployment.Batch() != 2 || cfg.Deployment.Failure() != OnFailureHalt ||
		cfg.Deployment.Cache() != SharedCacheRedis || cfg.Deployment.Health() != "/api/health" {
		t.Errorf("deployment = %+v", cfg.Deployment)
	}
}
