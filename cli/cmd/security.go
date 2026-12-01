package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"github.com/aynaash/nextdeploy/cli/internal/server"
	"github.com/aynaash/nextdeploy/shared"
	"github.com/aynaash/nextdeploy/shared/config"
	"github.com/aynaash/nextdeploy/shared/hostsec"
	"github.com/spf13/cobra"
)

var securityCmd = &cobra.Command{
	Use:   "security",
	Short: "VPS host security: look for signs of compromise",
}

var securityCheckCmd = &cobra.Command{
	Use:   "check",
	Short: "Look for signs your VPS was hacked, and for open doors",
	Long: `Runs on the server and reports, most severe first:

  Signs of compromise  extra UID-0 accounts, crypto-miners, programs running from /tmp,
                       /etc/ld.so.preload hooks, an SSH login that succeeded after
                       password guessing, deployed app files changed after deploy
  Changes since the    new SSH keys, login accounts, sudo rules, cron jobs, boot
  baseline             services and public listeners
  Open doors           password SSH, root password login, no firewall, the app port
                       exposed, automatic security updates off, fail2ban down

The baseline is recorded by prepare (or on the first check). When a change is
yours, accept it with --accept.

Exit codes: 0 no high/critical findings · 2 high · 3 critical (possible compromise).
Run it from cron or CI to get alerted.`,
	Run: func(cmd *cobra.Command, args []string) {
		log := shared.PackageLogger("security", "🛡  SECURITY")
		asJSON, _ := cmd.Flags().GetBool("json")
		accept, _ := cmd.Flags().GetBool("accept")
		verbose, _ := cmd.Flags().GetBool("verbose")
		envFlag, _ := cmd.Flags().GetString("environment")

		cfg, err := config.Load()
		if err != nil {
			log.Error("Failed to load config: %v", err)
			os.Exit(1)
		}
		if err := applyEnvironmentOverride(cfg, envFlag); err != nil {
			log.Error("%v", err)
			os.Exit(1)
		}
		if strings.ToLower(cfg.ResolveTargetType("")) == "serverless" {
			log.Error("`security check` inspects a VPS. Serverless targets have no host for you to secure.")
			os.Exit(1)
		}

		ctx := cmd.Context()
		if ctx == nil {
			ctx = context.Background()
		}
		srv, err := server.New(server.WithConfig(), server.WithSSH())
		if err != nil {
			log.Error("Failed to initialize server connection: %v", err)
			os.Exit(1)
		}
		defer srv.CloseSSHConnection()
		target, err := srv.GetDeploymentServer()
		if err != nil {
			log.Error("Failed to get deployment server: %v", err)
			os.Exit(1)
		}

		remote := "sudo /usr/local/bin/nextdeployd security-check --json"
		if accept {
			remote += " --accept"
		}
		out, err := srv.ExecuteCommand(ctx, target, remote, nil)
		if err != nil {
			if strings.Contains(err.Error(), "Unknown command: security-check") {
				log.Error("The server's nextdeployd predates `security-check`. Run `nextdeploy upgrade-daemon`, then retry.")
			} else {
				log.Error("Security check failed: %v", err)
			}
			os.Exit(1)
		}
		var rep hostsec.Report
		if err := json.Unmarshal([]byte(out), &rep); err != nil {
			log.Error("Unexpected response from the server: %v", err)
			os.Exit(1)
		}
		if asJSON {
			fmt.Print(out)
		} else {
			hostsec.Format(os.Stdout, &rep, verbose)
		}
		os.Exit(rep.ExitCode())
	},
}

func init() {
	securityCheckCmd.Flags().Bool("json", false, "Output the report as JSON")
	securityCheckCmd.Flags().Bool("accept", false, "Accept the current state (new keys, cron jobs, services…) as expected")
	securityCheckCmd.Flags().BoolP("verbose", "v", false, "Also list passed checks")
	securityCheckCmd.Flags().String("environment", "", "Check the server of a named environment")
	securityCmd.AddCommand(securityCheckCmd)
	rootCmd.AddCommand(securityCmd)
}
