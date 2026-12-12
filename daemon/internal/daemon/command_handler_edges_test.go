package daemon

import (
	"context"
	"errors"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aynaash/nextdeploy/v2/daemon/internal/wire"
	"github.com/aynaash/nextdeploy/v2/shared/nextcore"
)

var errEdgeReservation = errors.New("reservation already closed")

// restoreSandbox is a sandbox with an active, sidecar-enabled release of
// testApp whose Node.js port is saved with the release.
func restoreSandbox(t *testing.T) (sbx *sandbox, releaseDir string) {
	t.Helper()

	sbx = newSandbox(t)
	releaseDir = sbx.newRelease(t, "r1", enabledSidecarMeta())
	mustWrite(t, filepath.Join(releaseDir, nextdeployDir, "node.port"), strconv.Itoa(freePort(t)))
	linkCurrent(t, releaseDir)

	return sbx, releaseDir
}

func TestRestoreSidecarsReloadsCaddy(t *testing.T) {
	tests := []struct {
		name       string
		reloadExit int
		wantErr    string
	}{
		{name: "reload succeeds", reloadExit: 0, wantErr: ""},
		{name: "reload fails", reloadExit: 1, wantErr: "reload restored sidecar Caddy config"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			installFlowCaddyTools(t, "", test.reloadExit)

			sbx, releaseDir := restoreSandbox(t)

			err := sbx.ch.RestoreSidecars()
			if test.wantErr == "" && err != nil {
				t.Fatalf("RestoreSidecars() = %v", err)
			}

			if test.wantErr != "" && (err == nil || !strings.Contains(err.Error(), test.wantErr)) {
				t.Fatalf("RestoreSidecars() = %v, want %q", err, test.wantErr)
			}

			fragment := readString(t, filepath.Join(sbx.ch.caddyManager.configDir, testApp+".caddy"))
			if !strings.Contains(fragment, "lb_policy first") {
				t.Errorf("restored fragment does not route through the sidecar:\n%s", fragment)
			}

			if !sbx.sidecarRunning(releaseDir) {
				t.Error("sidecar not running after restore")
			}
		})
	}
}

func TestRestoreSidecarsCannotReadAppsDir(t *testing.T) {
	sbx := newSandbox(t)
	sbx.ch.paths.apps = filepath.Join(sbx.root, "apps-file")
	mustWrite(t, sbx.ch.paths.apps, "not a directory")

	err := sbx.ch.RestoreSidecars()
	if err == nil || !strings.Contains(err.Error(), "read apps directory for sidecar restore") {
		t.Fatalf("RestoreSidecars() = %v", err)
	}
}

func TestRestoreSidecarRoutingFallsBackToNode(t *testing.T) {
	installFlowCaddyScript(t, "", 0, flowRejectSidecarRule)

	sbx, releaseDir := restoreSandbox(t)

	changed, err := sbx.ch.restoreAppSidecar(testApp)
	if !changed || err != nil {
		t.Fatalf("restoreAppSidecar() = (%v, %v), want (true, nil)", changed, err)
	}

	fragment := readString(t, filepath.Join(sbx.ch.caddyManager.configDir, testApp+".caddy"))
	if strings.Contains(fragment, "lb_policy first") {
		t.Errorf("fallback fragment still routes through the sidecar:\n%s", fragment)
	}

	if sbx.sidecarRunning(releaseDir) {
		t.Error("the sidecar Caddy rejected was left running")
	}
}

