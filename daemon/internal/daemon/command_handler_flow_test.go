package daemon

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// End-to-end activation tests. Every external tool is a stand-in: systemctl
// for units goes through flowSystemd (the ProcessManager runner), and caddy
// and systemctl for Caddy reloads are shell fakes first on PATH, installed by
// installFlowCaddyTools. No test here can touch the host's Caddy or systemd.

const (
	flowDomain      = "chapp.example.com"
	flowUnitPortKey = "Environment=PORT="
)

var (
	errFlowSystemctl   = errors.New("exit status 1")
	errFlowUnitNoPort  = errors.New("unit file has no PORT line")
	errFlowUnitUnknown = errors.New("unit file not found")
)

// flowSystemd stands in for systemctl and journalctl. It records every call,
// fails the verbs listed in failures, and on `start` or `restart` serves HTTP
// 200 on the unit's PORT as the release's Node.js server would. Like a
// Type=simple unit, a start whose port is taken still succeeds: "Node.js"
// logs EADDRINUSE to the unit's journal instead.
type flowSystemd struct {
	t        *testing.T
	unitDir  string
	failures map[string]error

	mu    sync.Mutex
	calls []string
	// journal holds each unit's journal lines; journalctl --since filters
	// them by the time each was logged.
	journal map[string][]flowJournalLine
	// activeSince is when each unit last entered the active state, as
	// `systemctl show -p ActiveEnterTimestamp` reports it. start and
	// restart set it; a unit with none reports nothing.
	activeSince map[string]time.Time
	// squatNextStart makes the next start lose the race for its port:
	// another process takes the port just before "Node.js" binds it.
	squatNextStart bool
}

// useFlowSystemd installs a flowSystemd as handler's systemctl.
func useFlowSystemd(t *testing.T, handler *CommandHandler, failures map[string]error) *flowSystemd {
	t.Helper()

	fake := &flowSystemd{
		t:        t,
		unitDir:  handler.processManager.systemdDir,
		failures: failures,
		mu:       sync.Mutex{},
		calls:    nil,
		journal:  make(map[string][]flowJournalLine),

		activeSince: make(map[string]time.Time),

		squatNextStart: false,
	}
	handler.processManager.runner = fake.run
	handler.processManager.skipReloadSettle = true

	return fake
}

func (f *flowSystemd) run(ctx context.Context, name string, args ...string) ([]byte, error) {
	f.mu.Lock()
	f.calls = append(f.calls, strings.Join(args, " "))
	f.mu.Unlock()

	if len(args) == 0 {
		return nil, nil
	}

	if filepath.Base(name) == "journalctl" {
		return f.readJournal(args), nil
	}

	failure := f.failures[args[0]]
	if failure != nil {
		return []byte("systemctl " + args[0] + " failed"), failure
	}

	if args[0] == "show" {
		return f.showActiveSince(args[len(args)-1]), nil
	}

	if args[0] == "start" || args[0] == "restart" {
		f.mu.Lock()
		f.activeSince[args[len(args)-1]] = time.Now()
		f.mu.Unlock()

		err := f.serveUnit(ctx, args[len(args)-1])
		if err != nil {
			return []byte(err.Error()), err
		}
	}

	return nil, nil
}

// flowJournalLine is one journal line and when it was logged.
type flowJournalLine struct {
	at   time.Time
	text string
}

