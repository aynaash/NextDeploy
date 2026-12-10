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
		Long: `Fetch the latest daemon release, upload it to your server, and perform a zero-downtime restart.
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
	install func(log *shared.Logger, newBin, tag, target string) error
}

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

// upgradeDownloadAndInstall downloads the latest daemon once and installs it
// on each target in turn, stopping at the first failure.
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

	newBin, err := upgradeFetchDaemonWith(log, tmpDir, latest.TagName, steps.fetch)
	if err != nil {
		return err
	}

	for done, target := range targets {
		err = steps.install(log, newBin, latest.TagName, target)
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

// upgradeDaemonFetchers are the release download and extract steps. Real runs
// use shared/updater; tests pass fakes so no network is needed.
type upgradeDaemonFetchers struct {
	download func(version, binaryName, destPath string, opts *updater.UpdateOptions) error
	extract  func(archivePath, binaryName, destPath string) error
}

// upgradeFetchDaemonWith downloads the release archive for tag into tmpDir
// with fetch and extracts the daemon binary from it. It returns the binary's
// local path.
func upgradeFetchDaemonWith(log *shared.Logger, tmpDir, tag string, fetch upgradeDaemonFetchers) (string, error) {
	// VPS targets are linux/amd64. The name must match checksums.txt exactly
	// (lowercase "linux"), or the integrity check finds no entry and skips.
	binaryBase := "nextdeployd"
	archiveName := updater.ReleaseArchiveName(tag, binaryBase, "linux", "amd64")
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

// upgradeInstallDaemon uploads newBin to the target server, moves it into
// place and restarts the daemon, then reports the upgrade to tag.
func upgradeInstallDaemon(log *shared.Logger, newBin, tag, target string) error {
	// Connect to the chosen server only; the others are never dialed.
	srv, err := server.New(server.WithConfig(), server.WithTarget(target))
	if err != nil {
		log.Error("Failed to initialize server: %v", err)

		return exitWith(1)
	}
	defer upgradeCloseSSH(log, srv)

	return upgradeInstallOn(log, srv, newBin, tag)
}

// upgradeDaemonServer is the part of *server.ServerStruct the daemon install
// uses once connected. Tests pass a fake.
type upgradeDaemonServer interface {
	Target() (string, error)
	UploadFile(ctx context.Context, serverName, localPath, remotePath string) error
	ExecuteCommand(ctx context.Context, serverName, command string, stream io.Writer) (string, error)
}

// upgradeInstallOn uploads newBin over an open connection, moves it into
// place and restarts the daemon, then reports the upgrade to tag.
func upgradeInstallOn(log *shared.Logger, srv upgradeDaemonServer, newBin, tag string) error {
	deploymentServer, err := srv.Target()
	if err != nil {
		log.Error("Failed to get deployment server: %v", err)

		return exitWith(1)
	}

	ctx, cancel := context.WithTimeout(context.Background(), upgradeRemoteTimeout)
	defer cancel()

	fmt.Printf("📤 Uploading to %s...\n", deploymentServer)

	remoteTmpPath := "/tmp/nextdeployd"

	err = srv.UploadFile(ctx, deploymentServer, newBin, remoteTmpPath)
	if err != nil {
		log.Error("Upload failed: %v", err)

		return exitWith(1)
	}

	fmt.Println("⚙️  Installing and restarting daemon...")
	// Move to /usr/local/bin, chmod, and restart.
	// We'll try to find if it's running via systemd or just pkill.
	installCmd := fmt.Sprintf(
		"sudo mv %s /usr/local/bin/nextdeployd && "+
			"sudo chmod +x /usr/local/bin/nextdeployd && "+
			"(sudo systemctl restart nextdeployd || (sudo pkill -f nextdeployd; sudo /usr/local/bin/nextdeployd))",
		remoteTmpPath,
	)

	_, err = srv.ExecuteCommand(ctx, deploymentServer, installCmd, os.Stdout)
	if err != nil {
		log.Warn("Installation command returned an error (it might still have worked if pkill succeeded): %v", err)
	}

	// It used to print "successfully upgraded" here whatever happened. Ask
	// the installed binary instead.
	err = upgradeCheckVersion(ctx, srv, deploymentServer, tag)
	if err != nil {
		log.Error("Upgrade of %s did not take: %v", deploymentServer, err)

		return exitWith(1)
	}

	fmt.Printf("\n✨ Remote daemon on %s successfully upgraded to %s!\n", deploymentServer, tag)
	fmt.Println("──────────────────────────────────────────────────")
	fmt.Println("You can now use all latest features of NextDeploy.")

	return nil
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
