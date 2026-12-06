package nextdeploy

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestNew_Defaults(t *testing.T) {
	t.Parallel()

	cfg := New()

	if cfg.Version != "1.0" || cfg.App.Port != defaultPort || cfg.App.Environment != "production" {
		t.Fatalf("app defaults wrong: %+v", cfg.App)
	}

	if cfg.Repository.Branch != "main" || !cfg.Repository.AutoDeploy {
		t.Fatalf("repository defaults wrong: %+v", cfg.Repository)
	}

	if cfg.Docker.Build.Args == nil || cfg.Docker.Build.Dockerfile != "Dockerfile" || !cfg.Docker.Push {
		t.Fatalf("docker defaults wrong: %+v", cfg.Docker)
	}

	health := cfg.Deployment.Container.Healthcheck
	if cfg.Deployment.Container.Restart != "always" || health.Interval != "30s" || health.Timeout != "5s" ||
		health.Retries != defaultHealthcheckRetries {
		t.Fatalf("deployment defaults wrong: %+v", cfg.Deployment)
	}

	if cfg.Monitoring.CPUThreshold != 80 || cfg.Monitoring.MemoryThreshold != 75 || cfg.Monitoring.DiskThreshold != 90 {
		t.Fatalf("monitoring defaults wrong: %+v", cfg.Monitoring)
	}

	if cfg.Backup.RetentionDays != 7 || cfg.Backup.Frequency != "daily" || cfg.SSL.Provider != "letsencrypt" ||
		!cfg.Logging.StreamLogs {
		t.Fatalf("backup/ssl/logging defaults wrong: %+v %+v %+v", cfg.Backup, cfg.SSL, cfg.Logging)
	}
}

func validConfig() *Config {
	cfg := New()
	cfg.UpdateApp("shop", "staging", "shop.example.com", 8080)
	cfg.UpdateRepository("git@example.com:shop.git", "release", false, "s3cret")
	cfg.Deployment.Server.Host = "203.0.113.10"

	return cfg
}

func TestSaveLoad_RoundTrip(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "nested", "nextdeploy.yml")
	want := validConfig()
	want.AddDockerBuildArg("NODE_ENV", "production")

	err := want.Save(path)
	if err != nil {
		t.Fatalf("Save: %v", err)
	}

	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}

	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("config mode = %o, want 600", perm)
	}

	got, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	if got.App != want.App || got.Repository != want.Repository || got.Docker.Build.Args["NODE_ENV"] != "production" {
		t.Fatalf("round trip lost data: %+v", got)
	}
}

func TestLoad_KeepsDefaultsForMissingKeys(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "nextdeploy.yml")

	err := os.WriteFile(path, []byte("app:\n  name: shop\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	if cfg.App.Name != "shop" || cfg.Repository.Branch != "main" {
		t.Fatalf("defaults not kept: %+v", cfg)
	}
}

