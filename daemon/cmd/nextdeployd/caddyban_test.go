//go:build !windows

package main

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aynaash/nextdeploy/v2/daemon/internal/caddyban"
	"github.com/aynaash/nextdeploy/v2/shared/caddy"
)

var errTestReload = errors.New("reload failed")

// newCaddyBanCLI is a root test cli whose ban store lives in a temp dir.
func newCaddyBanCLI(t *testing.T) (app *testCLI, store *caddyban.Store) {
	t.Helper()

	app = newTestCLI(t)
	app.euid = 0
	root := t.TempDir()
	store = &caddyban.Store{
		Dir:      filepath.Join(root, "caddy-bans"),
		BanFile:  filepath.Join(root, caddy.BanFileName),
		Reload:   func() error { return nil },
		Coalesce: nil,
	}
	app.caddyBans = func() *caddyban.Store { return store }

	return app, store
}

func readBanFile(t *testing.T, store *caddyban.Store) string {
	t.Helper()

	data, err := os.ReadFile(store.BanFile)
	if err != nil {
		t.Fatal(err)
	}

	return string(data)
}

// TestCaddyBanFollowsFail2ban runs the exact command lines the
// nextdeploy-caddy-ban action runs.
func TestCaddyBanFollowsFail2ban(t *testing.T) {
	app, store := newCaddyBanCLI(t)

	if code := app.exec("caddy-ban", "add", "--jail=caddy", "203.0.113.9"); code != exitOK {
		t.Fatalf("add code=%d stderr=%q", code, app.errs.String())
	}

	want := caddy.BanSnippet([]netip.Addr{netip.MustParseAddr("203.0.113.9")})
	if got := readBanFile(t, store); got != want {
		t.Fatalf("after add, ban file = %q, want %q", got, want)
	}

	if code := app.exec("caddy-ban", "remove", "--jail=caddy", "203.0.113.9"); code != exitOK {
		t.Fatalf("remove code=%d stderr=%q", code, app.errs.String())
	}

	if got := readBanFile(t, store); got != caddy.BanSnippet(nil) {
		t.Fatalf("after remove, ban file = %q, want the empty snippet", got)
	}

	if code := app.exec("caddy-ban", "flush", "--jail=caddy"); code != exitOK {
		t.Fatalf("flush code=%d stderr=%q", code, app.errs.String())
	}
}

func TestCaddyBanNeedsRoot(t *testing.T) {
	app := newTestCLI(t)

	code := app.exec("caddy-ban", "add", "--jail=caddy", "203.0.113.9")
	if code != exitFailure || !strings.Contains(app.errs.String(), "caddy-ban needs root") {
		t.Fatalf("code=%d stderr=%q", code, app.errs.String())
	}
}

func TestCaddyBanUsage(t *testing.T) {
	for _, argv := range [][]string{
		{"caddy-ban"},
		{"caddy-ban", "add", "--jail=caddy"},
		{"caddy-ban", "flush", "--jail=caddy", "203.0.113.9"},
		{"caddy-ban", "ban", "--jail=caddy", "203.0.113.9"},
		{"caddy-ban", "reload", "--jail=caddy"},
		{"caddy-ban", "reload", "203.0.113.9"},
	} {
		app, _ := newCaddyBanCLI(t)

		code := app.exec(argv...)
		if code != exitUsage || !strings.Contains(app.errs.String(), "Usage: nextdeployd caddy-ban") {
			t.Errorf("%v: code=%d stderr=%q", argv, code, app.errs.String())
		}
	}

	app, _ := newCaddyBanCLI(t)
	if code := app.exec("caddy-ban", "add", "--nope"); code != exitUsage {
		t.Errorf("bad flag code = %d", code)
	}
}

func TestCaddyBanReportsFailures(t *testing.T) {
	app, _ := newCaddyBanCLI(t)

	code := app.exec("caddy-ban", "add", "--jail=caddy", "not-an-ip")
	if code != exitFailure || !strings.Contains(app.errs.String(), "not an IP address") {
		t.Fatalf("bad ip: code=%d stderr=%q", code, app.errs.String())
	}

	app, store := newCaddyBanCLI(t)
	store.Reload = func() error { return errTestReload }

	code = app.exec("caddy-ban", "add", "--jail=caddy", "203.0.113.9")
	if code != exitFailure || !strings.Contains(app.errs.String(), "caddy-ban add: ban store: reload failed") {
		t.Fatalf("reload failure: code=%d stderr=%q", code, app.errs.String())
	}
}

func TestRealCaddyBansUsesTheServerPaths(t *testing.T) {
	store := realCaddyBans()
	if store.Dir != caddyban.DefaultDir || store.BanFile != caddy.BanFilePath || store.Reload == nil {
		t.Fatalf("store = %+v, want the server paths and a reload", store)
	}

	if store.Coalesce == nil || store.Coalesce.Quiet != banReloadQuiet || store.Coalesce.MaxWait != banReloadMaxWait {
		t.Fatalf("coalesce = %+v, want reloads coalesced", store.Coalesce)
	}
}

