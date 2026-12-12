package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/aynaash/nextdeploy/v2/cli/internal/server"
	"github.com/aynaash/nextdeploy/v2/shared"
	"github.com/aynaash/nextdeploy/v2/shared/config"
	"github.com/aynaash/nextdeploy/v2/shared/updater"
)

// upgradeDaemonCmdName is the command's name, shared by Use and the explain text.
const upgradeDaemonCmdName = "upgrade-daemon"

// upgradeRemoteTimeout bounds the upload and the remote install together.
const upgradeRemoteTimeout = 5 * time.Minute

// upgradeDaemonPath is where prepare installs the daemon binary.
const upgradeDaemonPath = "/usr/local/bin/nextdeployd"

// upgradeArchDirMode is the mode of each per-arch download dir.
const upgradeArchDirMode = 0o700

// upgradeIdlePollInterval and upgradeIdleWaitLimit pace the wait for running
// deploys on an older daemon. The limit matches the daemon's own wait.
const (
	upgradeIdlePollInterval = 5 * time.Second
	upgradeIdleWaitLimit    = 5 * time.Minute
)

// upgradeBusyProbeCmd lists nextdeployd client processes whose command (a
// deploy, rollback, destroy, stop or secrets change) is still in flight.
// "nextdeploy[d]" keeps the probe's own shell out of the match.
const upgradeBusyProbeCmd = "pgrep -f " +
	"'nextdeploy[d] (ship|stage|activate|rollback|destroy|remove|stop|secrets)' || true"

// The GOARCH values a daemon is published for.
const (
	upgradeArchAMD64 = "amd64"
	upgradeArchARM64 = "arm64"
)

// upgradeLegacyRestartCmd restarts a daemon too old for `nextdeployd restart`.
const upgradeLegacyRestartCmd = "sudo systemctl restart nextdeployd || " +
	"(sudo pkill -f nextdeployd; sudo " + upgradeDaemonPath + ")"

// upgradeRunningExeCmd prints the executable of every running nextdeployd
// process. The install moves a new file over the old path, so a process still
// running the old binary shows it as "<path> (deleted)". This asks the
// running daemon, where `nextdeployd version` only asks the file on disk.
const upgradeRunningExeCmd = "sudo sh -c 'for p in $(pgrep -x nextdeployd); do readlink /proc/$p/exe; done'"

// upgradeRunningCheckLimit caps how long the upgrade waits for the restarted
// daemon to be the new binary.
const upgradeRunningCheckLimit = 30 * time.Second

// upgradeNotRestartedHint says where a refused restart leaves the server.
const upgradeNotRestartedHint = "The new binary is installed but the old daemon is still running; " +
	"run `nextdeploy upgrade-daemon` again once the deploy has finished"

// errUnsupportedServerArch means the server's `uname -m` has no published daemon.
var errUnsupportedServerArch = errors.New("unsupported server architecture")

// errUpgradeDeployRunning means a deploy outlasted the wait before a restart.
var errUpgradeDeployRunning = errors.New("a deploy is still running")

// errDaemonStillOld means the daemon process still runs the binary the
// install replaced: the restart did not happen.
var errDaemonStillOld = errors.New("the daemon is still running the replaced binary")

// errDaemonNotRunning means no nextdeployd process runs after the restart.
var errDaemonNotRunning = errors.New("no nextdeployd process is running after the restart")

// errDaemonVersionMismatch means the install ran but the server does not
// report the new version.
var errDaemonVersionMismatch = errors.New("the daemon does not report the new version")

// upgradeDaemonOptions are the flags of one `upgrade-daemon` run.
type upgradeDaemonOptions struct {
	// server is --server: the one server to upgrade.
	server string
	// all is --all: upgrade every configured server, one at a time.
	all bool
}

