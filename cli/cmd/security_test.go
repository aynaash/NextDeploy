package cmd

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

// errSecurityTestOldDaemon is what an old daemon answers to security-check.
var errSecurityTestOldDaemon = fmt.Errorf("remote: %s", "Unknown command: security-check")

const securityTestCleanReport = `{"verdict":"clean","counts":{},"findings":[]}`

func securityTestOptions(asJSON, accept bool, environment string) *securityCheckOptions {
	return &securityCheckOptions{asJSON: asJSON, accept: accept, showPassed: false, environment: environment, server: ""}
}

func runSecurityForTest(
	t *testing.T, opts *securityCheckOptions, deps remoteCommandDeps,
) (stdout, stderr string, err error) {
	t.Helper()

	cmd := &cobra.Command{}
	cmd.SetContext(context.Background())

	stdout, stderr = captureCmdStreams(t, func() { err = runSecurityCheck(cmd, opts, deps) })

	return stdout, stderr, err
}

// securityExitCode returns the exit code carried by err (0 for nil).
func securityExitCode(t *testing.T, err error) int {
	t.Helper()

	if err == nil {
		return 0
	}

	exitErr, ok := errors.AsType[exitCodeError](err)
	if !ok {
		t.Fatalf("err = %v, want an exit code", err)
	}

	return exitErr.code
}

func TestRunSecurityCheckEarlyExits(t *testing.T) {
	tests := []struct {
		name        string
		yaml        string
		environment string
		wantLog     string
	}{
		{name: "no config", yaml: "", environment: "", wantLog: "Failed to load config"},
		{name: "bad environment", yaml: remoteTestVPSYAML, environment: "_", wantLog: `"_"`},
		{name: "serverless", yaml: remoteTestCloudflareYAML, environment: "", wantLog: "inspects a VPS"},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			chdirWithNextDeployYAML(t, testCase.yaml)

			_, stderr, err := runSecurityForTest(t, securityTestOptions(false, false, testCase.environment),
				failingRemoteDeps(t))

			wantExitCode(t, err, 1)

			if !strings.Contains(stderr, testCase.wantLog) {
				t.Errorf("log missing %q:\n%s", testCase.wantLog, stderr)
			}
		})
	}
}

func TestRunSecurityCheckReports(t *testing.T) {
	tests := []struct {
		name     string
		asJSON   bool
		accept   bool
		output   string
		wantCode int
		wantCmd  string
	}{
		{
			name: "clean json", asJSON: true, accept: false, output: securityTestCleanReport, wantCode: 0,
			wantCmd: "sudo /usr/local/bin/nextdeployd security-check --json",
		},
		{
			name: "critical formatted with accept", asJSON: false, accept: true,
			output:   `{"verdict":"possible-compromise","counts":{"critical":1},"findings":[]}`,
			wantCode: 3, wantCmd: "sudo /usr/local/bin/nextdeployd security-check --json --accept",
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			chdirWithNextDeployYAML(t, remoteTestVPSYAML)

			session := newFakeSSHSession()
			session.output = testCase.output

			stdout, _, err := runSecurityForTest(t, securityTestOptions(testCase.asJSON, testCase.accept, ""),
				sshDeps(t, session))

			if code := securityExitCode(t, err); code != testCase.wantCode {
				t.Errorf("exit code = %d, want %d", code, testCase.wantCode)
			}

			if session.commands[0] != testCase.wantCmd {
				t.Errorf("command = %q, want %q", session.commands[0], testCase.wantCmd)
			}

			if testCase.asJSON && stdout != testCase.output {
				t.Errorf("--json must print the report as-is, got %q", stdout)
			}

			if !testCase.asJSON && strings.HasPrefix(stdout, "{") {
				t.Errorf("the report should be formatted for people, got %q", stdout)
			}
		})
	}
}

func TestRunSecurityCheckFailures(t *testing.T) {
	tests := []struct {
		name      string
		openErr   error
		serverErr error
		execErr   error
		output    string
		wantLog   string
	}{
		{
			name: "ssh", openErr: errRemoteTestSSH, serverErr: nil, execErr: nil, output: "",
			wantLog: "Failed to initialize server",
		},
		{
			name: "server", openErr: nil, serverErr: errRemoteTestServer, execErr: nil, output: "",
			wantLog: "deployment server",
		},
		{
			name: "old daemon", openErr: nil, serverErr: nil, execErr: errSecurityTestOldDaemon, output: "",
			wantLog: "predates `security-check`",
		},
		{
			name: "exec", openErr: nil, serverErr: nil, execErr: errRemoteTestExec, output: "",
			wantLog: "Security check failed",
		},
		{
			name: "bad json", openErr: nil, serverErr: nil, execErr: nil, output: "nope",
			wantLog: "Unexpected response from the server",
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			chdirWithNextDeployYAML(t, remoteTestVPSYAML)

			session := newFakeSSHSession()
			session.serverErr = testCase.serverErr
			session.execErr = testCase.execErr
			session.output = testCase.output
			session.closeErr = errRemoteTestClose

			deps := failingRemoteDeps(t)
			deps.openSSH = func(string) (sshDeploySession, error) {
				if testCase.openErr != nil {
					return nil, testCase.openErr
				}

				return session, nil
			}

			_, stderr, err := runSecurityForTest(t, securityTestOptions(false, false, ""), deps)

			wantExitCode(t, err, 1)

			if !strings.Contains(stderr, testCase.wantLog) {
				t.Errorf("log missing %q:\n%s", testCase.wantLog, stderr)
			}
		})
	}
}

func TestNewSecurityCmdTree(t *testing.T) {
	cmd := newSecurityCmd()

	check, _, err := cmd.Find([]string{cmdCheck})
	if err != nil || check == cmd {
		t.Fatalf("security check missing: %v", err)
	}

	for _, name := range []string{"json", "accept", "verbose", "environment"} {
		if check.Flags().Lookup(name) == nil {
			t.Errorf("flag --%s missing", name)
		}
	}
}
