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
	"time"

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
				newBin, err = upgradeFetchDaemonWith(rootTestLogger(&buf), tmpDir, "v1.3.0", "amd64",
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
	// machine is what `uname -m` prints; unameErr fails it.
	machine  string
	unameErr error
	// help is what the installed `nextdeployd help` prints.
	help string
	// busyChecks is how many pgrep probes report a running deploy.
	busyChecks int
	probeErr   error
	probes     int
	// restartErr fails the restart commands; execErr fails the others.
	restartErr error
	// running is what the running-daemon probe prints: the executable of
	// each nextdeployd process.
	running string
}

func (s *upgradeTestServer) Target() (string, error) {
	return "production", s.nameErr
}

func (s *upgradeTestServer) UploadFile(_ context.Context, serverName, localPath, remotePath string) error {
	s.uploads = append(s.uploads, serverName+" "+localPath+" -> "+remotePath)

	return s.uploadErr
}

func (s *upgradeTestServer) ExecuteCommand(_ context.Context, serverName, command string, _ io.Writer) (string, error) {
	switch {
	case strings.HasSuffix(command, "nextdeployd version"):
		return s.version, nil
	case command == upgradeRunningExeCmd:
		return s.running, nil
	case command == "uname -m":
		return s.machine, s.unameErr
	case strings.HasSuffix(command, "nextdeployd help"):
		return s.help, nil
	case command == upgradeBusyProbeCmd:
		s.probes++
		if s.probes <= s.busyChecks {
			return "4242 /usr/local/bin/nextdeployd ship --tarball=/opt/nextdeploy/uploads/a.tgz\n", s.probeErr
		}

		return "", s.probeErr
	}

	s.commands = append(s.commands, serverName+": "+command)

	if strings.Contains(command, " restart") {
		return "", s.restartErr
	}

	return "", s.execErr
}

// upgradeTestFakeServer is an x86_64 fake server running an old daemon (no
// `restart` in its help) whose steps fail with the given errors; after the
// install it reports v1.3.0.
func upgradeTestFakeServer(nameErr, uploadErr, execErr error) *upgradeTestServer {
	return &upgradeTestServer{
		nameErr: nameErr, uploadErr: uploadErr, execErr: execErr, uploads: nil, commands: nil,
		version: "nextdeployd 1.3.0\n", machine: "x86_64\n", unameErr: nil,
		help:       "Available commands:\n  stop --appName=<name>     Stop an application\n",
		busyChecks: 0, probeErr: nil, probes: 0, restartErr: nil,
		running: upgradeDaemonPath + "\n",
	}
}

// upgradeTestNoDaemonServer is a fake where no daemon runs after the restart.
func upgradeTestNoDaemonServer() *upgradeTestServer {
	srv := upgradeTestFakeServer(nil, nil, nil)
	srv.running = ""

	return srv
}

// upgradeTestUnrestartedServer is a fake whose restart failed: the binary on
// disk is new but the running daemon still runs the replaced (deleted) one.
func upgradeTestUnrestartedServer() *upgradeTestServer {
	srv := upgradeTestFakeServer(nil, nil, nil)
	srv.restartErr = errUpgradeTestInstall
	srv.running = upgradeDaemonPath + " (deleted)\n"

	return srv
}

// upgradeTestStaleServer is a fake whose install works but leaves the old daemon.
func upgradeTestStaleServer() *upgradeTestServer {
	srv := upgradeTestFakeServer(nil, nil, nil)
	srv.version = "nextdeployd 1.2.0\n"

	return srv
}

// upgradeTestIdleServer is a fake whose installed daemon has `restart`,
// which fails with restartErr.
func upgradeTestIdleServer(restartErr error) *upgradeTestServer {
	srv := upgradeTestFakeServer(nil, nil, nil)
	srv.restartErr = restartErr
	srv.help += "  restart                   Restart the daemon once no deploy is running\n"

	return srv
}

// upgradeTestBinaries records the archs asked for and returns a fixed path,
// or err.
func upgradeTestBinaries(asked *[]string, err error) upgradeBinaries {
	return func(goarch string) (string, error) {
		*asked = append(*asked, goarch)

		if err != nil {
			return "", err
		}

		return "/tmp/x/" + goarch + "/nextdeployd", nil
	}
}

