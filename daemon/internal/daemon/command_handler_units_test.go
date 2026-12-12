package daemon

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/signal"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aynaash/nextdeploy/v2/daemon/internal/wire"
	"github.com/aynaash/nextdeploy/v2/shared/nextcore"
)

const commandHandlerTestApp = "chapp"

var (
	errCommandHandlerTestCause    = errors.New("step failed")
	errCommandHandlerTestCaddy    = errors.New("caddy restore failed")
	errCommandHandlerTestSymlink  = errors.New("symlink restore failed")
	errCommandHandlerTestUpToDate = errors.New("daemon is up to date")
	errCommandHandlerTestStart    = errors.New("unit failed to start")
	errCommandHandlerTestRemove   = errors.New("unit removal failed")
)

// lockedLogBuffer collects log output written from several goroutines.
type lockedLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedLogBuffer) Write(data []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	written, err := b.buf.Write(data)
	if err != nil {
		return written, fmt.Errorf("buffer log output: %w", err)
	}

	return written, nil
}

func (b *lockedLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.String()
}

// captureCommandHandlerLog sends the standard logger to a buffer for the rest
// of the test. Tests that use it must not run in parallel.
func captureCommandHandlerLog(t *testing.T) *lockedLogBuffer {
	t.Helper()

	captured := new(lockedLogBuffer)
	previous := log.Writer()

	log.SetOutput(captured)
	t.Cleanup(func() { log.SetOutput(previous) })

	return captured
}

// newCommandHandlerTestSandbox returns a handler whose paths and managers all
// live in a fresh temp tree. The main Caddyfile never exists, so any Caddy
// reload stops at validation and never reaches systemctl.
func newCommandHandlerTestSandbox(t *testing.T) (handler *CommandHandler, root string) {
	t.Helper()

	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	paths := sandboxPaths(root)

	for _, dir := range []string{paths.apps, paths.uploads, filepath.Join(root, "caddy"), filepath.Join(root, "systemd")} {
		writeCommandHandlerDir(t, dir)
	}

	sidecars := newSidecarManagerAt(paths.apps)
	sidecars.SetLogger(log.New(new(lockedLogBuffer), "", 0))
	t.Cleanup(sidecars.Shutdown)

	processes := new(ProcessManager)
	processes.systemdDir = filepath.Join(root, "systemd")

	caddy := new(CaddyManager)
	caddy.configDir = filepath.Join(root, "caddy")
	caddy.mainCaddyfile = filepath.Join(root, "no-caddy", "Caddyfile")
	caddy.lockPath = filepath.Join(root, "run", "caddy.lock")
	caddy.superseded = newSupersededRegistry()

	handler = &CommandHandler{
		config:           new(wire.DaemonConfig),
		caddyManager:     caddy,
		processManager:   processes,
		sidecarManager:   sidecars,
		stateManager:     NewStateManager(filepath.Join(root, "state", "state.json")),
		auditLogger:      NewAuditLogger(filepath.Join(root, "audit.log")),
		rateLimiter:      NewRateLimiter(100, 100),
		replayGuard:      NewReplayGuard(commandReplayWindow),
		deployLocks:      newAppLocker(),
		paths:            paths,
		secretsDir:       filepath.Join(root, "secrets"),
		selfUpdate:       nil, // No network in tests; stubSelfUpdateForTest installs a fake.
		serviceOwner:     nil,
		restartUnit:      nil,
		restartIdleWait:  0,
		lockdownWarnings: nil,
	}

	return handler, root
}

func writeCommandHandlerDir(t *testing.T, dir string) {
	t.Helper()

	err := os.MkdirAll(dir, 0o750)
	if err != nil {
		t.Fatal(err)
	}
}

func writeCommandHandlerFile(t *testing.T, path, content string) {
	t.Helper()

	writeCommandHandlerDir(t, filepath.Dir(path))

	err := os.WriteFile(path, []byte(content), 0o600)
	if err != nil {
		t.Fatal(err)
	}
}

func readCommandHandlerFile(t *testing.T, path string) string {
	t.Helper()

	data, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		t.Fatal(err)
	}

	return string(data)
}

func commandHandlerPathExists(path string) bool {
	_, err := os.Lstat(path)

	return err == nil
}

// writeCommandHandlerRelease creates releases/<id> for commandHandlerTestApp
// with an optional metadata.json (skipped when metadataJSON is "").
func writeCommandHandlerRelease(t *testing.T, handler *CommandHandler, releaseID, metadataJSON string) string {
	t.Helper()

	dir := filepath.Join(handler.paths.apps, commandHandlerTestApp, "releases", releaseID)
	writeCommandHandlerDir(t, dir)

	if metadataJSON != "" {
		writeCommandHandlerFile(t, filepath.Join(dir, nextdeployDir, "metadata.json"), metadataJSON)
	}

	return dir
}

// writeShipTarballForTest writes a .tar.gz holding files at path.
func writeShipTarballForTest(t *testing.T, path string, files map[string]string) {
	t.Helper()

	var buf bytes.Buffer

	gzipWriter := gzip.NewWriter(&buf)
	tarWriter := tar.NewWriter(gzipWriter)

	for name, body := range files {
		header := new(tar.Header)
		header.Name = name
		header.Mode = 0o600
		header.Size = int64(len(body))
		header.Typeflag = tar.TypeReg

		err := tarWriter.WriteHeader(header)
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

	writeCommandHandlerFile(t, path, buf.String())
}

// closedLoopbackPort returns a loopback TCP port that was free a moment ago.
func closedLoopbackPort(t *testing.T) int {
	t.Helper()

	var listenConfig net.ListenConfig

	listener, err := listenConfig.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}

	addr, isTCP := listener.Addr().(*net.TCPAddr)
	if !isTCP {
		t.Fatalf("listener address %v is not TCP", listener.Addr())
	}

	err = listener.Close()
	if err != nil {
		t.Fatal(err)
	}

	return addr.Port
}

// stubSelfUpdateForTest replaces the updater and returns a channel that
// receives once the background update check has run. Waiting on it before the
// test ends keeps the real updater from ever running.
func stubSelfUpdateForTest(t *testing.T, handler *CommandHandler) <-chan struct{} {
	t.Helper()

	called := make(chan struct{}, 1)
	handler.selfUpdate = func(string) (bool, error) {
		called <- struct{}{}

		return false, errCommandHandlerTestUpToDate
	}

	return called
}

func waitForSelfUpdateStub(t *testing.T, called <-chan struct{}) {
	t.Helper()

	select {
	case <-called:
	case <-time.After(5 * time.Second):
		t.Fatal("background self-update check never ran")
	}
}

func requireFailure(t *testing.T, resp wire.Response, wantMessage string) {
	t.Helper()

	if resp.Success || resp.Message != wantMessage {
		t.Fatalf("response = %+v, want failure %q", resp, wantMessage)
	}
}

func requireFailureContaining(t *testing.T, resp wire.Response, wantSubstring string) {
	t.Helper()

	if resp.Success || !strings.Contains(resp.Message, wantSubstring) {
		t.Fatalf("response = %+v, want failure containing %q", resp, wantSubstring)
	}
}

func TestCommandRateLimits(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		rate      float64
		burst     float64
		wantRate  float64
		wantBurst float64
	}{
		{name: "zero uses defaults", rate: 0, burst: 0, wantRate: 10, wantBurst: 20},
		{name: "configured values win", rate: 3, burst: 7, wantRate: 3, wantBurst: 7},
		{name: "only burst configured", rate: 0, burst: 9, wantRate: 10, wantBurst: 9},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			cfg := new(wire.DaemonConfig)
			cfg.RateLimitRate = test.rate
			cfg.RateLimitBurst = test.burst

			rate, burst := commandRateLimits(cfg)
			if rate != test.wantRate || burst != test.wantBurst {
				t.Errorf("commandRateLimits() = (%v, %v), want (%v, %v)", rate, burst, test.wantRate, test.wantBurst)
			}
		})
	}
}

func TestDefaultStatePath(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	if got := defaultStatePath(0); got != "/var/lib/nextdeployd/state.json" {
		t.Errorf("root state path = %q", got)
	}

	want := filepath.Join(home, ".nextdeploy", "state.json")
	if got := defaultStatePath(1000); got != want {
		t.Errorf("user state path = %q, want %q", got, want)
	}

	// Without a home directory the old relative fallback is kept and logged.
	captured := captureCommandHandlerLog(t)
	t.Setenv("HOME", "")

	if got := defaultStatePath(1000); got != filepath.Join(".nextdeploy", "state.json") {
		t.Errorf("state path without HOME = %q", got)
	}

	if !strings.Contains(captured.String(), "cannot resolve home directory") {
		t.Errorf("missing HOME was not logged: %q", captured.String())
	}
}

func TestValidateCommand(t *testing.T) {
	t.Parallel()

	handler := new(CommandHandler)

	allowed := []string{
		"setupCaddy", "stopdaemon", "restartDaemon", "ship", "rollback",
		"secrets", "status", "logs", "destroy", "stop",
	}
	for _, cmdType := range allowed {
		err := handler.ValidateCommand(wire.Command{Type: cmdType, Args: nil, Signature: "", Timestamp: 0, Nonce: ""})
		if err != nil {
			t.Errorf("ValidateCommand(%q) = %v, want nil", cmdType, err)
		}
	}

	err := handler.ValidateCommand(wire.Command{Type: "rm -rf", Args: nil, Signature: "", Timestamp: 0, Nonce: ""})
	if !errors.Is(err, errCommandNotAllowed) || err.Error() != "command not allowed: rm -rf" {
		t.Errorf("ValidateCommand(disallowed) = %v", err)
	}
}

