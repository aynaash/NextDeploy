package serverless

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aynaash/nextdeploy/v2/shared/config"
)

// cloudflareConfigWith returns a config whose Cloudflare bindings are set,
// built with new() so only the fields under test are populated.
func cloudflareConfigWith(bindings *config.CFBindings) *config.NextDeployConfig {
	cfg := new(config.NextDeployConfig)
	cfg.Serverless = new(config.ServerlessConfig)
	cfg.Serverless.Cloudflare = new(config.CloudflareConfig)
	cfg.Serverless.Cloudflare.Bindings = bindings

	return cfg
}

func plainTextBindings(name, value string) *config.CFBindings {
	bindings := new(config.CFBindings)
	bindings.PlainText = []config.CFPlainTextBinding{{Name: name, Value: value}}

	return bindings
}

func secretStoreBindings(name string) *config.CFBindings {
	bindings := new(config.CFBindings)
	bindings.SecretsStore = []config.CFSecretStoreBinding{{Name: name, StoreID: "s", Ref: "", SecretName: "n"}}

	return bindings
}

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()

	err := os.WriteFile(path, []byte(content), 0o600)
	if err != nil {
		t.Fatal(err)
	}
}

func clearDopplerEnv(t *testing.T) {
	t.Helper()

	for _, key := range []string{"DOPPLER_TOKEN", "DOPPLER_PROJECT", "DOPPLER_CONFIG", "DOPPLER_ENVIRONMENT"} {
		t.Setenv(key, "")
	}
}

func TestSecretsPreflightDir_FlagsUncommittedEnvAndPlaintextSecret(t *testing.T) {
	clearDopplerEnv(t)

	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, ".env"), "X=1")
	writeTestFile(t, filepath.Join(dir, ".gitignore"), "node_modules\n")

	cfg := cloudflareConfigWith(plainTextBindings("DB_PASSWORD", "hunter2"))
	warnings := secretsPreflightDir(context.Background(), cfg, dir)

	joined := strings.Join(warnings, "\n")
	if !strings.Contains(joined, "not gitignored") {
		t.Errorf("expected uncommitted-env warning: %v", warnings)
	}

	if !strings.Contains(joined, "DB_PASSWORD") {
		t.Errorf("expected plaintext-secret warning for DB_PASSWORD: %v", warnings)
	}
}

func TestSecretsPreflightDir_CleanWithSecretStore(t *testing.T) {
	clearDopplerEnv(t)

	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, ".gitignore"), ".env*\n")

	cfg := cloudflareConfigWith(secretStoreBindings("K"))

	warnings := secretsPreflightDir(context.Background(), cfg, dir)
	if len(warnings) != 0 {
		t.Errorf("expected no warnings (gitignored, secret store in use), got %v", warnings)
	}
}

// git check-ignore sees ignore rules the local .gitignore text can't (here
// .git/info/exclude), so an .env ignored that way must not be flagged.
func TestSecretsPreflightDir_GitExcludedEnvIsNotFlagged(t *testing.T) {
	clearDopplerEnv(t)

	_, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not installed")
	}

	dir := t.TempDir()

	gitInit := exec.CommandContext(context.Background(), "git", "init", "-q")
	gitInit.Dir = dir

	err = gitInit.Run()
	if err != nil {
		t.Skipf("git init failed: %v", err)
	}

	writeTestFile(t, filepath.Join(dir, ".git", "info", "exclude"), ".env\n")
	writeTestFile(t, filepath.Join(dir, ".env"), "X=1")

	if !gitIgnores(context.Background(), dir, ".env") {
		t.Fatal("git should report .env as ignored")
	}

	warnings := secretsPreflightDir(context.Background(), cloudflareConfigWith(secretStoreBindings("K")), dir)
	if strings.Contains(strings.Join(warnings, "\n"), "not gitignored") {
		t.Errorf("git-excluded .env must not be flagged: %v", warnings)
	}
}

func TestSecretsPreflight_UsesWorkingDirectory(t *testing.T) {
	clearDopplerEnv(t)

	dir := t.TempDir()
	t.Chdir(dir)
	writeTestFile(t, filepath.Join(dir, ".env"), "X=1")

	warnings := secretsPreflight(context.Background(), new(config.NextDeployConfig))
	if !strings.Contains(strings.Join(warnings, "\n"), "not gitignored") {
		t.Errorf("expected cwd .env to be inspected: %v", warnings)
	}
}

func TestReadGitignore(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	if got := readGitignore(dir); got != "" {
		t.Errorf("missing .gitignore should read as empty, got %q", got)
	}

	writeTestFile(t, filepath.Join(dir, ".gitignore"), ".env\n")

	if got := readGitignore(dir); got != ".env\n" {
		t.Errorf("readGitignore = %q", got)
	}
}

func TestHasUnignoredEnvFile_NoEnv(t *testing.T) {
	t.Parallel()

	if hasUnignoredEnvFile(context.Background(), t.TempDir()) {
		t.Error("no .env file should report false")
	}
}

func TestHasSecretsStoreBinding(t *testing.T) {
	t.Parallel()

	noBindings := new(config.NextDeployConfig)
	noBindings.Serverless = new(config.ServerlessConfig)
	noBindings.Serverless.Cloudflare = new(config.CloudflareConfig)

	tests := []struct {
		name string
		cfg  *config.NextDeployConfig
		want bool
	}{
		{"nil config", nil, false},
		{"no serverless", new(config.NextDeployConfig), false},
		{"nil bindings", noBindings, false},
		{"plain text only", cloudflareConfigWith(plainTextBindings("A", "b")), false},
		{"secret store", cloudflareConfigWith(secretStoreBindings("X")), true},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			if got := hasSecretsStoreBinding(testCase.cfg); got != testCase.want {
				t.Errorf("hasSecretsStoreBinding = %v, want %v", got, testCase.want)
			}
		})
	}
}

func TestPlainTextValues(t *testing.T) {
	t.Parallel()

	if got := plainTextValues(nil); len(got) != 0 {
		t.Errorf("nil config should yield no values, got %v", got)
	}

	got := plainTextValues(cloudflareConfigWith(plainTextBindings("API_URL", "https://x")))
	if len(got) != 1 || got["API_URL"] != "https://x" {
		t.Errorf("plainTextValues = %v", got)
	}
}