// readJournal answers `journalctl -u UNIT ... [--since @SECONDS]`.
func (f *flowSystemd) readJournal(args []string) []byte {
	since := int64(0)

	index := slices.Index(args, "--since")
	if index >= 0 && index+1 < len(args) {
		parsed, err := strconv.ParseInt(strings.TrimPrefix(args[index+1], "@"), 10, 64)
		if err == nil {
			since = parsed
		}
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	var lines []string

	for _, line := range f.journal[args[1]] {
		if line.at.Unix() >= since {
			lines = append(lines, line.text)
		}
	}

	return []byte(strings.Join(lines, "\n"))
}

// showActiveSince answers `systemctl show --timestamp=unix -p
// ActiveEnterTimestamp --value UNIT`: "@<seconds>", or "" for a unit that
// never went active.
func (f *flowSystemd) showActiveSince(unit string) []byte {
	f.mu.Lock()
	defer f.mu.Unlock()

	at, ok := f.activeSince[unit]
	if !ok {
		return []byte("\n")
	}

	return []byte("@" + strconv.FormatInt(at.Unix(), 10) + "\n")
}

// serveUnit starts an HTTP server on the PORT the unit file names.
func (f *flowSystemd) serveUnit(ctx context.Context, unit string) error {
	data, err := os.ReadFile(filepath.Clean(filepath.Join(f.unitDir, unit)))
	if err != nil {
		return fmt.Errorf("%w: %w", errFlowUnitUnknown, err)
	}

	port := 0

	for line := range strings.SplitSeq(string(data), "\n") {
		value, found := strings.CutPrefix(line, flowUnitPortKey)
		if found {
			port, err = strconv.Atoi(value)
			if err != nil {
				return fmt.Errorf("parse unit port: %w", err)
			}
		}
	}

	if port == 0 {
		return errFlowUnitNoPort
	}

	f.mu.Lock()
	squat := f.squatNextStart
	f.squatNextStart = false
	f.mu.Unlock()

	if squat {
		squatFlowPort(ctx, f.t, port)
	}

	var listenConfig net.ListenConfig

	listener, err := listenConfig.Listen(ctx, "tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if errors.Is(err, syscall.EADDRINUSE) {
		f.logPortInUse(unit, port)

		return nil
	}

	if err != nil {
		return fmt.Errorf("listen on unit port: %w", err)
	}

	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	closeErr := server.Listener.Close()
	if closeErr != nil {
		return fmt.Errorf("close default listener: %w", closeErr)
	}

	server.Listener = listener
	server.Start()
	f.t.Cleanup(server.Close)

	return nil
}

// logPortInUse records the line Node.js prints when its port is taken.
func (f *flowSystemd) logPortInUse(unit string, port int) {
	f.logPortInUseAt(unit, port, time.Now())
}

// logPortInUseAt is logPortInUse for a line logged at a given time.
func (f *flowSystemd) logPortInUseAt(unit string, port int, at time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.journal[unit] = append(f.journal[unit], flowJournalLine{
		at: at, text: "Error: listen EADDRINUSE: address already in use 127.0.0.1:" + strconv.Itoa(port),
	})
}

// squatFlowPort holds port for the rest of the test as a process that is not
// the app would: it accepts connections and drops them without a response.
func squatFlowPort(ctx context.Context, t *testing.T, port int) {
	t.Helper()

	var listenConfig net.ListenConfig

	listener, err := listenConfig.Listen(ctx, "tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		t.Fatalf("squat port %d: %v", port, err)
	}

	t.Cleanup(func() {
		closeErr := listener.Close()
		if closeErr != nil {
			t.Errorf("close squatter on port %d: %v", port, closeErr)
		}
	})

	go dropFlowConnections(listener)
}

// dropFlowConnections accepts and closes connections until listener closes.
func dropFlowConnections(listener net.Listener) {
	for {
		conn, err := listener.Accept()
		if err != nil {
			return
		}

		err = conn.Close()
		if err != nil {
			return
		}
	}
}

func (f *flowSystemd) recorded() []string {
	f.mu.Lock()
	defer f.mu.Unlock()

	return slices.Clone(f.calls)
}

// installFlowCaddyTools puts fake caddy and systemctl binaries first on PATH.
// `caddy validate` fails only for the config path failValidate (never when
// empty); `caddy reload` and `systemctl` exit with reloadExit.
func installFlowCaddyTools(t *testing.T, failValidate string, reloadExit int) {
	t.Helper()

	installFlowCaddyScript(t, failValidate, reloadExit, "")
}

// flowRejectSidecarRule makes the fake `caddy validate` reject any config
// whose directory holds a route through the Go sidecar.
const flowRejectSidecarRule = "if [ \"$1\" = validate ] && grep -rq 'lb_policy first' \"$(dirname \"$3\")\"; " +
	"then exit 1; fi\n"

// installFlowCaddyScript is installFlowCaddyTools with an extra shell rule
// (such as flowRejectSidecarRule) run before the reload check; "" adds none.
func installFlowCaddyScript(t *testing.T, failValidate string, reloadExit int, extraRule string) {
	t.Helper()

	binDir := t.TempDir()
	caddyScript := fmt.Sprintf("#!/bin/sh\n"+
		"if [ \"$1\" = validate ] && [ \"$3\" = '%s' ]; then echo 'Error: invalid'; exit 1; fi\n"+
		extraRule+
		"if [ \"$1\" = reload ]; then exit %d; fi\n"+
		"exit 0\n", failValidate, reloadExit)
	systemctlScript := fmt.Sprintf("#!/bin/sh\nexit %d\n", reloadExit)

	for name, body := range map[string]string{"caddy": caddyScript, "systemctl": systemctlScript} {
		//nolint:gosec // G306: the fake tool must be executable to stand in for the real binary.
		err := os.WriteFile(filepath.Join(binDir, name), []byte(body), 0o700)
		if err != nil {
			t.Fatal(err)
		}
	}

	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// newFlowSandbox is a command handler sandbox whose main Caddyfile can be
// written, so activations get as far as `caddy validate`.
func newFlowSandbox(t *testing.T) *CommandHandler {
	t.Helper()

	handler, root := newCommandHandlerTestSandbox(t)
	handler.caddyManager.mainCaddyfile = filepath.Join(root, "Caddyfile")

	return handler
}

// flowMetadata is the metadata.json of a standalone release of the test app.
func flowMetadata() string {
	return fmt.Sprintf(`{"app_name":%q,"domain":%q,"output_mode":"standalone","dist_dir":".next"}`,
		commandHandlerTestApp, flowDomain)
}

// writeFlowReleases creates releases with static assets and points current
// at the newest. It returns the release dirs, oldest first.
func writeFlowReleases(t *testing.T, handler *CommandHandler, ids ...string) []string {
	t.Helper()

	dirs := make([]string, 0, len(ids))

	for _, id := range ids {
		dir := writeCommandHandlerRelease(t, handler, id, flowMetadata())
		writeCommandHandlerFile(t, filepath.Join(dir, ".next", "static", "chunks", id+".js"), id)
		dirs = append(dirs, dir)
	}

	err := os.Symlink(dirs[len(dirs)-1], filepath.Join(handler.paths.apps, commandHandlerTestApp, "current"))
	if err != nil {
		t.Fatal(err)
	}

	return dirs
}

func flowUnitName(releaseID string) string {
	return fmt.Sprintf("nextdeploy-%s-%s.service", commandHandlerTestApp, releaseID)
}

func flowCurrentTarget(t *testing.T, handler *CommandHandler) string {
	t.Helper()

	target, err := os.Readlink(filepath.Join(handler.paths.apps, commandHandlerTestApp, "current"))
	if err != nil {
		t.Fatal(err)
	}

	return target
}

func TestHandleRollbackActivatesPreviousRelease(t *testing.T) {
	installFlowCaddyTools(t, "", 0)

	handler := newFlowSandbox(t)
	systemd := useFlowSystemd(t, handler, nil)
	ids := []string{"1764700100-aaaaaaa", "1764700200-bbbbbbb", "1764700300-ccccccc", "1764700400-ddddddd", "1764700500-eeeeeee", "1764700600-fffffff", "1764700700-ggggggg"}
	dirs := writeFlowReleases(t, handler, ids...)

	// The live release's unit is stale once the rollback succeeds.
	staleUnit := filepath.Join(handler.processManager.systemdDir, flowUnitName("1764700700-ggggggg"))
	writeCommandHandlerFile(t, staleUnit, "[Unit]\n")

	tarball := filepath.Join(handler.paths.uploads, commandHandlerTestApp+".tar.gz")
	writeCommandHandlerFile(t, tarball, "kept: rollback has no upload")

	resp := handler.handleRollback(map[string]any{"appName": commandHandlerTestApp})
	if !resp.Success || resp.Message != "Successfully activated release 1764700600-fffffff for "+commandHandlerTestApp {
		t.Fatalf("handleRollback = %+v", resp)
	}

	if got := flowCurrentTarget(t, handler); got != dirs[5] {
		t.Errorf("current -> %q, want %q", got, dirs[5])
	}

	appDir := filepath.Join(handler.paths.apps, commandHandlerTestApp)
	port := strings.TrimSpace(readCommandHandlerFile(t, filepath.Join(appDir, "port")))

	if got := strings.TrimSpace(readCommandHandlerFile(t, filepath.Join(dirs[5], nextdeployDir, "node.port"))); got != port {
		t.Errorf("release node.port = %q, app port file = %q", got, port)
	}

	if strconv.Itoa(handler.stateManager.GetPort(commandHandlerTestApp)) != port {
		t.Errorf("state port = %d, port file = %q", handler.stateManager.GetPort(commandHandlerTestApp), port)
	}

	fragment := readCommandHandlerFile(t, filepath.Join(handler.caddyManager.configDir, commandHandlerTestApp+".caddy"))
	if !strings.Contains(fragment, flowDomain) || !strings.Contains(fragment, port) {
		t.Errorf("Caddy fragment does not route %s to port %s:\n%s", flowDomain, port, fragment)
	}

	if got := readCommandHandlerFile(t, filepath.Join(appDir, "shared_static", "chunks", "1764700600-fffffff.js")); got != "1764700600-fffffff" {
		t.Errorf("shared static asset = %q", got)
	}

	if commandHandlerPathExists(staleUnit) {
		t.Error("the previous release's unit was not removed")
	}

	if !commandHandlerPathExists(filepath.Join(handler.processManager.systemdDir, flowUnitName("1764700600-fffffff"))) {
		t.Error("the activated release has no unit file")
	}

	// The window counts releases at or older than the live one (600): 200-600
	// stay, 100 goes. 700, live a moment ago, is kept to roll forward to.
	if commandHandlerPathExists(dirs[0]) {
		t.Errorf("release %s outside the retention window was kept", filepath.Base(dirs[0]))
	}

	for _, kept := range dirs[1:] {
		if !commandHandlerPathExists(kept) {
			t.Errorf("release %s inside the retention window was pruned", filepath.Base(kept))
		}
	}

	if !commandHandlerPathExists(tarball) {
		t.Error("rollback removed an upload it does not own")
	}

	if !slices.Contains(systemd.recorded(), "start "+flowUnitName("1764700600-fffffff")) {
		t.Errorf("systemctl calls = %v, want the candidate started", systemd.recorded())
	}
}

func TestHandleRollbackUndoesFailedActivation(t *testing.T) {
	tests := []struct {
		name         string
		failures     map[string]error
		failValidate bool
		reloadExit   int
		want         string
		wantUnitGone bool
	}{
		{
			name:         "unit fails to start",
			failures:     map[string]error{"start": errFlowSystemctl},
			failValidate: false,
			reloadExit:   0,
			want:         "failed to start service",
			wantUnitGone: true,
		},
		{
			name:         "live Caddy config fails validation",
			failures:     nil,
			failValidate: true,
			reloadExit:   0,
			want:         "Caddy validation failed",
			wantUnitGone: true,
		},
		{
			name:         "Caddy reload fails",
			failures:     nil,
			failValidate: false,
			reloadExit:   1,
			want:         "failed to reload Caddy",
			wantUnitGone: true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			handler := newFlowSandbox(t)

			failValidate := ""
			if test.failValidate {
				failValidate = handler.caddyManager.mainCaddyfile
			}

			installFlowCaddyTools(t, failValidate, test.reloadExit)
			useFlowSystemd(t, handler, test.failures)

			dirs := writeFlowReleases(t, handler, "1764700100-aaaaaaa", "1764700200-bbbbbbb")
			appDir := filepath.Join(handler.paths.apps, commandHandlerTestApp)
			writeCommandHandlerFile(t, filepath.Join(appDir, "port"), "4999\n")

			resp := handler.handleRollback(map[string]any{"appName": commandHandlerTestApp})
			requireFailureContaining(t, resp, test.want)

			if got := flowCurrentTarget(t, handler); got != dirs[1] {
				t.Errorf("current -> %q after a failed rollback, want %q", got, dirs[1])
			}

			if got := readCommandHandlerFile(t, filepath.Join(appDir, "port")); got != "4999\n" {
				t.Errorf("port file = %q after a failed rollback", got)
			}

			unit := filepath.Join(handler.processManager.systemdDir, flowUnitName("1764700100-aaaaaaa"))
			if commandHandlerPathExists(unit) == test.wantUnitGone {
				t.Errorf("candidate unit exists = %v, want %v", commandHandlerPathExists(unit), !test.wantUnitGone)
			}

			fragment := filepath.Join(handler.caddyManager.configDir, commandHandlerTestApp+".caddy")
			if commandHandlerPathExists(fragment) {
				t.Error("a failed first activation left a Caddy fragment behind")
			}
		})
	}
}

func TestHandleShipActivatesUpload(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("as root, handleShip writes a real integrity manifest under /var/lib/nextdeploy")
	}

	installFlowCaddyTools(t, "", 0)

	handler := newFlowSandbox(t)
	updateRan := stubSelfUpdateForTest(t, handler)
	useFlowSystemd(t, handler, nil)

	tarball := filepath.Join(handler.paths.uploads, "upload.tar.gz")
	writeShipTarballForTest(t, tarball, map[string]string{
		"metadata.json":            flowMetadata(),
		".next/static/chunks/a.js": "a",
	})

	// A partial upload abandoned long ago by a dead connection, and one
	// another CLI is writing right now.
	stale := filepath.Join(handler.paths.uploads, "nextdeploy_"+commandHandlerTestApp+"_1700000000.tar.gz")
	fresh := filepath.Join(handler.paths.uploads, "nextdeploy_"+commandHandlerTestApp+"_1700000001.tar.gz")

	writeCommandHandlerFile(t, stale, "partial")
	writeCommandHandlerFile(t, fresh, "partial")

	staleTime := time.Now().Add(-2 * staleUploadAge)

	err := os.Chtimes(stale, staleTime, staleTime)
	if err != nil {
		t.Fatal(err)
	}

	resp := handler.handleShip(map[string]any{"tarball": tarball})

	waitForSelfUpdateStub(t, updateRan)

	if !resp.Success || !strings.HasSuffix(resp.Message, "-nogit for "+commandHandlerTestApp) {
		t.Fatalf("handleShip = %+v", resp)
	}

	if commandHandlerPathExists(tarball) {
		t.Error("the upload was not removed after a successful ship")
	}

	if commandHandlerPathExists(stale) {
		t.Error("the stale partial upload survived the ship")
	}

	if !commandHandlerPathExists(fresh) {
		t.Error("ship removed a fresh upload that may still be in progress")
	}

	target := flowCurrentTarget(t, handler)
	if filepath.Dir(target) != filepath.Join(handler.paths.apps, commandHandlerTestApp, "releases") {
		t.Errorf("current -> %q, want a release of %s", target, commandHandlerTestApp)
	}

	if got := readCommandHandlerFile(t, filepath.Join(target, "metadata.json")); got != flowMetadata() {
		t.Errorf("installed metadata = %q", got)
	}
}