// newUpgradeDaemonCmd returns a fresh `upgrade-daemon` command.
func newUpgradeDaemonCmd() *cobra.Command {
	var opts upgradeDaemonOptions

	cmd := &cobra.Command{
		Use:     upgradeDaemonCmdName,
		Aliases: []string{"update-daemon"},
		Short:   "Automatically upgrade the remote NextDeploy daemon on your server",
		Long: `Fetch the latest daemon release for your server's architecture (x86_64 or aarch64), upload it,
and restart the daemon into it once no deploy is running, so a deploy in flight is never killed.
This is useful when the remote daemon is an old version that cannot self-update.
With --all, every server is upgraded one at a time, stopping at the first failure.`,
		RunE: func(_ *cobra.Command, _ []string) error {
			return runUpgradeDaemon(opts, defaultUpgradeDaemonSteps())
		},
	}

	addServerFlag(cmd, &opts.server)
	cmd.Flags().BoolVar(&opts.all, "all", false,
		"upgrade every server in nextdeploy.yml, one at a time (stops at the first failure)")

	registerExplain(cmd, upgradeDaemonExplanation())

	return cmd
}

// upgradeDaemonSteps are the parts of an upgrade that reach the network: the
// release lookup, the download and extract, and the install on one server.
// Real runs use defaultUpgradeDaemonSteps; tests pass fakes.
type upgradeDaemonSteps struct {
	latest  func() (updater.Release, error)
	fetch   upgradeDaemonFetchers
	install func(log *shared.Logger, binaries upgradeBinaries, tag, target string) error
}

// upgradeBinaries returns the local path of the extracted daemon for one
// linux GOARCH, downloading it the first time that arch is asked for.
type upgradeBinaries func(goarch string) (string, error)

// defaultUpgradeDaemonSteps downloads from GitHub (checked against
// checksums.txt) and installs over SSH.
func defaultUpgradeDaemonSteps() upgradeDaemonSteps {
	return upgradeDaemonSteps{
		latest: updater.LatestRelease,
		fetch: upgradeDaemonFetchers{
			download: updater.DownloadVerifiedForCLI,
			extract:  updater.ExtractBinaryForCLI,
		},
		install: upgradeInstallDaemon,
	}
}

// runUpgradeDaemon upgrades the daemon on the server named by --server
// (empty means the only configured server), or on every server with --all.
func runUpgradeDaemon(opts upgradeDaemonOptions, steps upgradeDaemonSteps) error {
	log := shared.PackageLogger("upgrade", "🚀 UPGRADE")

	cfg, err := config.Load()
	if err != nil {
		log.Error("Failed to load config: %v", err)

		return exitWith(1)
	}

	if strings.ToLower(cfg.ResolveTargetType("")) == targetServerless {
		log.Info("Deployment target is SERVERLESS — NextDeploy daemon is only used for VPS deployments.")

		return nil
	}

	if len(cfg.Servers) == 0 {
		log.Error("No servers configured in nextdeploy.yml")

		return exitWith(1)
	}

	// Choose (and validate) the server before the download, so a missing
	// --server costs nothing.
	selected, err := config.SelectServers(cfg.Servers, config.ServerSelection{Name: opts.server, All: opts.all})
	if err != nil {
		log.Error("%v", err)

		return exitWith(1)
	}

	return upgradeDownloadAndInstall(log, upgradeTargets(selected, opts), steps)
}

// upgradeTargets is the --server value to connect with for each selected
// server: without --all, the user's own choice (so a one-server config
// keeps connecting exactly as before); with --all, each server's label.
func upgradeTargets(selected []config.ServerConfig, opts upgradeDaemonOptions) []string {
	if !opts.all {
		return []string{opts.server}
	}

	targets := make([]string, 0, len(selected))
	for i := range selected {
		targets = append(targets, config.ServerLabel(&selected[i]))
	}

	return targets
}

