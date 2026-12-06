package secrets

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/aynaash/nextdeploy/shared/config"
)

func TestLogger(t *testing.T) {
	if logger() == nil {
		t.Fatal("logger() returned nil")
	}
}

func TestWithKeyPath(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	tests := []struct {
		name string
		opts []Option
		want string
	}{
		{"explicit path", []Option{WithKeyPath("/custom/keys")}, "/custom/keys"},
		{"default app", []Option{WithKeyPath("")}, filepath.Join(home, ".nextdeploy", defaultAppName)},
		{
			"configured app",
			[]Option{WithConfig(testConfig("myapp")), WithKeyPath("")},
			filepath.Join(home, ".nextdeploy", "myapp"),
		},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			mgr, err := NewSecretManager(append([]Option{WithConfig(testConfig(""))}, testCase.opts...)...)
			if err != nil {
				t.Fatalf("NewSecretManager: %v", err)
			}

			if mgr.keyPath != testCase.want {
				t.Fatalf("keyPath = %q, want %q", mgr.keyPath, testCase.want)
			}
		})
	}

	t.Run("no home dir leaves keyPath empty", func(t *testing.T) {
		t.Setenv("HOME", "")

		mgr, err := NewSecretManager(WithConfig(testConfig("x")), WithKeyPath(""))
		if err != nil {
			t.Fatalf("NewSecretManager: %v", err)
		}

		if mgr.keyPath != "" {
			t.Fatalf("keyPath = %q, want empty", mgr.keyPath)
		}
	})
}

func TestWithProvider(t *testing.T) {
	first := newFakeProvider(nil)
	second := newFakeProvider(nil)
	mgr := newTestManager(t, "providers", WithProvider("a", first), WithProvider("b", second))

	if mgr.manager.providers["a"] != first || mgr.manager.providers["b"] != second {
		t.Fatalf("providers not registered: %v", mgr.manager.providers)
	}
}

func TestLoadEnvFile(t *testing.T) {
	mgr := newTestManager(t, "loadenv")

	err := mgr.SetSecret("EXISTING", "keep-me", false)
	if err != nil {
		t.Fatalf("SetSecret: %v", err)
	}

	envPath := filepath.Join(t.TempDir(), "app.env")
	content := "EXISTING=overwritten\nNEW_KEY=new-value\nBAD-KEY=x\nND_INTERNAL=y\n"

	err = os.WriteFile(envPath, []byte(content), 0o600)
	if err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	err = mgr.LoadEnvFile(envPath)
	if err != nil {
		t.Fatalf("LoadEnvFile: %v", err)
	}

	if got := mgr.secrets["EXISTING"].Value; got != "keep-me" {
		t.Fatalf("existing secret overwritten: %q", got)
	}

	newKey := mgr.secrets["NEW_KEY"]
	if newKey == nil || newKey.Value != "new-value" || newKey.Version != 1 || newKey.IsEncrypted {
		t.Fatalf("NEW_KEY not loaded correctly: %+v", newKey)
	}

	for _, rejected := range []string{"BAD-KEY", "ND_INTERNAL"} {
		if _, ok := mgr.secrets[rejected]; ok {
			t.Errorf("invalid key %s was loaded", rejected)
		}
	}

	err = mgr.LoadEnvFile(filepath.Join(t.TempDir(), "missing.env"))
	if err == nil {
		t.Fatal("LoadEnvFile(missing): want error")
	}
}

func TestLoadDefaultEnvFile(t *testing.T) {
	t.Run("missing file is ignored", func(t *testing.T) {
		t.Chdir(t.TempDir())

		mgr := newTestManager(t, "noenv")
		mgr.loadDefaultEnvFile()

		if len(mgr.secrets) != 0 {
			t.Fatalf("secrets loaded without .env: %v", mgr.secrets)
		}
	})

	t.Run("unreadable file is logged not returned", func(t *testing.T) {
		dir := t.TempDir()
		t.Chdir(dir)

		// A directory named .env exists but cannot be read as a file.
		err := os.Mkdir(filepath.Join(dir, defaultEnvFile), 0o700)
		if err != nil {
			t.Fatalf("Mkdir: %v", err)
		}

		mgr := newTestManager(t, "direnv")
		mgr.loadDefaultEnvFile()

		if len(mgr.secrets) != 0 {
			t.Fatalf("secrets loaded from a directory: %v", mgr.secrets)
		}
	})
}

func TestNewSecretManager_ConfigProvidedSkipsDotEnv(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)

	err := os.WriteFile(filepath.Join(dir, defaultEnvFile), []byte("FROM_DOTENV=1\n"), 0o600)
	if err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	mgr := newTestManager(t, "cfgprovided")
	if _, ok := mgr.secrets["FROM_DOTENV"]; ok {
		t.Fatal("./.env must not be loaded when a config was provided")
	}
}

func TestLoadOrDefaultConfig(t *testing.T) {
	t.Run("env app name", func(t *testing.T) {
		t.Chdir(t.TempDir())
		t.Setenv(appNameEnv, "from-env")

		mgr := newTestManager(t, "ignored")

		err := mgr.loadOrDefaultConfig()
		if err != nil {
			t.Fatalf("loadOrDefaultConfig: %v", err)
		}

		if mgr.cfg.App.Name != "from-env" {
			t.Fatalf("app name = %q, want from-env", mgr.cfg.App.Name)
		}
	})

	t.Run("default app name", func(t *testing.T) {
		t.Chdir(t.TempDir())
		t.Setenv(appNameEnv, "")

		mgr := newTestManager(t, "ignored")

		err := mgr.loadOrDefaultConfig()
		if err != nil {
			t.Fatalf("loadOrDefaultConfig: %v", err)
		}

		if mgr.cfg.App.Name != defaultAppName {
			t.Fatalf("app name = %q, want %q", mgr.cfg.App.Name, defaultAppName)
		}
	})

	t.Run("invalid config file", func(t *testing.T) {
		dir := t.TempDir()
		t.Chdir(dir)

		err := os.WriteFile(filepath.Join(dir, config.ConfigFile), []byte("app: [unterminated\n"), 0o600)
		if err != nil {
			t.Fatalf("WriteFile: %v", err)
		}

		mgr := newTestManager(t, "ignored")

		err = mgr.loadOrDefaultConfig()
		if !errors.Is(err, ErrConfigNotFound) {
			t.Fatalf("loadOrDefaultConfig = %v, want ErrConfigNotFound", err)
		}

		_, err = NewSecretManager()
		if !errors.Is(err, ErrConfigNotFound) {
			t.Fatalf("NewSecretManager = %v, want ErrConfigNotFound", err)
		}
	})
}

func TestFileExists(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "f")

	if fileExists(path) {
		t.Fatal("fileExists(missing) = true")
	}

	err := os.WriteFile(path, nil, 0o600)
	if err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	if !fileExists(path) || !fileExists(dir) {
		t.Fatal("fileExists(existing) = false")
	}
}

func TestEnsureProviderManager(t *testing.T) {
	mgr := newTestManager(t, "ensure")
	mgr.ensureProviderManager()

	existing := mgr.manager
	existing.providers["x"] = newFakeProvider(nil)

	mgr.ensureProviderManager()

	if mgr.manager != existing || len(mgr.manager.providers) != 1 {
		t.Fatal("ensureProviderManager replaced an existing manager")
	}
}