// A persisted sidecar port that another process took while the daemon was
// down must not keep the sidecar off: restore moves it to a fresh port,
// persists that, and points the Caddy fragment at it.
func TestRestoreSidecarsMovesOffTakenPersistedPort(t *testing.T) {
	installFlowCaddyTools(t, "", 0)

	sbx, releaseDir := restoreSandbox(t)

	var logs synchronizedBuffer
	sbx.ch.sidecarManager.SetLogger(log.New(&logs, "", 0))

	taken := occupyLoopbackPort(t)
	portPath := filepath.Join(releaseDir, nextdeployDir, sidecarPortFile)
	mustWrite(t, portPath, strconv.Itoa(taken))

	err := sbx.ch.RestoreSidecars()
	if err != nil {
		t.Fatalf("RestoreSidecars() = %v", err)
	}

	if !sbx.sidecarRunning(releaseDir) {
		t.Fatal("sidecar not running after restore")
	}

	moved, err := readSidecarPortAt(t, portPath)
	if err != nil {
		t.Fatal(err)
	}

	if moved == taken {
		t.Fatalf("persisted port is still the taken port %d", taken)
	}

	want := "[gosidecar] persisted port " + strconv.Itoa(taken) + " for " + testApp +
		" is taken; moved to " + strconv.Itoa(moved)
	if !strings.Contains(logs.String(), want) {
		t.Errorf("log %q does not contain %q", logs.String(), want)
	}

	fragment := readString(t, filepath.Join(sbx.ch.caddyManager.configDir, testApp+".caddy"))
	if !strings.Contains(fragment, "reverse_proxy 127.0.0.1:"+strconv.Itoa(moved)+" ") {
		t.Errorf("fragment does not route through the moved sidecar port %d:\n%s", moved, fragment)
	}

	if strings.Contains(fragment, "127.0.0.1:"+strconv.Itoa(taken)+" ") {
		t.Errorf("fragment still routes to the taken port %d:\n%s", taken, fragment)
	}
}

func TestRestoreSidecarRoutingWithoutSidecar(t *testing.T) {
	installFlowCaddyTools(t, "", 0)

	captured := captureCommandHandlerLog(t)
	sbx := newSandbox(t)
	releaseDir := sbx.newRelease(t, "r1", nil)

	// Port 0 cannot be proxied, so the sidecar refuses to start.
	changed, err := sbx.ch.restoreSidecarRouting(testApp, releaseDir, 0, enabledSidecarMeta())
	if !changed || err != nil {
		t.Fatalf("restoreSidecarRouting() = (%v, %v), want (true, nil)", changed, err)
	}

	if !strings.Contains(captured.String(), "configuring Node.js fallback") {
		t.Errorf("log = %q, want the sidecar failure reported", captured.String())
	}

	if sbx.sidecarRunning(releaseDir) {
		t.Error("sidecar running although it failed to start")
	}
}

func TestNewCommandHandler(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("as root, NewCommandHandler creates /etc/caddy/nextdeploy.d on the host")
	}

	t.Setenv("HOME", t.TempDir())

	cfg := new(wire.DaemonConfig)
	cfg.LogDir = t.TempDir()
	cfg.RateLimitRate = 3

	handler := NewCommandHandler(cfg)
	t.Cleanup(handler.sidecarManager.Shutdown)

	if handler.config != cfg || handler.secretsDir != defaultSecretsDir || handler.selfUpdate == nil {
		t.Errorf("handler = %+v", handler)
	}

	if *handler.dirs() != *defaultDaemonPaths() {
		t.Errorf("dirs = %+v, want the server defaults", *handler.dirs())
	}

	// The test machine's firewall is not locked to Cloudflare by prepare.
	if handler.lockdownWarnings == nil || handler.lockdownWarnings() != nil {
		t.Error("status must check the host for a Cloudflare lockdown")
	}

	if handler.auditLogger.path != filepath.Join(cfg.LogDir, "audit.log") {
		t.Errorf("audit log = %q", handler.auditLogger.path)
	}

	if handler.caddyManager.configDir != defaultCaddyFragmentDir || handler.sidecarManager.appsRoot != defaultAppsDir {
		t.Errorf("caddy dir = %q, sidecar root = %q", handler.caddyManager.configDir, handler.sidecarManager.appsRoot)
	}
}

// restartDaemon starts the test binary itself, which exits at once on the
// unknown flags, and then signals this process like stopDaemon does.
func TestRestartDaemonStartsReplacementThenStops(t *testing.T) {
	interrupts := make(chan os.Signal, 1)
	signal.Notify(interrupts, os.Interrupt)
	t.Cleanup(func() { signal.Stop(interrupts) })

	t.Setenv("INVOCATION_ID", "") // Not under systemd.

	handler := new(CommandHandler)
	handler.config = new(wire.DaemonConfig)

	resp := handler.restartDaemon(nil)
	if !resp.Success || resp.Message != "daemon restarted" {
		t.Fatalf("restartDaemon = %+v", resp)
	}

	select {
	case <-interrupts:
	case <-time.After(5 * time.Second):
		t.Fatal("restartDaemon did not shut the current daemon down")
	}
}

