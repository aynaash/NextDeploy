package daemon

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aynaash/nextdeploy/v2/shared/config"
	"github.com/aynaash/nextdeploy/v2/shared/nextcore"
)

// Every sandbox handler works in its own temp tree. None of these tests may
// reload the host's Caddy. Rollback runs
// `caddy validate` on the main Caddyfile and only then `systemctl reload
// caddy`; the sandbox's main Caddyfile does not exist, so validation always
// fails first. requireNoReload asserts that before every rollback.

// testApp is the app every activation test deploys.
const testApp = "demo"

var (
	errUpToDate      = errors.New("daemon is up to date")
	errDownload      = errors.New("download failed")
	errBadDirective  = errors.New("validate: bad directive")
	errRenameFailed  = errors.New("rename failed")
	errNotTCPAddress = errors.New("listener address is not TCP")
)

// sandbox holds a handler whose paths and managers all live in a temp tree.
type sandbox struct {
	root string
	ch   *CommandHandler
}

// sandboxPaths puts every daemon directory under root.
func sandboxPaths(root string) *daemonPaths {
	return &daemonPaths{
		apps:          filepath.Join(root, "apps"),
		uploads:       filepath.Join(root, "uploads"),
		workTmp:       filepath.Join(root, "tmp"),
		containerLogs: filepath.Join(root, "containers"),
	}
}

// newSandbox points every path the handler touches at a fresh temp tree.
func newSandbox(t *testing.T) *sandbox {
	t.Helper()

	// Resolve symlinks (macOS: /var -> /private/var) so paths compare as they
	// would on a Linux server.
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	paths := sandboxPaths(root)

	for _, dir := range []string{paths.apps, paths.uploads, filepath.Join(root, "caddy"), filepath.Join(root, "systemd")} {
		mustMkdir(t, dir)
	}

	sidecars := newSidecarManagerAt(paths.apps)
	sidecars.SetLogger(log.New(new(synchronizedBuffer), "", 0))
	t.Cleanup(sidecars.Shutdown)

	handler := new(CommandHandler)
	handler.paths = paths
	handler.caddyManager = &CaddyManager{
		configDir: filepath.Join(root, "caddy"), mainCaddyfile: filepath.Join(root, "Caddyfile"), tlsDir: "", dnsTokenDir: "", lookupCaddyGID: nil,
		lockPath: testCaddyLockPath(t), superseded: newSupersededRegistry(), lockHeld: false, onLockTaken: nil,
	}
	handler.processManager = new(ProcessManager)
	handler.processManager.systemdDir = filepath.Join(root, "systemd")
	handler.sidecarManager = sidecars
	handler.stateManager = NewStateManager(filepath.Join(root, "state", "state.json"))
	handler.deployLocks = newAppLocker()
	handler.secretsDir = filepath.Join(root, "secrets")

	return &sandbox{root: root, ch: handler}
}

// brokenCaddy makes every Caddy fragment commit fail, whether or not the
// caddy binary is installed: validation fails without it, and the final
// write fails because the config directory does not exist.
func (sbx *sandbox) brokenCaddy() {
	sbx.ch.caddyManager.configDir = filepath.Join(sbx.root, "no-such-caddy-dir")
}

// newRelease creates a release directory for testApp with a .next dist dir
// and, when meta is non-nil, its metadata.json.
func (sbx *sandbox) newRelease(t *testing.T, id string, meta *nextcore.NextCorePayload) string {
	t.Helper()

	dir := filepath.Join(sbx.ch.paths.apps, testApp, "releases", id)
	mustMkdir(t, filepath.Join(dir, ".next"))

	if meta == nil {
		return dir
	}

	data, err := json.Marshal(meta)
	if err != nil {
		t.Fatal(err)
	}

	mustWrite(t, filepath.Join(dir, nextdeployDir, "metadata.json"), string(data))

	return dir
}

// linkCurrent points the app's `current` symlink at releaseDir.
func linkCurrent(t *testing.T, releaseDir string) {
	t.Helper()

	err := os.Symlink(releaseDir, filepath.Join(filepath.Dir(filepath.Dir(releaseDir)), "current"))
	if err != nil {
		t.Fatal(err)
	}
}

// requireNoReload fails the test unless rollback is sure to stop at
// `caddy validate`, before it could run `systemctl reload caddy`.
func requireNoReload(t *testing.T, sbx *sandbox) {
	t.Helper()

	if exists(sbx.ch.caddyManager.mainCaddyfile) {
		t.Fatalf("%s exists: rollback could reach systemctl reload caddy", sbx.ch.caddyManager.mainCaddyfile)
	}
}

// activation returns a releaseActivation for testApp's release at releaseDir,
// in the state newActivation leaves a first deploy in.
func (sbx *sandbox) activation(releaseDir string) *releaseActivation {
	appDir := filepath.Join(sbx.ch.paths.apps, testApp)

	ctx := new(ReleaseContext)
	ctx.AppName = testApp
	ctx.Domain = "example.com"
	ctx.ReleaseDir = releaseDir
	ctx.ReleaseID = filepath.Base(releaseDir)
	ctx.OutputMode = "standalone"
	ctx.DistDir = ".next"

	act := new(releaseActivation)
	act.ch = sbx.ch
	act.ctx = ctx
	act.currentSymlink = filepath.Join(appDir, "current")
	act.portFilePath = filepath.Join(appDir, "port")

	return act
}

func (sbx *sandbox) sidecarRunning(releaseDir string) bool {
	release, err := filepath.Abs(releaseDir)
	if err != nil {
		return false
	}

	sbx.ch.sidecarManager.mu.Lock()
	defer sbx.ch.sidecarManager.mu.Unlock()

	_, running := sbx.ch.sidecarManager.instances[sidecarInstanceKey(testApp, release)]

	return running
}

func mustMkdir(t *testing.T, dir string) {
	t.Helper()

	err := os.MkdirAll(dir, 0o750)
	if err != nil {
		t.Fatal(err)
	}
}

func mustWrite(t *testing.T, path, content string) {
	t.Helper()

	mustMkdir(t, filepath.Dir(path))

	err := os.WriteFile(path, []byte(content), 0o600)
	if err != nil {
		t.Fatal(err)
	}
}

func readString(t *testing.T, path string) string {
	t.Helper()

	data, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		t.Fatal(err)
	}

	return string(data)
}

func exists(path string) bool {
	_, err := os.Lstat(path)

	return err == nil
}

