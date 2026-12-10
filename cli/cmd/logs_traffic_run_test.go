package cmd

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

// errTrafficTestOldDaemon wraps the old daemon's reply, which starts with a capital.
var errTrafficTestOldDaemon = fmt.Errorf("remote: %s", "Unknown command: traffic")

func trafficTestFlags() *logsTrafficFlags {
	return &logsTrafficFlags{
		since:       "24h",
		host:        "",
		allHosts:    false,
		asJSON:      false,
		top:         logsTrafficDefaultTop,
		follow:      false,
		noVerify:    false,
		environment: "",
		server:      "",
	}
}

// runTrafficForTest runs `logs traffic` against session and returns the error
// with what was printed.
func runTrafficForTest(
	t *testing.T, flags *logsTrafficFlags, deps remoteCommandDeps,
) (stdout, stderr string, err error) {
	t.Helper()

	cmd := &cobra.Command{}
	cmd.SetContext(context.Background())

	stdout, stderr = captureCmdStreams(t, func() {
		err = runLogsTraffic(cmd, flags, deps)
	})

	return stdout, stderr, err
}

func TestRunLogsTrafficEarlyFailures(t *testing.T) {
	tests := []struct {
		name        string
		yaml        string
		since       string
		environment string
		wantLog     string
	}{
		{name: "bad since", yaml: remoteTestVPSYAML, since: "soon", environment: "", wantLog: "invalid --since"},
		{name: "no config", yaml: "", since: "1h", environment: "", wantLog: "Failed to load config"},
		{name: "bad environment", yaml: remoteTestVPSYAML, since: "1h", environment: "no_way", wantLog: "no_way"},
		{name: "serverless target", yaml: remoteTestCloudflareYAML, since: "1h", environment: "", wantLog: "VPS Caddy"},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			chdirWithNextDeployYAML(t, testCase.yaml)

			flags := trafficTestFlags()
			flags.since = testCase.since
			flags.environment = testCase.environment

			_, stderr, err := runTrafficForTest(t, flags, failingRemoteDeps(t))

			wantExitCode(t, err, 1)

			if !strings.Contains(stderr, testCase.wantLog) {
				t.Errorf("log missing %q:\n%s", testCase.wantLog, stderr)
			}
		})
	}
}

func TestRunLogsTrafficJSONPassesThrough(t *testing.T) {
	chdirWithNextDeployYAML(t, remoteTestVPSYAML)

	session := newFakeSSHSession()
	session.output = `{"lines":3}`

	flags := trafficTestFlags()
	flags.asJSON = true
	flags.allHosts = true
	flags.noVerify = true

	stdout, _, err := runTrafficForTest(t, flags, sshDeps(t, session))

	wantExitCode(t, err, 0)

	if stdout != `{"lines":3}` {
		t.Errorf("stdout = %q, want the daemon JSON as-is", stdout)
	}

	want := "sudo /usr/local/bin/nextdeployd traffic --since=24h0m0s --top=10 --no-verify --json"
	if len(session.commands) != 1 || session.commands[0] != want {
		t.Errorf("command = %q, want %q", session.commands, want)
	}

	if session.closed != 1 {
		t.Errorf("closed = %d, want 1", session.closed)
	}
}

func TestRunLogsTrafficFormatsReport(t *testing.T) {
	chdirWithNextDeployYAML(t, remoteTestVPSYAML)

	session := newFakeSSHSession()
	session.output = `{"lines":42,"hosts":["example.com"]}`

	stdout, _, err := runTrafficForTest(t, trafficTestFlags(), sshDeps(t, session))

	wantExitCode(t, err, 0)

	if stdout == "" || strings.HasPrefix(stdout, "{") {
		t.Errorf("the report should be formatted for people, got:\n%s", stdout)
	}
}

func TestRunLogsTrafficBadReport(t *testing.T) {
	chdirWithNextDeployYAML(t, remoteTestVPSYAML)

	session := newFakeSSHSession()
	session.output = "not json"

	_, stderr, err := runTrafficForTest(t, trafficTestFlags(), sshDeps(t, session))

	wantExitCode(t, err, 1)

	if !strings.Contains(stderr, "Unexpected response from the server") {
		t.Errorf("stderr = %q", stderr)
	}
}