// upgradeDownloadAndInstall installs the latest daemon on each target in
// turn, stopping at the first failure. Each server's architecture picks the
// archive; each archive is downloaded once however many servers use it.
func upgradeDownloadAndInstall(log *shared.Logger, targets []string, steps upgradeDaemonSteps) error {
	fmt.Println("\n🔍 Checking for latest daemon release...")

	latest, err := steps.latest()
	if err != nil {
		log.Error("Failed to fetch latest release: %v", err)

		return exitWith(1)
	}

	fmt.Printf("📈 Latest version: %s\n", latest.TagName)

	// Create temp dir for the update.
	tmpDir, err := os.MkdirTemp("", "nextdeploy-daemon-upgrade-*")
	if err != nil {
		log.Error("Failed to create temp dir: %v", err)

		return exitWith(1)
	}
	defer upgradeRemoveTempDir(log, tmpDir)

	binaries := upgradeCachedBinaries(log, tmpDir, latest.TagName, steps.fetch)

	for done, target := range targets {
		err = steps.install(log, binaries, latest.TagName, target)
		if err != nil {
			if len(targets) > 1 {
				log.Error("Stopped: %d of %d server(s) upgraded before %s failed; the rest were not touched",
					done, len(targets), target)
			}

			return err
		}
	}

	return nil
}

// upgradeCachedBinaries fetches the daemon for an arch into its own
// directory under tmpDir the first time it is asked for, and returns the same
// binary after that.
func upgradeCachedBinaries(log *shared.Logger, tmpDir, tag string, fetch upgradeDaemonFetchers) upgradeBinaries {
	fetched := make(map[string]string)

	return func(goarch string) (string, error) {
		newBin, ok := fetched[goarch]
		if ok {
			return newBin, nil
		}

		archDir := filepath.Join(tmpDir, goarch)

		err := os.MkdirAll(archDir, upgradeArchDirMode)
		if err != nil {
			log.Error("Failed to create %s: %v", archDir, err)

			return "", exitWith(1)
		}

		newBin, err = upgradeFetchDaemonWith(log, archDir, tag, goarch, fetch)
		if err != nil {
			return "", err
		}

		fetched[goarch] = newBin

		return newBin, nil
	}
}

// upgradeDaemonFetchers are the release download and extract steps. Real runs
// use shared/updater; tests pass fakes so no network is needed.
type upgradeDaemonFetchers struct {
	download func(version, binaryName, destPath string, opts *updater.UpdateOptions) error
	extract  func(archivePath, binaryName, destPath string) error
}

// upgradeFetchDaemonWith downloads the linux/goarch release archive for tag
// into tmpDir with fetch and extracts the daemon binary from it. It returns
// the binary's local path.
func upgradeFetchDaemonWith(
	log *shared.Logger, tmpDir, tag, goarch string, fetch upgradeDaemonFetchers,
) (string, error) {
	// The name must match checksums.txt exactly (lowercase "linux"), or the
	// integrity check finds no entry.
	binaryBase := "nextdeployd"
	archiveName := updater.ReleaseArchiveName(tag, binaryBase, "linux", goarch)
	archivePath := filepath.Join(tmpDir, archiveName)
	newBin := filepath.Join(tmpDir, binaryBase)

	opts := updater.DefaultUpdateOptions()

	fmt.Printf("📥 Downloading %s...\n", archiveName)

	// The same download and checksums.txt check self-update uses.
	err := fetch.download(tag, archiveName, archivePath, opts)
	if err != nil {
		log.Error("Download failed or did not verify: %v", err)

		return "", exitWith(1)
	}

	fmt.Println("📦 Extracting binary...")

	err = fetch.extract(archivePath, binaryBase, newBin)
	if err != nil {
		log.Error("Extraction failed: %v", err)

		return "", exitWith(1)
	}

	return newBin, nil
}

// upgradeInstallDaemon connects to the target server, installs the daemon
// built for its architecture, and restarts into it once no deploy is running.
func upgradeInstallDaemon(log *shared.Logger, binaries upgradeBinaries, tag, target string) error {
	// Connect to the chosen server only; the others are never dialed.
	srv, err := server.New(server.WithConfig(), server.WithTarget(target))
	if err != nil {
		log.Error("Failed to initialize server: %v", err)

		return exitWith(1)
	}
	defer upgradeCloseSSH(log, srv)

	return upgradeInstallOn(log, srv, binaries, tag, upgradeDefaultIdleWait())
}

