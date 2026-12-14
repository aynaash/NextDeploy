//go:build !windows

package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	daemoniclient "github.com/aynaash/nextdeploy/v3/daemon/internal/client"
	"github.com/aynaash/nextdeploy/v3/daemon/internal/prepare"
	daemonwire "github.com/aynaash/nextdeploy/v3/daemon/internal/wire"
	"github.com/aynaash/nextdeploy/v3/shared"
	"github.com/aynaash/nextdeploy/v3/shared/hostsec"
	"github.com/aynaash/nextdeploy/v3/shared/traffic"
)

var (
	errTestFake   = errors.New("fake failure")
	errTestNoHome = errors.New("no home directory")
)

// testUID is the non-root identity most tests run as.
const testUID = 1000

// syncBuffer is a bytes.Buffer safe to read while a goroutine writes to it.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	n, err := b.buf.Write(p)
	if err != nil {
		return n, fmt.Errorf("buffer write: %w", err)
	}

	return n, nil
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.String()
}

// sentCommands records what the fake daemon client was asked to send.
type sentCommands struct {
	configs  []daemoniclient.ClientConfig
	commands []daemonwire.Command
}

// testCLI is a cli wired to buffers and fakes: nothing touches the real
// host, the network or the running daemon.
type testCLI struct {
	*cli

	out  *syncBuffer
	errs *syncBuffer
	home string
	sent *sentCommands
	resp *daemonwire.Response
}

func newTestCLI(t *testing.T) *testCLI {
	t.Helper()

	out := &syncBuffer{mu: sync.Mutex{}, buf: bytes.Buffer{}}
	errs := &syncBuffer{mu: sync.Mutex{}, buf: bytes.Buffer{}}
	home := t.TempDir()
	tmp := t.TempDir()
	stderr := &console{out: errs, err: nil}

	app := &testCLI{
		cli:  newCLI(),
		out:  out,
		errs: errs,
		home: home,
		sent: &sentCommands{configs: nil, commands: nil},
		resp: &daemonwire.Response{Success: true, Message: "ok", Data: nil},
	}

	wired := app.cli
	wired.stdout = &console{out: out, err: nil}
	wired.stderr = stderr
	wired.stdin = strings.NewReader("")
	wired.logger = log.New(stderr, "", 0)
	wired.euid, wired.uid, wired.pid = testUID, testUID, 4242
	wired.getenv = func(string) string { return "" }
	wired.homeDir = func() (string, error) { return home, nil }
	wired.tempDir = func() string { return tmp }
	wired.now = func() time.Time { return time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC) }
	wired.geoDBPath = filepath.Join(tmp, "missing.mmdb")
	wired.followPoll = 5 * time.Millisecond
	wired.lockWait = 0
	wired.loadConfig = func(string) (*daemonwire.DaemonConfig, error) {
		cfg := new(daemonwire.DaemonConfig)
		cfg.SecuritySecret, cfg.TLSCertFile, cfg.TLSKeyFile, cfg.TLSCAFile = "s3cret", "cert", "key", "ca"

		return cfg, nil
	}
	wired.sendCommand = func(cfg *daemoniclient.ClientConfig, cmd daemonwire.Command) (*daemonwire.Response, error) {
		app.sent.configs = append(app.sent.configs, *cfg)
		app.sent.commands = append(app.sent.commands, cmd)

		return app.resp, nil
	}
	wired.selfUpdate = func(string) error { return errTestFake }
	wired.requireRoot = func() error { return errTestFake }
	wired.prepareHost = func(prepare.Options, io.Writer) *prepare.Report {
		t.Fatal("prepareHost called unexpectedly")

		return nil
	}
	wired.localSystem = func() hostsec.System {
		t.Fatal("localSystem called unexpectedly")

		return hostsec.System{Root: "", Run: nil, Country: nil, Now: nil}
	}
	wired.openGeo = func(string) (*traffic.MMDBLookup, error) { return nil, errTestFake }
	wired.updateGeoDB = nil
	wired.executable = func() (string, error) { return "/usr/bin/nextdeployd", nil }
	wired.daemonReady = func(string, string, int) bool { return true }
	wired.startupWait = time.Second
	wired.startDetached = func(context.Context, string, []string, *os.File) (int, <-chan error, error) {
		t.Fatal("startDetached called unexpectedly")

		return 0, nil, nil
	}
	wired.startMetrics = func(string) {}
	wired.startDaemon = func(string, string) error {
		t.Fatal("startDaemon called unexpectedly")

		return nil
	}

	return app
}

// exec runs the binary's entry point with argv (program name prepended).
func (app *testCLI) exec(argv ...string) int {
	return app.run(context.Background(), append([]string{"nextdeployd"}, argv...))
}