// listen opens a TCP listener on a free local port.
func listen(t *testing.T) (listener net.Listener, port int) {
	t.Helper()

	var listenConfig net.ListenConfig

	listener, err := listenConfig.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	addr, isTCP := listener.Addr().(*net.TCPAddr)
	if !isTCP {
		t.Fatal(errNotTCPAddress)
	}

	return listener, addr.Port
}

// freePort returns a TCP port that was free a moment ago.
func freePort(t *testing.T) int {
	t.Helper()

	listener, port := listen(t)

	err := listener.Close()
	if err != nil {
		t.Fatal(err)
	}

	return port
}

func enabledSidecarMeta() *nextcore.NextCorePayload {
	meta := sidecarTestMeta(".next")
	meta.OutputMode = nextcore.OutputModeStandalone
	meta.Domain = "example.com"

	return meta
}

func TestReadRestoredNodePort(t *testing.T) {
	tests := []struct {
		name        string
		releasePort string // "" means no file.
		appPort     string // "" means no file.
		want        int
		wantErr     string
	}{
		{name: "release port wins", releasePort: "4100\n", appPort: "3000", want: 4100, wantErr: ""},
		{name: "falls back to app port from older daemons", releasePort: "", appPort: " 3000\n", want: 3000, wantErr: ""},
		{name: "neither file", releasePort: "", appPort: "", want: 0, wantErr: "read Node.js port"},
		{name: "not a number", releasePort: "abc", appPort: "", want: 0, wantErr: "invalid Node.js port"},
		{name: "zero", releasePort: "0", appPort: "", want: 0, wantErr: "invalid Node.js port"},
		{name: "above 65535", releasePort: "70000", appPort: "", want: 0, wantErr: "invalid Node.js port"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			appDir := t.TempDir()
			releaseDir := filepath.Join(appDir, "releases", "r1")
			mustMkdir(t, releaseDir)

			if test.releasePort != "" {
				mustWrite(t, filepath.Join(releaseDir, nextdeployDir, "node.port"), test.releasePort)
			}

			if test.appPort != "" {
				mustWrite(t, filepath.Join(appDir, "port"), test.appPort)
			}

			got, err := readRestoredNodePort(appDir, releaseDir)
			if test.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), test.wantErr) {
					t.Fatalf("err = %v, want %q", err, test.wantErr)
				}

				return
			}

			if err != nil || got != test.want {
				t.Fatalf("got %d, %v; want %d", got, err, test.want)
			}
		})
	}
}

func TestRestoreAppSidecarSkipsAndRejects(t *testing.T) {
	disabled := enabledSidecarMeta()
	disabled.GoSidecar.Enabled = false

	export := enabledSidecarMeta()
	export.OutputMode = nextcore.OutputModeExport

	tests := []struct {
		name    string
		setup   func(t *testing.T, sbx *sandbox)
		wantErr string // "" means (false, nil).
	}{
		{
			name:    "no active release",
			setup:   func(t *testing.T, _ *sandbox) { t.Helper() },
			wantErr: "",
		},
		{
			name: "current points outside releases",
			setup: func(t *testing.T, sbx *sandbox) {
				t.Helper()
				mustMkdir(t, filepath.Join(sbx.ch.paths.apps, testApp))

				err := os.Symlink(t.TempDir(), filepath.Join(sbx.ch.paths.apps, testApp, "current"))
				if err != nil {
					t.Fatal(err)
				}
			},
			wantErr: "outside releases directory",
		},
		{
			name: "no metadata",
			setup: func(t *testing.T, sbx *sandbox) {
				t.Helper()
				linkCurrent(t, sbx.newRelease(t, "r1", nil))
			},
			wantErr: "read active release metadata",
		},
		{
			name: "sidecar disabled",
			setup: func(t *testing.T, sbx *sandbox) {
				t.Helper()
				linkCurrent(t, sbx.newRelease(t, "r1", disabled))
			},
			wantErr: "",
		},
		{
			name: "export mode has no sidecar",
			setup: func(t *testing.T, sbx *sandbox) {
				t.Helper()
				linkCurrent(t, sbx.newRelease(t, "r1", export))
			},
			wantErr: "",
		},
		{
			name: "no saved Node.js port",
			setup: func(t *testing.T, sbx *sandbox) {
				t.Helper()
				linkCurrent(t, sbx.newRelease(t, "r1", enabledSidecarMeta()))
			},
			wantErr: "read Node.js port",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			sbx := newSandbox(t)
			test.setup(t, sbx)

			changed, err := sbx.ch.restoreAppSidecar(testApp)
			if changed {
				t.Error("changed = true, want false")
			}

			if test.wantErr == "" {
				if err != nil {
					t.Fatalf("err = %v, want nil", err)
				}

				return
			}

			if err == nil || !strings.Contains(err.Error(), test.wantErr) {
				t.Fatalf("err = %v, want %q", err, test.wantErr)
			}
		})
	}
}

func TestRestoreAppSidecarStopsSidecarWhenCaddyFails(t *testing.T) {
	sbx := newSandbox(t)
	sbx.brokenCaddy()

	releaseDir := sbx.newRelease(t, "r1", enabledSidecarMeta())
	mustWrite(t, filepath.Join(releaseDir, nextdeployDir, "node.port"), strconv.Itoa(freePort(t)))
	linkCurrent(t, releaseDir)

	changed, err := sbx.ch.restoreAppSidecar(testApp)
	if changed || err == nil || !strings.Contains(err.Error(), "configure Caddy") {
		t.Fatalf("got changed=%v err=%v; want a Caddy error", changed, err)
	}

	// The sidecar was started, its Caddy config failed, and the Node-only
	// fallback failed too: the sidecar must not be left running.
	if sbx.sidecarRunning(releaseDir) {
		t.Error("sidecar left running after Caddy could not be configured")
	}
}

func TestRestoreAppSidecarConfiguresCaddy(t *testing.T) {
	_, err := exec.LookPath("caddy")
	if err != nil {
		t.Skip("caddy binary not available; the fragment cannot be validated")
	}

	sbx := newSandbox(t)
	releaseDir := sbx.newRelease(t, "r1", enabledSidecarMeta())
	mustWrite(t, filepath.Join(releaseDir, nextdeployDir, "node.port"), strconv.Itoa(freePort(t)))
	linkCurrent(t, releaseDir)

	changed, err := sbx.ch.restoreAppSidecar(testApp)
	if !changed || err != nil {
		t.Fatalf("got changed=%v err=%v; want true, nil", changed, err)
	}

	if !sbx.sidecarRunning(releaseDir) {
		t.Error("sidecar not running after restore")
	}

	if !exists(filepath.Join(sbx.ch.caddyManager.configDir, testApp+".caddy")) {
		t.Error("Caddy fragment not written")
	}
}