func TestDispatchRoutesByCommandType(t *testing.T) {
	handler, _ := newCommandHandlerTestSandbox(t)

	tests := []struct {
		name    string
		cmdType string
		args    map[string]any
		want    string
	}{
		{name: "unknown", cmdType: "bogus", args: nil, want: "unknown command: bogus"},
		{name: "setupCaddy without setup", cmdType: "setupCaddy", args: map[string]any{}, want: "setupCaddy requires 'setup: true'"},
		{name: "rollback without app", cmdType: "rollback", args: map[string]any{}, want: "missing 'appName' argument"},
		{name: "destroy without app", cmdType: "destroy", args: map[string]any{}, want: "missing 'appName' argument"},
		{name: "stop without app", cmdType: "stop", args: map[string]any{}, want: "missing 'appName' argument"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			cmd := wire.Command{Type: test.cmdType, Args: test.args, Signature: "", Timestamp: 0, Nonce: ""}
			requireFailure(t, handler.dispatch(cmd), test.want)
		})
	}
}

func TestHandleCommandRejectsBeforeDispatch(t *testing.T) {
	t.Run("rate limit", func(t *testing.T) {
		handler := newTestHandler(t, nil)
		handler.rateLimiter = NewRateLimiter(1, 1)

		first := signTestCommand(t, "test-secret", "status", map[string]any{}, "nonce-rate-1")
		handler.HandleCommand(first, localSocketIdentity, TransportUnix)

		second := signTestCommand(t, "test-secret", "status", map[string]any{}, "nonce-rate-2")
		requireFailure(t, handler.HandleCommand(second, localSocketIdentity, TransportUnix), "rate limit exceeded")
	})

	t.Run("wrong secret", func(t *testing.T) {
		handler := newTestHandler(t, nil)
		cmd := signTestCommand(t, "not-the-secret", "status", map[string]any{}, "nonce-badsig")
		requireFailure(t, handler.HandleCommand(cmd, localSocketIdentity, TransportUnix), "invalid command signature")
	})

	t.Run("unencodable args fail closed", func(t *testing.T) {
		handler := newTestHandler(t, nil)
		cmd := wire.Command{
			Type:      "status",
			Args:      map[string]any{"bad": make(chan int)},
			Signature: "",
			Timestamp: time.Now().Unix(),
			Nonce:     "nonce-chan",
		}
		requireFailure(t, handler.HandleCommand(cmd, localSocketIdentity, TransportUnix), "invalid command signature")
	})

	t.Run("replayed nonce", func(t *testing.T) {
		handler := newTestHandler(t, nil)
		cmd := signTestCommand(t, "test-secret", "bogus", map[string]any{}, "nonce-replay")

		first := handler.HandleCommand(cmd, localSocketIdentity, TransportUnix)
		requireFailure(t, first, "unknown command: bogus")

		requireFailureContaining(t, handler.HandleCommand(cmd, localSocketIdentity, TransportUnix), "replay protection:")
	})
}

func TestHandleCommandAuditsDispatchedCommand(t *testing.T) {
	handler := newTestHandler(t, nil)
	cmd := signTestCommand(t, "test-secret", "bogus", map[string]any{"appName": "x", "token": "hidden"}, "nonce-audit")

	resp := handler.HandleCommand(cmd, "203.0.113.5:4000", TransportTCP)
	requireFailure(t, resp, "unknown command: bogus")

	_, entries := readAuditEntries(t, handler.auditLogger.path)
	if len(entries) != 1 {
		t.Fatalf("audit entries = %d, want 1", len(entries))
	}

	entry := entries[0]
	if entry.CommandType != "bogus" || entry.Result != "false" || entry.ClientIdentity != "203.0.113.5:4000" {
		t.Errorf("audit entry = %+v", entry)
	}

	if entry.Timestamp.IsZero() {
		t.Error("audit entry was not timestamped")
	}

	args, isMap := entry.Args.(map[string]any)
	if !isMap || args["appName"] != "x" || args["token"] != nil {
		t.Errorf("audit args = %#v, want appName kept and token dropped", entry.Args)
	}
}

func TestCommandSignaturePayload(t *testing.T) {
	t.Parallel()

	cmd := wire.Command{Type: "status", Args: map[string]any{"a": "b"}, Signature: "sig", Timestamp: 42, Nonce: "n1"}

	payload, err := commandSignaturePayload(cmd)
	if err != nil {
		t.Fatal(err)
	}

	// encoding/json sorts map keys, so this is exactly what client.go signs.
	const want = `{"args":{"a":"b"},"nonce":"n1","timestamp":42,"type":"status"}`
	if string(payload) != want {
		t.Errorf("payload = %s, want %s", payload, want)
	}

	cmd.Args = map[string]any{"bad": func() {}}

	_, err = commandSignaturePayload(cmd)
	if err == nil {
		t.Error("unencodable args should fail")
	}
}

func TestCommandHandlerResponses(t *testing.T) {
	t.Parallel()

	failure := commandHandlerFailure("nope")
	if failure.Success || failure.Message != "nope" || failure.Data != nil {
		t.Errorf("commandHandlerFailure = %+v", failure)
	}

	success := commandHandlerSuccess("yes")
	if !success.Success || success.Message != "yes" || success.Data != nil {
		t.Errorf("commandHandlerSuccess = %+v", success)
	}

	if got := appOperationBusyMessage("web"); got != `another deploy or rollback for "web" is already in progress` {
		t.Errorf("appOperationBusyMessage = %q", got)
	}
}

func TestRequireAppNameArg(t *testing.T) {
	t.Parallel()

	got, err := requireAppNameArg(map[string]any{"appName": "web"})
	if err != nil || got != "web" {
		t.Errorf("valid name = (%q, %v)", got, err)
	}

	_, err = requireAppNameArg(map[string]any{})
	if !errors.Is(err, errMissingAppNameArg) || err.Error() != "missing 'appName' argument" {
		t.Errorf("missing name err = %v", err)
	}

	_, err = requireAppNameArg(map[string]any{"appName": "../etc"})
	if err == nil {
		t.Error("path traversal name should be rejected")
	}
}

func TestIsRedactedAuditArg(t *testing.T) {
	t.Parallel()

	for _, key := range []string{"value", "DopplerToken", "TOKEN", "secret", "Password"} {
		if !isRedactedAuditArg(key) {
			t.Errorf("isRedactedAuditArg(%q) = false, want true", key)
		}
	}

	for _, key := range []string{"appName", "key", "action", "tarball", ""} {
		if isRedactedAuditArg(key) {
			t.Errorf("isRedactedAuditArg(%q) = true, want false", key)
		}
	}
}

func TestAuditResponseDetails(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		cmdType string
		action  string
		success bool
		want    string
	}{
		{name: "secrets get success", cmdType: "secrets", action: "get", success: true, want: "secret value retrieved"},
		{name: "secrets list success", cmdType: "secrets", action: "list", success: true, want: "secret keys listed"},
		{name: "secrets set keeps message", cmdType: "secrets", action: "set", success: true, want: "raw message"},
		{name: "secrets get failure keeps message", cmdType: "secrets", action: "get", success: false, want: "raw message"},
		{name: "other command keeps message", cmdType: "status", action: "get", success: true, want: "raw message"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			cmd := wire.Command{
				Type: test.cmdType, Args: map[string]any{"action": test.action},
				Signature: "", Timestamp: 0, Nonce: "",
			}
			resp := wire.Response{Success: test.success, Message: "raw message", Data: nil}

			if got := auditResponseDetails(cmd, resp); got != test.want {
				t.Errorf("auditResponseDetails() = %q, want %q", got, test.want)
			}
		})
	}
}

func TestStopDaemonSignalsOwnProcess(t *testing.T) {
	interrupts := make(chan os.Signal, 1)
	signal.Notify(interrupts, os.Interrupt)
	t.Cleanup(func() { signal.Stop(interrupts) })

	resp := new(CommandHandler).stopDaemon(nil)
	if !resp.Success || resp.Message != "daemon stopped" {
		t.Fatalf("stopDaemon = %+v", resp)
	}

	select {
	case <-interrupts:
	case <-time.After(5 * time.Second):
		t.Fatal("Shutdown did not send SIGINT to the daemon process")
	}
}

func TestSetUpCaddyStopsBeforeTouchingSystemFiles(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	handler := new(CommandHandler)

	requireFailure(t, handler.setUpCaddy(map[string]any{"setup": false}), "setupCaddy requires 'setup: true'")
	requireFailure(t, handler.setUpCaddy(map[string]any{"setup": "yes"}), "setupCaddy requires 'setup: true'")
	requireFailureContaining(t, handler.setUpCaddy(map[string]any{"setup": true}), "failed to read Caddyfile at")
}

func TestReadOperatorCaddyfile(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	_, err := readOperatorCaddyfile()
	if err == nil || !strings.Contains(err.Error(), "failed to read Caddyfile at") {
		t.Fatalf("missing Caddyfile err = %v", err)
	}

	const caddyfile = "example.com {\n\treverse_proxy 127.0.0.1:3000\n}\n"
	writeCommandHandlerFile(t, filepath.Join(home, "app", nextdeployDir, "caddy", "Caddyfile"), caddyfile)

	got, err := readOperatorCaddyfile()
	if err != nil || string(got) != caddyfile {
		t.Errorf("readOperatorCaddyfile() = (%q, %v)", got, err)
	}
}

func TestReloadOrStartCaddy(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		caddy     string
		systemctl string
		wantErr   bool
	}{
		{name: "reload succeeds", caddy: "true", systemctl: "false", wantErr: false},
		{name: "reload fails, start succeeds", caddy: "false", systemctl: "true", wantErr: false},
		{name: "both fail", caddy: "false", systemctl: "false", wantErr: true},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			err := reloadOrStartCaddy(t.Context(), test.caddy, test.systemctl)
			if (err != nil) != test.wantErr {
				t.Fatalf("reloadOrStartCaddy() = %v, wantErr %v", err, test.wantErr)
			}

			if test.wantErr && !strings.Contains(err.Error(), "failed to start Caddy service") {
				t.Errorf("err = %v", err)
			}
		})
	}
}