func TestHandleShipFailsWhenReleaseCannotBePlaced(t *testing.T) {
	handler, _ := newCommandHandlerTestSandbox(t)
	updateRan := stubSelfUpdateForTest(t, handler)

	// The app directory is a file, so its releases directory cannot exist.
	writeCommandHandlerFile(t, filepath.Join(handler.paths.apps, commandHandlerTestApp), "not a directory")

	tarball := filepath.Join(handler.paths.uploads, "upload.tar.gz")
	writeShipTarballForTest(t, tarball, map[string]string{"metadata.json": flowMetadata()})

	resp := handler.handleShip(map[string]any{"tarball": tarball})

	waitForSelfUpdateStub(t, updateRan)
	requireFailureContaining(t, resp, "failed to create releases dir")

	leftovers, err := filepath.Glob(filepath.Join(handler.paths.workTmp, "unpack-*"))
	if err != nil || len(leftovers) != 0 {
		t.Errorf("unpack dirs left behind: %v (%v)", leftovers, err)
	}
}

func TestHandleRollbackReportsUnreadableTarget(t *testing.T) {
	handler, _ := newCommandHandlerTestSandbox(t)
	writeCommandHandlerRelease(t, handler, "1764700100-aaaaaaa", "{broken")
	writeCommandHandlerRelease(t, handler, "1764700200-bbbbbbb", flowMetadata())

	requireFailureContaining(t, handler.handleRollback(map[string]any{"appName": commandHandlerTestApp}),
		"failed to read metadata of previous release")
}