var errTestUnitRestart = errors.New("unit restart refused")

// Under systemd the daemon must not spawn its own replacement: the child
// would share the unit's cgroup and die with it, leaving no daemon. It asks
// systemd to restart the unit instead, and does not stop itself.
func TestRestartDaemonUnderSystemdQueuesUnitRestart(t *testing.T) {
	t.Setenv("INVOCATION_ID", "0123456789abcdef")

	interrupts := make(chan os.Signal, 1)
	signal.Notify(interrupts, os.Interrupt)
	t.Cleanup(func() { signal.Stop(interrupts) })

	for _, testCase := range []struct {
		name        string
		restartErr  error
		wantSuccess bool
		wantMessage string
	}{
		{name: "queued", restartErr: nil, wantSuccess: true, wantMessage: "daemon restart queued with systemd"},
		{
			name: "systemctl fails", restartErr: errTestUnitRestart, wantSuccess: false,
			wantMessage: "failed to queue a restart of nextdeployd.service: unit restart refused",
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			calls := 0

			handler := new(CommandHandler)
			handler.config = new(wire.DaemonConfig)
			handler.restartUnit = func(context.Context) error {
				calls++

				return testCase.restartErr
			}

			resp := handler.restartDaemon(nil)
			if resp.Success != testCase.wantSuccess || resp.Message != testCase.wantMessage {
				t.Fatalf("restartDaemon = %+v, want success=%v %q", resp, testCase.wantSuccess, testCase.wantMessage)
			}

			if calls != 1 {
				t.Errorf("restartUnit calls = %d, want 1", calls)
			}

			select {
			case <-interrupts:
				t.Fatal("the daemon stopped itself; systemd must do the restart")
			case <-time.After(100 * time.Millisecond):
			}
		})
	}
}

func TestSetUpCaddyReportsWriteFailure(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("as root, setUpCaddy would overwrite the host's /etc/caddy/Caddyfile")
	}

	home := t.TempDir()
	t.Setenv("HOME", home)
	writeCommandHandlerFile(t, filepath.Join(home, "app", nextdeployDir, "caddy", "Caddyfile"), ":80 {\n}\n")

	requireFailureContaining(t, new(CommandHandler).setUpCaddy(map[string]any{"setup": true}),
		"failed to write "+setupCaddyTargetPath)
}

func TestReadOperatorCaddyfileWithoutHome(t *testing.T) {
	t.Setenv("HOME", "")

	_, err := readOperatorCaddyfile()
	if err == nil || !strings.Contains(err.Error(), "failed to resolve home directory") {
		t.Fatalf("readOperatorCaddyfile() = %v", err)
	}
}

func TestUnpackUploadCannotCreateWorkDir(t *testing.T) {
	handler, root := newCommandHandlerTestSandbox(t)
	handler.paths.workTmp = filepath.Join(root, "tmp-file", "tmp")
	writeCommandHandlerFile(t, filepath.Join(root, "tmp-file"), "x")

	_, _, err := handler.unpackUpload(map[string]any{"tarball": filepath.Join(handler.paths.uploads, "a.tar.gz")})
	if err == nil || !strings.Contains(err.Error(), "failed to ensure tmp dir") {
		t.Fatalf("unpackUpload() = %v", err)
	}
}

func TestPlaceShipReleaseCannotMoveOntoExistingRelease(t *testing.T) {
	handler, root := newCommandHandlerTestSandbox(t)
	writeCommandHandlerRelease(t, handler, "1764700100-aaaaaaa", flowMetadata())

	upload := filepath.Join(root, "unpacked")
	writeCommandHandlerFile(t, filepath.Join(upload, "metadata.json"), flowMetadata())

	_, err := handler.placeShipRelease(commandHandlerTestApp, "1764700100-aaaaaaa", upload)
	if err == nil || !strings.Contains(err.Error(), "failed to move release") {
		t.Fatalf("placeShipRelease() = %v", err)
	}

	if !commandHandlerPathExists(upload) {
		t.Error("the unpacked upload was lost although the move failed")
	}
}