func TestRemoveBestEffortHelpers(t *testing.T) {
	captured := captureCommandHandlerLog(t)
	dir := t.TempDir()

	file := filepath.Join(dir, "file")
	writeCommandHandlerFile(t, file, "x")
	removeFileBestEffort("[test]", file)

	if commandHandlerPathExists(file) {
		t.Error("removeFileBestEffort left the file")
	}

	removeFileBestEffort("[test]", file) // Already gone: silent.

	if captured.String() != "" {
		t.Errorf("removing a missing file logged: %q", captured.String())
	}

	// os.Remove refuses a non-empty directory: logged, and the tree stays.
	tree := filepath.Join(dir, "tree")
	writeCommandHandlerFile(t, filepath.Join(tree, "nested", "f"), "x")
	removeFileBestEffort("[test]", tree)

	if !commandHandlerPathExists(tree) || !strings.Contains(captured.String(), "[test] Warning: failed to remove") {
		t.Errorf("non-empty directory: exists=%v log=%q", commandHandlerPathExists(tree), captured.String())
	}

	removeTreeBestEffort("[test]", tree)

	if commandHandlerPathExists(tree) {
		t.Error("removeTreeBestEffort left the tree")
	}
}

func TestHandleShipRejectsBeforeInstalling(t *testing.T) {
	tests := []struct {
		name     string
		metadata string
		lockApp  string
		want     string
	}{
		{
			name:     "bad metadata",
			metadata: "{not json",
			lockApp:  "",
			want:     "metadata error: parse",
		},
		{
			name:     "INVALID app.name",
			metadata: `{"app_name":"Bad Name!"}`,
			lockApp:  "",
			want:     "INVALID app.name",
		},
		{
			name:     "app already busy",
			metadata: fmt.Sprintf(`{"app_name":%q}`, commandHandlerTestApp),
			lockApp:  commandHandlerTestApp,
			want:     appOperationBusyMessage(commandHandlerTestApp),
		},
		{
			name:     "invalid domain",
			metadata: fmt.Sprintf(`{"app_name":%q,"domain":"bad domain!"}`, commandHandlerTestApp),
			lockApp:  "",
			want:     "invalid domain name format",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			handler, _ := newCommandHandlerTestSandbox(t)
			updateRan := stubSelfUpdateForTest(t, handler)

			tarball := filepath.Join(handler.paths.uploads, "upload.tar.gz")
			writeShipTarballForTest(t, tarball, map[string]string{"metadata.json": test.metadata})

			if test.lockApp != "" {
				release, acquired := handler.deployLocks.tryAcquire(test.lockApp)
				if !acquired {
					t.Fatal("setup: could not take the app lock")
				}

				defer release()
			}

			resp := handler.handleShip(map[string]any{"tarball": tarball})

			waitForSelfUpdateStub(t, updateRan)
			requireFailureContaining(t, resp, test.want)

			leftovers, err := filepath.Glob(filepath.Join(handler.paths.workTmp, "unpack-*"))
			if err != nil || len(leftovers) != 0 {
				t.Errorf("unpack dirs left behind: %v (%v)", leftovers, err)
			}

			if commandHandlerPathExists(filepath.Join(handler.paths.apps, commandHandlerTestApp, "releases")) {
				t.Error("a rejected ship created a releases directory")
			}
		})
	}
}

func TestHandleShipMissingTarball(t *testing.T) {
	handler, _ := newCommandHandlerTestSandbox(t)
	updateRan := stubSelfUpdateForTest(t, handler)

	resp := handler.handleShip(map[string]any{})

	waitForSelfUpdateStub(t, updateRan)
	requireFailure(t, resp, "missing 'tarball' argument")
}

func TestNewShipReleaseID(t *testing.T) {
	t.Parallel()

	deployedAt := time.Unix(1_700_000_000, 0)

	if got := newShipReleaseID(deployedAt, "abcdef1234567"); got != "1700000000-abcdef1" {
		t.Errorf("with commit = %q", got)
	}

	if got := newShipReleaseID(deployedAt, ""); got != "1700000000-nogit" {
		t.Errorf("without commit = %q", got)
	}
}

func TestPlaceShipRelease(t *testing.T) {
	handler, _ := newCommandHandlerTestSandbox(t)

	tmpDir := filepath.Join(handler.paths.workTmp, "unpack-1")
	writeCommandHandlerFile(t, filepath.Join(tmpDir, "server.js"), "console.log(1)")

	releaseDir, err := handler.placeShipRelease(commandHandlerTestApp, "100-abc", tmpDir)
	if err != nil {
		t.Fatal(err)
	}

	if releaseDir != filepath.Join(handler.paths.apps, commandHandlerTestApp, "releases", "100-abc") {
		t.Errorf("release dir = %q", releaseDir)
	}

	if got := readCommandHandlerFile(t, filepath.Join(releaseDir, "server.js")); got != "console.log(1)" {
		t.Errorf("installed file = %q", got)
	}

	if commandHandlerPathExists(tmpDir) {
		t.Error("unpack dir still exists after install")
	}
}

func TestPlaceShipReleaseCannotCreateReleasesDir(t *testing.T) {
	handler, root := newCommandHandlerTestSandbox(t)

	// The apps dir is a regular file, so the releases directory cannot exist.
	blocker := filepath.Join(root, "apps-file")
	writeCommandHandlerFile(t, blocker, "x")
	handler.paths.apps = blocker

	_, err := handler.placeShipRelease(commandHandlerTestApp, "100-abc", t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "failed to create releases dir") {
		t.Errorf("err = %v", err)
	}
}

func TestFingerprintShipRelease(t *testing.T) {
	handler, _ := newCommandHandlerTestSandbox(t)
	captured := captureCommandHandlerLog(t)

	releaseDir := writeCommandHandlerRelease(t, handler, "100-abc", "")
	writeCommandHandlerFile(t, filepath.Join(releaseDir, "server.js"), "x")

	integrityDir := t.TempDir()
	handler.fingerprintShipRelease(integrityDir, commandHandlerTestApp, "100-abc", releaseDir)

	written, err := filepath.Glob(filepath.Join(integrityDir, "*", "*"))
	if err != nil || len(written) == 0 {
		t.Errorf("no manifest written under %s: %v", integrityDir, err)
	}

	// An unwritable integrity dir only logs: a deploy must not fail on it.
	blocker := filepath.Join(t.TempDir(), "file")
	writeCommandHandlerFile(t, blocker, "x")
	handler.fingerprintShipRelease(blocker, commandHandlerTestApp, "100-abc", releaseDir)

	if !strings.Contains(captured.String(), "could not fingerprint release") {
		t.Errorf("fingerprint failure was not logged: %q", captured.String())
	}
}

func TestNewReleaseContext(t *testing.T) {
	t.Parallel()

	meta := new(nextcore.NextCorePayload)
	meta.OutputMode = nextcore.OutputModeStandalone
	meta.PackageManager = "pnpm"
	meta.DistDir = ".next"
	meta.ExportDir = "out"
	meta.HealthPath = "/healthz"

	got := newReleaseContext("web", "example.com", "/r/1", "1", "tok", "/u/web.tgz", meta)

	want := &ReleaseContext{
		AppName:          "web",
		Domain:           "example.com",
		ReleaseDir:       "/r/1",
		ReleaseID:        "1",
		OutputMode:       "standalone",
		DopplerToken:     "tok",
		PackageManager:   "pnpm",
		TarballPath:      "/u/web.tgz",
		DetectedFeatures: nil,
		DistDir:          ".next",
		ExportDir:        "out",
		Resources:        nil,
		HealthPath:       "/healthz",
		Metadata:         meta,
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("newReleaseContext() = %+v, want %+v", got, want)
	}
}

func TestRuntimeDriftWarningFormatBytes(t *testing.T) {
	t.Parallel()

	// The split constant must print exactly what the one-line literal did.
	const original = "[drift] ⚠️  Host environment drift detected — %s. The artifact was compiled " +
		"against a different runtime and may misbehave; re-prepare or rebuild if it crashes."
	if runtimeDriftWarningFormat != original {
		t.Errorf("runtimeDriftWarningFormat = %q, want %q", runtimeDriftWarningFormat, original)
	}
}

func TestActivationFailure(t *testing.T) {
	t.Parallel()

	plain := activationFailure("Caddy validation failed", errCommandHandlerTestCause, nil)
	if plain.Error() != "Caddy validation failed: step failed" || !errors.Is(plain, errCommandHandlerTestCause) {
		t.Errorf("without rollback error = %v", plain)
	}

	both := activationFailure("Caddy validation failed", errCommandHandlerTestCause, errCommandHandlerTestCaddy)
	if both.Error() != "Caddy validation failed: step failed; rollback failed: caddy restore failed" {
		t.Errorf("with rollback error = %q", both.Error())
	}

	if !errors.Is(both, errCommandHandlerTestCause) || !errors.Is(both, errCommandHandlerTestCaddy) {
		t.Error("both errors should stay wrapped")
	}
}

func TestCombineRollbackErrors(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		caddyErr error
		linkErr  error
		want     string
	}{
		{name: "neither", caddyErr: nil, linkErr: nil, want: ""},
		{name: "caddy only", caddyErr: errCommandHandlerTestCaddy, linkErr: nil, want: "caddy restore failed"},
		{
			name: "symlink only", caddyErr: nil, linkErr: errCommandHandlerTestSymlink,
			want: "restore current symlink: symlink restore failed",
		},
		{
			name: "both", caddyErr: errCommandHandlerTestCaddy, linkErr: errCommandHandlerTestSymlink,
			want: "caddy restore failed; restore current symlink: symlink restore failed",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			got := combineRollbackErrors(test.caddyErr, test.linkErr)
			if test.want == "" {
				if got != nil {
					t.Errorf("combineRollbackErrors() = %v, want nil", got)
				}

				return
			}

			if got == nil || got.Error() != test.want {
				t.Errorf("combineRollbackErrors() = %v, want %q", got, test.want)
			}
		})
	}
}

