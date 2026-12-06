package serverless

import (
	"os"
	"os/exec"
	"path/filepath"

	"github.com/aynaash/nextdeploy/shared/config"
	"github.com/aynaash/nextdeploy/shared/secenv"
)

// secretsPreflight gathers secret-hygiene signals from the working directory +
// config and returns non-fatal warnings (committable .env, plaintext secrets,
// no managed store). Thin adapter over the unit-tested secenv.Preflight.
func secretsPreflight(cfg *config.NextDeployConfig) []string {
	return secretsPreflightDir(cfg, ".")
}

func secretsPreflightDir(cfg *config.NextDeployConfig, dir string) []string {
	in := secenv.PreflightInput{
		UsingDoppler:     os.Getenv("DOPPLER_TOKEN") != "" || os.Getenv("DOPPLER_PROJECT") != "",
		UsingSecretStore: hasSecretsStoreBinding(cfg),
		PlainText:        plainTextValues(cfg),
	}
	if data, err := os.ReadFile(filepath.Join(dir, ".gitignore")); err == nil { // #nosec G304
		in.Gitignore = string(data)
	}

	if _, err := os.Stat(filepath.Join(dir, ".env")); err == nil {
		// Ask git first: .env may be ignored by a parent .gitignore (monorepo
		// root) or core.excludesFile, which the local-file check can't see.
		in.HasEnvFile = !gitIgnores(dir, ".env")
	}

	return secenv.Preflight(in)
}

func hasSecretsStoreBinding(cfg *config.NextDeployConfig) bool {
	if cfg == nil || cfg.Serverless == nil || cfg.Serverless.Cloudflare == nil || cfg.Serverless.Cloudflare.Bindings == nil {
		return false
	}

	return len(cfg.Serverless.Cloudflare.Bindings.SecretsStore) > 0
}

func plainTextValues(cfg *config.NextDeployConfig) map[string]string {
	out := map[string]string{}
	if cfg == nil || cfg.Serverless == nil || cfg.Serverless.Cloudflare == nil || cfg.Serverless.Cloudflare.Bindings == nil {
		return out
	}

	for _, pt := range cfg.Serverless.Cloudflare.Bindings.PlainText {
		out[pt.Name] = pt.Value
	}

	return out
}

// gitIgnores reports whether git considers path (relative to dir) ignored.
// Returns false when git is unavailable or dir isn't a repo, so callers fall
// back to the plain .gitignore text check.
func gitIgnores(dir, path string) bool {
	cmd := exec.Command("git", "check-ignore", "-q", path) // #nosec G204 — fixed args
	cmd.Dir = dir

	return cmd.Run() == nil
}
