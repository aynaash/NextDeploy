//go:build !windows

package main

import (
	"context"
	"io"
	"path/filepath"
	"strconv"
	"strings"

	daemoniclient "github.com/aynaash/nextdeploy/v2/daemon/internal/client"
	"github.com/aynaash/nextdeploy/v2/daemon/internal/prepare"
	daemonwire "github.com/aynaash/nextdeploy/v2/daemon/internal/wire"
	"github.com/aynaash/nextdeploy/v2/shared"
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
	argSteps        = "steps"
	argAction       = "action"
	argKey          = "key"
	argValue        = "value"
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
  status --appName=<name>   Check app status
  stop --appName=<name>     Stop an application
  destroy --appName=<name>  Remove an application
  remove --appName=<name>   Remove an application (alias for destroy)
  logs --appName=<name>     Stream app logs
  traffic [--since=24h]     Who is visiting: humans vs bots vs fakes, countries, Go sidecar vs Node
  geoip update              Refresh the DB-IP Lite country database
  security-check [--accept] Look for signs of compromise (new keys/users/cron, miners, tampered app files)
  rollback --appName=<name> Rollback to previous release
  secrets --action=...      Manage application secrets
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

	err := parseFlags(flagSet, args)
	if err != nil {
		return err
	}

	err = c.requireRoot()
	if err != nil {
		return fail(err, "%v", err)
	}

	report := c.prepareHost(prepare.Options{
		SkipRuntimes:  *skipRuntimes,
		SkipHardening: *skipHardening,
		SkipFirewall:  *skipFirewall,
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

func (c *cli) runSecrets(_ context.Context, args []string) error {
	value := strings.Trim(lastArg(args, argValue), quoteChars)
	if value == "" && wantsStdinValue(args) {
		value = readSecretValue(c.stdin)
	}

	return c.send(newCommand(cmdSecrets, map[string]any{
		argAction:  lastArg(args, argAction),
		argAppName: lastArg(args, argAppName),
		argKey:     lastArg(args, argKey),
		argValue:   value,
	}))
}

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
