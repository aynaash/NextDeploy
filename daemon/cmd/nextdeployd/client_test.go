//go:build !windows

package main

import (
	"errors"
	"io"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	daemoniclient "github.com/aynaash/nextdeploy/v3/daemon/internal/client"
	"github.com/aynaash/nextdeploy/v3/daemon/internal/prepare"
	daemonwire "github.com/aynaash/nextdeploy/v3/daemon/internal/wire"
)

// TestClientSubcommandsSendCommand pins the command type and args each
// subcommand puts on the wire; the daemon decodes exactly these keys.
func TestClientSubcommandsSendCommand(t *testing.T) {
	tests := []struct {
		name     string
		argv     []string
		stdin    string
		wantType string
		wantArgs map[string]any
	}{
		{
			name: "ship", argv: []string{"ship", "--tarball=\"/tmp/app.tgz\"", "--dopplerToken=dp"},
			stdin: "", wantType: "ship", wantArgs: map[string]any{"tarball": "/tmp/app.tgz", "dopplerToken": "dp"},
		},
		{
			name: "ship last tarball wins", argv: []string{"ship", "--tarball=a", "--tarball='b'"},
			stdin: "", wantType: "ship", wantArgs: map[string]any{"tarball": "b"},
		},
		{
			name: "status", argv: []string{"status", "--appName=web"},
			stdin: "", wantType: "status", wantArgs: map[string]any{"appName": "web"},
		},
		{
			name: "status without app", argv: []string{"status"},
			stdin: "", wantType: "status", wantArgs: map[string]any{"appName": ""},
		},
		{
			name: "logs", argv: []string{"logs", "--appName=web", "--ignored"},
			stdin: "", wantType: "logs", wantArgs: map[string]any{"appName": "web"},
		},
		{
			name: "stop", argv: []string{"stop", "--appName=web"},
			stdin: "", wantType: "stop", wantArgs: map[string]any{"appName": "web"},
		},
		{
			name: "restart waits for idle in the daemon", argv: []string{"restart"},
			stdin: "", wantType: "restartDaemon", wantArgs: map[string]any{},
		},
		{
			name: "destroy", argv: []string{"destroy", "--appName=web"},
			stdin: "", wantType: "destroy", wantArgs: map[string]any{"appName": "web"},
		},
		{
			name: "remove is destroy", argv: []string{"remove", "--appName=web"},
			stdin: "", wantType: "destroy", wantArgs: map[string]any{"appName": "web"},
		},
		{
			name: "rollback all options", argv: []string{
				"rollback", "--appName=web", "--dopplerToken=dp", "--toCommit=abc", "--steps=2",
			},
			stdin: "", wantType: "rollback",
			wantArgs: map[string]any{"appName": "web", "dopplerToken": "dp", "toCommit": "abc", "steps": float64(2)},
		},
		{
			name: "rollback zero steps omitted", argv: []string{"rollback", "--appName=web", "--steps=0"},
			stdin: "", wantType: "rollback", wantArgs: map[string]any{"appName": "web"},
		},
		{
			name: "rollback to an exact release", argv: []string{"rollback", "--appName=web", "--toRelease=1764700000-abc1234"},
			stdin: "", wantType: "rollback", wantArgs: map[string]any{"appName": "web", "toRelease": "1764700000-abc1234"},
		},
		{
			name: "stage", argv: []string{
				"stage", "--tarball='/opt/nextdeploy/uploads/a.tar.gz'", "--releaseId=1764700000-abc1234",
				"--socket-path=/tmp/s.sock",
			},
			stdin: "", wantType: "stage",
			wantArgs: map[string]any{"tarball": "/opt/nextdeploy/uploads/a.tar.gz", "releaseId": "1764700000-abc1234"},
		},
		{
			name: "activate", argv: []string{
				"activate", "--appName=web", "--releaseId=1764700000-abc1234", "--dopplerToken=dp",
			},
			stdin: "", wantType: "activate",
			wantArgs: map[string]any{"appName": "web", "releaseId": "1764700000-abc1234", "dopplerToken": "dp"},
		},
		{
			name: "secrets value", argv: []string{"secrets", "--action=set", "--appName=web", "--key=K", "--value='v'"},
			stdin: "", wantType: "secrets",
			wantArgs: map[string]any{"action": "set", "appName": "web", "key": "K", "value": "v"},
		},
		{
			name: "secrets stdin", argv: []string{"secrets", "--action=set", "--key=K", "--stdin"},
			stdin: "from-stdin\r\n", wantType: "secrets",
			wantArgs: map[string]any{"action": "set", "appName": "", "key": "K", "value": "from-stdin"},
		},
		{
			name: "secrets deferred", argv: []string{"secrets", "--action=set", "--key=K", "--stdin", "--defer-restart"},
			stdin: "v", wantType: "secrets",
			wantArgs: map[string]any{"action": "set", "appName": "", "key": "K", "value": "v", "deferRestart": "true"},
		},
		{
			name: "secrets value wins over stdin", argv: []string{"secrets", "--value=v", "--value-stdin"},
			stdin: "ignored", wantType: "secrets",
			wantArgs: map[string]any{"action": "", "appName": "", "key": "", "value": "v"},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			app := newTestCLI(t)
			app.stdin = strings.NewReader(test.stdin)

			code := app.exec(test.argv...)
			if code != exitOK {
				t.Fatalf("code = %d, stderr = %q", code, app.errs.String())
			}

			if len(app.sent.commands) != 1 {
				t.Fatalf("sent %d commands, want 1", len(app.sent.commands))
			}

			got := app.sent.commands[0]
			want := daemonwire.Command{Type: test.wantType, Args: test.wantArgs, Signature: "", Timestamp: 0, Nonce: ""}

			if !reflect.DeepEqual(got, want) {
				t.Fatalf("command = %#v, want %#v", got, want)
			}

			if app.out.String() != "ok\n" {
				t.Fatalf("stdout = %q", app.out.String())
			}
		})
	}
}

