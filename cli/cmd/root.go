// Package cmd implements the nextdeploy command-line interface: one
// constructor per command, all assembled by newRootCmd.
package cmd

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/fatih/color"
	"github.com/spf13/cobra"

	"github.com/aynaash/nextdeploy/v2/shared"
	"github.com/aynaash/nextdeploy/v2/shared/palette"
	"github.com/aynaash/nextdeploy/v2/shared/updater"
)

// Terminal colors for CLI output. Each call builds its color, so there is no
// package-level state and color.NoColor is read at print time.
func title(a ...any) string     { return palette.Amber.New(color.Bold).Sprint(a...) }
func success(a ...any) string   { return palette.Sage.New().Sprint(a...) }
func warning(a ...any) string   { return palette.Warn.New(color.Bold).Sprint(a...) }
func errorMsg(a ...any) string  { return palette.Error.New(color.Bold).Sprint(a...) }
func command(a ...any) string   { return palette.Amber.New().Sprint(a...) }
func highlight(a ...any) string { return color.New(color.Bold).Sprint(a...) }

// exitCodeError makes Execute exit with code without printing anything more:
// the command has already told the user what went wrong.
type exitCodeError struct{ code int }

func (e exitCodeError) Error() string { return "exit status " + strconv.Itoa(e.code) }

// exitWith is what a command returns instead of calling os.Exit(code) after it
// has printed its own error.
func exitWith(code int) error { return exitCodeError{code: code} }

// newRootCmd builds the whole command tree. Every call returns a fresh tree, so
// tools that read it (RootCommand) and Execute never share flag state.
func newRootCmd() *cobra.Command {
	root := &cobra.Command{
		Use:     cliName,
		Version: shared.Version,
		// Execute prints the error itself; without this Cobra prints it too.
		SilenceErrors: true,
		// Runs after flags parse and before any command's RunE: from here on a
		// failure is not a usage mistake, so don't print the usage text with it.
		PersistentPreRun: func(cmd *cobra.Command, _ []string) {
			cmd.SilenceUsage = true
		},
		Short: "CLI for automating Next.js deployments on Serverless (Cloudflare Workers, AWS Lambda) and VPS.",
		Long:  rootLongHelp(),
		Run:   rootWelcome,
	}

	root.AddCommand(rootSubcommands()...)

	root.SetHelpTemplate(title("✨ NextDeploy CLI Toolkit") +
		"\n{{if or .Runnable .HasSubCommands}}{{.UsageString}}{{end}}")
	root.SetUsageTemplate(rootUsageTemplate())

	return root
}

// rootSubcommands returns every top-level command, each freshly built.
func rootSubcommands() []*cobra.Command {
	return []*cobra.Command{
		newApplyCmd(),
		newBuildCmd(),
		newCacheCmd(),
		newCredsCmd(),
		newDestroyCmd(),
		newDevCmd(),
		newDoctorCmd(),
		newDrainCmd(),
		newGenerateCICmd(),
		newIngressCmd(),
		newInitCmd(),
		newInspectCmd(),
		newLogsCmd(),
		newMCPCmd(),
		newPlanCmd(),
		newPrepareCmd(),
		newPromoteCmd(),
		newRollbackCmd(),
		newSecretsCmd(),
		newSecurityCmd(),
		newShipCmd(),
		newStatusCmd(),
		newTargetCmd(),
		newTelemetryCmd(),
		newTraceCmd(),
		newTraceTakeoverAliasCmd(),
		newTypesCmd(),
		newUndrainCmd(),
		newUpdateCmd(),
		newUpgradeDaemonCmd(),
		newVersionCmd(),
	}
}

// rootLongHelp is the banner shown by `nextdeploy --help`.
func rootLongHelp() string {
	return fmt.Sprintf(`%s %s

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
	)
}

// rootWelcome is what bare `nextdeploy` prints.
func rootWelcome(_ *cobra.Command, args []string) {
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
}

// updateNoticeWait is how long a finished command waits for the background
// update check before exiting without its notice.
const updateNoticeWait = 300 * time.Millisecond

// Execute runs the CLI and returns the process exit code; main passes it to os.Exit.
func Execute() int {
	isMCP := len(os.Args) > 1 && os.Args[1] == cmdMCP && (len(os.Args) == 2 || os.Args[2] != cmdInit)
	// Keep machine-readable output clean: no update notice or help footer
	// when the MCP server is driving the CLI or the caller asked for JSON.
	quiet := isMCP || os.Getenv(mcpChildEnv) != "" || hasArg(os.Args[1:], flagJSON)

	var notice *updater.Notice
	if !quiet {
		notice = updater.StartCheck(shared.Version)
	}

	code := executeRoot()
	if code == 0 && !quiet {
		printHelpFooter()
	}

	// The notice is printed only after the command's own output, and the
	// wait for it is bounded, so a slow GitHub never delays the exit by much.
	notice.Print(os.Stderr, updateNoticeWait)

	return code
}

// executeRoot runs the command tree, prints its error, and returns the exit
// code.
func executeRoot() int {
	err := newRootCmd().Execute()

	if exitErr, ok := errors.AsType[exitCodeError](err); ok {
		return exitErr.code
	}

	if err != nil {
		fmt.Printf("\n%s %s\n\n",
			errorMsg("Error:"), err,
		)

		return 1
	}

	return 0
}

// printHelpFooter prints the docs and repo links after a successful command.
func printHelpFooter() {
	fmt.Println(strings.Repeat("─", rootRuleWidth))
	fmt.Printf("%s %s\n",
		command("Need help?"),
		warning("Docs: https://nextdeploy.org/docs  ·  Repo: https://github.com/aynaash/NextDeploy"),
	)
	fmt.Println(strings.Repeat("─", rootRuleWidth))
	fmt.Println()
}

func hasArg(args []string, flag string) bool {
	for _, a := range args {
		if a == flag || strings.HasPrefix(a, flag+"=") {
			return true
		}
	}

	return false
}

// rootUsageTemplate is the colored usage text every command prints.
func rootUsageTemplate() string {
	return `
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
`
}
