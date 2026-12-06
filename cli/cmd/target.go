package cmd

import (
	"encoding/json"
	"fmt"
	"os"

	"github.com/spf13/cobra"

	"github.com/aynaash/nextdeploy/v2/shared/config"
)

// targetCmdName is the command's name.
const targetCmdName = "target"

// targetReport is the `target --json` shape. Fields are in alphabetical key
// order, matching the map it replaced byte for byte.
type targetReport struct {
	DeploymentType string `json:"deployment_type"`
	Provider       string `json:"provider"`
	Target         string `json:"target"`
}

// newTargetCmd returns a fresh `target` command with its own --json value.
func newTargetCmd() *cobra.Command {
	var jsonOutput bool

	cmd := &cobra.Command{
		Use:     targetCmdName,
		Aliases: []string{"target-type", "deployment-type"},
		Short:   "Print the resolved deployment target and provider for this project",
		Long: `Reads nextdeploy.yml and prints the effective deployment type (cloudflare, aws, or vps).
Useful in CI/CD pipelines, automation scripts, and local debugging.`,
		RunE: func(_ *cobra.Command, _ []string) error {
			report, err := targetResolve()
			if err != nil {
				return err
			}

			if jsonOutput {
				return targetPrintJSON(report)
			}

			fmt.Println(report.DeploymentType)

			return nil
		},
	}

	cmd.Flags().BoolVar(&jsonOutput, "json", false, "Output resolved target as JSON")

	return cmd
}

// targetResolve loads nextdeploy.yml and resolves its deployment target. A
// load failure is printed here and returned as exit code 1.
func targetResolve() (targetReport, error) {
	cfg, err := config.Load()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error loading configuration: %v\n", err)

		return targetReport{DeploymentType: "", Provider: "", Target: ""}, exitWith(1)
	}

	target, provider := resolveCITarget(cfg)

	return targetReport{
		DeploymentType: targetDeployType(target, provider),
		Provider:       provider,
		Target:         target,
	}, nil
}

// targetPrintJSON prints report as indented JSON on stdout.
func targetPrintJSON(report targetReport) error {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")

	err := enc.Encode(report)
	if err != nil {
		return fmt.Errorf("encode target JSON: %w", err)
	}

	return nil
}

// targetDeployType is what `target` prints: the provider for a serverless
// target that names one, otherwise the target itself.
func targetDeployType(target, provider string) string {
	if target == targetServerless && provider != "" {
		return provider
	}

	return target
}
