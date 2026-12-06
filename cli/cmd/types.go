package cmd

import (
	"context"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"github.com/aynaash/nextdeploy/v2/cli/internal/serverless"
	"github.com/aynaash/nextdeploy/v2/cli/internal/serverless/cloudflare"
	"github.com/aynaash/nextdeploy/v2/shared"
	"github.com/aynaash/nextdeploy/v2/shared/config"
)

const (
	// typesDefaultOutput is where the declarations go when --output is empty.
	typesDefaultOutput = "nextdeploy-env.d.ts"
	// typesDirPerm is the mode for a missing output directory.
	typesDirPerm = 0o750
	// typesFilePerm is the mode for the generated declaration file.
	typesFilePerm = 0o600
)

// typesOptions holds the `types` flag values.
type typesOptions struct {
	outputPath  string
	environment string
}

// newTypesCmd returns a fresh `types` command with its own flag values.
func newTypesCmd() *cobra.Command {
	var opts typesOptions

	cmd := &cobra.Command{
		Use:   "types",
		Short: "Generate TypeScript declarations (nextdeploy-env.d.ts) from nextdeploy.yml bindings",
		Long: "Reads serverless.cloudflare.bindings.* and local secret names from nextdeploy.yml and " +
			"writes a typed CloudflareEnv declaration file so `getEnv()` has full IDE autocomplete.",
		RunE: func(_ *cobra.Command, _ []string) error {
			return runTypes(opts)
		},
	}

	cmd.Flags().StringVarP(&opts.outputPath, "output", "o", typesDefaultOutput,
		"Output path for generated TypeScript declarations")
	cmd.Flags().StringVarP(&opts.environment, "environment", "e", "",
		"Generate types for a named environment")

	return cmd
}

func runTypes(opts typesOptions) error {
	log := shared.PackageLogger("types", "🔷 TYPES")

	cfg, err := config.Load()
	if err != nil {
		log.Error("Failed to load config: %v", err)

		return exitWith(1)
	}

	err = applyEnvironmentOverride(cfg, opts.environment)
	if err != nil {
		log.Error("%v", err)

		return exitWith(1)
	}

	if cfg.Serverless == nil || !strings.EqualFold(cfg.Serverless.Provider, providerCloudflare) {
		log.Error("`nextdeploy types` requires `serverless.provider: cloudflare`.")

		return exitWith(1)
	}

	content := cloudflare.GenerateEnvDTS(cfg, typesSecretNames(context.Background(), cfg))

	outPath := opts.outputPath
	if outPath == "" {
		outPath = typesDefaultOutput
	}

	err = typesWriteFile(log, outPath, content)
	if err != nil {
		return err
	}

	log.Success("Wrote TypeScript bindings to %s", outPath)

	return nil
}

// typesSecretNames lists the local secret names for the declarations.
// Secrets are optional: without a readable secrets file it lists none.
func typesSecretNames(ctx context.Context, cfg *config.NextDeployConfig) []string {
	var secretNames []string

	localSecrets, err := serverless.LoadLocalSecrets(ctx, cfg)
	if err != nil {
		return secretNames
	}

	for name := range localSecrets {
		secretNames = append(secretNames, name)
	}

	return secretNames
}

// typesWriteFile writes content to outPath, creating its directory first.
// Failures are printed here and returned as exit code 1.
func typesWriteFile(log *shared.Logger, outPath, content string) error {
	if dir := filepath.Dir(outPath); dir != "" && dir != "." {
		err := os.MkdirAll(dir, typesDirPerm)
		if err != nil {
			log.Error("Failed to create output directory %s: %v", dir, err)

			return exitWith(1)
		}
	}

	err := os.WriteFile(outPath, []byte(content), typesFilePerm)
	if err != nil {
		log.Error("Failed to write %s: %v", outPath, err)

		return exitWith(1)
	}

	return nil
}