// upgradeDaemonServer is the part of *server.ServerStruct the daemon install
// uses once connected. Tests pass a fake.
type upgradeDaemonServer interface {
	Target() (string, error)
	UploadFile(ctx context.Context, serverName, localPath, remotePath string) error
	ExecuteCommand(ctx context.Context, serverName, command string, stream io.Writer) (string, error)
}

// upgradeIdleWait is how a restart waits for running deploys on a daemon too
// old to wait itself: poll every interval, give up after limit.
type upgradeIdleWait struct {
	interval time.Duration
	limit    time.Duration
}

// upgradeDefaultIdleWait polls every 5s for up to the daemon's own wait.
func upgradeDefaultIdleWait() upgradeIdleWait {
	return upgradeIdleWait{interval: upgradeIdlePollInterval, limit: upgradeIdleWaitLimit}
}

// upgradeInstallOn detects the server's architecture, uploads the matching
// binary over an open connection, moves it into place and restarts the
// daemon once no deploy is running, then reports the upgrade to tag.
func upgradeInstallOn(
	log *shared.Logger, srv upgradeDaemonServer, binaries upgradeBinaries, tag string, wait upgradeIdleWait,
) error {
	deploymentServer, err := srv.Target()
	if err != nil {
		log.Error("Failed to get deployment server: %v", err)

		return exitWith(1)
	}

	ctx, cancel := context.WithTimeout(context.Background(), upgradeRemoteTimeout)
	defer cancel()

	newBin, err := upgradeBinaryFor(ctx, log, srv, deploymentServer, binaries)
	if err != nil {
		return err
	}

	// Ask the binary that is installed now (the one running) how it can be
	// restarted, before it is replaced.
	restart := upgradeChooseRestart(ctx, srv, deploymentServer)

	err = upgradeReplaceBinary(ctx, log, srv, deploymentServer, newBin)
	if err != nil {
		return err
	}

	fmt.Println("🔄 Restarting the daemon once no deploy is running...")

	err = restart(log, srv, deploymentServer, wait)
	if err != nil {
		return err
	}

	// It used to print "successfully upgraded" here whatever happened. Ask
	// the installed binary instead.
	err = upgradeCheckVersion(ctx, srv, deploymentServer, tag)
	if err != nil {
		log.Error("Upgrade of %s did not take: %v", deploymentServer, err)

		return exitWith(1)
	}

	// The version above comes from the file on disk. Check the process too:
	// a failed restart leaves the old daemon running the replaced binary.
	err = upgradeCheckRunning(ctx, srv, deploymentServer, wait)
	if err != nil {
		log.Error("Upgrade of %s did not take: %v. %s", deploymentServer, err, upgradeNotRestartedHint)

		return exitWith(1)
	}

	fmt.Printf("\n✨ Remote daemon on %s successfully upgraded to %s!\n", deploymentServer, tag)
	fmt.Println("──────────────────────────────────────────────────")
	fmt.Println("You can now use all latest features of NextDeploy.")

	return nil
}

// upgradeBinaryFor asks the server for its architecture (`uname -m`) and
// returns the daemon built for it.
func upgradeBinaryFor(
	ctx context.Context, log *shared.Logger, srv upgradeDaemonServer, serverName string, binaries upgradeBinaries,
) (string, error) {
	out, err := srv.ExecuteCommand(ctx, serverName, "uname -m", nil)
	if err != nil {
		log.Error("Could not read the architecture of %s (uname -m): %v", serverName, err)

		return "", exitWith(1)
	}

	goarch, err := upgradeGoArch(out)
	if err != nil {
		log.Error("%s: %v", serverName, err)

		return "", exitWith(1)
	}

	fmt.Printf("🖥️  %s is linux/%s\n", serverName, goarch)

	return binaries(goarch)
}

