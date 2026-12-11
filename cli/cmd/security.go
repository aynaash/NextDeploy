package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/aynaash/nextdeploy/v2/shared"
	"github.com/aynaash/nextdeploy/v2/shared/config"
	"github.com/aynaash/nextdeploy/v2/shared/hostsec"
)

// securityCheckOptions are the `security check` flag values.
type securityCheckOptions struct {
	asJSON      bool
	accept      bool
	showPassed  bool
	environment string
	server      string
}

// newSecurityCmd returns a fresh `security` command with its `check` subcommand.
func newSecurityCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   cmdSecurity,
		Short: "VPS host security: look for signs of compromise",
	}

	cmd.AddCommand(newSecurityCheckCmd())

	return cmd
}

func newSecurityCheckCmd() *cobra.Command {
	opts := securityCheckOptions{
		asJSON:      false,
		accept:      false,
		showPassed:  false,
		environment: "",
		server:      "",
	}

	cmd := &cobra.Command{
		Use:   cmdCheck,
		Short: "Look for signs your VPS was hacked, and for open doors",
		Long: `Runs on the server and reports, most severe first:

  Signs of compromise  extra UID-0 accounts, crypto-miners, programs running from /tmp,
                       /etc/ld.so.preload hooks, an SSH login that succeeded after
                       password guessing, deployed app files changed after deploy
  Changes since the    new SSH keys, login accounts, sudo rules, cron jobs, boot
  baseline             services and public listeners
  Open doors           password SSH, root password login, no firewall, the app port
                       exposed, 80/443 open to everyone on a host behind Cloudflare,
                       automatic security updates off, fail2ban down

The baseline is recorded by prepare (or on the first check). When a change is
yours, accept it with --accept.

Exit codes: 0 no high/critical findings · 2 high · 3 critical (possible compromise).
Run it from cron or CI to get alerted.`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runSecurityCheck(cmd, &opts, defaultRemoteCommandDeps().withServer(opts.server))
		},
	}

	cmd.Flags().BoolVar(&opts.asJSON, "json", false, "Output the report as JSON")
	cmd.Flags().BoolVar(&opts.accept, "accept", false,
		"Accept the current state (new keys, cron jobs, services…) as expected")
	cmd.Flags().BoolVarP(&opts.showPassed, "verbose", "v", false, "Also list passed checks")
	cmd.Flags().StringVar(&opts.environment, "environment", "", "Check the server of a named environment")
	addServerFlag(cmd, &opts.server)

	return cmd
}

func runSecurityCheck(cmd *cobra.Command, opts *securityCheckOptions, deps remoteCommandDeps) error {
	log := shared.PackageLogger(cmdSecurity, "🛡  SECURITY")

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

	if strings.ToLower(cfg.ResolveTargetType("")) == targetServerless {
		log.Error("`security check` inspects a VPS. Serverless targets have no host for you to secure.")

		return exitWith(1)
	}

	ctx := cmd.Context()
	if ctx == nil {
		ctx = context.Background()
	}

	remote := "sudo /usr/local/bin/nextdeployd security-check --json"
	if opts.accept {
		remote += " --accept"
	}

	out, err := securityRunRemote(ctx, log, remote, deps)
	if err != nil {
		return err
	}

	var rep hostsec.Report

	err = json.Unmarshal([]byte(out), &rep)
	if err != nil {
		log.Error("Unexpected response from the server: %v", err)

		return exitWith(1)
	}

	if opts.asJSON {
		fmt.Print(out)
	} else {
		hostsec.Format(os.Stdout, &rep, hostsec.FormatOptions{Verbose: opts.showPassed})
	}

	return exitWith(rep.ExitCode())
}

// securityRunRemote runs the remote security-check command on the deployment
// server and returns its JSON report.
func securityRunRemote(ctx context.Context, log *shared.Logger, remote string, deps remoteCommandDeps) (string, error) {
	srv, err := deps.openSSH(deps.server)
	if err != nil {
		log.Error("Failed to initialize server connection: %v", err)

		return "", exitWith(1)
	}
	defer securityCloseSSH(log, srv)

	target, err := srv.Target()
	if err != nil {
		log.Error("Failed to get deployment server: %v", err)

		return "", exitWith(1)
	}

	out, err := srv.ExecuteCommand(ctx, target, remote, nil)
	if err != nil {
		if strings.Contains(err.Error(), "Unknown command: security-check") {
			log.Error("The server's nextdeployd predates `security-check`. Run `nextdeploy upgrade-daemon`, then retry.")
		} else {
			log.Error("Security check failed: %v", err)
		}

		return "", exitWith(1)
	}

	return out, nil
}

// securityCloseSSH closes the SSH connection once the check has its report.
// The report is already in hand, so a close failure is only logged at debug level.
func securityCloseSSH(log *shared.Logger, srv sshDeploySession) {
	err := srv.CloseSSHConnection()
	if err != nil {
		log.Debug("Failed to close SSH connection: %v", err)
	}
}