// A handler not built by NewCommandHandler has no updater and skips the check.
func TestSelfUpdateInBackgroundWithoutUpdater(t *testing.T) {
	t.Parallel()

	select {
	case <-new(CommandHandler).selfUpdateInBackground():
	case <-time.After(time.Second):
		t.Fatal("check without an updater did not finish at once")
	}
}

func TestSelfUpdateInBackground(t *testing.T) {
	tests := []struct {
		name        string
		installed   bool
		err         error
		wantLog     bool
		wantRestart bool
	}{
		{name: "update installed restarts", installed: true, err: nil, wantLog: false, wantRestart: true},
		{name: "nothing to install", installed: false, err: nil, wantLog: false, wantRestart: false},
		{
			name: "already up to date is not a warning", installed: false, err: errUpToDate, wantLog: false,
			wantRestart: false,
		},
		{name: "real failure is logged", installed: false, err: errDownload, wantLog: true, wantRestart: false},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("INVOCATION_ID", "0123456789abcdef")

			var gotVersion string

			restarts := 0
			handler := new(CommandHandler)
			handler.deployLocks = newAppLocker()
			handler.restartUnit = func(context.Context) error {
				restarts++

				return nil
			}
			handler.selfUpdate = func(version string) (bool, error) {
				gotVersion = version

				return test.installed, test.err
			}

			logs := new(synchronizedBuffer)

			log.SetOutput(logs)
			t.Cleanup(func() { log.SetOutput(os.Stderr) })

			<-handler.selfUpdateInBackground()

			if gotVersion == "" {
				t.Error("updater not called with the daemon version")
			}

			if logged := strings.Contains(logs.String(), "auto-update check failed"); logged != test.wantLog {
				t.Errorf("warning logged = %v, want %v (log: %q)", logged, test.wantLog, logs.String())
			}

			if (restarts == 1) != test.wantRestart || restarts > 1 {
				t.Errorf("restarts = %d, want restart %v", restarts, test.wantRestart)
			}
		})
	}
}

// TestUpdateRestartWaitsForRunningDeploy: the update used to restart the
// daemon the moment it was installed, killing the ship that triggered it
// (or any deploy the hourly check overlapped) halfway through activation.
// The restart now refuses new operations, waits until no deploy holds a
// lock, and only then restarts.
func TestUpdateRestartWaitsForRunningDeploy(t *testing.T) {
	t.Setenv("INVOCATION_ID", "0123456789abcdef")
	log.SetOutput(new(synchronizedBuffer))
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	restarted := make(chan struct{}, 1)
	handler := new(CommandHandler)
	handler.deployLocks = newAppLocker()
	handler.selfUpdate = func(string) (bool, error) { return true, nil }
	handler.restartUnit = func(context.Context) error {
		restarted <- struct{}{}

		return nil
	}

	release, acquired := handler.deployLocks.tryAcquire(testApp)
	if !acquired {
		t.Fatal("could not take the deploy lock")
	}

	done := handler.selfUpdateInBackground()

	select {
	case <-restarted:
		t.Fatal("the daemon restarted while a deploy held its lock")
	case <-time.After(200 * time.Millisecond):
	}

	// New operations are refused while it waits, so a busy host cannot
	// hold the restart off forever.
	if releaseOther, otherAcquired := handler.deployLocks.tryAcquire("other"); otherAcquired {
		releaseOther()
		t.Fatal("a deploy started while the update was waiting to restart")
	}

	release()

	select {
	case <-restarted:
	case <-time.After(5 * time.Second):
		t.Fatal("the restart never ran once the deploys finished")
	}

	<-done

	_, acquired = handler.deployLocks.tryAcquire(testApp)
	if acquired {
		t.Fatal("a deploy started after the restart was queued; systemd would kill it")
	}

	if got := handler.deployLocks.refusal(testApp); got != daemonRestartingMessage {
		t.Errorf("refusal = %q, want the restarting message", got)
	}
}

func TestUpdateRestartFailureReopensDeploys(t *testing.T) {
	t.Setenv("INVOCATION_ID", "0123456789abcdef")

	logs := new(synchronizedBuffer)

	log.SetOutput(logs)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	handler := new(CommandHandler)
	handler.deployLocks = newAppLocker()
	handler.selfUpdate = func(string) (bool, error) { return true, nil }
	handler.restartUnit = func(context.Context) error { return errRenameFailed }

	<-handler.selfUpdateInBackground()

	release, acquired := handler.deployLocks.tryAcquire(testApp)
	if !acquired {
		t.Fatal("deploys stay refused after a restart that was never queued")
	}

	release()

	if !strings.Contains(logs.String(), "sudo systemctl restart "+daemonUnitName) {
		t.Errorf("no manual restart hint: %q", logs.String())
	}

	if got := handler.deployLocks.refusal(testApp); got != appOperationBusyMessage(testApp) {
		t.Errorf("refusal = %q, want the busy message", got)
	}
}

// Outside systemd there is no unit to restart; the update waits for the
// next start, and deploys are never refused.
func TestUpdateOutsideSystemdDoesNotRestart(t *testing.T) {
	t.Setenv("INVOCATION_ID", "")

	logs := new(synchronizedBuffer)

	log.SetOutput(logs)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	handler := new(CommandHandler)
	handler.selfUpdate = func(string) (bool, error) { return true, nil }
	handler.restartUnit = func(context.Context) error {
		t.Error("restarted a daemon systemd does not run")

		return nil
	}

	handler.updateDaemon("[auto-update]")

	if !strings.Contains(logs.String(), "not running under systemd") {
		t.Errorf("log = %q", logs.String())
	}
}

func TestInstallReleaseMovesTree(t *testing.T) {
	root := t.TempDir()
	tmpDir := filepath.Join(root, "unpack-1")
	mustWrite(t, filepath.Join(tmpDir, "server.js"), "ok")

	releaseDir := filepath.Join(root, "releases", "r1")
	mustMkdir(t, filepath.Dir(releaseDir))

	err := installRelease(tmpDir, releaseDir)
	if err != nil {
		t.Fatal(err)
	}

	if got := readString(t, filepath.Join(releaseDir, "server.js")); got != "ok" {
		t.Errorf("release content = %q", got)
	}

	if exists(tmpDir) {
		t.Error("unpack dir still exists after the move")
	}
}