func TestClientSubcommandValidation(t *testing.T) {
	tests := []struct {
		name       string
		argv       []string
		wantStderr string
	}{
		{name: "ship needs tarball", argv: []string{"ship"}, wantStderr: "Error: --tarball is required\n"},
		{
			name: "stage needs a release id", argv: []string{"stage", "--tarball=/x"},
			wantStderr: "Error: --tarball and --releaseId are required\n",
		},
		{
			name: "activate needs an app", argv: []string{"activate", "--releaseId=1764700000-abc1234"},
			wantStderr: "Error: --appName and --releaseId are required\n",
		},
		{name: "stop needs app", argv: []string{"stop"}, wantStderr: "Error: --appName is required\n"},
		{name: "destroy needs app", argv: []string{"destroy"}, wantStderr: "Error: --appName is required\n"},
		{name: "rollback needs app", argv: []string{"rollback"}, wantStderr: "Error: --appName is required\n"},
		{
			name: "rollback bad steps before app", argv: []string{"rollback", "--steps=x"},
			wantStderr: "Error: --steps must be a non-negative integer\n",
		},
		{
			name: "rollback negative steps", argv: []string{"rollback", "--appName=a", "--steps=-1"},
			wantStderr: "Error: --steps must be a non-negative integer\n",
		},
		{
			name: "rollback any bad steps fails", argv: []string{"rollback", "--appName=a", "--steps=x", "--steps=2"},
			wantStderr: "Error: --steps must be a non-negative integer\n",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			app := newTestCLI(t)

			code := app.exec(test.argv...)
			if code != exitFailure || app.errs.String() != test.wantStderr {
				t.Fatalf("code=%d stderr=%q, want %q", code, app.errs.String(), test.wantStderr)
			}

			if len(app.sent.commands) != 0 {
				t.Fatalf("sent %d commands on invalid input", len(app.sent.commands))
			}
		})
	}
}

func TestShipSocketPathOverride(t *testing.T) {
	app := newTestCLI(t)

	code := app.exec("ship", "--tarball=x", "--socket-path=/tmp/custom.sock")
	if code != exitOK {
		t.Fatalf("code = %d", code)
	}

	if got := app.sent.configs[0].Address; got != "/tmp/custom.sock" {
		t.Fatalf("address = %q", got)
	}
}

func TestSendUsesConfigAndSocket(t *testing.T) {
	app := newTestCLI(t)

	var loaded string

	base := app.loadConfig
	app.loadConfig = func(path string) (*daemonwire.DaemonConfig, error) {
		loaded = path

		return base(path)
	}

	err := app.send(newCommand("status", nil))
	if err != nil {
		t.Fatal(err)
	}

	if want := filepath.Join(app.home, ".nextdeploy", "config.json"); loaded != want {
		t.Fatalf("config path = %q, want %q", loaded, want)
	}

	want := daemoniclient.ClientConfig{
		Address: filepath.Join(app.home, ".nextdeploy", "daemon.sock"), Secret: "s3cret",
		CertFile: "cert", KeyFile: "key", CAFile: "ca", SkipVerify: false,
	}
	if app.sent.configs[0] != want {
		t.Fatalf("client config = %#v, want %#v", app.sent.configs[0], want)
	}
}

