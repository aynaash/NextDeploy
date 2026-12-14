//go:build !windows

package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	daemoniclient "github.com/aynaash/nextdeploy/v3/daemon/internal/client"
	"github.com/aynaash/nextdeploy/v3/daemon/internal/prepare"
	daemonwire "github.com/aynaash/nextdeploy/v3/daemon/internal/wire"
	"github.com/aynaash/nextdeploy/v3/shared"
	"github.com/aynaash/nextdeploy/v3/shared/config"
)

// Paths the root daemon uses. Non-root runs keep everything under ~/.nextdeploy.
const (
	rootConfigPath = "/etc/nextdeployd/config.json"
	rootSocketPath = "/run/nextdeployd/nextdeployd.sock"
	userStateDir   = ".nextdeploy"
)

// Argument keys sent to the daemon. They are part of the CLI↔daemon wire format.
const (
	argAppName      = "appName"
	argTarball      = "tarball"
	argDopplerToken = "dopplerToken"
	argToCommit     = "toCommit"
	argToRelease    = "toRelease"
	argReleaseID    = "releaseId"
	argSteps        = "steps"
	argAction       = "action"
	argKey          = "key"
	argValue        = "value"
	argDeferRestart = "deferRestart"
	argSocketPath   = "socket-path"
)

// quoteChars are stripped from --tarball and --value, which shells and
// callers sometimes pass through still quoted.
const quoteChars = "\"'"

const helpText = `NextDeploy Daemon (nextdeployd)
Usage: nextdeployd <command> [arguments]

Available commands:
  prepare                   Provision this host for NextDeploy (idempotent)
  ship --tarball=<path>     Deploy a new release
  stage --tarball=<path> --releaseId=<id>
                            Unpack a release without starting it (fleet deploy, step 1)
  activate --appName=<name> --releaseId=<id>
                            Start a staged release and switch traffic to it (step 2)
  status --appName=<name>   Check app status
  stop --appName=<name>     Stop an application
  restart                   Restart the daemon once no deploy is running
  destroy --appName=<name>  Remove an application
  remove --appName=<name>   Remove an application (alias for destroy)
  logs --appName=<name>     Stream app logs
  traffic [--since=24h]     Who is visiting: humans vs bots vs fakes, countries, Go sidecar vs Node
  geoip update              Refresh the DB-IP Lite country database
  security-check [--accept] Look for signs of compromise (new keys/users/cron, miners, tampered app files)
  caddy-ban add|remove|flush --jail=<name> [<ip>]
                            Ban an IP in Caddy by client_ip (run by fail2ban)
  rollback --appName=<name> Rollback to previous release
                            [--steps=N | --toCommit=<sha> | --toRelease=<id>]
  secrets --action=...      Manage application secrets
                            [--stdin] [--defer-restart: store only, apply at the next release]
  version                   Show version information
  update                    Update nextdeployd to latest version

Run as daemon:
  nextdeployd [--config <path>] [--socket-path <path>] [--foreground]
`

func (c *cli) runVersion(_ context.Context, _ []string) error {
	c.stdout.printf("nextdeployd %s\n", shared.Version)

	return nil
}

func (c *cli) runHelp(_ context.Context, _ []string) error {
	c.stdout.printf("%s", helpText)

	return nil
}

func (c *cli) runUpdate(_ context.Context, _ []string) error {
	err := c.selfUpdate(shared.Version)
	if err != nil {
		return fail(err, "Error: %v", err)
	}

	return nil
}