func TestInstallReleaseReportsMoveFailure(t *testing.T) {
	root := t.TempDir()
	tmpDir := filepath.Join(root, "unpack-1")
	mustMkdir(t, tmpDir)

	err := installRelease(tmpDir, filepath.Join(root, "missing-parent", "r1"))
	if err == nil || !strings.Contains(err.Error(), "failed to move release") {
		t.Fatalf("err = %v, want a move failure", err)
	}

	if !exists(tmpDir) {
		t.Error("unpack dir removed although nothing was installed")
	}
}

func writeTarGz(t *testing.T, path string, files map[string]string) {
	t.Helper()

	var buf bytes.Buffer

	gzipWriter := gzip.NewWriter(&buf)
	tarWriter := tar.NewWriter(gzipWriter)

	for name, body := range files {
		var header tar.Header

		header.Name = name
		header.Mode = 0o600
		header.Size = int64(len(body))
		header.Typeflag = tar.TypeReg

		err := tarWriter.WriteHeader(&header)
		if err != nil {
			t.Fatal(err)
		}

		_, err = tarWriter.Write([]byte(body))
		if err != nil {
			t.Fatal(err)
		}
	}

	err := tarWriter.Close()
	if err != nil {
		t.Fatal(err)
	}

	err = gzipWriter.Close()
	if err != nil {
		t.Fatal(err)
	}

	mustWrite(t, path, buf.String())
}

func TestUnpackUploadRejectsBadPaths(t *testing.T) {
	sbx := newSandbox(t)

	tests := []struct {
		name    string
		args    map[string]any
		wantErr string
	}{
		{name: "missing", args: map[string]any{}, wantErr: "missing 'tarball'"},
		{name: "outside uploads", args: map[string]any{"tarball": "/etc/passwd"}, wantErr: "within uploads directory"},
		{
			name:    "sibling dir sharing the prefix",
			args:    map[string]any{"tarball": sbx.ch.paths.uploads + "-other/app.tar.gz"},
			wantErr: "within uploads directory",
		},
		{
			name:    "climbs out with ..",
			args:    map[string]any{"tarball": sbx.ch.paths.uploads + "/../secrets/app.json"},
			wantErr: "within uploads directory",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, _, err := sbx.ch.unpackUpload(test.args)
			if err == nil || !strings.Contains(err.Error(), test.wantErr) {
				t.Fatalf("err = %v, want %q", err, test.wantErr)
			}
		})
	}

	if exists(sbx.ch.paths.workTmp) {
		t.Error("work dir created for a rejected upload")
	}
}

func TestUnpackUploadExtracts(t *testing.T) {
	sbx := newSandbox(t)

	tarball := filepath.Join(sbx.ch.paths.uploads, "demo-1.tar.gz")
	writeTarGz(t, tarball, map[string]string{"server.js": "hello"})

	gotPath, tmpDir, err := sbx.ch.unpackUpload(map[string]any{"tarball": tarball})
	if err != nil {
		t.Fatal(err)
	}

	if gotPath != tarball {
		t.Errorf("tarball path = %q, want %q", gotPath, tarball)
	}

	if filepath.Dir(tmpDir) != sbx.ch.paths.workTmp {
		t.Errorf("extracted to %q, want a dir under %q", tmpDir, sbx.ch.paths.workTmp)
	}

	if got := readString(t, filepath.Join(tmpDir, "server.js")); got != "hello" {
		t.Errorf("extracted content = %q", got)
	}
}

func TestUnpackUploadCleansUpFailedExtraction(t *testing.T) {
	sbx := newSandbox(t)

	tarball := filepath.Join(sbx.ch.paths.uploads, "demo-1.tar.gz")
	mustWrite(t, tarball, "not a tarball")

	_, _, err := sbx.ch.unpackUpload(map[string]any{"tarball": tarball})
	if err == nil || !strings.Contains(err.Error(), "extraction failed") {
		t.Fatalf("err = %v, want an extraction failure", err)
	}

	left, err := os.ReadDir(sbx.ch.paths.workTmp)
	if err != nil {
		t.Fatal(err)
	}

	if len(left) != 0 {
		t.Errorf("failed extraction left %d dir(s) in the work dir", len(left))
	}
}

func newContext() *ReleaseContext {
	ctx := new(ReleaseContext)
	ctx.AppName = testApp

	return ctx
}

func TestNewActivationFirstDeployReservesPort(t *testing.T) {
	sbx := newSandbox(t)

	act, err := sbx.ch.newActivation(newContext())
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(act.freePortReservation)

	if act.hadCurrent || act.hadPortFile || act.previousPort != 0 {
		t.Errorf("first deploy recorded prior state: %+v", act)
	}

	if act.port == 0 || act.releasePort == nil {
		t.Fatalf("no port reserved: port=%d", act.port)
	}

	if isPortAvailable(act.port) {
		t.Error("reserved port is not held while the reservation is open")
	}

	// The new port is saved, so a restart mid-deploy keeps it.
	if got := NewStateManager(sbx.ch.stateManager.path).GetPort(testApp); got != act.port {
		t.Errorf("saved port = %d, want %d", got, act.port)
	}
}

func TestNewActivationRecordsLiveRelease(t *testing.T) {
	sbx := newSandbox(t)
	previous := sbx.newRelease(t, "r1", nil)
	linkCurrent(t, previous)
	mustWrite(t, filepath.Join(sbx.ch.paths.apps, testApp, "port"), "3000\n")

	port := freePort(t)
	sbx.ch.stateManager.SetPort(testApp, port)

	act, err := sbx.ch.newActivation(newContext())
	if err != nil {
		t.Fatal(err)
	}

	if !act.hadCurrent || act.previousTarget != previous {
		t.Errorf("previous target = %q (had=%v), want %q", act.previousTarget, act.hadCurrent, previous)
	}

	if !act.hadPortFile || string(act.previousPortFile) != "3000\n" {
		t.Errorf("previous port file = %q (had=%v)", act.previousPortFile, act.hadPortFile)
	}

	// The app's previous port is free, so it is reused without a reservation.
	if act.port != port || act.releasePort != nil {
		t.Errorf("port = %d (reservation=%v), want reuse of %d", act.port, act.releasePort != nil, port)
	}
}