// TestSendConfigLoadError is the regression test for the nil-config panic:
// LoadConfig returns (nil, err) for a malformed or unreadable file and the
// client used to dereference it.
func TestSendConfigLoadError(t *testing.T) {
	app := newTestCLI(t)
	app.loadConfig = func(string) (*daemonwire.DaemonConfig, error) { return nil, errTestFake }

	code := app.exec("status")
	if code != exitFailure {
		t.Fatalf("code = %d", code)
	}

	want := "Error: cannot load " + filepath.Join(app.home, ".nextdeploy", "config.json") + ": fake failure\n"
	if app.errs.String() != want {
		t.Fatalf("stderr = %q, want %q", app.errs.String(), want)
	}
}

func TestSendDaemonUnreachable(t *testing.T) {
	app := newTestCLI(t)
	app.sendCommand = func(*daemoniclient.ClientConfig, daemonwire.Command) (*daemonwire.Response, error) {
		return nil, errTestFake
	}

	code := app.exec("status")
	if code != exitFailure || app.errs.String() != "Error contacting daemon: fake failure (Is nextdeployd running?)\n" {
		t.Fatalf("code=%d stderr=%q", code, app.errs.String())
	}
}

func TestPrintResponse(t *testing.T) {
	tests := []struct {
		name       string
		resp       *daemonwire.Response
		wantOut    string
		wantErrMsg string
	}{
		{name: "nil", resp: nil, wantOut: "", wantErrMsg: ""},
		{
			name: "adds newline", resp: &daemonwire.Response{Success: true, Message: "done", Data: nil},
			wantOut: "done\n", wantErrMsg: "",
		},
		{
			name: "keeps newline", resp: &daemonwire.Response{Success: true, Message: "done\n", Data: nil},
			wantOut: "done\n", wantErrMsg: "",
		},
		{
			name: "failure", resp: &daemonwire.Response{Success: false, Message: "boom", Data: nil},
			wantOut: "", wantErrMsg: "Error: boom",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			app := newTestCLI(t)

			err := app.printResponse(test.resp)
			if app.out.String() != test.wantOut {
				t.Fatalf("stdout = %q", app.out.String())
			}

			if test.wantErrMsg == "" {
				if err != nil {
					t.Fatalf("err = %v", err)
				}

				return
			}

			if err == nil || err.Error() != test.wantErrMsg || !errors.Is(err, errDaemonRejected) {
				t.Fatalf("err = %v, want %q", err, test.wantErrMsg)
			}
		})
	}
}

func TestSocketPath(t *testing.T) {
	tests := []struct {
		name     string
		override string
		euid     int
		homeErr  error
		want     string
	}{
		{name: "override", override: "/x.sock", euid: 0, homeErr: nil, want: "/x.sock"},
		{name: "root", override: "", euid: 0, homeErr: nil, want: rootSocketPath},
		{name: "user", override: "", euid: testUID, homeErr: nil, want: "/home/u/.nextdeploy/daemon.sock"},
		{name: "user without home", override: "", euid: testUID, homeErr: errTestNoHome, want: rootSocketPath},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			app := newTestCLI(t)
			app.socketPathOverride, app.euid = test.override, test.euid
			app.homeDir = func() (string, error) { return "/home/u", test.homeErr }

			if got := app.socketPath(); got != test.want {
				t.Fatalf("socketPath = %q, want %q", got, test.want)
			}
		})
	}
}

func TestClientConfigPath(t *testing.T) {
	tests := []struct {
		name    string
		euid    int
		homeErr error
		want    string
	}{
		{name: "root", euid: 0, homeErr: nil, want: rootConfigPath},
		{name: "user", euid: testUID, homeErr: nil, want: "/home/u/.nextdeploy/config.json"},
		// Historical quirk kept on purpose: relative to the working directory.
		{name: "user without home", euid: testUID, homeErr: errTestNoHome, want: ".nextdeploy/config.json"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			app := newTestCLI(t)
			app.euid = test.euid
			app.homeDir = func() (string, error) { return "/home/u", test.homeErr }

			if got := app.clientConfigPath(); got != test.want {
				t.Fatalf("clientConfigPath = %q, want %q", got, test.want)
			}
		})
	}
}

