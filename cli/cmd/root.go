/*
NextDeploy - A clean and powerful CLI for Next.js deployments
*/
package cmd

import (
	"fmt"
	"os"
	"strings"

	"github.com/aynaash/nextdeploy/shared"
	"github.com/aynaash/nextdeploy/shared/palette"
	"github.com/aynaash/nextdeploy/shared/updater"
	"github.com/fatih/color"
	"github.com/spf13/cobra"
)

var (
	title     = palette.Amber.New(color.Bold).SprintFunc()
	success   = palette.Sage.New().SprintFunc()
	warning   = palette.Warn.New(color.Bold).SprintFunc()
	errorMsg  = palette.Error.New(color.Bold).SprintFunc()
	command   = palette.Amber.New().SprintFunc()
	highlight = color.New(color.Bold).SprintFunc()
)

var rootCmd = &cobra.Command{
	Use:     "nextdeploy",
	Version: shared.Version,
	Short:   "CLI for automating Next.js deployments on Serverless (Cloudflare Workers, AWS Lambda) and VPS.",
	Long: fmt.Sprintf(`%s %s

%s
Deploy your Next.js app to Serverless (Cloudflare Workers, AWS Lambda) or VPS — with SSL, logs, and zero downtime.

%s
%s Build Next.js applications seamlessly
%s Deploy to Cloudflare Workers, AWS, or VPS in seconds
%s Configure automatic SSL + monitoring
%s Ship production-ready builds with full control

%s %s
`,
		title("NextDeploy"), warning(shared.Version),
		highlight("Simple. Fast. Infrastructure-Agnostic."),
		highlight("Features:"),
		success("✓"),
		success("✓"),
		success("✓"),
		success("✓"),
		warning("Tip:"), command("nextdeploy --help"),
	),
	Run: func(cmd *cobra.Command, args []string) {
		fmt.Printf("\n%s %s\n\n",
			success("✨ Welcome to"), highlight("NextDeploy CLI"),
		)

		if len(args) == 0 {
			fmt.Println(highlight("Quick Start:"))
			fmt.Printf("  %s - Initialize a new project\n", command("nextdeploy init"))
			fmt.Printf("  %s - Prepare a target server (VPS)\n", command("nextdeploy prepare"))
			fmt.Printf("  %s - Build your app locally\n", command("nextdeploy build"))
			fmt.Printf("  %s - Deploy your app (Serverless or VPS)\n\n", command("nextdeploy ship"))

			fmt.Printf("%s %s\n\n",
				warning("Docs →"), command("https://nextdeploy.org/docs"),
			)
		}
	},
}

func Execute() {
	isMCP := len(os.Args) > 1 && os.Args[1] == "mcp" && (len(os.Args) == 2 || os.Args[2] != "init")
	// Keep machine-readable output clean: no update notice or help footer
	// when the MCP server is driving the CLI or the caller asked for JSON.
	quiet := isMCP || os.Getenv(mcpChildEnv) != "" || hasArg(os.Args[1:], "--json")

	if !quiet {
		go updater.CheckAndPrint(shared.Version)
	}

	if err := rootCmd.Execute(); err != nil {
		fmt.Printf("\n%s %s\n\n",
			errorMsg("Error:"), err,
		)
		os.Exit(1)
	}

	if !quiet {
		fmt.Println(strings.Repeat("─", 60))
		fmt.Printf("%s %s\n",
			command("Need help?"),
			warning("Docs: https://nextdeploy.org/docs  ·  Repo: https://github.com/aynaash/NextDeploy"),
		)
		fmt.Println(strings.Repeat("─", 60))
		fmt.Println()
	}
}

func hasArg(args []string, flag string) bool {
	for _, a := range args {
		if a == flag || strings.HasPrefix(a, flag+"=") {
			return true
		}
	}
	return false
}

func init() {
	rootCmd.SetHelpTemplate(fmt.Sprintf(`%s
{{if or .Runnable .HasSubCommands}}{{.UsageString}}{{end}}`,
		title("✨ NextDeploy CLI Toolkit"),
	))

	rootCmd.SetUsageTemplate(`
` + warning("Usage:") + `
  {{.UseLine}}

{{if .HasAvailableSubCommands}}` + highlight("Commands:") + `
{{range .Commands}}{{if .IsAvailableCommand}}  {{rpad .Name .NamePadding }} {{.Short}}
{{end}}{{end}}{{end}}

{{if .HasAvailableLocalFlags}}` + highlight("Options:") + `
{{.LocalFlags.FlagUsages | trimTrailingWhitespaces}}{{end}}

{{if .HasAvailableInheritedFlags}}` + highlight("Global Options:") + `
{{.InheritedFlags.FlagUsages | trimTrailingWhitespaces}}{{end}}

Use "{{.CommandPath}} [command] --help" for more information about a command.
`)
}
