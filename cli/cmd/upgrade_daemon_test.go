package cmd

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aynaash/nextdeploy/v2/shared/updater"
)

var (
	errUpgradeTestNoServer = errors.New("no deployment server")
	errUpgradeTestUpload   = errors.New("scp failed")
	errUpgradeTestInstall  = errors.New("systemctl failed")
	errUpgradeTestClose    = errors.New("close failed")
	errUpgradeTestDownload = errors.New("404 not found")
	errUpgradeTestExtract  = errors.New("not a tarball")
)

// upgradeTestFetchers records what the fetch steps were asked for (fields
// joined with "|") and fails them with the given errors.
func upgradeTestFetchers(calls *[]string, downloadErr, extractErr error) upgradeDaemonFetchers {
	return upgradeDaemonFetchers{
		download: func(version, binaryName, destPath string, opts *updater.UpdateOptions) error {
			if opts == nil {
				return errUpgradeTestDownload
			}

			*calls = append(*calls, strings.Join([]string{"download", version, binaryName, filepath.Base(destPath)}, "|"))

			return downloadErr
		},
		extract: func(archivePath, binaryName, destPath string) error {
			*calls = append(*calls,
				strings.Join([]string{"extract", filepath.Base(archivePath), binaryName, filepath.Base(destPath)}, "|"))

			return extractErr
		},
	}
}

func TestUpgradeFetchDaemonWith(t *testing.T) {
	tests := []struct {
		name        string
		downloadErr error
		extractErr  error
		wantCalls   int
		wantLogs    string
	}{
		{name: "ok", downloadErr: nil, extractErr: nil, wantCalls: 2, wantLogs: ""},
		{
			name: "download fails", downloadErr: errUpgradeTestDownload, extractErr: nil, wantCalls: 1,
			wantLogs: "Download failed or did not verify: 404 not found",
		},
		{
			name: "extract fails", downloadErr: nil, extractErr: errUpgradeTestExtract, wantCalls: 2,
			wantLogs: "Extraction failed: not a tarball",
		},
	}

	for _, tcase := range tests {
		t.Run(tcase.name, func(t *testing.T) {
			tmpDir := t.TempDir()

			var (
				calls  []string
				buf    bytes.Buffer
				newBin string
				err    error
			)

			_, _ = rootTestCaptureOutput(t, func() {
				newBin, err = upgradeFetchDaemonWith(rootTestLogger(&buf), tmpDir, "v1.3.0",
					upgradeTestFetchers(&calls, tcase.downloadErr, tcase.extractErr))
			})

			if len(calls) != tcase.wantCalls ||
				calls[0] != "download|v1.3.0|nextdeployd_1.3.0_linux_amd64.tar.gz|nextdeployd_1.3.0_linux_amd64.tar.gz" {
				t.Errorf("calls = %q", calls)
			}

			if tcase.wantLogs != "" {
				if rootTestExitCode(err) != 1 || newBin != "" || !strings.Contains(buf.String(), tcase.wantLogs) {
					t.Errorf("err = %v, bin = %q, log = %q", err, newBin, buf.String())
				}

				return
			}

			if err != nil || newBin != filepath.Join(tmpDir, "nextdeployd") {
				t.Errorf("bin = %q, err = %v", newBin, err)
			}

			if calls[1] != "extract|nextdeployd_1.3.0_linux_amd64.tar.gz|nextdeployd|nextdeployd" {
				t.Errorf("extract call = %q", calls[1])
			}
		})
	}
}

// upgradeTestServer is a fake upgradeDaemonServer.
type upgradeTestServer struct {
	nameErr   error
	uploadErr error
	execErr   error
	uploads   []string
	commands  []string
	// version is what `nextdeployd version` prints after the install.
	version string
}

func (s *upgradeTestServer) Target() (string, error) {
	return "production", s.nameErr
}

func (s *upgradeTestServer) UploadFile(_ context.Context, serverName, localPath, remotePath string) error {
	s.uploads = append(s.uploads, serverName+" "+localPath+" -> "+remotePath)

	return s.uploadErr
}

func (s *upgradeTestServer) ExecuteCommand(_ context.Context, serverName, command string, _ io.Writer) (string, error) {
	if strings.HasSuffix(command, "nextdeployd version") {
		return s.version, nil
	}

	s.commands = append(s.commands, serverName+": "+command)

	return "", s.execErr
}

// upgradeTestFakeServer is a fake server whose steps fail with the given
// errors; after the install it reports v1.3.0.
func upgradeTestFakeServer(nameErr, uploadErr, execErr error) *upgradeTestServer {
	return &upgradeTestServer{
		nameErr: nameErr, uploadErr: uploadErr, execErr: execErr, uploads: nil, commands: nil,
		version: "nextdeployd 1.3.0\n",
	}
}

// upgradeTestStaleServer is a fake whose install fails and leaves the old daemon.
func upgradeTestStaleServer() *upgradeTestServer {
	srv := upgradeTestFakeServer(nil, nil, errUpgradeTestInstall)
	srv.version = "nextdeployd 1.2.0\n"

	return srv
}

