//go:build !windows

package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aynaash/nextdeploy/v2/shared/hostsec"
	"github.com/aynaash/nextdeploy/v2/shared/traffic"
)

// newSecurityCLI is a root test cli whose host is an empty temp directory
// where every command fails, so the checks run without touching the machine.
func newSecurityCLI(t *testing.T) (app *testCLI, baselinePath string) {
	t.Helper()

	app = newTestCLI(t)
	app.euid = 0
	root := t.TempDir()
	app.localSystem = func() hostsec.System {
		return hostsec.System{
			Root:    root,
			Run:     func(string, ...string) (string, error) { return "", os.ErrNotExist },
			Country: nil,
			Now:     func() time.Time { return time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC) },
		}
	}

	return app, filepath.Join(t.TempDir(), "security", "baseline.json")
}

func TestSecurityCheckNeedsRoot(t *testing.T) {
	app := newTestCLI(t)

	code := app.exec("security-check")
	want := "security-check needs root (it reads sshd config, other users' keys and /proc): run with sudo\n"

	if code != exitFailure || app.errs.String() != want {
		t.Fatalf("code=%d stderr=%q", code, app.errs.String())
	}
}

func TestSecurityCheckFlags(t *testing.T) {
	app := newTestCLI(t)

	// Flags are parsed before the root check, so -h works without sudo.
	if code := app.exec("security-check", "-h"); code != exitOK {
		t.Fatalf("-h code = %d", code)
	}

	if !strings.Contains(app.errs.String(), "Usage of security-check:") {
		t.Fatalf("stderr = %q", app.errs.String())
	}

	if code := newTestCLI(t).exec("security-check", "--nope"); code != exitUsage {
		t.Fatalf("bad flag code = %d", code)
	}
}

func TestSecurityCheckInitBaseline(t *testing.T) {
	app, baseline := newSecurityCLI(t)

	code := app.exec("security-check", "--init-baseline", "--baseline="+baseline)
	if code != exitOK || app.out.String() != "Security baseline recorded at "+baseline+"\n" {
		t.Fatalf("code=%d stdout=%q stderr=%q", code, app.out.String(), app.errs.String())
	}

	_, err := os.Stat(baseline)
	if err != nil {
		t.Fatalf("baseline not written: %v", err)
	}

	// A second run with a baseline present does nothing.
	app2, _ := newSecurityCLI(t)
	app2.localSystem = app.localSystem

	code = app2.exec("security-check", "--init-baseline", "--baseline="+baseline)
	if code != exitOK || app2.out.String() != "" {
		t.Fatalf("second run: code=%d stdout=%q", code, app2.out.String())
	}
}

func TestSecurityCheckJSONCreatesThenAccepts(t *testing.T) {
	app, baseline := newSecurityCLI(t)

	// The fake country database exercises the geo hook and its Close.
	app.openGeo = func(string) (*traffic.MMDBLookup, error) { return new(traffic.MMDBLookup), nil }

	code := app.exec("security-check", "--json", "--baseline="+baseline)
	if code != exitOK {
		t.Fatalf("code=%d stderr=%q", code, app.errs.String())
	}

	var first hostsec.Report

	err := json.Unmarshal([]byte(app.out.String()), &first)
	if err != nil {
		t.Fatalf("decode %q: %v", app.out.String(), err)
	}

	if !first.BaselineCreated || first.BaselineAccepted {
		t.Fatalf("first run created=%v accepted=%v", first.BaselineCreated, first.BaselineAccepted)
	}

	app2, _ := newSecurityCLI(t)
	app2.localSystem = app.localSystem

	code = app2.exec("security-check", "--json", "--accept", "--baseline="+baseline)
	if code != exitOK {
		t.Fatalf("accept code=%d stderr=%q", code, app2.errs.String())
	}

	var second hostsec.Report

	err = json.Unmarshal([]byte(app2.out.String()), &second)
	if err != nil {
		t.Fatal(err)
	}

	if second.BaselineCreated || !second.BaselineAccepted {
		t.Fatalf("accept run created=%v accepted=%v", second.BaselineCreated, second.BaselineAccepted)
	}
}

func TestSecurityCheckTextReport(t *testing.T) {
	app, baseline := newSecurityCLI(t)

	code := app.exec("security-check", "--verbose", "--baseline="+baseline)
	if code != exitOK || app.out.String() == "" {
		t.Fatalf("code=%d stdout=%q stderr=%q", code, app.out.String(), app.errs.String())
	}
}

func TestSecurityCheckBaselineErrors(t *testing.T) {
	t.Run("unreadable baseline", func(t *testing.T) {
		app, _ := newSecurityCLI(t)
		dir := t.TempDir() // reading a directory as the baseline fails.

		code := app.exec("security-check", "--baseline="+dir)
		if code != exitFailure || !strings.HasPrefix(app.errs.String(), "Error: ") {
			t.Fatalf("code=%d stderr=%q", code, app.errs.String())
		}
	})

	// blocked is a baseline path that loads as "absent" but cannot be saved:
	// its directory is a dangling symlink, so reading the file finds nothing,
	// while creating the directory fails (as root too).
	blocked := func(t *testing.T) string {
		t.Helper()

		root := t.TempDir()
		dir := filepath.Join(root, "state")

		err := os.Symlink(filepath.Join(root, "missing"), dir)
		if err != nil {
			t.Fatal(err)
		}

		return filepath.Join(dir, "baseline.json")
	}

	t.Run("init cannot save", func(t *testing.T) {
		app, _ := newSecurityCLI(t)

		code := app.exec("security-check", "--init-baseline", "--baseline="+blocked(t))
		if code != exitFailure || !strings.HasPrefix(app.errs.String(), "Error: ") {
			t.Fatalf("code=%d stderr=%q", code, app.errs.String())
		}
	})

	t.Run("check cannot save", func(t *testing.T) {
		app, _ := newSecurityCLI(t)

		code := app.exec("security-check", "--baseline="+blocked(t))
		if code != exitFailure || !strings.HasPrefix(app.errs.String(), "Error saving baseline: ") {
			t.Fatalf("code=%d stderr=%q", code, app.errs.String())
		}
	})
}

// closeFailer is a database whose Close fails.
type closeFailer struct{}

func (closeFailer) Close() error { return errTestFake }

func TestCloseGeo(t *testing.T) {
	app := newTestCLI(t)
	app.closeGeo(new(traffic.MMDBLookup))

	if app.errs.String() != "" {
		t.Fatalf("stderr = %q", app.errs.String())
	}

	app.closeGeo(closeFailer{})

	if app.errs.String() != "warning: closing GeoIP database: fake failure\n" {
		t.Fatalf("stderr = %q", app.errs.String())
	}
}