func TestNewCLIWiresRealProcess(t *testing.T) {
	wired := newCLI()

	if wired.euid != os.Geteuid() || wired.uid != os.Getuid() || wired.pid != os.Getpid() {
		t.Fatalf("identity = %d/%d/%d, want the process's", wired.euid, wired.uid, wired.pid)
	}

	if wired.geoDBPath != traffic.DefaultGeoDBPath || wired.socketPathOverride != "" || wired.followPoll != 0 {
		t.Fatalf("defaults = %q %q %v", wired.geoDBPath, wired.socketPathOverride, wired.followPoll)
	}

	funcs := map[string]bool{
		"getenv": wired.getenv == nil, "homeDir": wired.homeDir == nil, "tempDir": wired.tempDir == nil, "now": wired.now == nil,
		"loadConfig": wired.loadConfig == nil, "sendCommand": wired.sendCommand == nil, "selfUpdate": wired.selfUpdate == nil,
		"requireRoot": wired.requireRoot == nil, "prepareHost": wired.prepareHost == nil, "localSystem": wired.localSystem == nil,
		"openGeo": wired.openGeo == nil, "updateGeoDB": wired.updateGeoDB == nil, "executable": wired.executable == nil,
		"startDetached": wired.startDetached == nil, "daemonReady": wired.daemonReady == nil, "startMetrics": wired.startMetrics == nil, "startDaemon": wired.startDaemon == nil,
	}
	for name, isNil := range funcs {
		if isNil {
			t.Errorf("%s is not wired", name)
		}
	}
}

func TestRunVersionAndHelp(t *testing.T) {
	tests := []struct {
		args []string
		want string
	}{
		{args: []string{"version"}, want: "nextdeployd " + shared.Version + "\n"},
		{args: []string{"--version"}, want: "nextdeployd " + shared.Version + "\n"},
		{args: []string{"-v"}, want: "nextdeployd " + shared.Version + "\n"},
		{args: []string{"help"}, want: helpText},
		{args: []string{"--help"}, want: helpText},
		{args: []string{"-h"}, want: helpText},
	}

	for _, test := range tests {
		t.Run(test.args[0], func(t *testing.T) {
			app := newTestCLI(t)

			code := app.exec(test.args...)
			if code != exitOK || app.out.String() != test.want || app.errs.String() != "" {
				t.Fatalf("code=%d stdout=%q stderr=%q", code, app.out.String(), app.errs.String())
			}
		})
	}
}

// TestHelpTextUnchanged pins the help output byte for byte: it used to be
// a run of fmt.Println calls and must read exactly as before, plus the fleet
// commands (stage, activate, rollback --toRelease). The CLI probes for the
// "activate --appName=" line before it relies on --toRelease.
func TestHelpTextUnchanged(t *testing.T) {
	lines := []string{
		"NextDeploy Daemon (nextdeployd)",
		"Usage: nextdeployd <command> [arguments]",
		"",
		"Available commands:",
		"  prepare                   Provision this host for NextDeploy (idempotent)",
		"  ship --tarball=<path>     Deploy a new release",
		"  stage --tarball=<path> --releaseId=<id>",
		"                            Unpack a release without starting it (fleet deploy, step 1)",
		"  activate --appName=<name> --releaseId=<id>",
		"                            Start a staged release and switch traffic to it (step 2)",
		"  status --appName=<name>   Check app status",
		"  stop --appName=<name>     Stop an application",
		"  restart                   Restart the daemon once no deploy is running",
		"  destroy --appName=<name>  Remove an application",
		"  remove --appName=<name>   Remove an application (alias for destroy)",
		"  logs --appName=<name>     Stream app logs",
		"  traffic [--since=24h]     Who is visiting: humans vs bots vs fakes, countries, Go sidecar vs Node",
		"  geoip update              Refresh the DB-IP Lite country database",
		"  security-check [--accept] Look for signs of compromise (new keys/users/cron, miners, tampered app files)",
		"  caddy-ban add|remove|flush --jail=<name> [<ip>]",
		"                            Ban an IP in Caddy by client_ip (run by fail2ban)",
		"  rollback --appName=<name> Rollback to previous release",
		"                            [--steps=N | --toCommit=<sha> | --toRelease=<id>]",
		"  secrets --action=...      Manage application secrets",
		"                            [--stdin] [--defer-restart: store only, apply at the next release]",
		"  version                   Show version information",
		"  update                    Update nextdeployd to latest version",
		"",
		"Run as daemon:",
		"  nextdeployd [--config <path>] [--socket-path <path>] [--foreground]",
	}

	want := strings.Join(lines, "\n") + "\n"
	if helpText != want {
		t.Fatalf("help text changed:\n%s", helpText)
	}
}

func TestRunUnknownCommand(t *testing.T) {
	app := newTestCLI(t)

	code := app.exec("bogus")
	if code != exitFailure {
		t.Fatalf("code = %d, want %d", code, exitFailure)
	}

	want := "Unknown command: bogus\nRun 'nextdeployd help' for usage.\n"
	if app.errs.String() != want {
		t.Fatalf("stderr = %q, want %q", app.errs.String(), want)
	}
}

func TestRunUpdate(t *testing.T) {
	app := newTestCLI(t)

	code := app.exec("update")
	if code != exitFailure || app.errs.String() != "Error: fake failure\n" {
		t.Fatalf("code=%d stderr=%q", code, app.errs.String())
	}

	app = newTestCLI(t)

	var gotVersion string

	app.selfUpdate = func(current string) error {
		gotVersion = current

		return nil
	}

	code = app.exec("update")
	if code != exitOK || gotVersion != shared.Version {
		t.Fatalf("code=%d version=%q", code, gotVersion)
	}
}

