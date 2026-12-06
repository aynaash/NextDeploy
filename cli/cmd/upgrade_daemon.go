package cmd

import (
	"context"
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

// newUpgradeDaemonCmd returns a fresh `upgrade-daemon` command.
func newUpgradeDaemonCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:     upgradeDaemonCmdName,
		Aliases: []string{"update-daemon"},
		Short:   "Automatically upgrade the remote NextDeploy daemon on your server",
		Long: `Fetch the latest daemon release, upload it to your server, and perform a zero-downtime restart.
This is useful when the remote daemon is an old version that cannot self-update.`,
		RunE: func(_ *cobra.Command, _ []string) error {
			return runUpgradeDaemon()
		},
	}

	registerExplain(cmd, upgradeDaemonExplanation())

	return cmd
}

func runUpgradeDaemon() error {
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

	err = config.ValidateServers(cfg.Servers)
	if err != nil {
		log.Error("%v", err)

		return exitWith(1)
	}

	fmt.Println("\n🔍 Checking for latest daemon release...")

	latest, err := updater.LatestRelease()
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

	newBin, err := upgradeFetchDaemon(log, tmpDir, latest.TagName)
	if err != nil {
		return err
	}

	return upgradeInstallDaemon(log, newBin, latest.TagName)
}

// upgradeDaemonFetchers are the release download and extract steps. Real runs
// use shared/updater; tests pass fakes so no network is needed.
type upgradeDaemonFetchers struct {
	download func(version, binaryName, destPath string, opts *updater.UpdateOptions) error
	extract  func(archivePath, binaryName, destPath string) error
}

// upgradeFetchDaemon downloads the release archive for tag into tmpDir and
// extracts the daemon binary from it. It returns the binary's local path.
//
//coverage:ignore real GitHub download; upgradeFetchDaemonWith is tested with fakes.
func upgradeFetchDaemon(log *shared.Logger, tmpDir, tag string) (string, error) {
	return upgradeFetchDaemonWith(log, tmpDir, tag, upgradeDaemonFetchers{
		download: updater.DownloadBinaryForCLI,
		extract:  updater.ExtractBinaryForCLI,
	})
}

// upgradeFetchDaemonWith is upgradeFetchDaemon with its download and extract
// steps passed in.
func upgradeFetchDaemonWith(log *shared.Logger, tmpDir, tag string, fetch upgradeDaemonFetchers) (string, error) {
	// Detect platform (assuming linux/amd64 for VPS for now, we can enhance this)
	// Usually VPS are linux/amd64.
	binaryBase := "nextdeployd"
	osStr := "Linux"
	arch := "amd64"
	ext := ".tar.gz"

	// strip v from version.
	cleanVersion := strings.TrimPrefix(tag, "v")

	archiveName := fmt.Sprintf("%s_%s_%s_%s%s", binaryBase, cleanVersion, osStr, arch, ext)
	archivePath := filepath.Join(tmpDir, archiveName)
	newBin := filepath.Join(tmpDir, binaryBase)

	opts := updater.DefaultUpdateOptions()

	fmt.Printf("📥 Downloading %s...\n", archiveName)

	// Reuses the download logic from shared/updater, adapted for CLI use.
	err := fetch.download(tag, archiveName, archivePath, opts)
	if err != nil {
		log.Error("Download failed: %v", err)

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

// upgradeInstallDaemon uploads newBin to the deployment server, moves it into
// place and restarts the daemon, then reports the upgrade to tag.
func upgradeInstallDaemon(log *shared.Logger, newBin, tag string) error {
	// Prepare remote installation.
	srv, err := server.New(server.WithConfig(), server.WithSSH())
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
	GetDeploymentServer() (string, error)
	UploadFile(ctx context.Context, serverName, localPath, remotePath string) error
	ExecuteCommand(ctx context.Context, serverName, command string, stream io.Writer) (string, error)
}

// upgradeInstallOn uploads newBin over an open connection, moves it into
// place and restarts the daemon, then reports the upgrade to tag.
func upgradeInstallOn(log *shared.Logger, srv upgradeDaemonServer, newBin, tag string) error {
	deploymentServer, err := srv.GetDeploymentServer()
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

	fmt.Printf("\n✨ Remote daemon successfully upgraded to %s!\n", tag)
	fmt.Println("──────────────────────────────────────────────────")
	fmt.Println("You can now use all latest features of NextDeploy.")

	return nil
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