// commandHandlerTestActivation builds a releaseActivation whose files live in
// dir, for the restore helpers.
func commandHandlerTestActivation(dir string) *releaseActivation {
	activation := new(releaseActivation)
	activation.currentSymlink = filepath.Join(dir, "current")
	activation.portFilePath = filepath.Join(dir, "port")

	return activation
}

func TestRestorePortFile(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	activation := commandHandlerTestActivation(dir)

	// Had a port file: its old content comes back.
	writeCommandHandlerFile(t, activation.portFilePath, "4000\n")
	activation.previousPortFile, activation.hadPortFile = []byte("3000\n"), true

	err := activation.restorePortFile()
	if err != nil {
		t.Fatal(err)
	}

	if got := readCommandHandlerFile(t, activation.portFilePath); got != "3000\n" {
		t.Errorf("restored port file = %q", got)
	}

	// Had none: the candidate's file is removed, and removing twice is fine.
	activation.previousPortFile, activation.hadPortFile = nil, false

	for range 2 {
		err = activation.restorePortFile()
		if err != nil {
			t.Fatal(err)
		}
	}

	if commandHandlerPathExists(activation.portFilePath) {
		t.Error("port file should be gone")
	}
}

func TestRestoreCurrentSymlink(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	activation := commandHandlerTestActivation(dir)
	previous := filepath.Join(dir, "releases", "1")
	candidate := filepath.Join(dir, "releases", "2")

	err := os.Symlink(candidate, activation.currentSymlink)
	if err != nil {
		t.Fatal(err)
	}

	activation.previousTarget, activation.hadCurrent = previous, true

	err = activation.restoreCurrentSymlink()
	if err != nil {
		t.Fatal(err)
	}

	target, err := os.Readlink(activation.currentSymlink)
	if err != nil || target != previous {
		t.Errorf("current -> %q (%v), want %q", target, err, previous)
	}

	if commandHandlerPathExists(activation.currentSymlink + ".rollback") {
		t.Error("temporary rollback link left behind")
	}

	activation.hadCurrent = false

	err = activation.restoreCurrentSymlink()
	if err != nil || commandHandlerPathExists(activation.currentSymlink) {
		t.Errorf("first deploy restore: err=%v exists=%v", err, commandHandlerPathExists(activation.currentSymlink))
	}
}

func TestReplaceSymlinkFailures(t *testing.T) {
	t.Parallel()

	// The parent directory does not exist, so the temporary link cannot be made.
	missingParent := filepath.Join(t.TempDir(), "missing", "current")

	err := replaceSymlink(missingParent, "/anywhere")
	if err == nil || !strings.Contains(err.Error(), "create rollback symlink") {
		t.Errorf("missing parent err = %v", err)
	}

	// A non-empty directory where the link should go: rename fails, the
	// temporary link is cleaned up.
	dir := t.TempDir()
	blocked := filepath.Join(dir, "current")
	writeCommandHandlerFile(t, filepath.Join(blocked, "keep"), "x")

	err = replaceSymlink(blocked, "/anywhere")
	if err == nil || !strings.Contains(err.Error(), "restore current symlink") {
		t.Errorf("blocked rename err = %v", err)
	}

	if commandHandlerPathExists(blocked + ".rollback") {
		t.Error("temporary rollback link left behind after a failed rename")
	}
}

func TestRemoveIfPresent(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	file := filepath.Join(dir, "f")
	writeCommandHandlerFile(t, file, "x")

	err := removeIfPresent(file)
	if err != nil || commandHandlerPathExists(file) {
		t.Errorf("remove existing: err=%v", err)
	}

	err = removeIfPresent(file)
	if err != nil {
		t.Errorf("remove missing: %v", err)
	}

	nonEmpty := filepath.Join(dir, "d")
	writeCommandHandlerFile(t, filepath.Join(nonEmpty, "f"), "x")

	err = removeIfPresent(nonEmpty)
	if err == nil || !strings.Contains(err.Error(), "remove "+nonEmpty) {
		t.Errorf("non-empty dir err = %v", err)
	}
}

func TestWriteAtomicPort(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, "port")

	err := writeReleasePort(path, 4321)
	if err != nil {
		t.Fatal(err)
	}

	if got := readCommandHandlerFile(t, path); got != "4321\n" {
		t.Errorf("port file = %q", got)
	}

	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != portFileMode {
		t.Errorf("port file mode = %v (%v), want %v", info.Mode().Perm(), err, os.FileMode(portFileMode))
	}

	leftovers, err := filepath.Glob(filepath.Join(dir, ".restore-port-*"))
	if err != nil || len(leftovers) != 0 {
		t.Errorf("temporary files left: %v", leftovers)
	}

	err = writeAtomicPort(filepath.Join(dir, "missing", "port"), []byte("1\n"))
	if err == nil || !strings.Contains(err.Error(), "restore port file") {
		t.Errorf("missing dir err = %v", err)
	}

	// Renaming over a non-empty directory fails after the temp file is written.
	blocked := filepath.Join(dir, "blocked")
	writeCommandHandlerFile(t, filepath.Join(blocked, "keep"), "x")

	err = writeAtomicPort(blocked, []byte("1\n"))
	if err == nil || !strings.Contains(err.Error(), "restore port file") {
		t.Errorf("blocked rename err = %v", err)
	}
}

func TestCloseFileAfterError(t *testing.T) {
	t.Parallel()

	file, err := os.Create(filepath.Join(t.TempDir(), "f"))
	if err != nil {
		t.Fatal(err)
	}

	got := closeFileAfterError(file, errCommandHandlerTestCause)
	if !errors.Is(got, errCommandHandlerTestCause) || got.Error() != errCommandHandlerTestCause.Error() {
		t.Errorf("first close = %v, want the cause alone", got)
	}

	// Closing again fails; that failure is joined onto the cause.
	got = closeFileAfterError(file, errCommandHandlerTestCause)
	if !errors.Is(got, errCommandHandlerTestCause) || !errors.Is(got, os.ErrClosed) {
		t.Errorf("second close = %v, want cause joined with os.ErrClosed", got)
	}
}

func TestReadSymlinkTarget(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	target, exists, err := readSymlinkTarget(filepath.Join(dir, "missing"))
	if err != nil || exists || target != "" {
		t.Errorf("missing link = (%q, %v, %v)", target, exists, err)
	}

	relative := filepath.Join(dir, "rel")

	err = os.Symlink(filepath.Join("releases", "1"), relative)
	if err != nil {
		t.Fatal(err)
	}

	target, exists, err = readSymlinkTarget(relative)
	if err != nil || !exists || target != filepath.Join(dir, "releases", "1") {
		t.Errorf("relative link = (%q, %v, %v)", target, exists, err)
	}

	regular := filepath.Join(dir, "regular")
	writeCommandHandlerFile(t, regular, "x")

	_, _, err = readSymlinkTarget(regular)
	if err == nil || !strings.Contains(err.Error(), "read symlink") {
		t.Errorf("regular file err = %v", err)
	}
}

func TestReadOptionalFile(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	content, exists, err := readOptionalFile(filepath.Join(dir, "missing"))
	if err != nil || exists || content != nil {
		t.Errorf("missing = (%q, %v, %v)", content, exists, err)
	}

	present := filepath.Join(dir, "present")
	writeCommandHandlerFile(t, present, "3000\n")

	content, exists, err = readOptionalFile(present)
	if err != nil || !exists || string(content) != "3000\n" {
		t.Errorf("present = (%q, %v, %v)", content, exists, err)
	}

	_, _, err = readOptionalFile(dir)
	if err == nil || !strings.Contains(err.Error(), "read "+dir) {
		t.Errorf("directory err = %v", err)
	}
}

func TestRollbackSelectors(t *testing.T) {
	t.Parallel()

	one := func(steps int, toCommit, toRelease string) rollbackSelector {
		return rollbackSelector{steps: steps, toCommit: toCommit, toRelease: toRelease}
	}

	tests := []struct {
		name    string
		args    map[string]any
		want    rollbackSelector
		wantErr error
	}{
		{name: "defaults", args: map[string]any{}, want: one(1, "", ""), wantErr: nil},
		{name: "steps", args: map[string]any{"steps": float64(3)}, want: one(3, "", ""), wantErr: nil},
		{name: "zero steps", args: map[string]any{"steps": float64(0)}, want: one(1, "", ""), wantErr: nil},
		{name: "negative steps", args: map[string]any{"steps": float64(-2)}, want: one(1, "", ""), wantErr: nil},
		{name: "non-number steps", args: map[string]any{"steps": "3"}, want: one(1, "", ""), wantErr: nil},
		{name: "commit", args: map[string]any{"toCommit": "abc1234"}, want: one(1, "abc1234", ""), wantErr: nil},
		{
			name: "commit with steps", args: map[string]any{"toCommit": "abc1234", "steps": float64(2)},
			want: one(0, "", ""), wantErr: errRollbackSelectorsExclusive,
		},
		{
			name: "exact release", args: map[string]any{"toRelease": "1764700000-abc1234"},
			want: one(1, "", "1764700000-abc1234"), wantErr: nil,
		},
		{
			name: "exact release with commit", args: map[string]any{"toRelease": "1764700000-abc1234", "toCommit": "abc"},
			want: one(0, "", ""), wantErr: errRollbackReleaseCombos,
		},
		{
			name: "exact release with steps", args: map[string]any{"toRelease": "1764700000-abc1234", "steps": float64(2)},
			want: one(0, "", ""), wantErr: errRollbackReleaseCombos,
		},
		{
			name: "exact release that is a path", args: map[string]any{"toRelease": "../../etc"},
			want: one(0, "", ""), wantErr: errInvalidReleaseID,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			got, err := rollbackSelectors(test.args)
			if !errors.Is(err, test.wantErr) || got != test.want {
				t.Errorf("rollbackSelectors() = (%+v, %v), want (%+v, %v)", got, err, test.want, test.wantErr)
			}
		})
	}
}

