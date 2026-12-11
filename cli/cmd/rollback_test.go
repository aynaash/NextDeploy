package cmd

import (
	"context"
	"strings"
	"testing"

	"github.com/aynaash/nextdeploy/v2/cli/internal/serverless"
	"github.com/aynaash/nextdeploy/v2/shared/config"
)

func rollbackTestOptions(steps int, toCommit, environment string) *rollbackOptions {
	return &rollbackOptions{steps: steps, toCommit: toCommit, environment: environment, server: "", all: false, release: ""}
}

func TestRunRollbackEarlyExits(t *testing.T) {
	tests := []struct {
		name    string
		yaml    string
		opts    *rollbackOptions
		wantLog string
	}{
		{name: "negative steps", yaml: remoteTestVPSYAML, opts: rollbackTestOptions(-1, "", ""), wantLog: "--steps must be >= 0"},
		{
			name: "to and steps", yaml: remoteTestVPSYAML, opts: rollbackTestOptions(2, "abc", ""),
			wantLog: "mutually exclusive",
		},
		{name: "no config", yaml: "", opts: rollbackTestOptions(1, "", ""), wantLog: "Failed to load config"},
		{name: "bad environment", yaml: remoteTestVPSYAML, opts: rollbackTestOptions(1, "", "A"), wantLog: `"A"`},
		{
			name: "unknown target", yaml: "version: \"1\"\ntarget_type: k8s\napp:\n  name: demo\n",
			opts: rollbackTestOptions(1, "", ""), wantLog: `target_type "k8s" is not valid: use vps or serverless`,
		},
		{
			name: "vps without servers", yaml: "version: \"1\"\napp:\n  name: demo\n", opts: rollbackTestOptions(1, "", ""),
			wantLog: "no servers are defined",
		},
		{
			name: "serverless without block", yaml: "version: \"1\"\ntarget_type: serverless\napp:\n  name: demo\n",
			opts: rollbackTestOptions(1, "", ""), wantLog: "config block is missing",
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			chdirWithNextDeployYAML(t, testCase.yaml)

			var err error

			_, stderr := captureCmdStreams(t, func() { err = runRollback(testCase.opts, failingRemoteDeps(t)) })

			wantExitCode(t, err, 1)

			if !strings.Contains(stderr, testCase.wantLog) {
				t.Errorf("log missing %q:\n%s", testCase.wantLog, stderr)
			}
		})
	}
}

func TestRunRollbackServerless(t *testing.T) {
	for _, failing := range []bool{false, true} {
		t.Run(map[bool]string{false: "succeeds", true: "fails"}[failing], func(t *testing.T) {
			chdirWithNextDeployYAML(t, remoteTestCloudflareYAML)

			var got serverless.RollbackOptions

			deps := failingRemoteDeps(t)
			deps.rollbackServerless = func(_ context.Context, _ *config.NextDeployConfig, opts serverless.RollbackOptions) error {
				got = opts

				if failing {
					return errRemoteTestProvider
				}

				return nil
			}

			var err error

			_, stderr := captureCmdStreams(t, func() { err = runRollback(rollbackTestOptions(0, "abc123", ""), deps) })

			if got.ToCommit != "abc123" || got.Steps != 0 {
				t.Errorf("rollback options = %+v", got)
			}

			if failing {
				wantExitCode(t, err, 1)

				if !strings.Contains(stderr, "Serverless rollback failed: provider failed") {
					t.Errorf("stderr = %q", stderr)
				}

				return
			}

			wantExitCode(t, err, 0)
		})
	}
}

func TestRunRollbackVPS(t *testing.T) {
	chdirWithNextDeployYAML(t, remoteTestVPSYAML)

	session := newFakeSSHSession()
	session.closeErr = errRemoteTestClose

	var err error

	_, stderr := captureCmdStreams(t, func() { err = runRollback(rollbackTestOptions(3, "", ""), sshDeps(t, session)) })

	wantExitCode(t, err, 0)

	want := "sudo /usr/local/bin/nextdeployd rollback --appName='demo' --steps=3"
	if len(session.commands) != 1 || session.commands[0] != want {
		t.Errorf("command = %q, want %q", session.commands, want)
	}

	if !strings.Contains(stderr, "Rollback successful!") || session.closed != 1 {
		t.Errorf("closed = %d, stderr = %q", session.closed, stderr)
	}
}

func TestRunRollbackVPSFailures(t *testing.T) {
	tests := []struct {
		name      string
		openErr   error
		serverErr error
		execErr   error
		wantLog   string
	}{
		{name: "ssh", openErr: errRemoteTestSSH, serverErr: nil, execErr: nil, wantLog: "Failed to initialize server"},
		{name: "server", openErr: nil, serverErr: errRemoteTestServer, execErr: nil, wantLog: "deployment server"},
		{name: "daemon", openErr: nil, serverErr: nil, execErr: errRemoteTestExec, wantLog: "Rollback failed"},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			chdirWithNextDeployYAML(t, remoteTestVPSYAML)

			session := newFakeSSHSession()
			session.serverErr = testCase.serverErr
			session.execErr = testCase.execErr

			deps := failingRemoteDeps(t)
			deps.openSSH = func(string) (sshDeploySession, error) {
				if testCase.openErr != nil {
					return nil, testCase.openErr
				}

				return session, nil
			}

			var err error

			_, stderr := captureCmdStreams(t, func() { err = runRollback(rollbackTestOptions(1, "", ""), deps) })

			wantExitCode(t, err, 1)

			if !strings.Contains(stderr, testCase.wantLog) {
				t.Errorf("log missing %q:\n%s", testCase.wantLog, stderr)
			}
		})
	}
}

func TestRollbackDaemonCommand(t *testing.T) {
	tests := []struct {
		name string
		opts *rollbackOptions
		want string
	}{
		{name: "to commit wins", opts: rollbackTestOptions(1, "abc", ""), want: " --toCommit='abc'"},
		{name: "steps", opts: rollbackTestOptions(2, "", ""), want: " --steps=2"},
		{name: "daemon default", opts: rollbackTestOptions(0, "", ""), want: ""},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			got := rollbackDaemonCommand("demo", testCase.opts)

			want := "sudo /usr/local/bin/nextdeployd rollback --appName='demo'" + testCase.want
			if got != want {
				t.Errorf("rollbackDaemonCommand() = %q, want %q", got, want)
			}
		})
	}
}

func TestNewRollbackCmdFlags(t *testing.T) {
	cmd := newRollbackCmd()
	for _, name := range []string{"steps", "to", "environment"} {
		if cmd.Flags().Lookup(name) == nil {
			t.Errorf("flag --%s missing", name)
		}
	}
}