// failWriter fails every write, like a closed pipe or a full disk.
type failWriter struct{}

func (failWriter) Write([]byte) (int, error) { return 0, errTestFake }

func TestRunReportsStdoutWriteFailure(t *testing.T) {
	app := newTestCLI(t)
	app.stdout = &console{out: failWriter{}, err: nil}

	code := app.exec("version")
	if code != exitFailure {
		t.Fatalf("code = %d, want %d", code, exitFailure)
	}

	if app.errs.String() != "Error: write output: fake failure\n" {
		t.Fatalf("stderr = %q", app.errs.String())
	}
}

func TestExitCode(t *testing.T) {
	tests := []struct {
		name       string
		err        error
		wantCode   int
		wantStderr string
	}{
		{name: "nil", err: nil, wantCode: exitOK, wantStderr: ""},
		{name: "plain error", err: errTestFake, wantCode: exitFailure, wantStderr: "Error: fake failure\n"},
		{name: "fail", err: fail(errTestFake, "custom %d", 7), wantCode: exitFailure, wantStderr: "custom 7\n"},
		{
			name: "silent usage", err: &exitError{cause: errTestFake, text: "", code: exitUsage},
			wantCode: exitUsage, wantStderr: "",
		},
		{
			name: "wrapped", err: errors.Join(fail(errTestFake, "inner")),
			wantCode: exitFailure, wantStderr: "inner\n",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			app := newTestCLI(t)

			code := app.exitCode(test.err)
			if code != test.wantCode || app.errs.String() != test.wantStderr {
				t.Fatalf("code=%d stderr=%q, want %d %q", code, app.errs.String(), test.wantCode, test.wantStderr)
			}
		})
	}
}

func TestExitError(t *testing.T) {
	withText := fail(errTestFake, "shown %s", "text")
	if withText.Error() != "shown text" || !errors.Is(withText, errTestFake) {
		t.Fatalf("withText = %q", withText.Error())
	}

	silent := &exitError{cause: errTestFake, text: "", code: exitUsage}
	if silent.Error() != errTestFake.Error() || !errors.Is(silent, errTestFake) {
		t.Fatalf("silent = %q", silent.Error())
	}
}

func TestFatalLogsAndExitsOne(t *testing.T) {
	app := newTestCLI(t)

	err := app.fatal(errTestFake, "Error starting daemon: %v", errTestFake)

	var exitErr *exitError
	if !errors.As(err, &exitErr) || exitErr.code != exitFailure || exitErr.text != "" {
		t.Fatalf("err = %#v", err)
	}

	if app.errs.String() != "Error starting daemon: fake failure\n" {
		t.Fatalf("log = %q", app.errs.String())
	}
}

func TestParseFlags(t *testing.T) {
	tests := []struct {
		name     string
		args     []string
		wantErr  bool
		wantCode int
	}{
		{name: "ok", args: []string{"--n=3"}, wantErr: false, wantCode: 0},
		{name: "help exits 0", args: []string{"-h"}, wantErr: true, wantCode: exitOK},
		{name: "bad flag exits 2", args: []string{"--nope"}, wantErr: true, wantCode: exitUsage},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var out bytes.Buffer

			flagSet := newFlagSet("probe", &out)
			flagSet.Int("n", 0, "a number")

			err := parseFlags(flagSet, test.args)
			if (err != nil) != test.wantErr {
				t.Fatalf("err = %v", err)
			}

			if err == nil {
				return
			}

			var exitErr *exitError
			if !errors.As(err, &exitErr) || exitErr.code != test.wantCode {
				t.Fatalf("err = %#v, want code %d", err, test.wantCode)
			}

			if !strings.Contains(out.String(), "Usage of probe:") {
				t.Fatalf("usage not printed: %q", out.String())
			}
		})
	}
}

func TestNewFlagSetContinuesOnError(t *testing.T) {
	var out bytes.Buffer

	flagSet := newFlagSet("x", &out)
	if flagSet.ErrorHandling() != flag.ContinueOnError || flagSet.Output() != &out {
		t.Fatal("flag set must report errors to the given writer instead of exiting")
	}
}

func TestConsoleKeepsFirstError(t *testing.T) {
	var buf bytes.Buffer

	good := &console{out: &buf, err: nil}
	good.printf("a%d", 1)

	written, err := good.Write([]byte("b"))
	if err != nil || written != 1 || buf.String() != "a1b" {
		t.Fatalf("written=%d err=%v buf=%q", written, err, buf.String())
	}

	bad := &console{out: failWriter{}, err: nil}
	bad.printf("x")

	if !errors.Is(bad.err, errTestFake) {
		t.Fatalf("err = %v", bad.err)
	}

	written, err = bad.Write([]byte("y"))
	if written != 0 || !errors.Is(err, errTestFake) {
		t.Fatalf("after failure: written=%d err=%v", written, err)
	}
}