func TestLoad_Errors(t *testing.T) {
	t.Parallel()

	_, err := Load(filepath.Join(t.TempDir(), "missing.yml"))
	if err == nil || !strings.Contains(err.Error(), "failed to read config file") {
		t.Fatalf("missing file: err = %v", err)
	}

	bad := filepath.Join(t.TempDir(), "bad.yml")

	err = os.WriteFile(bad, []byte("app: [unclosed"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	_, err = Load(bad)
	if err == nil || !strings.Contains(err.Error(), "failed to parse YAML") {
		t.Fatalf("bad yaml: err = %v", err)
	}
}

func TestSave_Errors(t *testing.T) {
	t.Parallel()

	blocker := filepath.Join(t.TempDir(), "blocker")

	err := os.WriteFile(blocker, []byte("x"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	err = New().Save(filepath.Join(blocker, "sub", "nextdeploy.yml"))
	if err == nil || !strings.Contains(err.Error(), "failed to create directory") {
		t.Fatalf("mkdir: err = %v", err)
	}

	err = New().Save(t.TempDir()) // A directory cannot be written as a file.
	if err == nil || !strings.Contains(err.Error(), "failed to write config file") {
		t.Fatalf("write: err = %v", err)
	}
}

func TestDockerBuildArgs(t *testing.T) {
	t.Parallel()

	var cfg Config

	cfg.AddDockerBuildArg("A", "1") // Must initialize a nil map.
	cfg.AddDockerBuildArg("A", "2")
	cfg.AddDockerBuildArg("B", "3")
	cfg.RemoveDockerBuildArg("B")

	if len(cfg.Docker.Build.Args) != 1 || cfg.Docker.Build.Args["A"] != "2" {
		t.Fatalf("args = %v", cfg.Docker.Build.Args)
	}
}

func TestListEditors(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name        string
		add         func(cfg *Config, value string) error
		remove      func(cfg *Config, value string) error
		list        func(cfg *Config) []string
		wantDup     error
		wantMissing error
	}{
		{
			name:        "volumes",
			add:         (*Config).AddContainerVolume,
			remove:      (*Config).RemoveContainerVolume,
			list:        func(cfg *Config) []string { return cfg.Deployment.Container.Volumes },
			wantDup:     errVolumeExists,
			wantMissing: errVolumeNotFound,
		},
		{
			name:        "ports",
			add:         (*Config).AddContainerPort,
			remove:      (*Config).RemoveContainerPort,
			list:        func(cfg *Config) []string { return cfg.Deployment.Container.Ports },
			wantDup:     errPortExists,
			wantMissing: errPortNotFound,
		},
		{
			name: "success webhooks",
			add: func(cfg *Config, value string) error {
				cfg.AddSuccessWebhook(value)

				return nil
			},
			remove:      (*Config).RemoveSuccessWebhook,
			list:        func(cfg *Config) []string { return cfg.Webhook.OnSuccess },
			wantDup:     nil,
			wantMissing: errWebhookNotFound,
		},
		{
			name: "failure webhooks",
			add: func(cfg *Config, value string) error {
				cfg.AddFailureWebhook(value)

				return nil
			},
			remove:      (*Config).RemoveFailureWebhook,
			list:        func(cfg *Config) []string { return cfg.Webhook.OnFailure },
			wantDup:     nil,
			wantMissing: errWebhookNotFound,
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			cfg := New()
			for _, value := range []string{"a", "b", "c"} {
				err := testCase.add(cfg, value)
				if err != nil {
					t.Fatalf("add %s: %v", value, err)
				}
			}

			if testCase.wantDup != nil {
				err := testCase.add(cfg, "a")
				if !errors.Is(err, testCase.wantDup) {
					t.Fatalf("duplicate add: err = %v, want %v", err, testCase.wantDup)
				}
			}

			err := testCase.remove(cfg, "b")
			if err != nil {
				t.Fatalf("remove b: %v", err)
			}

			if got := testCase.list(cfg); !slices.Equal(got, []string{"a", "c"}) {
				t.Fatalf("list after remove = %v", got)
			}

			err = testCase.remove(cfg, "zzz")
			if !errors.Is(err, testCase.wantMissing) {
				t.Fatalf("remove missing: err = %v, want %v", err, testCase.wantMissing)
			}
		})
	}
}

func TestValidate(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		mutate  func(cfg *Config)
		wantErr error
	}{
		{"valid", func(*Config) {}, nil},
		{"no name", func(cfg *Config) { cfg.App.Name = "" }, errAppNameRequired},
		{"no domain", func(cfg *Config) { cfg.App.Domain = "" }, errAppDomainRequired},
		{"no repo", func(cfg *Config) { cfg.Repository.URL = "" }, errRepoURLRequired},
		{"no host", func(cfg *Config) { cfg.Deployment.Server.Host = "" }, errServerHostMissing},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			cfg := validConfig()
			testCase.mutate(cfg)

			err := New().Validate(cfg)
			if !errors.Is(err, testCase.wantErr) {
				t.Fatalf("err = %v, want %v", err, testCase.wantErr)
			}
		})
	}
}

// ConfigOkay reads nextdeploy.yml from the working directory, so these
// subtests chdir and are not parallel.
func TestConfigOkay(t *testing.T) {
	t.Run("missing file", func(t *testing.T) {
		t.Chdir(t.TempDir())

		ok, err := New().ConfigOkay()
		if ok || !errors.Is(err, errConfigMissing) {
			t.Fatalf("got %v, %v; want false, errConfigMissing", ok, err)
		}
	})

	t.Run("unparsable", func(t *testing.T) {
		t.Chdir(t.TempDir())

		err := os.WriteFile(configFileName, []byte("app: [unclosed"), 0o600)
		if err != nil {
			t.Fatal(err)
		}

		ok, err := New().ConfigOkay()
		if ok || err == nil || !strings.Contains(err.Error(), "failed to load nextdeploy.yml") {
			t.Fatalf("got %v, %v", ok, err)
		}
	})

	t.Run("invalid", func(t *testing.T) {
		t.Chdir(t.TempDir())

		err := New().Save(configFileName)
		if err != nil {
			t.Fatal(err)
		}

		ok, err := New().ConfigOkay()
		if ok || !errors.Is(err, errAppNameRequired) {
			t.Fatalf("got %v, %v; want false, errAppNameRequired", ok, err)
		}
	})

	t.Run("valid", func(t *testing.T) {
		t.Chdir(t.TempDir())

		err := validConfig().Save(configFileName)
		if err != nil {
			t.Fatal(err)
		}

		ok, err := New().ConfigOkay()
		if !ok || err != nil {
			t.Fatalf("got %v, %v; want true, nil", ok, err)
		}
	})

	t.Run("stat error", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root ignores directory permissions")
		}

		dir := t.TempDir()
		t.Chdir(dir)

		// An unreadable working directory makes Stat fail with EACCES rather
		// than "not exist".
		err := os.Chmod(dir, 0o000)
		if err != nil {
			t.Fatal(err)
		}

		t.Cleanup(func() {
			chmodErr := os.Chmod(dir, 0o700) // #nosec G302 -- restore so t.TempDir can clean up.
			if chmodErr != nil {
				t.Errorf("restore permissions: %v", chmodErr)
			}
		})

		valid, err := New().ConfigOkay()
		if valid || err == nil || !strings.Contains(err.Error(), "config file error") {
			t.Fatalf("got %v, %v; want a stat error", valid, err)
		}
	})
}