func TestPickRollbackRelease(t *testing.T) {
	t.Parallel()

	steps := func(n int) rollbackSelector { return rollbackSelector{steps: n, toCommit: "", toRelease: ""} }

	_, err := pickRollbackRelease(filepath.Join(t.TempDir(), "missing"), "", steps(1))
	if err == nil || !strings.HasPrefix(err.Error(), "failed to read releases: ") {
		t.Errorf("missing dir err = %v", err)
	}

	single := t.TempDir()
	writeCommandHandlerDir(t, filepath.Join(single, "100-aaaaaaa"))

	_, err = pickRollbackRelease(single, "", steps(1))
	if !errors.Is(err, errNotEnoughReleases) {
		t.Errorf("single release err = %v", err)
	}

	releases := t.TempDir()
	for _, id := range []string{"300-ccccccc", "100-aaaaaaa", "200-bbbbbbb"} {
		writeCommandHandlerDir(t, filepath.Join(releases, id))
	}

	writeCommandHandlerFile(t, filepath.Join(releases, "999-notadir"), "x")

	got, err := pickRollbackRelease(releases, "", steps(1))
	if err != nil || got != "200-bbbbbbb" {
		t.Errorf("one step, no live link = (%q, %v)", got, err)
	}

	got, err = pickRollbackRelease(releases, "", rollbackSelector{steps: 0, toCommit: "AAAA", toRelease: ""})
	if err != nil || got != "100-aaaaaaa" {
		t.Errorf("by commit = (%q, %v)", got, err)
	}
}

// TestPickRollbackReleaseFollowsTheLiveRelease is the "second rollback is a
// no-op" bug: after 300 -> 200, the newest directory (300) is not live, so
// "one more step back" must go to 100, not re-activate 200. Releases staged by
// a fleet deploy that never switched are newer than the live one and never
// picked.
func TestPickRollbackReleaseFollowsTheLiveRelease(t *testing.T) {
	t.Parallel()

	releases := t.TempDir()
	for _, id := range []string{"100-aaaaaaa", "200-bbbbbbb", "300-ccccccc", "400-ddddddd"} {
		writeCommandHandlerDir(t, filepath.Join(releases, id))
	}

	tests := []struct {
		name     string
		active   string
		selector rollbackSelector
		want     string
		wantErr  error
	}{
		{
			name: "one step from the newest live", active: "400-ddddddd",
			selector: rollbackSelector{steps: 1, toCommit: "", toRelease: ""}, want: "300-ccccccc", wantErr: nil,
		},
		{
			name: "second rollback goes further back", active: "300-ccccccc",
			selector: rollbackSelector{steps: 1, toCommit: "", toRelease: ""}, want: "200-bbbbbbb", wantErr: nil,
		},
		{
			name: "staged newer releases are skipped", active: "200-bbbbbbb",
			selector: rollbackSelector{steps: 1, toCommit: "", toRelease: ""}, want: "100-aaaaaaa", wantErr: nil,
		},
		{
			name: "no older release", active: "100-aaaaaaa",
			selector: rollbackSelector{steps: 1, toCommit: "", toRelease: ""}, want: "", wantErr: errNotEnoughReleases,
		},
		{
			name: "commit of a newer staged release is not history", active: "200-bbbbbbb",
			selector: rollbackSelector{steps: 1, toCommit: "ddd", toRelease: ""}, want: "", wantErr: errRollbackCommitNotFound,
		},
		{
			name: "exact release, older", active: "400-ddddddd",
			selector: rollbackSelector{steps: 1, toCommit: "", toRelease: "200-bbbbbbb"}, want: "200-bbbbbbb", wantErr: nil,
		},
		{
			name: "exact release may be newer (undo an overshoot)", active: "200-bbbbbbb",
			selector: rollbackSelector{steps: 1, toCommit: "", toRelease: "400-ddddddd"}, want: "400-ddddddd", wantErr: nil,
		},
		{
			name: "exact release already live", active: "400-ddddddd",
			selector: rollbackSelector{steps: 1, toCommit: "", toRelease: "400-ddddddd"}, want: "", wantErr: errReleaseAlreadyActive,
		},
		{
			name: "exact release pruned", active: "400-ddddddd",
			selector: rollbackSelector{steps: 1, toCommit: "", toRelease: "050-zzzzzzz"}, want: "", wantErr: errReleaseNotFound,
		},
		{
			name: "live release missing from disk", active: "999-xxxxxxx",
			selector: rollbackSelector{steps: 1, toCommit: "", toRelease: ""}, want: "", wantErr: errLiveReleaseNotListed,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			got, err := pickRollbackRelease(releases, test.active, test.selector)
			if !errors.Is(err, test.wantErr) || got != test.want {
				t.Errorf("pickRollbackRelease() = (%q, %v), want (%q, %v)", got, err, test.want, test.wantErr)
			}
		})
	}
}

func TestReleaseDirNames(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	writeCommandHandlerDir(t, filepath.Join(dir, "b"))
	writeCommandHandlerDir(t, filepath.Join(dir, "a"))
	writeCommandHandlerFile(t, filepath.Join(dir, "file"), "x")

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}

	if got := releaseDirNames(entries); !slices.Equal(got, []string{"a", "b"}) {
		t.Errorf("releaseDirNames() = %v", got)
	}

	if got := releaseDirNames(nil); got != nil {
		t.Errorf("releaseDirNames(nil) = %v, want nil", got)
	}
}

func TestShortSha(t *testing.T) {
	t.Parallel()

	tests := map[string]string{
		"":                 "nogit",
		"abc":              "abc",
		"abcdef1":          "abcdef1",
		"abcdef1234567890": "abcdef1",
	}
	for full, want := range tests {
		if got := shortSha(full); got != want {
			t.Errorf("shortSha(%q) = %q, want %q", full, got, want)
		}
	}
}

func TestResolveRollbackTarget(t *testing.T) {
	t.Parallel()

	releasesDir := t.TempDir()
	// A legacy bare-timestamp release only matches through its metadata.
	writeCommandHandlerFile(t, filepath.Join(releasesDir, "150", nextdeployDir, "metadata.json"),
		`{"git_commit":"FEEDFACE0000"}`)

	releases := []string{"100-aaaaaaa", "150", "200-bbbbbbb", "300-ccccccc"}

	tests := []struct {
		name     string
		releases []string
		steps    int
		toCommit string
		want     string
		wantErr  string
	}{
		{name: "one step", releases: releases, steps: 1, toCommit: "", want: "200-bbbbbbb", wantErr: ""},
		{name: "non-positive steps means one", releases: releases, steps: -1, toCommit: "", want: "200-bbbbbbb", wantErr: ""},
		{name: "three steps", releases: releases, steps: 3, toCommit: "", want: "100-aaaaaaa", wantErr: ""},
		{
			name: "too many steps", releases: releases, steps: 4, toCommit: "", want: "",
			wantErr: "not enough releases to rollback 4 step(s) (found 4, need at least 5)",
		},
		{
			name: "too few releases", releases: releases[:1], steps: 1, toCommit: "", want: "",
			wantErr: "not enough releases to rollback (found 1, need at least 2)",
		},
		{name: "commit by suffix", releases: releases, steps: 1, toCommit: " AAAA ", want: "100-aaaaaaa", wantErr: ""},
		{name: "commit by metadata", releases: releases, steps: 1, toCommit: "feedface", want: "150", wantErr: ""},
		{
			name: "active release is never a target", releases: releases, steps: 1, toCommit: "ccc", want: "",
			wantErr: `commit "ccc" not found in release history (retention window may have pruned it)`,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			got, err := resolveRollbackTarget(releasesDir, test.releases, test.steps, test.toCommit)
			if test.wantErr != "" {
				if err == nil || err.Error() != test.wantErr {
					t.Fatalf("err = %v, want %q", err, test.wantErr)
				}

				return
			}

			if err != nil || got != test.want {
				t.Errorf("resolveRollbackTarget() = (%q, %v), want %q", got, err, test.want)
			}
		})
	}
}

func TestHandleRollbackStopsBeforeActivation(t *testing.T) {
	handler, _ := newCommandHandlerTestSandbox(t)

	requireFailureContaining(t, handler.handleRollback(map[string]any{"appName": "../etc"}), "INVALID app.name")

	release, acquired := handler.deployLocks.tryAcquire(commandHandlerTestApp)
	if !acquired {
		t.Fatal("setup: could not take the app lock")
	}

	requireFailure(t, handler.handleRollback(map[string]any{"appName": commandHandlerTestApp}),
		appOperationBusyMessage(commandHandlerTestApp))
	release()

	args := map[string]any{"appName": commandHandlerTestApp, "toCommit": "abc", "steps": float64(2)}
	requireFailure(t, handler.handleRollback(args), "--toCommit and --steps are mutually exclusive")

	requireFailureContaining(t, handler.handleRollback(map[string]any{"appName": commandHandlerTestApp}),
		"failed to read releases")

	// Two releases without metadata: rollback stops before touching anything live.
	writeCommandHandlerRelease(t, handler, "100-aaaaaaa", "")
	writeCommandHandlerRelease(t, handler, "200-bbbbbbb", "")
	requireFailureContaining(t, handler.handleRollback(map[string]any{"appName": commandHandlerTestApp}),
		"failed to read metadata of previous release")
}