func TestNewActivationMovesOffBusyPort(t *testing.T) {
	sbx := newSandbox(t)

	busy, busyPort := listen(t)
	t.Cleanup(func() {
		closeErr := busy.Close()
		if closeErr != nil {
			t.Error(closeErr)
		}
	})

	sbx.ch.stateManager.SetPort(testApp, busyPort)

	act, err := sbx.ch.newActivation(newContext())
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(act.freePortReservation)

	if act.port == busyPort || act.previousPort != busyPort {
		t.Errorf("port = %d previous = %d; want a new port and previous %d", act.port, act.previousPort, busyPort)
	}
}

func TestNewActivationFailsOnUnreadablePortFile(t *testing.T) {
	sbx := newSandbox(t)
	// A directory where the port file belongs cannot be read as a file.
	mustMkdir(t, filepath.Join(sbx.ch.paths.apps, testApp, "port"))

	_, err := sbx.ch.newActivation(newContext())
	if err == nil || !strings.Contains(err.Error(), "current app port file") {
		t.Fatalf("err = %v, want a port file error", err)
	}
}

func TestFreePortReservationRunsOnce(t *testing.T) {
	calls := 0
	act := new(releaseActivation)
	act.releasePort = func() error {
		calls++

		return nil
	}

	act.freePortReservation()
	act.freePortReservation()

	if calls != 1 || act.releasePort != nil {
		t.Errorf("release called %d times (cleared=%v), want once", calls, act.releasePort == nil)
	}

	new(releaseActivation).freePortReservation() // No reservation: no panic.
}

func TestStartCandidateStopsOnBadSecrets(t *testing.T) {
	sbx := newSandbox(t)
	mustWrite(t, filepath.Join(sbx.ch.secretsDir, testApp+".json"), "{not json")

	act := sbx.activation(sbx.newRelease(t, "r1", nil))

	err := act.startCandidate()
	if err == nil || !strings.Contains(err.Error(), "render secrets env file") {
		t.Fatalf("err = %v, want a secrets error", err)
	}

	if act.serviceGenerated {
		t.Error("service generated although secrets failed")
	}
}

func TestStartCandidateStopsOnBadServiceConfig(t *testing.T) {
	injected := new(config.ResourceLimits)
	injected.MemoryMax = "1G\nUser=root"

	tests := []struct {
		name   string
		mutate func(ctx *ReleaseContext)
	}{
		{name: "unknown output mode", mutate: func(ctx *ReleaseContext) { ctx.OutputMode = "bogus" }},
		{
			name:   "resource limit that could inject unit directives",
			mutate: func(ctx *ReleaseContext) { ctx.Resources = injected },
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			sbx := newSandbox(t)
			act := sbx.activation(sbx.newRelease(t, "r1", nil))
			test.mutate(act.ctx)

			err := act.startCandidate()
			if err == nil || !strings.Contains(err.Error(), "generate service file") {
				t.Fatalf("err = %v, want a service file error", err)
			}

			units, err := os.ReadDir(sbx.ch.processManager.systemdDir)
			if err != nil {
				t.Fatal(err)
			}

			if len(units) != 0 {
				t.Errorf("%d unit file(s) written for a rejected config", len(units))
			}
		})
	}
}

// Export mode has no systemd unit, so startCandidate goes straight to the
// health check without running systemctl.
func TestStartCandidateWritesSecretsAndWaitsForHealth(t *testing.T) {
	sbx := newSandbox(t)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(server.Close)

	releaseDir := sbx.newRelease(t, "r1", nil)
	act := sbx.activation(releaseDir)
	act.ctx.OutputMode = "export"
	act.ctx.DopplerToken = "dp.st.test"
	act.port = testHTTPPort(t, server)

	released := false
	act.releasePort = func() error {
		released = true

		return nil
	}

	err := act.startCandidate()
	if err != nil {
		t.Fatal(err)
	}

	if act.serviceGenerated {
		t.Error("export mode generated a systemd unit")
	}

	if !released || act.releasePort != nil {
		t.Error("port reservation not closed after the candidate was healthy")
	}

	if env := readString(t, act.ch.renderedEnvPath(act.ctx.AppName, filepath.Base(releaseDir))); !strings.Contains(env, "DOPPLER_TOKEN=") {
		t.Errorf("env file missing the Doppler token:\n%s", env)
	}
}

func TestPrepareCandidatePersistsPortAndStatic(t *testing.T) {
	sbx := newSandbox(t)
	releaseDir := sbx.newRelease(t, "r1", nil)
	mustWrite(t, filepath.Join(releaseDir, ".next", "static", "chunks", "app.js"), "js")

	act := sbx.activation(releaseDir)
	act.port = 4123

	err := act.prepareCandidate()
	if err != nil {
		t.Fatal(err)
	}

	if got := readString(t, filepath.Join(releaseDir, nextdeployDir, "node.port")); got != "4123\n" {
		t.Errorf("node.port = %q", got)
	}

	shared := filepath.Join(sbx.ch.paths.apps, testApp, "shared_static", "chunks", "app.js")
	if got := readString(t, shared); got != "js" {
		t.Errorf("shared static = %q", got)
	}

	if act.sidecarStarted {
		t.Error("sidecar started without metadata enabling it")
	}
}

func TestPrepareCandidateFailsWhenReleaseIsNotADirectory(t *testing.T) {
	sbx := newSandbox(t)
	releaseFile := filepath.Join(sbx.root, "release-file")
	mustWrite(t, releaseFile, "")

	err := sbx.activation(releaseFile).prepareCandidate()
	if err == nil || !strings.Contains(err.Error(), "failed to persist candidate release port: open release") {
		t.Fatalf("err = %v, want a state directory error", err)
	}
}

