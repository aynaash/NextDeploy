package cmd

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/aynaash/nextdeploy/cli/internal/serverless"
	"github.com/aynaash/nextdeploy/cli/internal/serverless/cloudflare"
	"github.com/aynaash/nextdeploy/shared"
	"github.com/aynaash/nextdeploy/shared/config"
	"github.com/spf13/cobra"
)

var (
	typesOutputPath  string
	typesEnvironment string
)

var typesCmd = &cobra.Command{
	Use:   "types",
	Short: "Generate TypeScript declarations (nextdeploy-env.d.ts) from nextdeploy.yml bindings",
	Long:  "Reads serverless.cloudflare.bindings.* and local secret names from nextdeploy.yml and writes a typed CloudflareEnv declaration file so `getEnv()` has full IDE autocomplete.",
	Run: func(cmd *cobra.Command, args []string) {
		log := shared.PackageLogger("types", "🔷 TYPES")
		cfg, err := config.Load()
		if err != nil {
			log.Error("Failed to load config: %v", err)
			os.Exit(1)
		}
		if err := applyEnvironmentOverride(cfg, typesEnvironment); err != nil {
			log.Error("%v", err)
			os.Exit(1)
		}
		if cfg.Serverless == nil || !strings.EqualFold(cfg.Serverless.Provider, "cloudflare") {
			log.Error("`nextdeploy types` requires `serverless.provider: cloudflare`.")
			os.Exit(1)
		}

		var secretNames []string
		if localSecrets, err := serverless.LoadLocalSecrets(cfg); err == nil {
			for k := range localSecrets {
				secretNames = append(secretNames, k)
			}
		}

		content := cloudflare.GenerateEnvDTS(cfg, secretNames)
		outPath := typesOutputPath
		if outPath == "" {
			outPath = "nextdeploy-env.d.ts"
		}
		if dir := filepath.Dir(outPath); dir != "" && dir != "." {
			if err := os.MkdirAll(dir, 0o750); err != nil {
				log.Error("Failed to create output directory %s: %v", dir, err)
				os.Exit(1)
			}
		}
		if err := os.WriteFile(outPath, []byte(content), 0o600); err != nil {
			log.Error("Failed to write %s: %v", outPath, err)
			os.Exit(1)
		}
		log.Success("Wrote TypeScript bindings to %s", outPath)
	},
}

func init() {
	typesCmd.Flags().StringVarP(&typesOutputPath, "output", "o", "nextdeploy-env.d.ts", "Output path for generated TypeScript declarations")
	typesCmd.Flags().StringVarP(&typesEnvironment, "environment", "e", "", "Generate types for a named environment")
	rootCmd.AddCommand(typesCmd)
}