func TestReadMetadataNotFound(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	_, err := readMetadata(dir)
	if !errors.Is(err, errReleaseMetadataNotFound) ||
		!strings.HasPrefix(err.Error(), "metadata.json not found in tarball (checked [") {
		t.Errorf("err = %v", err)
	}

	// The root-level fallback is read when .nextdeploy/metadata.json is absent.
	writeCommandHandlerFile(t, filepath.Join(dir, "metadata.json"), `{"app_name":"fallback"}`)

	meta, err := readMetadata(dir)
	if err != nil || meta.AppName != "fallback" {
		t.Errorf("fallback = (%+v, %v)", meta, err)
	}
}

func TestPortProbes(t *testing.T) {
	t.Parallel()

	port, release, err := findFreePort()
	if err != nil {
		t.Fatal(err)
	}

	if isPortAvailable(port) {
		t.Error("a reserved port reported available")
	}

	// Whether the port is free again is not asserted: a parallel test may
	// take it the moment it is released.
	err = release()
	if err != nil {
		t.Fatal(err)
	}
}

func TestNormalizeHealthPath(t *testing.T) {
	t.Parallel()

	tests := map[string]string{"": "/", "/": "/", "healthz": "/healthz", "/api/health?x=1": "/api/health?x=1"}
	for input, want := range tests {
		if got := normalizeHealthPath(input); got != want {
			t.Errorf("normalizeHealthPath(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestWaitForHealthyKeepsQueryInHealthPath(t *testing.T) {
	t.Parallel()

	var (
		gotURI    string
		requestMu sync.Mutex
	)

	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, req *http.Request) {
		requestMu.Lock()
		gotURI = req.URL.RequestURI()
		requestMu.Unlock()
		writer.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	err := waitForHealthy(portOf(t, server), "api/health?deep=1", 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}

	requestMu.Lock()
	defer requestMu.Unlock()

	if gotURI != "/api/health?deep=1" {
		t.Errorf("probed %q, want /api/health?deep=1", gotURI)
	}
}

func TestHealthProbeHealthy(t *testing.T) {
	t.Parallel()

	newProbe := func(t *testing.T, port int) *healthProbe {
		t.Helper()

		addr := fmt.Sprintf("127.0.0.1:%d", port)

		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+addr+"/", http.NoBody)
		if err != nil {
			t.Fatal(err)
		}

		return &healthProbe{
			addr:   addr,
			url:    "http://" + addr + "/",
			dialer: &net.Dialer{Timeout: time.Second},
			client: &http.Client{Timeout: time.Second},
			req:    req,
		}
	}

	serving := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.WriteHeader(http.StatusNotFound) // Below 500 counts as serving.
	}))
	defer serving.Close()

	broken := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.WriteHeader(http.StatusBadGateway)
	}))
	defer broken.Close()

	if !newProbe(t, portOf(t, serving)).healthy(t.Context()) {
		t.Error("404 should count as healthy")
	}

	if newProbe(t, portOf(t, broken)).healthy(t.Context()) {
		t.Error("502 should not count as healthy")
	}

	if newProbe(t, closedLoopbackPort(t)).healthy(t.Context()) {
		t.Error("a closed port should not count as healthy")
	}
}

func TestOpenSharedStaticRoot(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	_, err := openSharedStaticRoot(filepath.Join(dir, "missing"))
	if !errors.Is(err, errSharedStaticMissing) {
		t.Errorf("missing err = %v", err)
	}

	file := filepath.Join(dir, "file")
	writeCommandHandlerFile(t, file, "x")

	_, err = openSharedStaticRoot(file)
	if !errors.Is(err, errSharedStaticNotDirectory) || err.Error() != "shared static path "+file+" is not a real directory" {
		t.Errorf("file err = %v", err)
	}

	realDir := filepath.Join(dir, "real")
	writeCommandHandlerDir(t, realDir)

	link := filepath.Join(dir, "link")

	err = os.Symlink(realDir, link)
	if err != nil {
		t.Fatal(err)
	}

	_, err = openSharedStaticRoot(link)
	if !errors.Is(err, errSharedStaticNotDirectory) {
		t.Errorf("symlink err = %v", err)
	}

	root, err := openSharedStaticRoot(realDir)
	if err != nil {
		t.Fatal(err)
	}

	closeRootBestEffort(root)
}

func TestRemoveUnreferencedStaticMissingDirIsNoop(t *testing.T) {
	t.Parallel()

	err := removeUnreferencedStatic(filepath.Join(t.TempDir(), "missing"), nil)
	if err != nil {
		t.Errorf("missing shared static dir err = %v", err)
	}
}

func TestRemoveEmptyStaticDirs(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	writeCommandHandlerDir(t, filepath.Join(dir, "a", "b"))
	writeCommandHandlerFile(t, filepath.Join(dir, "keep", "f.js"), "x")

	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer closeRootBestEffort(root)

	err = removeEmptyStaticDirs(root, []string{"a", filepath.Join("a", "b"), "keep", "gone"})
	if err != nil {
		t.Fatal(err)
	}

	if commandHandlerPathExists(filepath.Join(dir, "a")) {
		t.Error("empty directories were not removed")
	}

	if !commandHandlerPathExists(filepath.Join(dir, "keep", "f.js")) {
		t.Error("a directory with files was removed")
	}
}

func TestCloseRootBestEffortIsQuietOnSuccess(t *testing.T) {
	captured := captureCommandHandlerLog(t)

	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	closeRootBestEffort(root)

	if captured.String() != "" {
		t.Errorf("a clean close logged: %q", captured.String())
	}
}

func TestCollectStaticFiles(t *testing.T) {
	t.Parallel()

	needed := make(map[string]struct{})

	err := collectStaticFiles(filepath.Join(t.TempDir(), "missing"), needed)
	if err != nil || len(needed) != 0 {
		t.Errorf("missing dir = (%v, %v)", needed, err)
	}

	static := t.TempDir()
	writeCommandHandlerFile(t, filepath.Join(static, "chunks", "a.js"), "a")
	writeCommandHandlerFile(t, filepath.Join(static, "b.css"), "b")

	err = os.Symlink(filepath.Join(static, "b.css"), filepath.Join(static, "link.css"))
	if err != nil {
		t.Fatal(err)
	}

	err = collectStaticFiles(static, needed)
	if err != nil {
		t.Fatal(err)
	}

	want := map[string]struct{}{filepath.Join("chunks", "a.js"): {}, "b.css": {}}
	if !reflect.DeepEqual(needed, want) {
		t.Errorf("needed = %v, want %v", needed, want)
	}
}

func TestCopyDir(t *testing.T) {
	t.Parallel()

	src := t.TempDir()
	writeCommandHandlerFile(t, filepath.Join(src, "server.js"), "server")
	writeCommandHandlerFile(t, filepath.Join(src, "nested", "deep", "page.html"), "page")
	writeCommandHandlerDir(t, filepath.Join(src, "empty"))

	err := os.Symlink("../server.js", filepath.Join(src, "nested", "link.js"))
	if err != nil {
		t.Fatal(err)
	}

	dst := filepath.Join(t.TempDir(), "release")

	err = copyDir(src, dst)
	if err != nil {
		t.Fatal(err)
	}

	if got := readCommandHandlerFile(t, filepath.Join(dst, "nested", "deep", "page.html")); got != "page" {
		t.Errorf("nested file = %q", got)
	}

	info, err := os.Stat(filepath.Join(dst, "empty"))
	if err != nil || !info.IsDir() {
		t.Errorf("empty directory not copied: %v", err)
	}

	target, err := os.Readlink(filepath.Join(dst, "nested", "link.js"))
	if err != nil || target != "../server.js" {
		t.Errorf("symlink target = %q (%v), want it copied unchanged", target, err)
	}
}

func TestCopyDirFailures(t *testing.T) {
	t.Parallel()

	err := copyDir(filepath.Join(t.TempDir(), "missing"), filepath.Join(t.TempDir(), "dst"))
	if err == nil || !strings.Contains(err.Error(), "copy ") {
		t.Errorf("missing source err = %v", err)
	}

	blocker := filepath.Join(t.TempDir(), "file")
	writeCommandHandlerFile(t, blocker, "x")

	err = copyDir(t.TempDir(), filepath.Join(blocker, "dst"))
	if err == nil || !strings.Contains(err.Error(), "create copy destination") {
		t.Errorf("blocked destination err = %v", err)
	}
}

func TestRestoreSidecarsWithoutChanges(t *testing.T) {
	handler, root := newCommandHandlerTestSandbox(t)
	handler.caddyManager.mainCaddyfile = filepath.Join(root, "Caddyfile")

	// No apps directory: nothing to do, and Caddy is never touched.
	handler.paths.apps = filepath.Join(root, "no-apps")

	err := handler.RestoreSidecars()
	if err != nil || commandHandlerPathExists(handler.caddyManager.mainCaddyfile) {
		t.Fatalf("no apps: err=%v caddyfile written=%v", err, commandHandlerPathExists(handler.caddyManager.mainCaddyfile))
	}

	handler.paths.apps = filepath.Join(root, "apps")
	// Skipped: a file, an invalid name, and an app with no active release.
	writeCommandHandlerFile(t, filepath.Join(handler.paths.apps, "stray-file"), "x")
	writeCommandHandlerDir(t, filepath.Join(handler.paths.apps, "Bad Name"))
	writeCommandHandlerDir(t, filepath.Join(handler.paths.apps, "fresh"))
	// Fails: current points outside releases/.
	writeCommandHandlerDir(t, filepath.Join(handler.paths.apps, commandHandlerTestApp))

	err = os.Symlink(root, filepath.Join(handler.paths.apps, commandHandlerTestApp, "current"))
	if err != nil {
		t.Fatal(err)
	}

	err = handler.RestoreSidecars()
	if !errors.Is(err, errSidecarRestoreWarnings) {
		t.Fatalf("err = %v, want sidecar restore warnings", err)
	}

	want := "sidecar restore warnings: " + commandHandlerTestApp + ": current release is outside releases directory"
	if err.Error() != want {
		t.Errorf("err = %q, want %q", err.Error(), want)
	}
}