// TestRunLogsTrafficFollowReportsStreamError is the regression test for the
// --follow failure being explained with the wrong (nil) error variable.
func TestRunLogsTrafficFollowReportsStreamError(t *testing.T) {
	chdirWithNextDeployYAML(t, remoteTestVPSYAML)

	session := newFakeSSHSession()
	session.output = "live line\n"
	session.execErr = errTrafficTestOldDaemon

	flags := trafficTestFlags()
	flags.follow = true

	stdout, stderr, err := runTrafficForTest(t, flags, sshDeps(t, session))

	wantExitCode(t, err, 1)

	if stdout != "live line\n" {
		t.Errorf("follow output must stream to stdout, got %q", stdout)
	}

	if !strings.Contains(stderr, "predates `traffic`") {
		t.Errorf("the stream error must be explained, got:\n%s", stderr)
	}

	if !strings.Contains(session.commands[0], "--follow") {
		t.Errorf("command = %q", session.commands[0])
	}
}

func TestRunLogsTrafficFollowSucceeds(t *testing.T) {
	chdirWithNextDeployYAML(t, remoteTestVPSYAML)

	session := newFakeSSHSession()

	flags := trafficTestFlags()
	flags.follow = true

	_, _, err := runTrafficForTest(t, flags, sshDeps(t, session))

	wantExitCode(t, err, 0)
}

func TestRunLogsTrafficConnectionFailures(t *testing.T) {
	tests := []struct {
		name      string
		openErr   error
		serverErr error
		execErr   error
		wantLog   string
	}{
		{name: "ssh", openErr: errRemoteTestSSH, serverErr: nil, execErr: nil, wantLog: "Failed to initialize server"},
		{name: "server", openErr: nil, serverErr: errRemoteTestServer, execErr: nil, wantLog: "deployment server"},
		{name: "exec", openErr: nil, serverErr: nil, execErr: errRemoteTestExec, wantLog: "Traffic analysis failed"},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			chdirWithNextDeployYAML(t, remoteTestVPSYAML)

			session := newFakeSSHSession()
			session.serverErr = testCase.serverErr
			session.execErr = testCase.execErr
			session.closeErr = errRemoteTestClose

			deps := failingRemoteDeps(t)
			deps.openSSH = func(string) (sshDeploySession, error) {
				if testCase.openErr != nil {
					return nil, testCase.openErr
				}

				return session, nil
			}

			_, stderr, err := runTrafficForTest(t, trafficTestFlags(), deps)

			wantExitCode(t, err, 1)

			if !strings.Contains(stderr, testCase.wantLog) {
				t.Errorf("log missing %q:\n%s", testCase.wantLog, stderr)
			}
		})
	}
}

func TestParseSinceRejectsBadDays(t *testing.T) {
	for _, value := range []string{"0d", "xd", "-1h"} {
		_, err := parseSince(value)
		if !errors.Is(err, errLogsInvalidSince) {
			t.Errorf("parseSince(%q) err = %v, want errLogsInvalidSince", value, err)
		}
	}

	got, err := parseSince("")
	if err != nil || got != logsDay {
		t.Errorf("parseSince(\"\") = %v, %v; want one day", got, err)
	}
}

func TestTrafficHostsEmptyDomain(t *testing.T) {
	if got := trafficHosts("", "  "); got != nil {
		t.Errorf("trafficHosts with no domain = %v, want nil", got)
	}
}

func TestNewLogsTrafficCmdFlags(t *testing.T) {
	cmd := newLogsTrafficCmd()
	for _, name := range []string{"since", "host", "all-hosts", "json", "top", "follow", "no-verify", "environment"} {
		if cmd.Flags().Lookup(name) == nil {
			t.Errorf("flag --%s missing", name)
		}
	}
}

// A report that cannot be written (stdout closed, say) fails the command
// instead of exiting 0 with nothing printed.
func TestPrintTrafficReportWriteFailure(t *testing.T) {
	var err error

	_, stderr := captureCmdStreams(t, func() {
		err = printTrafficReport(newCmdTestLogger(), logsTestFailWriter{}, `{"lines":1}`, logsTrafficDefaultTop)
	})

	wantExitCode(t, err, 1)

	if !strings.Contains(stderr, "write traffic report") {
		t.Errorf("stderr = %q, want the write error", stderr)
	}
}

func TestPrintTrafficReportWritesReport(t *testing.T) {
	var (
		buf strings.Builder
		err error
	)

	captureCmdStreams(t, func() {
		err = printTrafficReport(newCmdTestLogger(), &buf, `{"lines":3}`, logsTrafficDefaultTop)
	})

	wantExitCode(t, err, 0)

	if buf.Len() == 0 {
		t.Error("nothing was written")
	}
}