func TestStartSidecar(t *testing.T) {
	disabled := enabledSidecarMeta()
	disabled.GoSidecar.Enabled = false

	tests := []struct {
		name        string
		meta        *nextcore.NextCorePayload
		outputMode  string
		nodePort    int
		wantStarted bool
	}{
		{name: "no metadata", meta: nil, outputMode: "standalone", nodePort: 3000, wantStarted: false},
		{name: "disabled", meta: disabled, outputMode: "standalone", nodePort: 3000, wantStarted: false},
		{name: "export mode", meta: enabledSidecarMeta(), outputMode: "export", nodePort: 3000, wantStarted: false},
		{
			name:        "fails to start, Node.js serves alone",
			meta:        enabledSidecarMeta(),
			outputMode:  "standalone",
			nodePort:    0,
			wantStarted: false,
		},
		{name: "enabled", meta: enabledSidecarMeta(), outputMode: "standalone", nodePort: 3000, wantStarted: true},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			sbx := newSandbox(t)
			releaseDir := sbx.newRelease(t, "r1", nil)

			act := sbx.activation(releaseDir)
			act.ctx.Metadata = test.meta
			act.ctx.OutputMode = test.outputMode
			act.port = test.nodePort

			act.startSidecar(filepath.Join(sbx.ch.paths.apps, testApp, "shared_static"))

			if act.sidecarStarted != test.wantStarted || (act.sidecarPort > 0) != test.wantStarted {
				t.Fatalf("started=%v port=%d, want started=%v", act.sidecarStarted, act.sidecarPort, test.wantStarted)
			}

			if sbx.sidecarRunning(releaseDir) != test.wantStarted {
				t.Error("sidecar manager disagrees with the activation record")
			}
		})
	}
}

// TestSwitchTrafficStopsBeforeReload covers only the steps before
// `caddy validate` and `systemctl reload caddy`: past that point
// switchTraffic reloads the host's Caddy.
func TestSwitchTrafficStopsBeforeReload(t *testing.T) {
	tests := []struct {
		name    string
		setup   func(t *testing.T, sbx *sandbox)
		wantErr string
	}{
		{
			name: "main Caddyfile cannot be written",
			setup: func(t *testing.T, sbx *sandbox) {
				t.Helper()

				sbx.ch.caddyManager.mainCaddyfile = filepath.Join(sbx.root, "missing", "Caddyfile")
			},
			wantErr: "update main Caddyfile",
		},
		{
			name: "existing fragment cannot be read",
			setup: func(t *testing.T, sbx *sandbox) {
				t.Helper()
				mustMkdir(t, filepath.Join(sbx.ch.caddyManager.configDir, testApp+".caddy"))
			},
			wantErr: "snapshot existing Caddy config",
		},
		{
			name: "new fragment is rejected",
			setup: func(t *testing.T, sbx *sandbox) {
				t.Helper()
				sbx.brokenCaddy()
			},
			wantErr: "configure Caddy",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			sbx := newSandbox(t)
			previous := sbx.newRelease(t, "r0", nil)
			linkCurrent(t, previous)

			act := sbx.activation(sbx.newRelease(t, "r1", nil))
			act.port = 4000

			test.setup(t, sbx)

			err := act.switchTraffic()
			if err == nil || !strings.Contains(err.Error(), test.wantErr) {
				t.Fatalf("err = %v, want %q", err, test.wantErr)
			}

			if act.fragmentChanged {
				t.Error("fragmentChanged set although no fragment was committed")
			}

			target, _, err := readSymlinkTarget(act.currentSymlink)
			if err != nil || target != previous {
				t.Errorf("current = %q (%v) before Caddy was ready, want %q", target, err, previous)
			}

			if exists(act.portFilePath) {
				t.Error("port file written before Caddy was ready")
			}
		})
	}
}

func TestAbortCaddy(t *testing.T) {
	tests := []struct {
		name     string
		app      string
		linkErr  error
		want     []string
		wantGone bool
	}{
		{
			name:    "removes the candidate fragment and reports the cause",
			app:     testApp,
			linkErr: nil,
			// Restoring succeeds; re-validating it fails in the sandbox, which
			// is what stops rollback short of reloading Caddy.
			want:     []string{"Caddy validation failed: validate: bad directive", "validate restored fragment"},
			wantGone: true,
		},
		{
			name:     "also reports a failed symlink restore",
			app:      testApp,
			linkErr:  errRenameFailed,
			want:     []string{"; restore current symlink: rename failed"},
			wantGone: true,
		},
		{
			name:     "reports a fragment that could not be restored",
			app:      "../bad",
			linkErr:  errRenameFailed,
			want:     []string{"rollback failed: restore previous fragment", "; restore current symlink: rename failed"},
			wantGone: false,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			sbx := newSandbox(t)
			fragment := filepath.Join(sbx.ch.caddyManager.configDir, testApp+".caddy")
			mustWrite(t, fragment, "example.com {}")

			act := sbx.activation(t.TempDir())
			act.ctx.AppName = test.app
			act.fragmentChanged = true // No previous fragment: restoring removes ours.

			requireNoReload(t, sbx)

			err := act.abortCaddy("Caddy validation failed", errBadDirective, test.linkErr)
			for _, want := range test.want {
				if err == nil || !strings.Contains(err.Error(), want) {
					t.Errorf("err = %v, want it to contain %q", err, want)
				}
			}

			if act.fragmentChanged {
				t.Error("fragmentChanged still set, so undo would restore twice")
			}

			if exists(fragment) == test.wantGone {
				t.Errorf("candidate fragment present = %v, want %v", exists(fragment), !test.wantGone)
			}
		})
	}
}

func TestUndoRestoresPreviousState(t *testing.T) {
	sbx := newSandbox(t)
	releaseDir := sbx.newRelease(t, "r1", nil)
	act := sbx.activation(releaseDir)

	// Steps that had run: a fragment was committed, the sidecar started,
	// the port moved and the port file was rewritten.
	fragment := filepath.Join(sbx.ch.caddyManager.configDir, testApp+".caddy")
	mustWrite(t, fragment, "example.com {}")

	act.fragmentChanged = true

	port, err := sbx.ch.sidecarManager.Upsert(testApp, releaseDir, "", 3000, enabledSidecarMeta())
	if err != nil {
		t.Fatal(err)
	}

	act.sidecarPort, act.sidecarStarted = port, true
	act.previousPort = 3000
	act.previousPortFile, act.hadPortFile = []byte("3000\n"), true

	sbx.ch.stateManager.SetPort(testApp, 4000)

	mustWrite(t, act.portFilePath, "4000\n")

	requireNoReload(t, sbx)
	act.undo()

	if exists(fragment) {
		t.Error("candidate Caddy fragment not removed")
	}

	if sbx.sidecarRunning(releaseDir) {
		t.Error("candidate sidecar still running")
	}

	if got := NewStateManager(sbx.ch.stateManager.path).GetPort(testApp); got != 3000 {
		t.Errorf("saved port = %d, want the previous 3000", got)
	}

	if got := readString(t, act.portFilePath); got != "3000\n" {
		t.Errorf("port file = %q, want the previous content", got)
	}
}