func TestNewActivationEdges(t *testing.T) {
	t.Run("current is not a symlink", func(t *testing.T) {
		handler, _ := newCommandHandlerTestSandbox(t)
		writeCommandHandlerFile(t, filepath.Join(handler.paths.apps, commandHandlerTestApp, "current"), "x")

		releaseDir := writeCommandHandlerRelease(t, handler, "1764700100-aaaaaaa", "")
		ctx := newReleaseContext(commandHandlerTestApp, flowDomain, releaseDir, "1764700100-aaaaaaa", "", "",
			new(nextcore.NextCorePayload))

		_, err := handler.newActivation(ctx)
		if err == nil || !strings.Contains(err.Error(), "failed to inspect current release link") {
			t.Fatalf("newActivation() = %v", err)
		}
	})

	t.Run("state cannot be saved", func(t *testing.T) {
		captured := captureCommandHandlerLog(t)
		handler, root := newCommandHandlerTestSandbox(t)
		writeCommandHandlerFile(t, filepath.Join(root, "state-blocker"), "")
		handler.stateManager = NewStateManager(filepath.Join(root, "state-blocker", "state.json"))

		releaseDir := writeCommandHandlerRelease(t, handler, "1764700100-aaaaaaa", "")
		ctx := newReleaseContext(commandHandlerTestApp, flowDomain, releaseDir, "1764700100-aaaaaaa", "", "",
			new(nextcore.NextCorePayload))

		activation, err := handler.newActivation(ctx)
		if err != nil {
			t.Fatal(err)
		}

		activation.freePortReservation()

		if activation.port == 0 || handler.stateManager.GetPort(commandHandlerTestApp) != activation.port {
			t.Errorf("port = %d, state port = %d", activation.port, handler.stateManager.GetPort(commandHandlerTestApp))
		}

		if !strings.Contains(captured.String(), "failed to save state") {
			t.Errorf("log = %q, want the save failure reported", captured.String())
		}
	})
}

func TestFreePortReservationLogsCloseFailure(t *testing.T) {
	captured := captureCommandHandlerLog(t)

	activation := commandHandlerTestActivation(t.TempDir())
	activation.port = 4100
	activation.releasePort = func() error { return errEdgeReservation }

	activation.freePortReservation()

	if activation.releasePort != nil {
		t.Error("a failed close left the reservation set")
	}

	if !strings.Contains(captured.String(), "failed to close reservation for port 4100") {
		t.Errorf("log = %q", captured.String())
	}
}

func TestPrepareCandidateFailures(t *testing.T) {
	tests := []struct {
		name    string
		setup   func(t *testing.T, handler *CommandHandler, releaseDir string)
		wantErr string
	}{
		{
			name: "node.port cannot be replaced",
			setup: func(t *testing.T, _ *CommandHandler, releaseDir string) {
				t.Helper()
				writeCommandHandlerFile(t, filepath.Join(releaseDir, nextdeployDir, "node.port", "x"), "")
			},
			wantErr: "failed to persist candidate release port",
		},
		{
			name: "static assets cannot be synced",
			setup: func(t *testing.T, handler *CommandHandler, releaseDir string) {
				t.Helper()
				writeCommandHandlerFile(t, filepath.Join(releaseDir, ".next", "static", "chunks", "a.js"), "a")
				// A file where the release has a directory: cp cannot merge them.
				writeCommandHandlerFile(t,
					filepath.Join(handler.paths.apps, commandHandlerTestApp, "shared_static", "chunks"), "file")
			},
			wantErr: "failed to sync shared static assets",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			handler, _ := newCommandHandlerTestSandbox(t)
			releaseDir := writeCommandHandlerRelease(t, handler, "1764700100-aaaaaaa", "")
			activation := commandHandlerSandboxActivation(handler, releaseDir)
			activation.ctx.DistDir = ".next"

			test.setup(t, handler, releaseDir)

			err := activation.prepareCandidate()
			if err == nil || !strings.Contains(err.Error(), test.wantErr) {
				t.Fatalf("prepareCandidate() = %v, want %q", err, test.wantErr)
			}
		})
	}
}