// fakeCaddyReloader records the calls a ban reload makes on the Caddy
// manager, wrapping its errors as daemon.CaddyManager does.
type fakeCaddyReloader struct {
	calls     []string
	ensureErr error
	reloadErr error
}

func (f *fakeCaddyReloader) EnsureMainCaddyfileAndReload() error {
	f.calls = append(f.calls, "ensure")
	if f.ensureErr != nil {
		return fmt.Errorf("main Caddyfile: %w", f.ensureErr)
	}

	f.calls = append(f.calls, "reload")
	if f.reloadErr != nil {
		return fmt.Errorf("reload Caddy: %w", f.reloadErr)
	}

	return nil
}

var (
	errTestEnsure   = errors.New("caddyfile read-only")
	errTestNoSelf   = errors.New("no /proc")
	errTestNoBinary = errors.New("not found")
	errTestUnit     = errors.New("exit status 1")
	errTestFork     = errors.New("start reloader: fork failed")
)

// TestCaddyBanStoreReloadImportsThenReloads checks the store's reload makes
// sure the main Caddyfile imports the bans before it reloads Caddy, and
// stops at the first failure.
func TestCaddyBanStoreReloadImportsThenReloads(t *testing.T) {
	tests := []struct {
		name      string
		manager   *fakeCaddyReloader
		wantCalls []string
		wantErr   string
	}{
		{"ok", &fakeCaddyReloader{calls: nil, ensureErr: nil, reloadErr: nil}, []string{"ensure", "reload"}, ""},
		{
			"import fails", &fakeCaddyReloader{calls: nil, ensureErr: errTestEnsure, reloadErr: nil},
			[]string{"ensure"},
			"caddy: main Caddyfile: caddyfile read-only",
		},
		{
			"reload fails", &fakeCaddyReloader{calls: nil, ensureErr: nil, reloadErr: errTestReload},
			[]string{"ensure", "reload"},
			"caddy: reload Caddy: reload failed",
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			scheduled := 0
			store := newCaddyBanStore(
				func() caddyReloader { return testCase.manager },
				func() error {
					scheduled++

					return nil
				},
			)

			if store.Dir != caddyban.DefaultDir || store.BanFile != caddy.BanFilePath {
				t.Fatalf("store paths = %q, %q", store.Dir, store.BanFile)
			}

			err := store.Reload()
			if got := errString(err); got != testCase.wantErr {
				t.Fatalf("Reload() = %q, want %q", got, testCase.wantErr)
			}

			if !slices.Equal(testCase.manager.calls, testCase.wantCalls) {
				t.Fatalf("calls = %q, want %q", testCase.manager.calls, testCase.wantCalls)
			}

			err = store.Coalesce.Schedule()
			if err != nil || scheduled != 1 {
				t.Fatalf("Schedule() = %v, scheduled = %d: want the scheduler passed in", err, scheduled)
			}
		})
	}
}

// errString is err's text, or "" for nil.
func errString(err error) string {
	if err == nil {
		return ""
	}

	return err.Error()
}

func TestHostBanReloadSchedulerIsWired(t *testing.T) {
	sched := hostBanReloadScheduler()
	if sched.executable == nil || sched.lookPath == nil || sched.runCommand == nil || sched.startCommand == nil {
		t.Fatal("hostBanReloadScheduler left a process call unset")
	}
}

// recordingScheduler is a banReloadScheduler whose process calls record the
// command lines instead of running them.
func recordingScheduler(systemdRun string, ran, started *[][]string) banReloadScheduler {
	return banReloadScheduler{
		executable: func() (string, error) { return "/usr/local/bin/nextdeployd", nil },
		lookPath: func(string) (string, error) {
			if systemdRun == "" {
				return "", errTestNoBinary
			}

			return systemdRun, nil
		},
		runCommand: func(cmd *exec.Cmd) ([]byte, error) {
			*ran = append(*ran, cmd.Args)

			return nil, nil
		},
		startCommand: func(cmd *exec.Cmd) error {
			*started = append(*started, cmd.Args)

			return nil
		},
	}
}

func TestBanReloadSchedulerPrefersSystemdRun(t *testing.T) {
	var ran, started [][]string

	err := recordingScheduler("/usr/bin/systemd-run", &ran, &started).schedule()
	if err != nil {
		t.Fatal(err)
	}

	if len(ran) != 1 || len(started) != 0 || ran[0][0] != "/usr/bin/systemd-run" ||
		!slices.Equal(ran[0][len(ran[0])-3:], []string{"/usr/local/bin/nextdeployd", "caddy-ban", "reload"}) {
		t.Fatalf("ran = %q, started = %q, want one systemd-run of caddy-ban reload", ran, started)
	}
}