func TestArgHelpers(t *testing.T) {
	args := []string{"--appName=a", "positional", "--appName=b", "--appNameX=c", "--key=", "--steps"}

	if got := argValues(args, "appName"); !reflect.DeepEqual(got, []string{"a", "b"}) {
		t.Fatalf("argValues = %q", got)
	}

	if got := lastArg(args, "appName"); got != "b" {
		t.Fatalf("lastArg = %q", got)
	}

	if got, ok := lastArgOK(args, "key"); !ok || got != "" {
		t.Fatalf("lastArgOK(key) = %q, %v; want empty but present", got, ok)
	}

	if got, ok := lastArgOK(args, "steps"); ok || got != "" {
		t.Fatalf("lastArgOK(steps) = %q, %v; bare flag is not --steps=value", got, ok)
	}
}

func TestParseSteps(t *testing.T) {
	tests := []struct {
		name    string
		values  []string
		want    int
		wantErr bool
	}{
		{name: "absent", values: nil, want: 0, wantErr: false},
		{name: "one", values: []string{"3"}, want: 3, wantErr: false},
		{name: "last wins", values: []string{"1", "4"}, want: 4, wantErr: false},
		{name: "not a number", values: []string{"x"}, want: 0, wantErr: true},
		{name: "negative", values: []string{"-2"}, want: 0, wantErr: true},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := parseSteps(test.values)
			if got != test.want || (err != nil) != test.wantErr {
				t.Fatalf("parseSteps = %d, %v", got, err)
			}

			if err != nil && !errors.Is(err, errInvalidSteps) {
				t.Fatalf("err = %v, want errInvalidSteps", err)
			}
		})
	}
}

func TestWantsStdinValue(t *testing.T) {
	tests := map[string]struct {
		args []string
		want bool
	}{
		"stdin":       {args: []string{"--stdin"}, want: true},
		"value-stdin": {args: []string{"--key=k", "--value-stdin"}, want: true},
		"neither":     {args: []string{"--value=v"}, want: false},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			if got := wantsStdinValue(test.args); got != test.want {
				t.Fatalf("wantsStdinValue = %v", got)
			}
		})
	}
}

// errReader fails every read.
type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, errTestFake }

func TestReadSecretValue(t *testing.T) {
	if got := readSecretValue(strings.NewReader("abc\n\n")); got != "abc" {
		t.Fatalf("readSecretValue = %q", got)
	}

	if got := readSecretValue(errReader{}); got != "" {
		t.Fatalf("readSecretValue on error = %q, want empty", got)
	}
}

func TestSetIfNotEmpty(t *testing.T) {
	args := map[string]any{}
	setIfNotEmpty(args, "a", "")
	setIfNotEmpty(args, "b", "x")

	if !reflect.DeepEqual(args, map[string]any{"b": "x"}) {
		t.Fatalf("args = %#v", args)
	}
}

func TestRunPrepare(t *testing.T) {
	t.Run("needs root", func(t *testing.T) {
		app := newTestCLI(t)

		code := app.exec("prepare")
		if code != exitFailure || app.errs.String() != "fake failure\n" {
			t.Fatalf("code=%d stderr=%q", code, app.errs.String())
		}
	})

	t.Run("bad flag", func(t *testing.T) {
		app := newTestCLI(t)

		if code := app.exec("prepare", "--nope"); code != exitUsage {
			t.Fatalf("code = %d, want %d", code, exitUsage)
		}
	})

	tests := []struct {
		name       string
		failed     bool
		wantCode   int
		wantStdout string
		wantStderr string
	}{
		{
			name: "success", failed: false, wantCode: exitOK, wantStderr: "",
			wantStdout: "steps\nHost prepared. Run `nextdeploy ship` from your project to deploy.\n",
		},
		{
			name: "failure", failed: true, wantCode: exitFailure, wantStdout: "steps\n",
			wantStderr: "prepare failed — the host is NOT ready. Fix the failure above and re-run; " +
				"completed steps are skipped.\n",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			app := newTestCLI(t)
			app.requireRoot = func() error { return nil }

			var gotOpts prepare.Options

			app.prepareHost = func(opts prepare.Options, out io.Writer) *prepare.Report {
				gotOpts = opts

				_, err := io.WriteString(out, "steps\n")
				if err != nil {
					t.Fatal(err)
				}

				report := new(prepare.Report)
				if test.failed {
					report.Results = []prepare.Result{{Name: "x", Status: prepare.StatusFailed, Err: errTestFake}}
				}

				return report
			}

			code := app.exec("prepare", "--skip-runtimes", "--skip-firewall", "--behind-cloudflare")
			if code != test.wantCode || app.out.String() != test.wantStdout || app.errs.String() != test.wantStderr {
				t.Fatalf("code=%d stdout=%q stderr=%q", code, app.out.String(), app.errs.String())
			}

			want := prepare.Options{
				SkipRuntimes: true, SkipHardening: false, SkipFirewall: true, WebAccess: prepare.WebAccessCloudflare,
				TrustedProxies: nil,
			}
			if !reflect.DeepEqual(gotOpts, want) {
				t.Fatalf("options = %#v, want %#v", gotOpts, want)
			}
		})
	}
}