func TestUndoLogsEveryFailedRevert(t *testing.T) {
	captured := captureCommandHandlerLog(t)
	handler, root := newCommandHandlerTestSandbox(t)

	writeCommandHandlerFile(t, filepath.Join(root, "state-blocker"), "")
	handler.stateManager = NewStateManager(filepath.Join(root, "state-blocker", "state.json"))

	releaseDir := writeCommandHandlerRelease(t, handler, "1764700100-aaaaaaa", "")
	activation := commandHandlerSandboxActivation(handler, releaseDir)
	// The sandbox has no main Caddyfile, so restoring Caddy stops at validation.
	activation.fragmentChanged = true
	// The old port file lived in a directory that is gone now.
	activation.portFilePath = filepath.Join(root, "gone", "port")
	activation.previousPortFile, activation.hadPortFile = []byte("3000\n"), true

	activation.undo()

	for _, want := range []string{
		"failed to restore prior Caddy routing",
		"failed to restore app port state",
		"failed to restore app port file",
	} {
		if !strings.Contains(captured.String(), want) {
			t.Errorf("log missing %q:\n%s", want, captured.String())
		}
	}
}

func TestHealthProbeRejectsConnectionThatCloses(t *testing.T) {
	t.Parallel()

	listener, port := listen(t)
	t.Cleanup(func() {
		closeErr := listener.Close()
		if closeErr != nil && !errors.Is(closeErr, net.ErrClosed) {
			t.Error(closeErr)
		}
	})

	// Accept and hang up at once: TCP is up, HTTP never answers.
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}

			closeErr := conn.Close()
			if closeErr != nil {
				return
			}
		}
	}()

	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+addr+"/", http.NoBody)
	if err != nil {
		t.Fatal(err)
	}

	probe := &healthProbe{
		addr:   addr,
		url:    "http://" + addr + "/",
		dialer: &net.Dialer{Timeout: time.Second},
		client: &http.Client{Timeout: time.Second},
		req:    req,
	}

	if probe.healthy(t.Context()) {
		t.Error("a server that hangs up without answering counted as healthy")
	}
}

func TestPruneReleasesWithoutReleasesDir(t *testing.T) {
	handler, _ := newCommandHandlerTestSandbox(t)

	err := handler.pruneReleases(commandHandlerTestApp, retainedReleaseCount, "")
	if err != nil {
		t.Fatalf("pruneReleases() = %v, want nil for an app with no releases", err)
	}
}

func TestPruneSharedStaticRejectsBadName(t *testing.T) {
	handler, _ := newCommandHandlerTestSandbox(t)

	err := handler.pruneSharedStatic("../etc", retainedReleaseCount, "")
	if err == nil {
		t.Fatal("pruneSharedStatic accepted an unsafe app name")
	}
}

func TestPruneSharedStaticAtFailures(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		setup   func(t *testing.T, appDir string)
		wantErr string
	}{
		{
			name:    "no releases",
			setup:   func(*testing.T, string) {},
			wantErr: "",
		},
		{
			name: "releases is a file",
			setup: func(t *testing.T, appDir string) {
				t.Helper()
				writeCommandHandlerFile(t, filepath.Join(appDir, "releases"), "x")
			},
			wantErr: "read releases for static cleanup",
		},
		{
			name: "retained release has broken metadata",
			setup: func(t *testing.T, appDir string) {
				t.Helper()
				writeCommandHandlerFile(t, filepath.Join(appDir, "releases", "1764700100-aaaaaaa", "metadata.json"), "{")
			},
			wantErr: "read retained release 1764700100-aaaaaaa metadata before static cleanup",
		},
		{
			name: "no shared static directory",
			setup: func(t *testing.T, appDir string) {
				t.Helper()
				writeCommandHandlerFile(t, filepath.Join(appDir, "releases", "1764700100-aaaaaaa", "metadata.json"), "{}")
			},
			wantErr: "",
		},
		{
			name: "shared static is a file",
			setup: func(t *testing.T, appDir string) {
				t.Helper()
				writeCommandHandlerFile(t, filepath.Join(appDir, "releases", "1764700100-aaaaaaa", "metadata.json"), "{}")
				writeCommandHandlerFile(t, filepath.Join(appDir, "shared_static"), "x")
			},
			wantErr: "is not a real directory",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			appDir := t.TempDir()
			test.setup(t, appDir)

			err := pruneSharedStaticAt(appDir, retainedReleaseCount, "")
			if test.wantErr == "" && err != nil {
				t.Fatalf("pruneSharedStaticAt() = %v", err)
			}

			if test.wantErr != "" && (err == nil || !strings.Contains(err.Error(), test.wantErr)) {
				t.Fatalf("pruneSharedStaticAt() = %v, want %q", err, test.wantErr)
			}
		})
	}
}