func TestHandleStopAppStopsEveryUnit(t *testing.T) {
	tests := []struct {
		name     string
		failures map[string]error
		want     string
		success  bool
	}{
		{
			name:     "all units stop",
			failures: nil,
			want:     "App " + commandHandlerTestApp + " stopped successfully",
			success:  true,
		},
		{
			name:     "disable fails",
			failures: map[string]error{"disable": errFlowSystemctl},
			want:     "Failed to stop some services for " + commandHandlerTestApp,
			success:  false,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			handler, _ := newCommandHandlerTestSandbox(t)
			systemd := useFlowSystemd(t, handler, test.failures)

			for _, id := range []string{"1764700100-aaaaaaa", "1764700200-bbbbbbb"} {
				writeCommandHandlerFile(t, filepath.Join(handler.processManager.systemdDir, flowUnitName(id)), "")
			}

			resp := handler.handleStopApp(map[string]any{"appName": commandHandlerTestApp})
			if resp.Success != test.success || !strings.HasPrefix(resp.Message, test.want) {
				t.Fatalf("handleStopApp = %+v, want success=%v %q", resp, test.success, test.want)
			}

			for _, id := range []string{"1764700100-aaaaaaa", "1764700200-bbbbbbb"} {
				if !slices.Contains(systemd.recorded(), "stop "+flowUnitName(id)) {
					t.Errorf("systemctl calls = %v, want %s stopped", systemd.recorded(), id)
				}
			}
		})
	}
}