func TestRestoreSidecarsCannotWriteCaddyfile(t *testing.T) {
	handler, _ := newCommandHandlerTestSandbox(t)

	// The main Caddyfile's directory does not exist, so EnsureMainCaddyfile fails.
	err := handler.RestoreSidecars()
	if err == nil || !strings.Contains(err.Error(), "ensure Caddyfile before sidecar restore") {
		t.Errorf("err = %v", err)
	}
}

func TestReloadRestoredSidecarCaddyStopsAtValidation(t *testing.T) {
	handler, _ := newCommandHandlerTestSandbox(t)

	// The main Caddyfile does not exist, so validation fails before any reload.
	err := handler.reloadRestoredSidecarCaddy()
	if err == nil || !strings.Contains(err.Error(), "validate restored sidecar Caddy config") {
		t.Errorf("err = %v", err)
	}
}

func TestActiveSidecarRelease(t *testing.T) {
	handler, _ := newCommandHandlerTestSandbox(t)

	appDir := filepath.Join(handler.paths.apps, commandHandlerTestApp)
	releaseDir := writeCommandHandlerRelease(t, handler, "100-aaaaaaa",
		`{"output_mode":"standalone","go_sidecar":{"enabled":false}}`)

	err := os.Symlink(releaseDir, filepath.Join(appDir, "current"))
	if err != nil {
		t.Fatal(err)
	}

	gotDir, meta, err := activeSidecarRelease(appDir)
	if err != nil || meta != nil || gotDir != "" {
		t.Errorf("sidecar off = (%q, %v, %v), want nothing to restore", gotDir, meta, err)
	}
}

func TestRestorableSidecar(t *testing.T) {
	t.Parallel()

	enabled := enabledSidecarMeta()
	if !restorableSidecar(enabled) {
		t.Error("enabled standalone sidecar should be restorable")
	}

	exported := enabledSidecarMeta()
	exported.OutputMode = nextcore.OutputModeExport

	if restorableSidecar(exported) {
		t.Error("export mode has no Node.js server to restore behind")
	}

	disabled := enabledSidecarMeta()
	disabled.GoSidecar.Enabled = false

	if restorableSidecar(disabled) {
		t.Error("disabled sidecar should not be restorable")
	}

	if restorableSidecar(new(nextcore.NextCorePayload)) {
		t.Error("missing sidecar config should not be restorable")
	}
}

func TestHandleDestroyCleansUpWithoutServices(t *testing.T) {
	handler, _ := newCommandHandlerTestSandbox(t)

	writeCommandHandlerRelease(t, handler, "100-aaaaaaa", "{}")
	writeCommandHandlerFile(t, filepath.Join(handler.paths.uploads, "nextdeploy_"+commandHandlerTestApp+"_1700000000.tar.gz"), "x")
	writeCommandHandlerFile(t, filepath.Join(handler.paths.uploads, "nextdeploy_other_1700000000.tar.gz"), "x")
	writeCommandHandlerFile(t, filepath.Join(handler.paths.containerLogs, commandHandlerTestApp+".log"), "x")
	handler.stateManager.SetPort(commandHandlerTestApp, 4000)

	resp := handler.handleDestroy(map[string]any{"appName": commandHandlerTestApp})

	// Caddy cannot reload in the sandbox, so destroy finishes with a warning.
	if !resp.Success || !strings.Contains(resp.Message, "destruction completed with warnings") ||
		!strings.Contains(resp.Message, "failed to reload Caddy") {
		t.Fatalf("destroy = %+v", resp)
	}

	if commandHandlerPathExists(filepath.Join(handler.paths.apps, commandHandlerTestApp)) {
		t.Error("app directory survived destroy")
	}

	if commandHandlerPathExists(filepath.Join(handler.paths.uploads, "nextdeploy_"+commandHandlerTestApp+"_1700000000.tar.gz")) {
		t.Error("app upload survived destroy")
	}

	if !commandHandlerPathExists(filepath.Join(handler.paths.uploads, "nextdeploy_other_1700000000.tar.gz")) {
		t.Error("another app's upload was removed")
	}

	if commandHandlerPathExists(filepath.Join(handler.paths.containerLogs, commandHandlerTestApp+".log")) {
		t.Error("legacy log survived destroy")
	}

	if port := handler.stateManager.GetPort(commandHandlerTestApp); port != 0 {
		t.Errorf("state port = %d, want 0", port)
	}
}

func TestHandleDestroyBusy(t *testing.T) {
	handler, _ := newCommandHandlerTestSandbox(t)

	release, acquired := handler.deployLocks.tryAcquire(commandHandlerTestApp)
	if !acquired {
		t.Fatal("setup: could not take the app lock")
	}
	defer release()

	requireFailure(t, handler.handleDestroy(map[string]any{"appName": commandHandlerTestApp}),
		appOperationBusyMessage(commandHandlerTestApp))
}

func TestRemoveAppServicesWithoutSystemdDir(t *testing.T) {
	handler, root := newCommandHandlerTestSandbox(t)

	if warnings := handler.removeAppServices(commandHandlerTestApp); len(warnings) != 0 {
		t.Errorf("no units: warnings = %v", warnings)
	}

	handler.processManager.systemdDir = filepath.Join(root, "missing-systemd")

	warnings := handler.removeAppServices(commandHandlerTestApp)
	if len(warnings) != 1 || !strings.HasPrefix(warnings[0], "failed to find app services: ") {
		t.Errorf("missing systemd dir: warnings = %v", warnings)
	}
}

func TestRemoveAppCaddyConfig(t *testing.T) {
	handler, root := newCommandHandlerTestSandbox(t)

	fragment := filepath.Join(root, "caddy", commandHandlerTestApp+".caddy")
	writeCommandHandlerFile(t, fragment, "example.com {\n}\n")

	warnings := handler.removeAppCaddyConfig(commandHandlerTestApp)
	if len(warnings) != 1 || !strings.HasPrefix(warnings[0], "failed to reload Caddy: ") {
		t.Errorf("warnings = %v, want only the sandbox reload failure", warnings)
	}
}

func TestRemoveStaleServicesKeepsLiveUnit(t *testing.T) {
	handler, root := newCommandHandlerTestSandbox(t)

	live := "nextdeploy-" + commandHandlerTestApp + "-200.service"
	writeCommandHandlerFile(t, filepath.Join(root, "systemd", live), "[Unit]\n")

	handler.removeStaleServices(commandHandlerTestApp, live)

	if !commandHandlerPathExists(filepath.Join(root, "systemd", live)) {
		t.Error("the live unit was removed")
	}

	// A missing systemd dir is skipped quietly.
	handler.processManager.systemdDir = filepath.Join(root, "missing-systemd")
	handler.removeStaleServices(commandHandlerTestApp, live)
}

func TestPruneAppHistory(t *testing.T) {
	handler, _ := newCommandHandlerTestSandbox(t)

	for index := range 7 {
		releaseID := fmt.Sprintf("%d-sha", 100+index)
		releaseDir := writeCommandHandlerRelease(t, handler, releaseID, `{"dist_dir":".next"}`)
		writeCommandHandlerFile(t, filepath.Join(releaseDir, ".next", "static", releaseID+".js"), "x")
		writeCommandHandlerFile(t, filepath.Join(handler.paths.apps, commandHandlerTestApp, "shared_static", releaseID+".js"), "x")
	}

	handler.pruneAppHistory(commandHandlerTestApp, "")

	entries, err := os.ReadDir(filepath.Join(handler.paths.apps, commandHandlerTestApp, "releases"))
	if err != nil {
		t.Fatal(err)
	}

	if names := releaseDirNames(entries); !slices.Equal(names, []string{"102-sha", "103-sha", "104-sha", "105-sha", "106-sha"}) {
		t.Errorf("kept releases = %v", names)
	}

	shared := filepath.Join(handler.paths.apps, commandHandlerTestApp, "shared_static")
	if commandHandlerPathExists(filepath.Join(shared, "100-sha.js")) || !commandHandlerPathExists(filepath.Join(shared, "106-sha.js")) {
		t.Error("shared static was not pruned to the retained releases")
	}
}

func TestPruneAppHistoryLogsStaticFailure(t *testing.T) {
	handler, _ := newCommandHandlerTestSandbox(t)
	captured := captureCommandHandlerLog(t)

	// A retained release without metadata makes static cleanup refuse to run.
	writeCommandHandlerRelease(t, handler, "100-sha", "")
	handler.pruneAppHistory(commandHandlerTestApp, "")

	if !strings.Contains(captured.String(), "failed to prune shared static assets") {
		t.Errorf("static prune failure was not logged: %q", captured.String())
	}
}

func TestHandleStopAppWithoutServices(t *testing.T) {
	handler, root := newCommandHandlerTestSandbox(t)

	requireFailure(t, handler.handleStopApp(map[string]any{"appName": commandHandlerTestApp}),
		"no services found for app "+commandHandlerTestApp)

	handler.processManager.systemdDir = filepath.Join(root, "missing-systemd")
	requireFailureContaining(t, handler.handleStopApp(map[string]any{"appName": commandHandlerTestApp}),
		"failed to find app services")
}

// fakeCandidateServiceRunner records calls in place of systemctl.
type fakeCandidateServiceRunner struct {
	startErr  error
	removeErr error
	started   []string
	removed   []string
}

func (runner *fakeCandidateServiceRunner) StartService(serviceName string) error {
	runner.started = append(runner.started, serviceName)

	return runner.startErr
}

func (runner *fakeCandidateServiceRunner) RemoveService(serviceName string) error {
	runner.removed = append(runner.removed, serviceName)

	return runner.removeErr
}