func TestUndoRemovesPortFileOnFirstDeploy(t *testing.T) {
	sbx := newSandbox(t)
	act := sbx.activation(sbx.newRelease(t, "r1", nil))
	mustWrite(t, act.portFilePath, "4000\n")

	act.undo()

	if exists(act.portFilePath) {
		t.Error("port file left behind after a failed first deploy")
	}

	if got := sbx.ch.stateManager.GetPort(testApp); got != 0 {
		t.Errorf("port = %d, want 0 on a failed first deploy", got)
	}
}

func TestSyncSharedStatic(t *testing.T) {
	root := t.TempDir()
	release := filepath.Join(root, "release")
	source := filepath.Join(release, ".next", "static")
	shared := filepath.Join(root, "shared_static")

	err := os.MkdirAll(release, 0o750)
	if err != nil {
		t.Fatal(err)
	}

	// No static dir in the release: nothing to do, nothing created.
	err = syncSharedStatic(release, ".next/static", shared)
	if err != nil || exists(shared) {
		t.Fatalf("missing source: err=%v, shared created=%v", err, exists(shared))
	}

	mustWrite(t, filepath.Join(source, "chunks", "new.js"), "new")
	mustWrite(t, filepath.Join(source, "css", "app.css"), "v2")
	mustWrite(t, filepath.Join(shared, "chunks", "old.js"), "old")
	mustWrite(t, filepath.Join(shared, "css", "app.css"), "v1")

	err = syncSharedStatic(release, ".next/static", shared)
	if err != nil {
		t.Fatal(err)
	}

	for path, want := range map[string]string{
		"chunks/new.js": "new",
		"chunks/old.js": "old", // Clients on the old release still need it.
		"css/app.css":   "v2",  // The newest version wins.
	} {
		if got := readString(t, filepath.Join(shared, path)); got != want {
			t.Errorf("%s = %q, want %q", path, got, want)
		}
	}
}

func TestSyncSharedStaticFailsWhenSharedPathIsAFile(t *testing.T) {
	root := t.TempDir()
	source := filepath.Join(root, "static")
	mustWrite(t, filepath.Join(source, "a.js"), "a")

	blocker := filepath.Join(root, "blocker")
	mustWrite(t, blocker, "")

	err := syncSharedStatic(root, "static", filepath.Join(blocker, "shared_static"))
	if err == nil || !strings.Contains(err.Error(), "shared static directory") {
		t.Fatalf("err = %v, want a directory error", err)
	}
}

// A stat error other than "does not exist" (here ENOTDIR, because a path
// component is a regular file) must fail the sync instead of skipping it.
func TestSyncSharedStaticFailsOnStatError(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	notADir := filepath.Join(root, "release")
	mustWrite(t, notADir, "")

	shared := filepath.Join(root, "shared_static")

	err := syncSharedStatic(notADir, "static", shared)
	if err == nil || !strings.Contains(err.Error(), "open release ") {
		t.Fatalf("err = %v, want a stat error", err)
	}

	if exists(shared) {
		t.Error("shared static dir created despite the stat failure")
	}
}

// A missing or dangling current link means "no active release". Any other
// resolution failure (a symlink loop here) is reported with its cause.
func TestActiveSidecarReleaseLinkErrors(t *testing.T) {
	t.Parallel()

	missing := t.TempDir()

	dir, meta, err := activeSidecarRelease(missing)
	if err != nil || meta != nil || dir != "" {
		t.Errorf("no current link = (%q, %v, %v), want nothing to restore", dir, meta, err)
	}

	dangling := t.TempDir()
	mustSymlink(t, filepath.Join(dangling, "releases", "gone"), filepath.Join(dangling, "current"))

	dir, meta, err = activeSidecarRelease(dangling)
	if err != nil || meta != nil || dir != "" {
		t.Errorf("dangling link = (%q, %v, %v), want nothing to restore", dir, meta, err)
	}

	loop := t.TempDir()
	mustSymlink(t, filepath.Join(loop, "current"), filepath.Join(loop, "current"))

	_, meta, err = activeSidecarRelease(loop)
	if err == nil || meta != nil || !strings.Contains(err.Error(), "resolve active release") {
		t.Errorf("symlink loop: meta=%v err=%v, want a resolve error", meta, err)
	}
}

func mustSymlink(t *testing.T, target, link string) {
	t.Helper()

	err := os.Symlink(target, link)
	if err != nil {
		t.Fatal(err)
	}
}

func TestCopyFileInto(t *testing.T) {
	src := filepath.Join(t.TempDir(), "src.txt")
	mustWrite(t, src, "payload")

	dst := t.TempDir()
	mustMkdir(t, filepath.Join(dst, "sub"))

	root, err := os.OpenRoot(dst)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		closeErr := root.Close()
		if closeErr != nil {
			t.Error(closeErr)
		}
	})

	err = copyFileInto(root, src, filepath.Join("sub", "out.txt"))
	if err != nil {
		t.Fatal(err)
	}

	if got := readString(t, filepath.Join(dst, "sub", "out.txt")); got != "payload" {
		t.Errorf("copied content = %q", got)
	}

	tests := []struct {
		name string
		src  string
		rel  string
	}{
		{name: "missing source", src: filepath.Join(dst, "nope"), rel: "x.txt"},
		{name: "escapes the root", src: src, rel: filepath.Join("..", "escape.txt")},
		{name: "missing parent inside root", src: src, rel: filepath.Join("no-dir", "x.txt")},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			copyErr := copyFileInto(root, test.src, test.rel)
			if copyErr == nil {
				t.Error("copy succeeded, want an error")
			}
		})
	}

	if exists(filepath.Join(filepath.Dir(dst), "escape.txt")) {
		t.Error("copy escaped the root")
	}
}