// runPrepare provisions the host in-process. This is the Go replacement for
// the Ansible playbook: nextdeployd is a static binary, so the target needs
// no Python interpreter and the control node needs no Ansible.
func (c *cli) runPrepare(_ context.Context, args []string) error {
	flagSet := newFlagSet(cmdPrepare, c.stderr)
	skipRuntimes := flagSet.Bool("skip-runtimes", false,
		"Do not install Node/Corepack (host manages runtimes separately)")
	skipHardening := flagSet.Bool("skip-hardening", false,
		"Do not install logrotate, fail2ban, SSH hardening, firewall or automatic updates")
	skipFirewall := flagSet.Bool("skip-firewall", false, "Harden the host but leave the firewall alone")
	behindCloudflare := flagSet.Bool("behind-cloudflare", false,
		"app.behind_cloudflare: allow 80/443 from Cloudflare only, and let fail2ban ban in Caddy. "+
			"Without the flag the host keeps the mode the last prepare left")
	trustedProxies := flagSet.String("trusted-proxies", "",
		"ingress.trusted_proxies (ingress.type: external), comma-separated: allow 80/443 from the load "+
			"balancer only, let fail2ban ban in Caddy and never ban the load balancer")

	err := parseFlags(flagSet, args)
	if err != nil {
		return err
	}

	access, proxies, err := webAccessFlags(flagSet, *behindCloudflare, *trustedProxies)
	if err != nil {
		return fail(err, "%v", err)
	}

	err = c.requireRoot()
	if err != nil {
		return fail(err, "%v", err)
	}

	report := c.prepareHost(prepare.Options{
		SkipRuntimes:   *skipRuntimes,
		SkipHardening:  *skipHardening,
		SkipFirewall:   *skipFirewall,
		WebAccess:      access,
		TrustedProxies: proxies,
	}, c.stdout)

	if report.Failed() {
		return fail(errPrepareFailed,
			"prepare failed — the host is NOT ready. Fix the failure above and re-run; completed steps are skipped.")
	}

	c.stdout.printf("Host prepared. Run `nextdeploy ship` from your project to deploy.\n")

	return nil
}

// prepareRealHost provisions the machine this binary runs on.
//
//coverage:ignore installs packages and edits /etc on the real host; prepare.Run is tested with a fake Host.
func prepareRealHost(opts prepare.Options, out io.Writer) *prepare.Report {
	return prepare.Run(prepare.NewHost(), opts, out)
}

func (c *cli) runShip(_ context.Context, args []string) error {
	tarball := strings.Trim(lastArg(args, argTarball), quoteChars)
	dopplerToken := lastArg(args, argDopplerToken)

	socketPath, ok := lastArgOK(args, argSocketPath)
	if ok {
		c.socketPathOverride = socketPath
	}

	if tarball == "" {
		return fail(errTarballRequired, "Error: --tarball is required")
	}

	cmdArgs := map[string]any{argTarball: tarball}
	setIfNotEmpty(cmdArgs, argDopplerToken, dopplerToken)

	return c.send(newCommand(cmdShip, cmdArgs))
}

// runStage is the first half of a fleet deploy: unpack the upload as the
// release id the CLI chose, without starting it or moving traffic.
func (c *cli) runStage(_ context.Context, args []string) error {
	tarball := strings.Trim(lastArg(args, argTarball), quoteChars)
	releaseID := lastArg(args, argReleaseID)

	socketPath, ok := lastArgOK(args, argSocketPath)
	if ok {
		c.socketPathOverride = socketPath
	}

	if tarball == "" || releaseID == "" {
		return fail(errStageArgsRequired, "Error: --tarball and --releaseId are required")
	}

	return c.send(newCommand(cmdStage, map[string]any{argTarball: tarball, argReleaseID: releaseID}))
}

// runActivate is the second half: start a staged release, gate it on its
// health check and switch traffic to it.
func (c *cli) runActivate(_ context.Context, args []string) error {
	appName := lastArg(args, argAppName)
	releaseID := lastArg(args, argReleaseID)

	socketPath, ok := lastArgOK(args, argSocketPath)
	if ok {
		c.socketPathOverride = socketPath
	}

	if appName == "" || releaseID == "" {
		return fail(errActivateArgsRequired, "Error: --appName and --releaseId are required")
	}

	cmdArgs := map[string]any{argAppName: appName, argReleaseID: releaseID}
	setIfNotEmpty(cmdArgs, argDopplerToken, lastArg(args, argDopplerToken))

	return c.send(newCommand(cmdActivate, cmdArgs))
}

func (c *cli) runSecrets(_ context.Context, args []string) error {
	value := strings.Trim(lastArg(args, argValue), quoteChars)
	if value == "" && wantsStdinValue(args) {
		value = readSecretValue(c.stdin)
	}

	cmdArgs := map[string]any{
		argAction:  lastArg(args, argAction),
		argAppName: lastArg(args, argAppName),
		argKey:     lastArg(args, argKey),
		argValue:   value,
	}

	if slices.Contains(args, deferRestartFlag) {
		cmdArgs[argDeferRestart] = "true"
	}

	return c.send(newCommand(cmdSecrets, cmdArgs))
}

// deferRestartFlag makes `secrets` set or unset only change the store; the
// running release is not restarted. `nextdeployd help` lists it, which is how
// the CLI tells a daemon that supports it from an older one.
const deferRestartFlag = "--defer-restart"

