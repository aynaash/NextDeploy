package cmd

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"github.com/aynaash/nextdeploy/v2/shared/config"

	"github.com/spf13/cobra"
)

// serverFlagTestYAML is a VPS project with two servers, the case where every
// VPS command must be told which one to act on.
const serverFlagTestYAML = `version: "1"
app:
  name: shop
  port: 3000
servers:
  - name: web-01
    host: 203.0.113.11
    username: deploy
  - name: web-02
    host: 203.0.113.12
    username: deploy
`

const serverFlagTestRefusal = "nextdeploy.yml lists 2 servers (web-01, web-02); " +
	"choose one with --server, e.g. --server web-01"

func TestVPSCommandsShareServerFlag(t *testing.T) {
	logs := newLogsCmd()

	traffic, _, err := logs.Find([]string{cmdTraffic})
	if err != nil {
		t.Fatal(err)
	}

	security, _, err := newSecurityCmd().Find([]string{cmdCheck})
	if err != nil {
		t.Fatal(err)
	}

	secrets := newSecretsCmd()

	secretsList, _, err := secrets.Find([]string{secretsActionList})
	if err != nil {
		t.Fatal(err)
	}

	commands := map[string]*cobra.Command{
		cmdShip:              newShipCmd(),
		cmdRollback:          newRollbackCmd(),
		cmdStatus:            newStatusCmd(),
		cmdLogs:              logs,
		"logs traffic":       traffic,
		"security check":     security,
		destroyCmdName:       newDestroyCmd(),
		upgradeDaemonCmdName: newUpgradeDaemonCmd(),
		"secrets list":       secretsList,
	}

	for name, command := range commands {
		flag := command.Flags().Lookup(serverFlagName)
		if flag == nil {
			flag = command.InheritedFlags().Lookup(serverFlagName)
		}

		if flag == nil {
			t.Errorf("%s has no --%s flag", name, serverFlagName)

			continue
		}

		if flag.Usage != serverFlagHelp || flag.DefValue != "" {
			t.Errorf("%s --server = %q (default %q), want the shared help and no default", name, flag.Usage, flag.DefValue)
		}
	}

	if secrets.PersistentFlags().Lookup(serverFlagName) == nil {
		t.Error("secrets --server must be persistent so every subcommand sees it")
	}
}

func TestCheckServerChoice(t *testing.T) {
	rootTestProject(t, serverFlagTestYAML)

	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}

	err = checkServerChoice(cfg, "")
	if !errors.Is(err, config.ErrServerChoiceRequired) || !strings.Contains(err.Error(), serverFlagTestRefusal) {
		t.Errorf("no --server with two servers = %v", err)
	}

	err = checkServerChoice(cfg, "web-09")
	if !errors.Is(err, config.ErrServerNotFound) {
		t.Errorf("unknown --server = %v", err)
	}

	for _, name := range []string{"web-02", "203.0.113.11"} {
		err = checkServerChoice(cfg, name)
		if err != nil {
			t.Errorf("--server %s = %v", name, err)
		}
	}

	// One server, or none: nothing to choose, the command's own checks run.
	cfg.Servers = cfg.Servers[:1]

	err = checkServerChoice(cfg, "")
	if err != nil {
		t.Errorf("one server = %v", err)
	}

	cfg.Servers = nil

	err = checkServerChoice(cfg, "")
	if err != nil {
		t.Errorf("no servers = %v", err)
	}
}

func TestRemoteDepsConnectToChosenServer(t *testing.T) {
	session := newFakeSSHSession()

	var dialed []string

	deps := failingRemoteDeps(t)
	deps.openSSH = func(target string) (sshDeploySession, error) {
		dialed = append(dialed, target)

		return session, nil
	}

	var logBuf bytes.Buffer

	log := rootTestLogger(&logBuf)

	_, err := securityRunRemote(t.Context(), log, "true", deps.withServer("web-02"))
	if err != nil {
		t.Fatal(err)
	}

	_, err = securityRunRemote(t.Context(), log, "true", deps)
	if err != nil {
		t.Fatal(err)
	}

	if strings.Join(dialed, "|") != "web-02|" {
		t.Errorf("openSSH targets = %q, want web-02 then empty (no flag)", dialed)
	}

	scope := &secretsScope{environment: "", server: "web-01", all: false}
	if got := scope.deps().server; got != "web-01" {
		t.Errorf("secrets deps server = %q, want web-01", got)
	}
}

// ship refuses at the config stage, before `next build`, so a forgotten
// --server costs milliseconds and `ship --json` reports stage "config".
func TestShipChoosesServerBeforeBuild(t *testing.T) {
	rootTestProject(t, serverFlagTestYAML)

	run, _, _ := shipTestRunWith(shipTestNoFlags())

	var err error

	_, _ = rootTestCaptureOutput(t, func() { _, err = run.loadConfig() })

	if rootTestExitCode(err) != 1 || run.rep.Stage != "config" || !strings.Contains(run.rep.Error, serverFlagTestRefusal) {
		t.Errorf("err = %v, stage = %q, error = %q", err, run.rep.Stage, run.rep.Error)
	}

	opts := shipTestNoFlags()
	opts.server = "web-02"
	run, _, _ = shipTestRunWith(opts)

	_, _ = rootTestCaptureOutput(t, func() { _, err = run.loadConfig() })

	if err != nil || run.rep.Stage != "" {
		t.Errorf("--server web-02: err = %v, stage = %q", err, run.rep.Stage)
	}
}

// destroy refuses before the confirmation prompt, not after the user typed
// the app name, and never opens SSH.
func TestDestroyChoosesServerBeforeConfirming(t *testing.T) {
	rootTestProject(t, serverFlagTestYAML)

	opts := &destroyOptions{force: false, yes: false, environment: "", server: ""}

	var err error

	stdout, stderr := rootTestCaptureOutput(t, func() { err = runDestroy(opts, failingRemoteDeps(t)) })

	if rootTestExitCode(err) != 1 || !strings.Contains(stderr, serverFlagTestRefusal) {
		t.Errorf("err = %v, stderr = %q", err, stderr)
	}

	if strings.Contains(stdout, "to confirm destruction") {
		t.Error("asked for confirmation before refusing")
	}
}

// upgrade-daemon refuses before it downloads a release.
func TestUpgradeDaemonChoosesServerBeforeDownload(t *testing.T) {
	rootTestProject(t, serverFlagTestYAML)

	var err error

	stdout, stderr := rootTestCaptureOutput(t, func() { err = runUpgradeDaemon(upgradeDaemonOptions{server: "", all: false}, upgradeTestNoNetwork(t)) })

	if rootTestExitCode(err) != 1 || !strings.Contains(stderr, serverFlagTestRefusal) {
		t.Errorf("err = %v, stderr = %q", err, stderr)
	}

	if strings.Contains(stdout, "Checking for latest daemon release") {
		t.Error("looked up a release before refusing")
	}
}