// upgradeTestFastWait polls without sleeping and gives up at once.
func upgradeTestFastWait() upgradeIdleWait {
	return upgradeIdleWait{interval: time.Millisecond, limit: 50 * time.Millisecond}
}

func TestUpgradeInstallOn(t *testing.T) {
	tests := []struct {
		name         string
		srv          *upgradeTestServer
		wantErr      bool
		wantUploads  int
		wantCommands []string
		wantLogs     string
	}{
		{
			name: "old daemon: idle, then systemctl restart", srv: upgradeTestFakeServer(nil, nil, nil),
			wantErr: false, wantUploads: 1,
			wantCommands: []string{"sudo mv /tmp/nextdeployd /usr/local/bin/nextdeployd", "sudo systemctl restart"},
			wantLogs:     "",
		},
		{
			name: "new daemon restarts itself once idle", srv: upgradeTestIdleServer(nil),
			wantErr: false, wantUploads: 1,
			wantCommands: []string{"sudo mv", "sudo /usr/local/bin/nextdeployd restart"}, wantLogs: "",
		},
		{
			name: "new daemon refuses while a deploy runs", srv: upgradeTestIdleServer(errUpgradeTestInstall),
			wantErr: true, wantUploads: 1, wantCommands: []string{"sudo mv", "nextdeployd restart"},
			wantLogs: "the old daemon is still running",
		},
		{
			name: "moving the binary into place fails", srv: upgradeTestFakeServer(nil, nil, errUpgradeTestInstall),
			wantErr: true, wantUploads: 1, wantCommands: []string{"sudo mv"},
			wantLogs: "Installing the binary failed",
		},
		{
			name: "old version still running fails", srv: upgradeTestStaleServer(),
			wantErr: true, wantUploads: 1, wantCommands: []string{"sudo mv", "sudo systemctl restart"},
			wantLogs: "want v1.3.0",
		},
		{
			name: "restart failed, old daemon still running", srv: upgradeTestUnrestartedServer(),
			wantErr: true, wantUploads: 1, wantCommands: []string{"sudo mv", "sudo systemctl restart"},
			wantLogs: "still running the replaced binary",
		},
		{
			name: "no daemon running after the restart", srv: upgradeTestNoDaemonServer(),
			wantErr: true, wantUploads: 1, wantCommands: []string{"sudo mv", "sudo systemctl restart"},
			wantLogs: "no nextdeployd process is running",
		},
		{
			name: "no server", srv: upgradeTestFakeServer(errUpgradeTestNoServer, nil, nil), wantErr: true,
			wantUploads: 0, wantCommands: nil, wantLogs: "Failed to get deployment server",
		},
		{
			name: "upload fails", srv: upgradeTestFakeServer(nil, errUpgradeTestUpload, nil), wantErr: true,
			wantUploads: 1, wantCommands: nil, wantLogs: "Upload failed",
		},
	}

	for _, tcase := range tests {
		t.Run(tcase.name, func(t *testing.T) {
			var (
				buf   bytes.Buffer
				asked []string
				err   error
			)

			stdout, _ := rootTestCaptureOutput(t, func() {
				err = upgradeInstallOn(rootTestLogger(&buf), tcase.srv, upgradeTestBinaries(&asked, nil), "v1.3.0",
					upgradeTestFastWait())
			})

			if (rootTestExitCode(err) == 1) != tcase.wantErr {
				t.Errorf("err = %v, wantErr %v", err, tcase.wantErr)
			}

			if len(tcase.srv.uploads) != tcase.wantUploads || len(tcase.srv.commands) < len(tcase.wantCommands) {
				t.Fatalf("uploads = %q, commands = %q", tcase.srv.uploads, tcase.srv.commands)
			}

			for i, want := range tcase.wantCommands {
				if !strings.Contains(tcase.srv.commands[i], want) {
					t.Errorf("command %d = %q, want %q", i, tcase.srv.commands[i], want)
				}
			}

			if tcase.wantUploads > 0 && !strings.Contains(tcase.srv.uploads[0], "/tmp/x/amd64/nextdeployd") {
				t.Errorf("uploaded %q, want the amd64 binary", tcase.srv.uploads[0])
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

// TestUpgradeInstallOnPicksTheServersArch: an arm64 server gets the arm64
// daemon; an unknown arch, or no answer, stops before any upload.
func TestUpgradeInstallOnPicksTheServersArch(t *testing.T) {
	tests := []struct {
		name      string
		machine   string
		unameErr  error
		binErr    error
		wantArch  []string
		wantLogs  string
		wantError bool
	}{
		{
			name: "aarch64", machine: "aarch64\n", unameErr: nil, binErr: nil,
			wantArch: []string{"arm64"}, wantLogs: "", wantError: false,
		},
		{
			name: "arm64", machine: "arm64", unameErr: nil, binErr: nil,
			wantArch: []string{"arm64"}, wantLogs: "", wantError: false,
		},
		{
			name: "amd64", machine: "amd64", unameErr: nil, binErr: nil,
			wantArch: []string{"amd64"}, wantLogs: "", wantError: false,
		},
		{
			name: "riscv64", machine: "riscv64\n", unameErr: nil, binErr: nil, wantArch: nil, wantError: true,
			wantLogs: `unsupported server architecture: the server reports "riscv64"`,
		},
		{
			name: "uname fails", machine: "", unameErr: errUpgradeTestInstall, binErr: nil, wantArch: nil,
			wantError: true, wantLogs: "Could not read the architecture of production (uname -m)",
		},
		{
			name: "download fails", machine: "x86_64", unameErr: nil, binErr: errUpgradeTestDownload,
			wantArch: []string{"amd64"}, wantLogs: "", wantError: true,
		},
	}

	for _, tcase := range tests {
		t.Run(tcase.name, func(t *testing.T) {
			srv := upgradeTestFakeServer(nil, nil, nil)
			srv.machine = tcase.machine
			srv.unameErr = tcase.unameErr

			var (
				buf   bytes.Buffer
				asked []string
				err   error
			)

			rootTestCaptureOutput(t, func() {
				err = upgradeInstallOn(rootTestLogger(&buf), srv, upgradeTestBinaries(&asked, tcase.binErr), "v1.3.0",
					upgradeTestFastWait())
			})

			if (err != nil) != tcase.wantError || strings.Join(asked, ",") != strings.Join(tcase.wantArch, ",") {
				t.Errorf("err = %v, asked = %q", err, asked)
			}

			if tcase.wantError && len(srv.uploads) != 0 {
				t.Errorf("uploaded after a failure: %q", srv.uploads)
			}

			if !strings.Contains(buf.String(), tcase.wantLogs) {
				t.Errorf("log missing %q: %q", tcase.wantLogs, buf.String())
			}
		})
	}
}

// TestUpgradeRestartWaitsForRunningDeploy: on a daemon too old to wait
// itself, the restart waits until no deploy command runs, and gives up
// (restarting nothing) if one outlasts the wait.
func TestUpgradeRestartWaitsForRunningDeploy(t *testing.T) {
	srv := upgradeTestFakeServer(nil, nil, nil)
	srv.busyChecks = 2

	var (
		buf bytes.Buffer
		err error
	)

	wait := upgradeIdleWait{interval: time.Millisecond, limit: time.Minute}

	stdout, _ := rootTestCaptureOutput(t, func() {
		err = upgradeRestartLegacy(rootTestLogger(&buf), srv, "production", wait)
	})

	if err != nil || srv.probes != 3 || len(srv.commands) != 1 ||
		!strings.Contains(srv.commands[0], "sudo systemctl restart nextdeployd") {
		t.Errorf("err %v, probes %d, commands %q", err, srv.probes, srv.commands)
	}

	if !strings.Contains(stdout, "A deploy is running; waiting") {
		t.Errorf("stdout = %q", stdout)
	}

	// Still busy at the deadline: no restart.
	srv = upgradeTestFakeServer(nil, nil, nil)
	srv.busyChecks = 1 << 20

	rootTestCaptureOutput(t, func() {
		err = upgradeRestartLegacy(rootTestLogger(&buf), srv, "production", upgradeTestFastWait())
	})

	if rootTestExitCode(err) != 1 || len(srv.commands) != 0 ||
		!strings.Contains(buf.String(), "a deploy is still running after 50ms, so the daemon was not restarted") ||
		!strings.Contains(buf.String(), "run `nextdeploy upgrade-daemon` again") {
		t.Errorf("err %v, commands %q, logs %q", err, srv.commands, buf.String())
	}

	// The probe itself fails: no restart either.
	srv = upgradeTestFakeServer(nil, nil, nil)
	srv.probeErr = errUpgradeTestInstall

	buf.Reset()
	rootTestCaptureOutput(t, func() {
		err = upgradeRestartLegacy(rootTestLogger(&buf), srv, "production", upgradeTestFastWait())
	})

	if rootTestExitCode(err) != 1 || len(srv.commands) != 0 ||
		!strings.Contains(buf.String(), "could not check for running deploys") {
		t.Errorf("err %v, commands %q, logs %q", err, srv.commands, buf.String())
	}

	// The restart command errors: a warning, the version check decides.
	srv = upgradeTestFakeServer(nil, nil, nil)
	srv.restartErr = errUpgradeTestInstall

	buf.Reset()
	rootTestCaptureOutput(t, func() {
		err = upgradeRestartLegacy(rootTestLogger(&buf), srv, "production", upgradeTestFastWait())
	})

	if err != nil || !strings.Contains(buf.String(), "it might still have worked") {
		t.Errorf("err %v, logs %q", err, buf.String())
	}
}

// TestUpgradeCachedBinariesFetchOncePerArch, and a download dir that cannot be
// made stops before any download.
func TestUpgradeCachedBinariesFetchOncePerArch(t *testing.T) {
	tmpDir := t.TempDir()

	var (
		calls []string
		buf   bytes.Buffer
	)

	binaries := upgradeCachedBinaries(rootTestLogger(&buf), tmpDir, "v1.3.0", upgradeTestFetchers(&calls, nil, nil))

	rootTestCaptureOutput(t, func() {
		for _, goarch := range []string{"amd64", "arm64", "amd64"} {
			newBin, err := binaries(goarch)
			if err != nil || newBin != filepath.Join(tmpDir, goarch, "nextdeployd") {
				t.Errorf("%s: bin %q, err %v", goarch, newBin, err)
			}
		}
	})

	if len(calls) != 4 {
		t.Errorf("calls = %q, want one download and extract per arch", calls)
	}

	// A file where the arch dir should go.
	blocked := filepath.Join(t.TempDir(), "file")

	err := os.WriteFile(blocked, nil, 0o600)
	if err != nil {
		t.Fatal(err)
	}

	calls = nil
	binaries = upgradeCachedBinaries(rootTestLogger(&buf), blocked, "v1.3.0", upgradeTestFetchers(&calls, nil, nil))

	_, err = binaries("amd64")
	if rootTestExitCode(err) != 1 || len(calls) != 0 || !strings.Contains(buf.String(), "Failed to create") {
		t.Errorf("err %v, calls %q, logs %q", err, calls, buf.String())
	}

	// A failed fetch is not cached as a success.
	binaries = upgradeCachedBinaries(rootTestLogger(&buf), tmpDir, "v1.3.0",
		upgradeTestFetchers(&calls, errUpgradeTestDownload, nil))

	rootTestCaptureOutput(t, func() { _, err = binaries("arm64") })

	if rootTestExitCode(err) != 1 {
		t.Errorf("err = %v", err)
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

	var asked []string

	err := upgradeInstallDaemon(rootTestLogger(&buf), upgradeTestBinaries(&asked, nil), "v1.3.0", "")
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

func TestUpgradeDefaultIdleWaitMatchesTheDaemon(t *testing.T) {
	t.Parallel()

	wait := upgradeDefaultIdleWait()
	if wait.interval != upgradeIdlePollInterval || wait.limit != upgradeIdleWaitLimit {
		t.Fatalf("wait = %+v, want interval %v and limit %v", wait, upgradeIdlePollInterval, upgradeIdleWaitLimit)
	}

	if wait.interval <= 0 || wait.limit < wait.interval {
		t.Fatalf("wait = %+v: the poll must be positive and shorter than the limit", wait)
	}
}