func TestRetirePreviousRelease(t *testing.T) {
	sbx := newSandbox(t)

	// Seven releases; ids sort in deploy order. The newest is live.
	dirs := make([]string, 0, 7)
	for i := 1; i <= 7; i++ {
		dirs = append(dirs, sbx.newRelease(t, "100"+strconv.Itoa(i)+"-abc", nil))
	}

	previous, current := dirs[5], dirs[6]

	for _, dir := range []string{previous, current} {
		_, err := sbx.ch.sidecarManager.Upsert(testApp, dir, "", 3000, enabledSidecarMeta())
		if err != nil {
			t.Fatal(err)
		}
	}

	// The live unit is the only one on disk, so nothing is removed through
	// systemctl.
	liveUnit := filepath.Join(sbx.ch.processManager.systemdDir, "nextdeploy-demo-r7.service")
	mustWrite(t, liveUnit, "")

	tarball := filepath.Join(sbx.ch.paths.uploads, "demo-7.tar.gz")
	mustWrite(t, tarball, "")

	act := sbx.activation(current)
	act.ctx.TarballPath = tarball
	act.previousTarget = previous
	act.serviceName = filepath.Base(liveUnit)
	act.sidecarStarted = true

	act.retirePreviousRelease()

	if sbx.sidecarRunning(previous) {
		t.Error("previous release's sidecar still running")
	}

	if !sbx.sidecarRunning(current) {
		t.Error("live release's sidecar was stopped")
	}

	left, err := os.ReadDir(filepath.Join(sbx.ch.paths.apps, testApp, "releases"))
	if err != nil {
		t.Fatal(err)
	}

	if len(left) != 5 || left[0].Name() != filepath.Base(dirs[2]) {
		t.Errorf("kept %d releases starting at %v, want the newest 5", len(left), left)
	}

	if exists(tarball) {
		t.Error("uploaded tarball not removed")
	}

	if !exists(liveUnit) {
		t.Error("live unit removed")
	}
}

func TestRetirePreviousReleaseStopsDisabledSidecar(t *testing.T) {
	sbx := newSandbox(t)
	current := sbx.newRelease(t, "r1", nil)

	_, err := sbx.ch.sidecarManager.Upsert(testApp, current, "", 3000, enabledSidecarMeta())
	if err != nil {
		t.Fatal(err)
	}

	// First deploy (no previous release) with the sidecar now turned off:
	// previousTarget, serviceName and sidecarStarted keep their zero values.
	sbx.activation(current).retirePreviousRelease()

	if sbx.sidecarRunning(current) {
		t.Error("sidecar still running although this release disables it")
	}
}

func TestRemoveUploadArtifacts(t *testing.T) {
	sbx := newSandbox(t)

	// The CLI names uploads nextdeploy_<app>_<unix>.tar.gz; a bare name prefix
	// match never saw them, and would also have caught another app's files.
	want := map[string]bool{
		"nextdeploy_demo_1700000000.tar.gz":      false,
		"nextdeploy_demo_1700000001.tar.gz":      false,
		"nextdeploy_demo-two_1700000000.tar.gz":  true,
		"nextdeploy_other_1700000000.tar.gz":     true,
		"demo-notes.txt":                         true,
		"nextdeploy_demo_1700000000.tar.gz.part": true,
	}

	for name := range want {
		mustWrite(t, filepath.Join(sbx.ch.paths.uploads, name), "")
	}

	sbx.ch.removeUploadArtifacts(testApp)

	for name, want := range want {
		if got := exists(filepath.Join(sbx.ch.paths.uploads, name)); got != want {
			t.Errorf("%s present = %v, want %v", name, got, want)
		}
	}

	sbx.ch.paths.uploads = filepath.Join(t.TempDir(), "missing")
	sbx.ch.removeUploadArtifacts(testApp) // No uploads dir: nothing to do, no panic.
}

func TestIsAppUpload(t *testing.T) {
	t.Parallel()

	tests := map[string]bool{
		"nextdeploy_demo_1700000000.tar.gz":                true, // Unix seconds: older CLIs.
		"nextdeploy_demo_1700000000123456789000042.tar.gz": true, // Unix nanoseconds + 6 random digits.
		"nextdeploy_demo-two_1700000000.tar.gz":            false,
		"nextdeploy_demo_.tar.gz":                          false,
		"nextdeploy_demo_17x.tar.gz":                       false,
		"nextdeploy_demo_1700000000.tar":                   false,
		"demo_1700000000.tar.gz":                           false,
	}

	for name, want := range tests {
		if got := isAppUpload(name, testApp); got != want {
			t.Errorf("isAppUpload(%q, %q) = %v, want %v", name, testApp, got, want)
		}
	}
}

// Uploads abandoned by a dead connection are swept on the app's next ship;
// the tarball being shipped, fresh (possibly in-progress) uploads and other
// apps' uploads are left alone.
func TestRemoveStaleUploads(t *testing.T) {
	sbx := newSandbox(t)
	now := time.Now()
	uploads := sbx.ch.paths.uploads

	files := []struct {
		name     string
		age      time.Duration
		wantKept bool
	}{
		{name: "nextdeploy_demo_1700000000.tar.gz", age: 2 * staleUploadAge, wantKept: false},
		{name: "nextdeploy_demo_1700000001.tar.gz", age: staleUploadAge / 2, wantKept: true},
		{name: "nextdeploy_demo_1700000002.tar.gz", age: 2 * staleUploadAge, wantKept: true}, // Being shipped.
		{name: "nextdeploy_other_1700000000.tar.gz", age: 2 * staleUploadAge, wantKept: true},
		{name: "unrelated.tar.gz", age: 2 * staleUploadAge, wantKept: true},
	}

	for _, file := range files {
		path := filepath.Join(uploads, file.name)
		mustWrite(t, path, "")

		modTime := now.Add(-file.age)

		err := os.Chtimes(path, modTime, modTime)
		if err != nil {
			t.Fatal(err)
		}
	}

	sbx.ch.removeStaleUploads(testApp, filepath.Join(uploads, "nextdeploy_demo_1700000002.tar.gz"), now)

	for _, file := range files {
		if got := exists(filepath.Join(uploads, file.name)); got != file.wantKept {
			t.Errorf("%s present = %v, want %v", file.name, got, file.wantKept)
		}
	}

	sbx.ch.paths.uploads = filepath.Join(t.TempDir(), "missing")
	sbx.ch.removeStaleUploads(testApp, "", now) // No uploads dir: nothing to do, no panic.
}

func TestRemoveLogArtifacts(t *testing.T) {
	sbx := newSandbox(t)

	mustWrite(t, filepath.Join(sbx.ch.paths.containerLogs, "demo.log"), "")
	mustWrite(t, filepath.Join(sbx.ch.paths.containerLogs, testApp, "out.log"), "")
	mustWrite(t, filepath.Join(sbx.ch.paths.containerLogs, "other.log"), "")

	sbx.ch.removeLogArtifacts(testApp)

	for name, want := range map[string]bool{"demo.log": false, testApp: false, "other.log": true} {
		if got := exists(filepath.Join(sbx.ch.paths.containerLogs, name)); got != want {
			t.Errorf("%s present = %v, want %v", name, got, want)
		}
	}

	sbx.ch.removeLogArtifacts("never-existed") // Nothing there: no error, no panic.
}
