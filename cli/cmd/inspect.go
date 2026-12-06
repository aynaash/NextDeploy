package cmd

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"github.com/aynaash/nextdeploy/v2/internal/packaging"
	"github.com/aynaash/nextdeploy/v2/shared/config"
	"github.com/aynaash/nextdeploy/v2/shared/nextcore"
	"github.com/aynaash/nextdeploy/v2/shared/sensitive"
)

// inspectCmdName is the command's name, shared by Use and the explain text.
const inspectCmdName = "inspect"

const (
	// inspectLambdaLimitMB is AWS Lambda's unzipped package size limit.
	inspectLambdaLimitMB = 250.0
	// inspectLambdaWarnMB is where the report starts warning about the Lambda limit.
	inspectLambdaWarnMB = 200
	// inspectPercent turns a fraction into a percentage.
	inspectPercent = 100
)

// newInspectCmd returns a fresh `inspect` command.
func newInspectCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   inspectCmdName,
		Short: "Inspect the deployment bundle size and dependencies",
		Long:  "Analyzes the .next/standalone directory to identify large dependencies and estimate deployment size.",
		RunE: func(_ *cobra.Command, _ []string) error {
			return runInspect()
		},
	}

	registerExplain(cmd, inspectExplanation())

	return cmd
}

func runInspect() error {
	projectDir, err := os.Getwd()
	if err != nil {
		return inspectFail("✗ Error getting current directory: %v\n", err)
	}

	target, provider := inspectTarget()

	payload, err := nextcore.LoadMetadata()

	distDir := ".next"
	if err == nil {
		distDir = payload.DistDir
	}

	standaloneDir := filepath.Join(projectDir, distDir, "standalone")

	_, err = os.Stat(standaloneDir)
	if os.IsNotExist(err) {
		fmt.Printf("✗ standalone directory not found at %s\n", standaloneDir)
		fmt.Println("  Ensure 'output: \"standalone\"' is set in your next.config.mjs and run 'nextdeploy build' first.")

		return exitWith(1)
	}

	fmt.Printf("🔍 Inspecting bundle in %s...\n\n", standaloneDir)

	report, err := packaging.AuditStandaloneSize(standaloneDir)
	if err != nil {
		return inspectFail("✗ Error auditing bundle: %v\n", err)
	}

	inspectPrintSizes(target, provider, report)

	fmt.Println("Top Dependencies by Size:")

	for i, offender := range report.TopOffenders {
		fmt.Printf("   %2d. %-30s %.2f MB\n", i+1, offender.Package, offender.SizeMB)
	}

	fmt.Println("\nTips to reduce size:")
	fmt.Println("   - Ensure specific large binaries (sharp, prisma) are only installed if needed.")
	fmt.Println("   - Use 'next-bundle-analyzer' to find large client-side chunks.")
	fmt.Println("   - Check for large data files mistakenly included in your source tree.")

	return nil
}

// inspectFail prints a scrubbed error line and returns exit code 1. If the
// line itself can't be written, that write error is returned instead.
func inspectFail(format string, err error) error {
	_, printErr := sensitive.Printf(format, err)
	if printErr != nil {
		return fmt.Errorf("print error: %w", printErr)
	}

	return exitWith(1)
}

// inspectTarget reads the deploy target and serverless provider from
// nextdeploy.yml. Without a readable config it reports a VPS target, so
// inspect still works on a project that has none.
func inspectTarget() (target, provider string) {
	cfg, err := config.Load()
	if err != nil {
		return targetVPS, ""
	}

	target = strings.ToLower(cfg.ResolveTargetType(""))
	if cfg.Serverless != nil {
		provider = strings.ToLower(cfg.Serverless.Provider)
	}

	return target, provider
}

func inspectPrintSizes(target, provider string, report *packaging.SizeReport) {
	totalMB := report.TotalMB

	switch {
	case target == targetServerless && provider == providerAWS:
		usagePercent := (totalMB / inspectLambdaLimitMB) * inspectPercent

		fmt.Println("AWS Lambda Package Analysis:")
		fmt.Printf("   Total Size:      %.2f MB / %.0f MB (%.1f%% usage)\n", totalMB, inspectLambdaLimitMB, usagePercent)
		fmt.Printf("   node_modules:    %.2f MB\n", report.NodeModulesMB)
		fmt.Printf("   Server Code:     %.2f MB\n", report.ServerCodeMB)
		fmt.Println()

		if totalMB > inspectLambdaLimitMB {
			fmt.Println("⚠️  WARNING: Your bundle exceeds the AWS Lambda 250MB unzipped limit!")
		} else if totalMB > inspectLambdaWarnMB {
			fmt.Println("⚠️  WARNING: Your bundle is approaching the 250MB limit.")
		}
	case target == targetServerless && provider == providerCloudflare:
		fmt.Println("Cloudflare Workers Bundle Analysis:")
		fmt.Printf("   Standalone Size: %.2f MB\n", totalMB)
		fmt.Printf("   node_modules:    %.2f MB\n", report.NodeModulesMB)
		fmt.Printf("   Server Code:     %.2f MB\n", report.ServerCodeMB)
		fmt.Println()
	default:
		fmt.Println("VPS Standalone Bundle Analysis:")
		fmt.Printf("   Total Size:      %.2f MB\n", totalMB)
		fmt.Printf("   node_modules:    %.2f MB\n", report.NodeModulesMB)
		fmt.Printf("   Server Code:     %.2f MB\n", report.ServerCodeMB)
		fmt.Println()
	}
}