// upgradeGoArch maps `uname -m` output to the GOARCH of a published daemon
// archive. Anything else is an error naming the machine's architecture.
func upgradeGoArch(unameMachine string) (string, error) {
	machine := strings.TrimSpace(unameMachine)

	switch machine {
	case "x86_64", upgradeArchAMD64:
		return upgradeArchAMD64, nil
	case "aarch64", upgradeArchARM64:
		return upgradeArchARM64, nil
	default:
		return "", fmt.Errorf("%w: the server reports %q; nextdeployd is published for "+
			"x86_64 (amd64) and aarch64 (arm64) Linux only", errUnsupportedServerArch, machine)
	}
}

// upgradeReplaceBinary uploads newBin and moves it over the installed
// daemon binary. Replacing the file does not touch the running daemon.
func upgradeReplaceBinary(
	ctx context.Context, log *shared.Logger, srv upgradeDaemonServer, serverName, newBin string,
) error {
	fmt.Printf("📤 Uploading to %s...\n", serverName)

	remoteTmpPath := "/tmp/nextdeployd"

	err := srv.UploadFile(ctx, serverName, newBin, remoteTmpPath)
	if err != nil {
		log.Error("Upload failed: %v", err)

		return exitWith(1)
	}

	fmt.Println("⚙️  Installing the new daemon binary...")

	installCmd := fmt.Sprintf("sudo mv %s %s && sudo chmod +x %s", remoteTmpPath, upgradeDaemonPath, upgradeDaemonPath)

	_, err = srv.ExecuteCommand(ctx, serverName, installCmd, os.Stdout)
	if err != nil {
		log.Error("Installing the binary failed: %v", err)

		return exitWith(1)
	}

	return nil
}

// upgradeRestartStep restarts the daemon on one server into the new binary.
type upgradeRestartStep func(log *shared.Logger, srv upgradeDaemonServer, serverName string, wait upgradeIdleWait) error

// upgradeChooseRestart picks how to restart the installed daemon. One with
// the `restart` subcommand waits for running deploys itself; an older one
// restarts at once when asked, so the CLI waits for it.
func upgradeChooseRestart(ctx context.Context, srv upgradeDaemonServer, serverName string) upgradeRestartStep {
	out, err := srv.ExecuteCommand(ctx, serverName, upgradeDaemonPath+" help", nil)
	if err == nil && strings.Contains(out, "\n  restart ") {
		return upgradeRestartViaDaemon
	}

	return upgradeRestartLegacy
}

// upgradeRestartContext bounds one restart: the wait for deploys plus room
// for the reply.
func upgradeRestartContext(wait upgradeIdleWait) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), wait.limit+upgradeRemoteTimeout)
}

// upgradeRestartViaDaemon has the new binary's client ask the running daemon
// to restart once no deploy holds a lock: the same wait its own auto-update
// makes. The daemon refuses if a deploy outlasts its wait.
func upgradeRestartViaDaemon(
	log *shared.Logger, srv upgradeDaemonServer, serverName string, wait upgradeIdleWait,
) error {
	ctx, cancel := upgradeRestartContext(wait)
	defer cancel()

	_, err := srv.ExecuteCommand(ctx, serverName, "sudo "+upgradeDaemonPath+" restart", os.Stdout)
	if err != nil {
		log.Error("%s did not restart: %v. %s", serverName, err, upgradeNotRestartedHint)

		return exitWith(1)
	}

	return nil
}