// wantsStdinValue reports whether the secret value should come from stdin.
func wantsStdinValue(args []string) bool {
	for _, arg := range args {
		if arg == "--stdin" || arg == "--value-stdin" {
			return true
		}
	}

	return false
}

// readSecretValue reads a secret from stdin without its trailing newline. A
// read error yields "" just as an empty stdin does, as it always has.
func readSecretValue(stdin io.Reader) string {
	data, err := io.ReadAll(stdin)
	if err != nil {
		return ""
	}

	return strings.TrimRight(string(data), "\r\n")
}

func (c *cli) runStatus(_ context.Context, args []string) error {
	return c.sendAppCommand(cmdStatus, lastArg(args, argAppName))
}

func (c *cli) runLogs(_ context.Context, args []string) error {
	return c.sendAppCommand(cmdLogs, lastArg(args, argAppName))
}

func (c *cli) runStop(_ context.Context, args []string) error {
	appName, err := requireAppName(args)
	if err != nil {
		return err
	}

	return c.sendAppCommand(cmdStop, appName)
}

// wireRestartDaemon is the daemon command type `restart` sends. It predates
// the subcommand, so its name differs.
const wireRestartDaemon = "restartDaemon"

// runRestart asks the running daemon to restart itself once no deploy,
// rollback or destroy holds a lock (nextdeploy upgrade-daemon runs it after
// installing a new binary). The daemon refuses if one is still running after
// its wait.
func (c *cli) runRestart(_ context.Context, _ []string) error {
	return c.send(newCommand(wireRestartDaemon, map[string]any{}))
}

func (c *cli) runDestroy(_ context.Context, args []string) error {
	appName, err := requireAppName(args)
	if err != nil {
		return err
	}

	return c.sendAppCommand(cmdDestroy, appName)
}

func (c *cli) runRollback(_ context.Context, args []string) error {
	// --steps is validated before --appName, as it always has been.
	steps, err := parseSteps(argValues(args, argSteps))
	if err != nil {
		return err
	}

	appName, err := requireAppName(args)
	if err != nil {
		return err
	}

	cmdArgs := map[string]any{argAppName: appName}
	setIfNotEmpty(cmdArgs, argDopplerToken, lastArg(args, argDopplerToken))
	setIfNotEmpty(cmdArgs, argToCommit, lastArg(args, argToCommit))
	setIfNotEmpty(cmdArgs, argToRelease, lastArg(args, argToRelease))

	if steps > 0 {
		// JSON over the wire decodes numbers as float64; encode as such for symmetry.
		cmdArgs[argSteps] = float64(steps)
	}

	return c.send(newCommand(cmdRollback, cmdArgs))
}

// parseSteps validates every --steps value in order and returns the last
// one (0 when absent). The first bad value is the error.
func parseSteps(values []string) (int, error) {
	steps := 0

	for _, value := range values {
		parsed, err := strconv.Atoi(value)
		if err != nil || parsed < 0 {
			return 0, fail(errInvalidSteps, "Error: --steps must be a non-negative integer")
		}

		steps = parsed
	}

	return steps, nil
}

func requireAppName(args []string) (string, error) {
	appName := lastArg(args, argAppName)
	if appName == "" {
		return "", fail(errAppNameRequired, "Error: --appName is required")
	}

	return appName, nil
}

func (c *cli) sendAppCommand(cmdType, appName string) error {
	return c.send(newCommand(cmdType, map[string]any{argAppName: appName}))
}

// newCommand builds an unsigned command; the client signs it on send.
func newCommand(cmdType string, args map[string]any) daemonwire.Command {
	return daemonwire.Command{Type: cmdType, Args: args, Signature: "", Timestamp: 0, Nonce: ""}
}

func setIfNotEmpty(args map[string]any, key, value string) {
	if value != "" {
		args[key] = value
	}
}

// argValues returns, in order, the value of every "--name=value" argument.
// The client subcommands take only this form; anything else is ignored.
func argValues(args []string, name string) []string {
	prefix := "--" + name + "="

	var values []string

	for _, arg := range args {
		value, ok := strings.CutPrefix(arg, prefix)
		if ok {
			values = append(values, value)
		}
	}

	return values
}

// lastArgOK returns the last "--name=value" value and whether there was one.
func lastArgOK(args []string, name string) (string, bool) {
	values := argValues(args, name)
	if len(values) == 0 {
		return "", false
	}

	return values[len(values)-1], true
}

// lastArg returns the last "--name=value" value, or "" when absent.
func lastArg(args []string, name string) string {
	value, _ := lastArgOK(args, name)

	return value
}