func TestStartCandidateService(t *testing.T) {
	tests := []struct {
		name        string
		startErr    error
		removeErr   error
		wantRemoved bool
		wantLog     string
	}{
		{name: "starts", startErr: nil, removeErr: nil, wantRemoved: false, wantLog: ""},
		{name: "failed start is removed", startErr: errCommandHandlerTestStart, removeErr: nil, wantRemoved: true, wantLog: ""},
		{
			name: "failed removal is logged", startErr: errCommandHandlerTestStart, removeErr: errCommandHandlerTestRemove,
			wantRemoved: true, wantLog: "after failed start",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			captured := captureCommandHandlerLog(t)

			runner := &fakeCandidateServiceRunner{
				startErr: test.startErr, removeErr: test.removeErr, started: nil, removed: nil,
			}

			activation := commandHandlerTestActivation(t.TempDir())
			activation.serviceName = "nextdeploy-chapp-1.service"
			reservationOpen := true
			activation.releasePort = func() error {
				reservationOpen = false

				return nil
			}

			err := activation.startCandidateService(runner)
			if !errors.Is(err, test.startErr) {
				t.Fatalf("err = %v, want %v", err, test.startErr)
			}

			if reservationOpen || activation.releasePort != nil {
				t.Error("the port reservation must close before the unit starts")
			}

			if len(runner.started) != 1 || (len(runner.removed) == 1) != test.wantRemoved {
				t.Errorf("started = %v, removed = %v, want removal %v", runner.started, runner.removed, test.wantRemoved)
			}

			if test.wantLog != "" && !strings.Contains(captured.String(), test.wantLog) {
				t.Errorf("log = %q, want %q", captured.String(), test.wantLog)
			}
		})
	}
}

// commandHandlerSandboxActivation is a first-deploy activation for
// commandHandlerTestApp, wired to the sandbox handler.
func commandHandlerSandboxActivation(handler *CommandHandler, releaseDir string) *releaseActivation {
	activation := commandHandlerTestActivation(filepath.Join(handler.paths.apps, commandHandlerTestApp))
	activation.ch = handler
	activation.ctx = newReleaseContext(commandHandlerTestApp, "example.com", releaseDir,
		filepath.Base(releaseDir), "", "", new(nextcore.NextCorePayload))
	activation.port = 4100

	return activation
}

func TestPointCurrentAtCandidate(t *testing.T) {
	handler, _ := newCommandHandlerTestSandbox(t)
	releaseDir := writeCommandHandlerRelease(t, handler, "200-bbbbbbb", "")
	activation := commandHandlerSandboxActivation(handler, releaseDir)

	err := activation.pointCurrentAtCandidate()
	if err != nil {
		t.Fatal(err)
	}

	target, err := os.Readlink(activation.currentSymlink)
	if err != nil || target != releaseDir {
		t.Errorf("current -> %q (%v), want %q", target, err, releaseDir)
	}

	if got := readCommandHandlerFile(t, activation.portFilePath); got != "4100\n" {
		t.Errorf("port file = %q", got)
	}
}

func TestPointCurrentAtCandidateRollsBackOnFailure(t *testing.T) {
	t.Run("port file cannot be written", func(t *testing.T) {
		handler, _ := newCommandHandlerTestSandbox(t)
		previous := writeCommandHandlerRelease(t, handler, "100-aaaaaaa", "")
		candidate := writeCommandHandlerRelease(t, handler, "200-bbbbbbb", "")
		activation := commandHandlerSandboxActivation(handler, candidate)

		err := os.Symlink(previous, activation.currentSymlink)
		if err != nil {
			t.Fatal(err)
		}

		activation.previousTarget, activation.hadCurrent = previous, true
		activation.portFilePath = filepath.Join(handler.paths.apps, commandHandlerTestApp, "missing", "port")
		activation.fragmentChanged = true

		err = activation.pointCurrentAtCandidate()
		if err == nil || !strings.HasPrefix(err.Error(), "failed to persist active app port: ") {
			t.Fatalf("err = %v", err)
		}

		target, err := os.Readlink(activation.currentSymlink)
		if err != nil || target != previous {
			t.Errorf("current -> %q (%v), want it restored to %q", target, err, previous)
		}

		if activation.fragmentChanged {
			t.Error("abortCaddy must clear fragmentChanged so undo does not restore twice")
		}
	})

	t.Run("current cannot be replaced", func(t *testing.T) {
		handler, _ := newCommandHandlerTestSandbox(t)
		candidate := writeCommandHandlerRelease(t, handler, "200-bbbbbbb", "")
		activation := commandHandlerSandboxActivation(handler, candidate)
		writeCommandHandlerFile(t, filepath.Join(activation.currentSymlink, "keep"), "x")

		err := activation.pointCurrentAtCandidate()
		if err == nil || !strings.HasPrefix(err.Error(), "failed to switch current symlink: ") {
			t.Fatalf("err = %v", err)
		}

		if commandHandlerPathExists(activation.currentSymlink + ".tmp") {
			t.Error("temporary current link left behind")
		}
	})

	t.Run("candidate link cannot be created", func(t *testing.T) {
		handler, root := newCommandHandlerTestSandbox(t)
		activation := commandHandlerSandboxActivation(handler, filepath.Join(root, "r"))
		activation.currentSymlink = filepath.Join(root, "missing", "current")

		err := activation.pointCurrentAtCandidate()
		if err == nil || !strings.HasPrefix(err.Error(), "failed to create candidate current symlink: ") {
			t.Fatalf("err = %v", err)
		}
	})
}

func TestActivateReleaseUndoesFailedStart(t *testing.T) {
	handler, _ := newCommandHandlerTestSandbox(t)
	writeCommandHandlerFile(t, filepath.Join(handler.secretsDir, commandHandlerTestApp+".json"), "{not json")

	releaseDir := writeCommandHandlerRelease(t, handler, "200-bbbbbbb", "")
	ctx := newReleaseContext(commandHandlerTestApp, "example.com", releaseDir, "200-bbbbbbb", "", "",
		new(nextcore.NextCorePayload))

	resp := handler.activateRelease(ctx)
	requireFailureContaining(t, resp, "failed to render secrets env file")

	if port := handler.stateManager.GetPort(commandHandlerTestApp); port != 0 {
		t.Errorf("state port = %d, want the pre-deploy value 0", port)
	}

	if commandHandlerPathExists(filepath.Join(handler.paths.apps, commandHandlerTestApp, "port")) {
		t.Error("a failed first deploy left an app port file")
	}

	if commandHandlerPathExists(filepath.Join(handler.paths.apps, commandHandlerTestApp, "current")) {
		t.Error("a failed deploy created the current link")
	}
}

func TestActivateReleaseReportsInspectionFailure(t *testing.T) {
	handler, _ := newCommandHandlerTestSandbox(t)

	// A directory where the port file belongs cannot be read as a file.
	writeCommandHandlerDir(t, filepath.Join(handler.paths.apps, commandHandlerTestApp, "port"))

	releaseDir := writeCommandHandlerRelease(t, handler, "200-bbbbbbb", "")
	ctx := newReleaseContext(commandHandlerTestApp, "example.com", releaseDir, "200-bbbbbbb", "", "",
		new(nextcore.NextCorePayload))

	requireFailureContaining(t, handler.activateRelease(ctx), "failed to inspect current app port file")
}

// The server directories are pinned literally: existing servers keep their
// apps, uploads and logs there.
func TestHandlerDirsDefaultToServerPaths(t *testing.T) {
	t.Parallel()

	want := daemonPaths{
		apps:          "/opt/nextdeploy/apps",
		uploads:       "/opt/nextdeploy/uploads",
		workTmp:       "/opt/nextdeploy/tmp",
		containerLogs: "/var/log/containers",
	}

	if got := *new(CommandHandler).dirs(); got != want {
		t.Errorf("zero handler dirs = %+v, want %+v", got, want)
	}

	if got := *defaultDaemonPaths(); got != want {
		t.Errorf("defaultDaemonPaths = %+v, want %+v", got, want)
	}

	if got := NewSidecarManager().appsRoot; got != want.apps {
		t.Errorf("NewSidecarManager root = %q, want %q", got, want.apps)
	}

	handler := new(CommandHandler)
	handler.paths = sandboxPaths("/tmp/sandbox")

	if got := handler.dirs().apps; got != "/tmp/sandbox/apps" {
		t.Errorf("configured apps dir = %q, want /tmp/sandbox/apps", got)
	}
}

// copyDir runs when uploads and apps sit on different filesystems. It
// created every file with root.Create (0666 minus umask), so a 0755 binary
// lost its execute bits and releaseTreeMode then kept it non-executable.
func TestCopyDirKeepsFileModes(t *testing.T) {
	t.Parallel()

	src, dst := t.TempDir(), t.TempDir()
	binary := filepath.Join(src, "node_modules", ".bin", "next")
	writeCommandHandlerFile(t, binary, "#!/bin/sh\n")

	err := os.Chmod(binary, 0o755) // #nosec G302 -- an executable as shipped, the case under test.
	if err != nil {
		t.Fatal(err)
	}

	writeCommandHandlerFile(t, filepath.Join(src, "page.html"), "page")

	err = os.Chmod(filepath.Join(src, "page.html"), 0o640) // #nosec G302 -- the mode is the assertion.
	if err != nil {
		t.Fatal(err)
	}

	err = copyDir(src, dst)
	if err != nil {
		t.Fatal(err)
	}

	for rel, want := range map[string]os.FileMode{"node_modules/.bin/next": 0o755, "page.html": 0o640} {
		info, statErr := os.Stat(filepath.Join(dst, rel))
		if statErr != nil {
			t.Fatal(statErr)
		}

		if got := info.Mode().Perm(); got != want {
			t.Errorf("%s mode = %v, want %v", rel, got, want)
		}
	}
}
