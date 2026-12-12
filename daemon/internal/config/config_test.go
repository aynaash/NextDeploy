package config

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/aynaash/nextdeploy/v2/daemon/internal/wire"
)

var errNoHome = errors.New("no home")

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()

	err := os.WriteFile(path, []byte(content), 0o600)
	if err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func TestDefaultPaths(t *testing.T) {
	t.Parallel()

	home := func() (string, error) { return "/home/dev", nil }
	noHome := func() (string, error) { return "", errNoHome }

	for _, testCase := range []struct {
		name       string
		euid       int
		homeDir    func() (string, error)
		wantSocket string
		wantLogDir string
	}{
		{name: "root", euid: 0, homeDir: home, wantSocket: rootSocketPath, wantLogDir: rootLogDir},
		{
			name: "user", euid: 1000, homeDir: home, wantSocket: "/home/dev/.nextdeploy/daemon.sock",
			wantLogDir: "/home/dev/.nextdeploy/log",
		},
		{name: "user without home", euid: 1000, homeDir: noHome, wantSocket: rootSocketPath, wantLogDir: rootLogDir},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			socket, logDir := defaultPaths(testCase.euid, testCase.homeDir)
			if socket != testCase.wantSocket || logDir != testCase.wantLogDir {
				t.Errorf("defaultPaths = (%q, %q), want (%q, %q)",
					socket, logDir, testCase.wantSocket, testCase.wantLogDir)
			}
		})
	}
}

func TestDefaultDaemonConfig(t *testing.T) {
	t.Parallel()

	cfg := defaultDaemonConfig("/s.sock", "/logs")

	if cfg.SocketPath != "/s.sock" || cfg.LogDir != "/logs" {
		t.Errorf("paths not applied: %+v", cfg)
	}

	if cfg.SocketMode != "0666" || cfg.DockerSocket != "/var/run/docker.sock" ||
		cfg.ContainerPrefix != "nextdeploy_" || cfg.LogLevel != "info" {
		t.Errorf("string defaults changed: %+v", cfg)
	}

	if cfg.RateLimitRate != 10 || cfg.RateLimitBurst != 20 {
		t.Errorf("numeric defaults changed: %+v", cfg)
	}

	if cfg.SecuritySecret != "" {
		t.Error("default config must not carry a secret")
	}
}

func TestLoadConfig(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)

	t.Run("no path gives defaults", func(t *testing.T) {
		cfg, err := LoadConfig("")
		if err != nil {
			t.Fatalf("LoadConfig(\"\") error: %v", err)
		}

		if cfg.LogLevel != defaultLogLevel {
			t.Errorf("LogLevel = %q, want default", cfg.LogLevel)
		}
	})

	t.Run("missing file gives defaults", func(t *testing.T) {
		cfg, err := LoadConfig(filepath.Join(dir, "absent.json"))
		if err != nil || cfg == nil {
			t.Fatalf("LoadConfig(missing) = %v, %v; want defaults, nil", cfg, err)
		}
	})

	t.Run("file overlays defaults", func(t *testing.T) {
		path := filepath.Join(dir, "config.json")
		writeTestFile(t, path, `{"log_level":"debug","security_secret":"abc","ip_whitelist":["10.0.0.1"]}`)

		cfg, err := LoadConfig(path)
		if err != nil {
			t.Fatalf("LoadConfig error: %v", err)
		}

		if cfg.LogLevel != "debug" || cfg.SecuritySecret != "abc" || len(cfg.IPWhitelist) != 1 {
			t.Errorf("file values not applied: %+v", cfg)
		}

		if cfg.DockerSocket != defaultDockerSocket || cfg.RateLimitBurst != defaultRateLimitBurst {
			t.Errorf("omitted fields lost their defaults: %+v", cfg)
		}
	})

	t.Run("invalid JSON is an error", func(t *testing.T) {
		path := filepath.Join(dir, "bad.json")
		writeTestFile(t, path, `{"log_level":`)

		_, err := LoadConfig(path)
		if err == nil {
			t.Fatal("LoadConfig accepted truncated JSON")
		}
	})

	t.Run("unreadable path is an error", func(t *testing.T) {
		// A path through a regular file fails with ENOTDIR, not ENOENT.
		file := filepath.Join(dir, "plain")
		writeTestFile(t, file, "x")

		_, err := LoadConfig(filepath.Join(file, "config.json"))
		if err == nil {
			t.Fatal("LoadConfig ignored a non-ENOENT open error")
		}
	})
}