func TestHandleStopAppRejectsBadName(t *testing.T) {
	t.Parallel()

	resp := new(CommandHandler).handleStopApp(map[string]any{"appName": "../etc"})
	if resp.Success {
		t.Fatalf("handleStopApp accepted an unsafe app name: %+v", resp)
	}
}

func TestHandleDestroyRemovesUnitsAndReloadsCaddy(t *testing.T) {
	installFlowCaddyTools(t, "", 0)

	handler := newFlowSandbox(t)
	systemd := useFlowSystemd(t, handler, nil)
	writeFlowReleases(t, handler, "1764700100-aaaaaaa")

	unit := filepath.Join(handler.processManager.systemdDir, flowUnitName("1764700100-aaaaaaa"))
	writeCommandHandlerFile(t, unit, "")

	fragment := filepath.Join(handler.caddyManager.configDir, commandHandlerTestApp+".caddy")
	writeCommandHandlerFile(t, fragment, flowDomain+" {\n}\n")

	resp := handler.handleDestroy(map[string]any{"appName": commandHandlerTestApp})
	if !resp.Success || resp.Message != "app "+commandHandlerTestApp+" successfully destroyed with deep cleanup" {
		t.Fatalf("handleDestroy = %+v", resp)
	}

	for _, gone := range []string{unit, fragment, filepath.Join(handler.paths.apps, commandHandlerTestApp)} {
		if commandHandlerPathExists(gone) {
			t.Errorf("%s survived destroy", gone)
		}
	}

	if !slices.Contains(systemd.recorded(), "stop "+flowUnitName("1764700100-aaaaaaa")) {
		t.Errorf("systemctl calls = %v, want the unit stopped", systemd.recorded())
	}
}

