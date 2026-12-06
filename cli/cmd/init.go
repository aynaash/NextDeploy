package cmd

import (
	"github.com/spf13/cobra"

	"github.com/aynaash/nextdeploy/v2/cli/internal/initialcommand"
)

// PackageManager  manage type can be either bun pnpm npm or yarn.
type PackageManager string

func (pm PackageManager) String() string {
	return string(pm)
}

// newInitCmd returns a fresh `init` command. Its flags are read by
// initialcommand.RunInitCommand.
func newInitCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   cmdInit,
		Short: "Initialize Next.js deployment configuration or scaffold a new fullstack project",
		Long: `Scaffolds deployment configuration for Next.js applications or generates a complete
production-ready fullstack starter (App Router, React 19, TypeScript, styling, and CI).

When run in an empty directory or non-Next.js project, NextDeploy prompts to create
the fullstack starter for your target platform (Cloudflare Workers, VPS, or AWS).`,
		RunE: initialcommand.RunInitCommand,
	}

	cmd.Flags().String("target", "", "Deploy target: vps | aws | cloudflare (skip the interactive prompt)")
	cmd.Flags().String("platform", "", "Alias for --target")
	cmd.Flags().String("mode", "", "Cloudflare only: scaffold | sniff (skip the interactive prompt)")
	cmd.Flags().String("db", "", "Cloudflare scaffold only: d1 | byo | none (skip the interactive prompt)")
	registerExplain(cmd, initExplanation())

	return cmd
}