func TestBanReloadSchedulerDetachesWithoutSystemd(t *testing.T) {
	var ran, started [][]string

	err := recordingScheduler("", &ran, &started).schedule()
	if err != nil {
		t.Fatal(err)
	}

	want := []string{"/usr/local/bin/nextdeployd", "caddy-ban", "reload"}
	if len(ran) != 0 || len(started) != 1 || !slices.Equal(started[0], want) {
		t.Fatalf("ran = %q, started = %q, want one detached %q", ran, started, want)
	}
}

func TestBanReloadSchedulerReportsFailures(t *testing.T) {
	var ran, started [][]string

	noSelf := recordingScheduler("", &ran, &started)
	noSelf.executable = func() (string, error) { return "", errTestNoSelf }

	if got := errString(noSelf.schedule()); got != "find nextdeployd: no /proc" {
		t.Errorf("executable failure = %q", got)
	}

	unitFails := recordingScheduler("/usr/bin/systemd-run", &ran, &started)
	unitFails.runCommand = func(*exec.Cmd) ([]byte, error) {
		return []byte("Failed to start transient service"), errTestUnit
	}

	if got := errString(unitFails.schedule()); got != "systemd-run: exit status 1: Failed to start transient service" {
		t.Errorf("systemd-run failure = %q", got)
	}

	startFails := recordingScheduler("", &ran, &started)
	startFails.startCommand = func(*exec.Cmd) error { return errTestFork }

	if got := errString(startFails.schedule()); got != "start reloader: fork failed" {
		t.Errorf("start failure = %q", got)
	}

	if len(ran) != 0 || len(started) != 0 {
		t.Errorf("failed schedules recorded ran=%q started=%q", ran, started)
	}
}

func TestStartAndRelease(t *testing.T) {
	missing := exec.CommandContext(t.Context(), filepath.Join(t.TempDir(), "no-such-binary")) // #nosec G204 -- a path in a test temp dir

	err := startAndRelease(missing)
	if err == nil || !strings.HasPrefix(err.Error(), "start reloader: ") {
		t.Fatalf("missing binary: err = %v, want a start error", err)
	}

	truePath, err := exec.LookPath("true")
	if err != nil {
		t.Skip("no true binary on PATH")
	}

	// No deadline: a released process is never waited for, like the reloader.
	started := exec.CommandContext(context.Background(), truePath) // #nosec G204 -- true from PATH, no arguments

	err = startAndRelease(started)
	if err != nil {
		t.Fatalf("startAndRelease(true) = %v", err)
	}

	if started.Process == nil {
		t.Fatal("process was not started")
	}
}

// TestCaddyBanReloadRunsThePendingReload is the background half: a ban marks
// a reload and schedules `caddy-ban reload`, which then reloads once.
func TestCaddyBanReloadRunsThePendingReload(t *testing.T) {
	app, store := newCaddyBanCLI(t)

	reloads, schedules := 0, 0
	store.Reload = func() error {
		reloads++

		return nil
	}
	store.Coalesce = &caddyban.Coalesce{
		Schedule: func() error {
			schedules++

			return nil
		},
		Quiet:   0,
		MaxWait: banReloadMaxWait,
		Now:     time.Now,
		Sleep:   time.Sleep,
	}

	for _, ip := range []string{"203.0.113.9", "203.0.113.10", "203.0.113.11"} {
		if code := app.exec("caddy-ban", "add", "--jail=caddy", ip); code != exitOK {
			t.Fatalf("add %s: code=%d stderr=%q", ip, code, app.errs.String())
		}
	}

	if schedules != 1 || reloads != 0 {
		t.Fatalf("schedules=%d reloads=%d after three bans, want 1 and 0", schedules, reloads)
	}

	if code := app.exec("caddy-ban", "reload"); code != exitOK || reloads != 1 {
		t.Fatalf("reload: code=%d reloads=%d stderr=%q", code, reloads, app.errs.String())
	}
}

func TestBanReloadCommand(t *testing.T) {
	viaSystemd := banReloadCommand(t.Context(), "/usr/local/bin/nextdeployd", "/usr/bin/systemd-run")

	want := []string{
		"/usr/bin/systemd-run", "--quiet", "--collect", "--no-block",
		"--description=NextDeploy: reload Caddy after fail2ban bans",
		"/usr/local/bin/nextdeployd", "caddy-ban", "reload",
	}
	if !slices.Equal(viaSystemd.Args, want) {
		t.Errorf("systemd-run argv = %q, want %q", viaSystemd.Args, want)
	}

	detached := banReloadCommand(t.Context(), "/usr/local/bin/nextdeployd", "")
	if !slices.Equal(detached.Args, []string{"/usr/local/bin/nextdeployd", "caddy-ban", "reload"}) ||
		detached.SysProcAttr == nil || !detached.SysProcAttr.Setsid {
		t.Errorf("fallback = %q (%+v), want a detached self-exec", detached.Args, detached.SysProcAttr)
	}
}