func TestHandleDestroyReportsEveryFailedStep(t *testing.T) {
	handler, root := newCommandHandlerTestSandbox(t)
	useFlowSystemd(t, handler, nil)

	// A unit "file" that is a non-empty directory cannot be removed.
	writeCommandHandlerFile(t, filepath.Join(handler.processManager.systemdDir, flowUnitName("1764700100-aaaaaaa"), "x"), "")
	// Nor can a fragment that is a non-empty directory.
	writeCommandHandlerFile(t, filepath.Join(handler.caddyManager.configDir, commandHandlerTestApp+".caddy", "x"), "")
	// State cannot be saved below a regular file.
	writeCommandHandlerFile(t, filepath.Join(root, "state-blocker"), "")
	handler.stateManager = NewStateManager(filepath.Join(root, "state-blocker", "state.json"))

	resp := handler.handleDestroy(map[string]any{"appName": commandHandlerTestApp})
	if !resp.Success {
		t.Fatalf("handleDestroy = %+v, want success with warnings", resp)
	}

	for _, want := range []string{
		"destruction completed with warnings",
		"failed to remove service " + flowUnitName("1764700100-aaaaaaa"),
		"failed to remove Caddy config",
		"failed to reload Caddy",
		"failed to save state",
	} {
		if !strings.Contains(resp.Message, want) {
			t.Errorf("message missing %q:\n%s", want, resp.Message)
		}
	}
}