// A keep below 1 still keeps the newest release's assets; symlinks are
// never assets, so they are neither collected nor deleted.
func TestPruneSharedStaticAtKeepsNewestReleaseAssets(t *testing.T) {
	t.Parallel()

	appDir := t.TempDir()

	for _, id := range []string{"1764700100-aaaaaaa", "1764700200-bbbbbbb"} {
		release := filepath.Join(appDir, "releases", id)
		writeCommandHandlerFile(t, filepath.Join(release, "metadata.json"), `{"dist_dir":".next"}`)
		writeCommandHandlerFile(t, filepath.Join(release, ".next", "static", "chunks", id+".js"), id)
	}

	newestStatic := filepath.Join(appDir, "releases", "1764700200-bbbbbbb", ".next", "static")

	err := os.Symlink("chunks/1764700200-bbbbbbb.js", filepath.Join(newestStatic, "alias.js"))
	if err != nil {
		t.Fatal(err)
	}

	shared := filepath.Join(appDir, "shared_static")
	writeCommandHandlerFile(t, filepath.Join(shared, "chunks", "1764700100-aaaaaaa.js"), "old")
	writeCommandHandlerFile(t, filepath.Join(shared, "chunks", "1764700200-bbbbbbb.js"), "new")
	writeCommandHandlerFile(t, filepath.Join(shared, "media", "old.png"), "old")

	err = os.Symlink("chunks/1764700100-aaaaaaa.js", filepath.Join(shared, "alias.js"))
	if err != nil {
		t.Fatal(err)
	}

	err = pruneSharedStaticAt(appDir, 0, "")
	if err != nil {
		t.Fatal(err)
	}

	for path, wantKept := range map[string]bool{
		filepath.Join(shared, "chunks", "1764700200-bbbbbbb.js"): true,
		filepath.Join(shared, "alias.js"):                        true,
		filepath.Join(shared, "chunks", "1764700100-aaaaaaa.js"): false,
		filepath.Join(shared, "media"):                           false,
	} {
		if commandHandlerPathExists(path) != wantKept {
			t.Errorf("%s kept = %v, want %v", path, !wantKept, wantKept)
		}
	}
}

func TestCopyDirConflicts(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		srcSetup func(t *testing.T, src string)
		dstSetup func(t *testing.T, dst string)
		wantErr  string
	}{
		{
			name: "file where a directory goes",
			srcSetup: func(t *testing.T, src string) {
				t.Helper()
				writeCommandHandlerDir(t, filepath.Join(src, "nested"))
			},
			dstSetup: func(t *testing.T, dst string) {
				t.Helper()
				writeCommandHandlerFile(t, filepath.Join(dst, "nested"), "x")
			},
			wantErr: "create directory nested",
		},
		{
			name: "directory where a file goes",
			srcSetup: func(t *testing.T, src string) {
				t.Helper()
				writeCommandHandlerFile(t, filepath.Join(src, "server.js"), "server")
			},
			dstSetup: func(t *testing.T, dst string) {
				t.Helper()
				writeCommandHandlerDir(t, filepath.Join(dst, "server.js"))
			},
			wantErr: "create server.js",
		},
		{
			name: "existing entry where a symlink goes",
			srcSetup: func(t *testing.T, src string) {
				t.Helper()

				err := os.Symlink("server.js", filepath.Join(src, "link.js"))
				if err != nil {
					t.Fatal(err)
				}
			},
			dstSetup: func(t *testing.T, dst string) {
				t.Helper()
				writeCommandHandlerFile(t, filepath.Join(dst, "link.js"), "x")
			},
			wantErr: "create symlink link.js",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			src, dst := t.TempDir(), t.TempDir()
			test.srcSetup(t, src)
			test.dstSetup(t, dst)

			err := copyDir(src, dst)
			if err == nil || !strings.Contains(err.Error(), test.wantErr) {
				t.Fatalf("copyDir() = %v, want %q", err, test.wantErr)
			}
		})
	}
}