// upgradeRestartLegacy restarts a daemon too old to wait for deploys itself:
// it watches the server until no deploy command is running, then restarts
// with systemctl.
func upgradeRestartLegacy(
	log *shared.Logger, srv upgradeDaemonServer, serverName string, wait upgradeIdleWait,
) error {
	ctx, cancel := upgradeRestartContext(wait)
	defer cancel()

	err := upgradeWaitForIdle(ctx, srv, serverName, wait)
	if err != nil {
		log.Error("%s: %v. %s", serverName, err, upgradeNotRestartedHint)

		return exitWith(1)
	}

	_, err = srv.ExecuteCommand(ctx, serverName, upgradeLegacyRestartCmd, os.Stdout)
	if err != nil {
		log.Warn("Restart command returned an error (it might still have worked if pkill succeeded): %v", err)
	}

	return nil
}

// upgradeWaitForIdle polls the server until no nextdeployd deploy, rollback,
// destroy, stop or secrets command is running, or wait.limit passes. Each of
// those runs as a `nextdeployd <command>` client process for its whole length.
func upgradeWaitForIdle(ctx context.Context, srv upgradeDaemonServer, serverName string, wait upgradeIdleWait) error {
	deadline := time.Now().Add(wait.limit)

	for {
		out, err := srv.ExecuteCommand(ctx, serverName, upgradeBusyProbeCmd, nil)
		if err != nil {
			return fmt.Errorf("could not check for running deploys: %w", err)
		}

		if strings.TrimSpace(out) == "" {
			return nil
		}

		if !time.Now().Before(deadline) {
			return fmt.Errorf("%w after %s, so the daemon was not restarted", errUpgradeDeployRunning, wait.limit)
		}

		fmt.Println("⏳ A deploy is running; waiting for it to finish before the restart...")
		time.Sleep(wait.interval)
	}
}

// upgradeCheckVersion runs `nextdeployd version` on the server and checks it
// reports tag (with or without the leading "v").
func upgradeCheckVersion(ctx context.Context, srv upgradeDaemonServer, serverName, tag string) error {
	out, err := srv.ExecuteCommand(ctx, serverName, "/usr/local/bin/nextdeployd version", nil)
	if err != nil {
		return fmt.Errorf("nextdeployd version: %w", err)
	}

	want := strings.TrimPrefix(tag, "v")
	for field := range strings.FieldsSeq(out) {
		if strings.TrimPrefix(field, "v") == want {
			return nil
		}
	}

	return fmt.Errorf("%w: want %s, got %q", errDaemonVersionMismatch, tag, strings.TrimSpace(out))
}

// upgradeCheckRunning polls until a nextdeployd process runs and none still
// runs a replaced (deleted) binary, for up to upgradeRunningCheckLimit (or
// wait.limit, if shorter). A restart may finish just after it was asked for.
func upgradeCheckRunning(ctx context.Context, srv upgradeDaemonServer, serverName string, wait upgradeIdleWait) error {
	deadline := time.Now().Add(min(wait.limit, upgradeRunningCheckLimit))

	for {
		out, err := srv.ExecuteCommand(ctx, serverName, upgradeRunningExeCmd, nil)
		if err != nil {
			return fmt.Errorf("could not check the running daemon: %w", err)
		}

		running := strings.TrimSpace(out)

		stale := strings.Contains(running, "(deleted)")
		if running != "" && !stale {
			return nil
		}

		if !time.Now().Before(deadline) {
			if stale {
				return errDaemonStillOld
			}

			return errDaemonNotRunning
		}

		time.Sleep(wait.interval)
	}
}

// upgradeRemoveTempDir deletes the local download dir. A failure only leaves
// files in the OS temp dir, so it is logged at debug level and not fatal.
func upgradeRemoveTempDir(log *shared.Logger, tmpDir string) {
	err := os.RemoveAll(tmpDir)
	if err != nil {
		log.Debug("Failed to remove temp dir %s: %v", tmpDir, err)
	}
}

// upgradeCloseSSH closes the SSH connection once the upgrade is done. The
// work has finished by then, so a close failure is only logged at debug level.
func upgradeCloseSSH(log *shared.Logger, srv interface{ CloseSSHConnection() error }) {
	err := srv.CloseSSHConnection()
	if err != nil {
		log.Debug("Failed to close SSH connection: %v", err)
	}
}