// send delivers cmd to the running daemon and prints its reply.
func (c *cli) send(cmd daemonwire.Command) error {
	cfgPath := c.clientConfigPath()

	cfg, err := c.loadConfig(cfgPath)
	if err != nil {
		// LoadConfig returns a nil config with the error; this used to be
		// dereferenced and panic on a malformed or unreadable config.
		return fail(err, "Error: cannot load %s: %v", cfgPath, err)
	}

	clientCfg := daemoniclient.ClientConfig{
		Address:    c.socketPath(),
		Secret:     cfg.SecuritySecret,
		CertFile:   cfg.TLSCertFile,
		KeyFile:    cfg.TLSKeyFile,
		CAFile:     cfg.TLSCAFile,
		SkipVerify: false,
	}

	resp, err := c.sendCommand(&clientCfg, cmd)
	if err != nil {
		return fail(err, "Error contacting daemon: %v (Is nextdeployd running?)", err)
	}

	return c.printResponse(resp)
}

func (c *cli) printResponse(resp *daemonwire.Response) error {
	if resp == nil {
		return nil
	}

	if !resp.Success {
		return fail(errDaemonRejected, "Error: %s", resp.Message)
	}

	c.stdout.printf("%s", resp.Message)

	if !strings.HasSuffix(resp.Message, "\n") {
		c.stdout.printf("\n")
	}

	return nil
}

// socketPath is where the *running* daemon listens. CLI subcommands use it
// to reach the already-running daemon process.
func (c *cli) socketPath() string {
	if c.socketPathOverride != "" {
		return c.socketPathOverride
	}

	if c.euid == 0 {
		// Primary path: inside the RuntimeDirectory that systemd creates.
		return rootSocketPath
	}

	home, err := c.homeDir()
	if err != nil {
		return rootSocketPath
	}

	return filepath.Join(home, userStateDir, "daemon.sock")
}

// clientConfigPath is the config the client reads its signing secret and
// TLS settings from. Without a home directory it has always fallen back to
// a path relative to the working directory (unlike the daemon's default).
func (c *cli) clientConfigPath() string {
	if c.euid == 0 {
		return rootConfigPath
	}

	home, err := c.homeDir()
	if err != nil {
		home = ""
	}

	return filepath.Join(home, userStateDir, "config.json")
}

// errTrustedProxies marks a --trusted-proxies value prepare refuses.
var errTrustedProxies = errors.New("invalid --trusted-proxies")

// webAccessFlags reads --trusted-proxies and --behind-cloudflare. A list of
// proxies is WebAccessProxies (the CLI sends it for ingress.type: external);
// otherwise --behind-cloudflare decides (see webAccessFlag). Every entry is
// checked again here: the firewall and fail2ban act on them as root.
func webAccessFlags(flagSet *flag.FlagSet, behindCloudflare bool, trustedProxies string) (
	prepare.WebAccess, []string, error,
) {
	access := webAccessFlag(flagSet, behindCloudflare)
	if strings.TrimSpace(trustedProxies) == "" {
		return access, nil, nil
	}

	if access == prepare.WebAccessCloudflare {
		return prepare.WebAccessKeep, nil, fmt.Errorf("%w: cannot be combined with --behind-cloudflare",
			errTrustedProxies)
	}

	var proxies []string

	for entry := range strings.SplitSeq(trustedProxies, ",") {
		prefix, err := config.ParseTrustedProxy(entry)
		if err != nil || prefix.Bits() == 0 {
			return prepare.WebAccessKeep, nil, fmt.Errorf("%w: %q is not an IP or CIDR of the load balancer",
				errTrustedProxies, strings.TrimSpace(entry))
		}

		proxies = append(proxies, config.FormatTrustedProxy(prefix))
	}

	return prepare.WebAccessProxies, proxies, nil
}

// webAccessFlag reads --behind-cloudflare as three states: absent (an older
// CLI that predates the flag) keeps the host's current mode, so it cannot
// silently reopen a host locked to Cloudflare; true or false is explicit.
func webAccessFlag(flagSet *flag.FlagSet, behindCloudflare bool) prepare.WebAccess {
	set := false

	flagSet.Visit(func(f *flag.Flag) {
		if f.Name == "behind-cloudflare" {
			set = true
		}
	})

	switch {
	case !set:
		return prepare.WebAccessKeep
	case behindCloudflare:
		return prepare.WebAccessCloudflare
	default:
		return prepare.WebAccessAnywhere
	}
}
