package serverless

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"

	"github.com/aynaash/nextdeploy/v2/shared/config"
	"github.com/aynaash/nextdeploy/v2/shared/secenv"
)

// secretsPreflight gathers secret-hygiene signals from the working directory +
// config and returns non-fatal warnings (committable .env, plaintext secrets,
// no managed store). Thin adapter over the unit-tested secenv.Preflight.
func secretsPreflight(ctx context.Context, cfg *config.NextDeployConfig) []string {
	return secretsPreflightDir(ctx, cfg, ".")
}

func secretsPreflightDir(ctx context.Context, cfg *config.NextDeployConfig, dir string) []string {
	input := secenv.PreflightInput{
		Gitignore:        readGitignore(dir),
		HasEnvFile:       hasUnignoredEnvFile(ctx, dir),
		UsingDoppler:     os.Getenv("DOPPLER_TOKEN") != "" || os.Getenv("DOPPLER_PROJECT") != "",
		UsingSecretStore: hasSecretsStoreBinding(cfg),
		PlainText:        plainTextValues(cfg),
	}

	return secenv.Preflight(input)
}

// readGitignore returns dir/.gitignore, or "" when it can't be read.
func readGitignore(dir string) string {
	data, err := os.ReadFile(filepath.Join(dir, ".gitignore")) // #nosec G304 -- fixed file name under the project dir.
	if err != nil {
		return ""
	}

	return string(data)
}

// hasUnignoredEnvFile reports whether dir/.env exists and git does not ignore it.
func hasUnignoredEnvFile(ctx context.Context, dir string) bool {
	_, err := os.Stat(filepath.Join(dir, ".env"))
	if err != nil {
		return false
	}

	// Ask git first: .env may be ignored by a parent .gitignore (monorepo
	// root) or core.excludesFile, which the local-file check can't see.
	return !gitIgnores(ctx, dir, ".env")
}

// cloudflareBindings returns the declared Cloudflare bindings, or nil.
func cloudflareBindings(cfg *config.NextDeployConfig) *config.CFBindings {
	if cfg == nil || cfg.Serverless == nil || cfg.Serverless.Cloudflare == nil {
		return nil
	}

	return cfg.Serverless.Cloudflare.Bindings
}

func hasSecretsStoreBinding(cfg *config.NextDeployConfig) bool {
	bindings := cloudflareBindings(cfg)
	if bindings == nil {
		return false
	}

	return len(bindings.SecretsStore) > 0
}

func plainTextValues(cfg *config.NextDeployConfig) map[string]string {
	out := map[string]string{}

	bindings := cloudflareBindings(cfg)
	if bindings == nil {
		return out
	}

	for _, binding := range bindings.PlainText {
		out[binding.Name] = binding.Value
	}

	return out
}

// gitIgnores reports whether git considers path (relative to dir) ignored.
// Returns false when git is unavailable or dir isn't a repo, so callers fall
// back to the plain .gitignore text check.
func gitIgnores(ctx context.Context, dir, path string) bool {
	cmd := exec.CommandContext(ctx, "git", "check-ignore", "-q", path) // #nosec G204 -- fixed binary and flags.
	cmd.Dir = dir

	return cmd.Run() == nil
}