func TestUpgradeInstallOn(t *testing.T) {
	tests := []struct {
		name         string
		srv          *upgradeTestServer
		wantErr      bool
		wantUploads  int
		wantCommands int
		wantLogs     string
	}{
		{
			name: "ok", srv: upgradeTestFakeServer(nil, nil, nil), wantErr: false,
			wantUploads: 1, wantCommands: 1, wantLogs: "",
		},
		{
			name:    "install error is a warning when the new version runs",
			srv:     upgradeTestFakeServer(nil, nil, errUpgradeTestInstall),
			wantErr: false, wantUploads: 1, wantCommands: 1, wantLogs: "it might still have worked",
		},
		{
			name: "old version still running fails", srv: upgradeTestStaleServer(),
			wantErr: true, wantUploads: 1, wantCommands: 1, wantLogs: "want v1.3.0",
		},
		{
			name: "no server", srv: upgradeTestFakeServer(errUpgradeTestNoServer, nil, nil), wantErr: true,
			wantUploads: 0, wantCommands: 0, wantLogs: "Failed to get deployment server",
		},
		{
			name: "upload fails", srv: upgradeTestFakeServer(nil, errUpgradeTestUpload, nil), wantErr: true,
			wantUploads: 1, wantCommands: 0, wantLogs: "Upload failed",
		},
	}

	for _, tcase := range tests {
		t.Run(tcase.name, func(t *testing.T) {
			var (
				buf bytes.Buffer
				err error
			)

			stdout, _ := rootTestCaptureOutput(t, func() {
				err = upgradeInstallOn(rootTestLogger(&buf), tcase.srv, "/tmp/x/nextdeployd", "v1.3.0")
			})

			if (rootTestExitCode(err) == 1) != tcase.wantErr {
				t.Errorf("err = %v, wantErr %v", err, tcase.wantErr)
			}

			if len(tcase.srv.uploads) != tcase.wantUploads || len(tcase.srv.commands) != tcase.wantCommands {
				t.Errorf("uploads = %q, commands = %q", tcase.srv.uploads, tcase.srv.commands)
			}

			if tcase.wantCommands > 0 && !strings.Contains(tcase.srv.commands[0],
				"sudo mv /tmp/nextdeployd /usr/local/bin/nextdeployd") {
				t.Errorf("install command = %q", tcase.srv.commands[0])
			}

			if !tcase.wantErr && !strings.Contains(stdout, "successfully upgraded to v1.3.0") {
				t.Errorf("stdout = %q", stdout)
			}

			if !strings.Contains(buf.String(), tcase.wantLogs) {
				t.Errorf("log missing %q: %q", tcase.wantLogs, buf.String())
			}
		})
	}
}

func TestRunUpgradeDaemonStopsBeforeNetwork(t *testing.T) {
	tests := []struct {
		name     string
		yaml     string
		wantCode int
		wantLogs string
	}{
		{name: "no config", yaml: "", wantCode: 1, wantLogs: "Failed to load config"},
		{name: "serverless", yaml: ciTestCloudflareYAML, wantCode: -1, wantLogs: "only used for VPS deployments"},
		{name: "no servers", yaml: "target_type: vps\napp:\n  name: shop\n", wantCode: 1, wantLogs: "No servers"},
		{
			name: "invalid server", yaml: "target_type: vps\napp:\n  name: shop\nservers:\n  - name: prod\n",
			wantCode: 1, wantLogs: "",
		},
	}

	for _, tcase := range tests {
		t.Run(tcase.name, func(t *testing.T) {
			rootTestProject(t, tcase.yaml)

			cmd := newUpgradeDaemonCmd()
			cmd.SetArgs(nil)

			var err error

			stdout, logs := rootTestCaptureOutput(t, func() { err = cmd.Execute() })
			if got := rootTestExitCode(err); got != tcase.wantCode || !strings.Contains(logs, tcase.wantLogs) {
				t.Errorf("exit %d, want %d with %q:\n%s", got, tcase.wantCode, tcase.wantLogs, logs)
			}

			if strings.Contains(stdout, "Checking for latest daemon release") {
				t.Error("the test must stop before the release lookup")
			}
		})
	}
}

func TestUpgradeInstallDaemonNeedsServerConfig(t *testing.T) {
	rootTestProject(t, "")

	var buf bytes.Buffer

	err := upgradeInstallDaemon(rootTestLogger(&buf), "nextdeployd", "v1.3.0", "")
	if rootTestExitCode(err) != 1 || !strings.Contains(buf.String(), "Failed to initialize server") {
		t.Errorf("err = %v, log = %q", err, buf.String())
	}
}

// upgradeTestCloser is a CloseSSHConnection fake.
type upgradeTestCloser struct{ err error }

func (c upgradeTestCloser) CloseSSHConnection() error { return c.err }

func TestUpgradeCleanupHelpers(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer

	log := rootTestLogger(&buf)

	upgradeCloseSSH(log, upgradeTestCloser{err: nil})
	upgradeCloseSSH(log, upgradeTestCloser{err: errUpgradeTestClose})

	if !strings.Contains(buf.String(), "Failed to close SSH connection: close failed") {
		t.Errorf("log = %q", buf.String())
	}

	tmpDir := filepath.Join(t.TempDir(), "download")

	err := os.MkdirAll(tmpDir, 0o750)
	if err != nil {
		t.Fatal(err)
	}

	upgradeRemoveTempDir(log, tmpDir)

	_, err = os.Stat(tmpDir)
	if !os.IsNotExist(err) {
		t.Errorf("temp dir still exists: %v", err)
	}
}