func TestRemoveStaleServices(t *testing.T) {
	t.Run("missing unit directory is a no-op", func(t *testing.T) {
		handler, root := newCommandHandlerTestSandbox(t)
		systemd := useFlowSystemd(t, handler, nil)
		handler.processManager.systemdDir = filepath.Join(root, "missing")

		handler.removeStaleServices(commandHandlerTestApp, "")

		if calls := systemd.recorded(); len(calls) != 0 {
			t.Errorf("systemctl calls = %v, want none", calls)
		}
	})

	t.Run("failed removal is logged and the rest go on", func(t *testing.T) {
		captured := captureCommandHandlerLog(t)
		handler, _ := newCommandHandlerTestSandbox(t)
		useFlowSystemd(t, handler, nil)

		units := handler.processManager.systemdDir
		writeCommandHandlerFile(t, filepath.Join(units, flowUnitName("1764700100-aaaaaaa"), "x"), "")
		writeCommandHandlerFile(t, filepath.Join(units, flowUnitName("1764700200-bbbbbbb")), "")
		writeCommandHandlerFile(t, filepath.Join(units, flowUnitName("1764700300-ccccccc")), "")

		handler.removeStaleServices(commandHandlerTestApp, flowUnitName("1764700300-ccccccc"))

		if !strings.Contains(captured.String(), "failed to remove old service "+flowUnitName("1764700100-aaaaaaa")) {
			t.Errorf("log = %q, want the failed removal reported", captured.String())
		}

		if commandHandlerPathExists(filepath.Join(units, flowUnitName("1764700200-bbbbbbb"))) {
			t.Error("a stale unit after the failing one was not removed")
		}

		if !commandHandlerPathExists(filepath.Join(units, flowUnitName("1764700300-ccccccc"))) {
			t.Error("the live unit was removed")
		}
	})
}

func TestPruneAppHistoryLogsUnreadableReleases(t *testing.T) {
	captured := captureCommandHandlerLog(t)
	handler, _ := newCommandHandlerTestSandbox(t)
	writeCommandHandlerFile(t, filepath.Join(handler.paths.apps, commandHandlerTestApp, "releases"), "not a directory")

	handler.pruneAppHistory(commandHandlerTestApp, "")

	if !strings.Contains(captured.String(), "failed to prune releases") {
		t.Errorf("log = %q, want the prune failure reported", captured.String())
	}
}
