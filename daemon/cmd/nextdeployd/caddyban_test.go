//go:build !windows

package main

import (
	"errors"
	"net/netip"
	"os"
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