// TestPrepareBehindCloudflareIsTriState: no flag (an older CLI) keeps the
// host's mode; =false is an explicit switch back to open.
func TestPrepareBehindCloudflareIsTriState(t *testing.T) {
	for _, test := range []struct {
		args []string
		want prepare.WebAccess
	}{
		{args: nil, want: prepare.WebAccessKeep},
		{args: []string{"--behind-cloudflare"}, want: prepare.WebAccessCloudflare},
		{args: []string{"--behind-cloudflare=true"}, want: prepare.WebAccessCloudflare},
		{args: []string{"--behind-cloudflare=false"}, want: prepare.WebAccessAnywhere},
	} {
		app := newTestCLI(t)
		app.requireRoot = func() error { return nil }

		var got prepare.WebAccess

		app.prepareHost = func(opts prepare.Options, _ io.Writer) *prepare.Report {
			got = opts.WebAccess

			return new(prepare.Report)
		}

		if code := app.exec(append([]string{"prepare"}, test.args...)...); code != exitOK {
			t.Fatalf("%v: code = %d", test.args, code)
		}

		if got != test.want {
			t.Errorf("%v: web access = %v, want %v", test.args, got, test.want)
		}
	}
}

// TestPrepareTrustedProxies: --trusted-proxies (ingress.type: external) locks
// the host to the load balancer; a bad entry or a mix with
// --behind-cloudflare is refused before anything runs.
func TestPrepareTrustedProxies(t *testing.T) {
	for _, test := range []struct {
		args        []string
		wantCode    int
		wantAccess  prepare.WebAccess
		wantProxies []string
	}{
		{
			args:     []string{"--trusted-proxies=10.0.0.0/16, 192.0.2.7,2001:db8::/48", "--behind-cloudflare=false"},
			wantCode: exitOK, wantAccess: prepare.WebAccessProxies,
			wantProxies: []string{"10.0.0.0/16", "192.0.2.7", "2001:db8::/48"},
		},
		{args: []string{"--trusted-proxies="}, wantCode: exitOK, wantAccess: prepare.WebAccessKeep, wantProxies: nil},
		{
			args:     []string{"--trusted-proxies=", "--behind-cloudflare=false"},
			wantCode: exitOK, wantAccess: prepare.WebAccessAnywhere, wantProxies: nil,
		},
		{args: []string{"--trusted-proxies=10.0.0.0/16", "--behind-cloudflare"}, wantCode: exitFailure, wantAccess: 0, wantProxies: nil},
		{args: []string{"--trusted-proxies=lb.example.com"}, wantCode: exitFailure, wantAccess: 0, wantProxies: nil},
		{args: []string{"--trusted-proxies=0.0.0.0/0"}, wantCode: exitFailure, wantAccess: 0, wantProxies: nil},
	} {
		app := newTestCLI(t)
		app.requireRoot = func() error { return nil }

		var got prepare.Options

		called := false
		app.prepareHost = func(opts prepare.Options, _ io.Writer) *prepare.Report {
			got, called = opts, true

			return new(prepare.Report)
		}

		code := app.exec(append([]string{"prepare"}, test.args...)...)
		if code != test.wantCode {
			t.Fatalf("%v: code = %d, want %d (stderr %q)", test.args, code, test.wantCode, app.errs.String())
		}

		if test.wantCode != exitOK {
			if called || !strings.Contains(app.errs.String(), "invalid --trusted-proxies") {
				t.Errorf("%v: refused flags must not prepare (called=%v, stderr %q)", test.args, called, app.errs.String())
			}

			continue
		}

		if got.WebAccess != test.wantAccess || !reflect.DeepEqual(got.TrustedProxies, test.wantProxies) {
			t.Errorf("%v: options = %+v", test.args, got)
		}
	}
}