func TestEnsureSecuritySecret(t *testing.T) {
	t.Parallel()

	t.Run("existing secret is kept", func(t *testing.T) {
		t.Parallel()

		cfg := defaultDaemonConfig("", "")
		cfg.SecuritySecret = "keep-me"

		generated, err := EnsureSecuritySecret(filepath.Join(t.TempDir(), "c.json"), cfg)
		if err != nil || generated || cfg.SecuritySecret != "keep-me" {
			t.Errorf("got generated=%v err=%v secret=%q", generated, err, cfg.SecuritySecret)
		}
	})

	t.Run("in-memory only without a path", func(t *testing.T) {
		t.Parallel()

		cfg := defaultDaemonConfig("", "")

		generated, err := EnsureSecuritySecret("", cfg)
		if err != nil || !generated {
			t.Fatalf("got generated=%v err=%v", generated, err)
		}

		if len(cfg.SecuritySecret) != 2*securitySecretBytes {
			t.Errorf("secret length = %d, want %d hex chars", len(cfg.SecuritySecret), 2*securitySecretBytes)
		}
	})

	t.Run("persists owner-only", func(t *testing.T) {
		t.Parallel()

		path := filepath.Join(t.TempDir(), "nested", "config.json")
		cfg := defaultDaemonConfig("/s.sock", "/logs")

		generated, err := EnsureSecuritySecret(path, cfg)
		if err != nil || !generated {
			t.Fatalf("got generated=%v err=%v", generated, err)
		}

		assertPersistedSecret(t, path, cfg.SecuritySecret)
	})

	t.Run("unwritable directory", func(t *testing.T) {
		t.Parallel()

		blocker := filepath.Join(t.TempDir(), "file")
		writeTestFile(t, blocker, "x")

		cfg := defaultDaemonConfig("", "")

		generated, err := EnsureSecuritySecret(filepath.Join(blocker, "sub", "config.json"), cfg)
		if err == nil || !generated {
			t.Errorf("got generated=%v err=%v; want true and an error", generated, err)
		}
	})
}

func assertPersistedSecret(t *testing.T, path, secret string) {
	t.Helper()

	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat persisted config: %v", err)
	}

	if mode := info.Mode().Perm(); mode != configFileMode {
		t.Errorf("config mode = %o, want %o", mode, configFileMode)
	}

	data, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		t.Fatalf("read persisted config: %v", err)
	}

	var saved wire.DaemonConfig

	err = json.Unmarshal(data, &saved)
	if err != nil {
		t.Fatalf("persisted config is not JSON: %v", err)
	}

	if saved.SecuritySecret != secret || saved.SocketPath != "/s.sock" {
		t.Errorf("persisted config = %+v", saved)
	}
}

func TestPersistConfig_WriteFailure(t *testing.T) {
	t.Parallel()

	// The target path is an existing directory, so WriteFile fails.
	dir := t.TempDir()

	err := persistConfig(dir, defaultDaemonConfig("", ""))
	if err == nil {
		t.Fatal("persistConfig wrote over a directory")
	}
}

func TestReadConfigInServer(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	valid := filepath.Join(dir, "nextdeploy.yml")
	writeTestFile(t, valid, "app:\n  name: shop\n")

	cfg, err := ReadConfigInServer(valid)
	if err != nil || cfg == nil {
		t.Fatalf("ReadConfigInServer(valid) = %v, %v", cfg, err)
	}

	invalid := filepath.Join(dir, "bad.yml")
	writeTestFile(t, invalid, "app: [unclosed\n")

	_, err = ReadConfigInServer(invalid)
	if err == nil {
		t.Error("ReadConfigInServer accepted invalid YAML")
	}

	_, err = ReadConfigInServer(filepath.Join(dir, "absent.yml"))
	if !errors.Is(err, os.ErrNotExist) {
		t.Errorf("missing file error = %v, want wrapped ErrNotExist", err)
	}
}

func TestReadBuildLock(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	valid := filepath.Join(dir, "build.lock")
	writeTestFile(t, valid, `{"git_commit":"abc123","git_dirty":true,"generated_at":"now","metadata_file":"m.json"}`)

	commit, err := GetGitCommit(valid)
	if err != nil || commit != "abc123" {
		t.Errorf("GetGitCommit = %q, %v; want abc123", commit, err)
	}

	lock, err := ReadBuildLock(valid)
	if err != nil || !lock.GitDirty || lock.MetadataFile != "m.json" {
		t.Errorf("ReadBuildLock = %+v, %v", lock, err)
	}

	bad := filepath.Join(dir, "bad.lock")
	writeTestFile(t, bad, "not json")

	_, err = GetGitCommit(bad)
	if err == nil {
		t.Error("GetGitCommit accepted invalid JSON")
	}

	_, err = ReadBuildLock(filepath.Join(dir, "absent.lock"))
	if err == nil {
		t.Error("ReadBuildLock accepted a missing file")
	}
}

// A daemon run by hand restarts itself with --config=<ConfigPath>. Nothing
// set ConfigPath, so the replacement loaded defaults with --config= and
// generated a new, unsaved security secret the CLI could not sign with.
func TestLoadConfigRecordsItsPath(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)

	path := filepath.Join(dir, "config.json")
	writeTestFile(t, path, `{"security_secret":"abc","config_path":"/elsewhere.json"}`)

	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig error: %v", err)
	}

	if cfg.ConfigPath != path {
		t.Errorf("ConfigPath = %q, want %q", cfg.ConfigPath, path)
	}

	missing := filepath.Join(dir, "absent.json")

	cfg, err = LoadConfig(missing)
	if err != nil {
		t.Fatalf("LoadConfig(missing) error: %v", err)
	}

	if cfg.ConfigPath != missing {
		t.Errorf("ConfigPath for a missing file = %q, want %q", cfg.ConfigPath, missing)
	}
}
