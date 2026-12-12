package cmd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aynaash/nextdeploy/v3/cli/internal/serverless"
)

func destroyTestOptions(force, yes bool, environment string) *destroyOptions {
	return &destroyOptions{force: force, yes: yes, environment: environment, server: ""}
}

const destroyTestProtectedYAML = `version: "1"
app:
  name: demo
  deletion_protection: true
servers:
  - name: prod
    host: prod.example.com
    username: deploy
`

func TestRunDestroyEarlyExits(t *testing.T) {
	tests := []struct {
		name     string
		yaml     string
		opts     *destroyOptions
		stdin    string
		wantCode int
		wantLog  string
	}{
		{
			name: "no config", yaml: "", opts: destroyTestOptions(false, true, ""), stdin: "",
			wantCode: 1, wantLog: "Failed to load config",
		},
		{
			name: "bad environment", yaml: remoteTestVPSYAML, opts: destroyTestOptions(false, true, "x_y"), stdin: "",
			wantCode: 1, wantLog: "x_y",
		},
		{
			name: "deletion protection", yaml: destroyTestProtectedYAML, opts: destroyTestOptions(false, true, ""),
			stdin: "", wantCode: 1, wantLog: "deletion_protection is enabled",
		},
		{
			name: "name mismatch aborts", yaml: remoteTestVPSYAML, opts: destroyTestOptions(false, false, ""),
			stdin: "other\n", wantCode: 0, wantLog: "Aborted — name did not match",
		},
		{
			name: "unknown target", yaml: "version: \"1\"\ntarget_type: lambda\napp:\n  name: demo\n",
			opts: destroyTestOptions(false, true, ""), stdin: "", wantCode: 1, wantLog: `target_type "lambda" is not valid: use vps or serverless`,
		},
		{
			name: "vps without servers", yaml: "version: \"1\"\napp:\n  name: demo\n",
			opts: destroyTestOptions(false, true, ""), stdin: "", wantCode: 1, wantLog: "no servers are defined",
		},
		{
			name: "serverless without block", yaml: "version: \"1\"\ntarget_type: serverless\napp:\n  name: demo\n",
			opts: destroyTestOptions(false, true, ""), stdin: "", wantCode: 1, wantLog: "config block is missing",
		},
		{
			name: "unsupported provider", yaml: "version: \"1\"\napp:\n  name: demo\nserverless:\n  provider: azure\n",
			opts: destroyTestOptions(false, true, ""), stdin: "", wantCode: 1, wantLog: `serverless.provider "azure" is not valid: use aws or cloudflare`,
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			chdirWithNextDeployYAML(t, testCase.yaml)
			withStdinText(t, testCase.stdin)

			var err error

			_, stderr := captureCmdStreams(t, func() { err = runDestroy(testCase.opts, failingRemoteDeps(t)) })

			wantExitCode(t, err, testCase.wantCode)

			if !strings.Contains(stderr, testCase.wantLog) {
				t.Errorf("log missing %q:\n%s", testCase.wantLog, stderr)
			}
		})
	}
}

// TestRunDestroyVPSRefusesMetadataNameMismatch: the user confirms the name in
// nextdeploy.yml, so destroy must never remove a different app named by a
// stale or copied .nextdeploy/metadata.json — not even with --yes.
func TestRunDestroyVPSRefusesMetadataNameMismatch(t *testing.T) {
	for _, yes := range []bool{false, true} {
		chdirWithNextDeployYAML(t, destroyTestProtectedYAML)
		withStdinText(t, "demo\n")

		err := os.MkdirAll(".nextdeploy", 0o750)
		if err != nil {
			t.Fatal(err)
		}

		err = os.WriteFile(filepath.Clean(destroyMetadataPath), []byte(`{"app_name":"demo-from-build"}`), 0o600)
		if err != nil {
			t.Fatal(err)
		}

		session := newFakeSSHSession()

		_, stderr := captureCmdStreams(t, func() {
			err = runDestroy(destroyTestOptions(true, yes, ""), sshDeps(t, session))
		})

		wantExitCode(t, err, 1)

		if len(session.commands) != 0 {
			t.Errorf("yes=%v: daemon commands = %q, want none", yes, session.commands)
		}

		if !strings.Contains(stderr, `"demo-from-build"`) || !strings.Contains(stderr, `"demo"`) {
			t.Errorf("yes=%v: refusal should name both apps:\n%s", yes, stderr)
		}
	}
}

// TestRunDestroyVPSUsesConfirmedAppName: with metadata that agrees with the
// config, the daemon is asked to destroy the confirmed name.
func TestRunDestroyVPSUsesConfirmedAppName(t *testing.T) {
	chdirWithNextDeployYAML(t, destroyTestProtectedYAML)
	withStdinText(t, "demo\n")

	err := os.MkdirAll(".nextdeploy", 0o750)
	if err != nil {
		t.Fatal(err)
	}

	err = os.WriteFile(filepath.Clean(destroyMetadataPath), []byte(`{"app_name":"demo"}`), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	session := newFakeSSHSession()
	session.closeErr = errRemoteTestClose

	stdout, _ := captureCmdStreams(t, func() {
		err = runDestroy(destroyTestOptions(true, false, ""), sshDeps(t, session))
	})

	wantExitCode(t, err, 0)

	if !strings.Contains(stdout, `Type the app name "demo" to confirm destruction: `) {
		t.Errorf("confirmation prompt missing:\n%s", stdout)
	}

	want := "sudo /usr/local/bin/nextdeployd destroy --appName='demo' " +
		"--socket-path=/run/nextdeployd/nextdeployd.sock"
	if len(session.commands) != 1 || session.commands[0] != want {
		t.Errorf("daemon command = %q, want %q", session.commands, want)
	}

	if session.closed != 1 {
		t.Errorf("closed = %d, want 1", session.closed)
	}
}

func TestRunDestroyVPSFailures(t *testing.T) {
	tests := []struct {
		name      string
		openErr   error
		serverErr error
		execErr   error
		wantLog   string
	}{
		{name: "ssh", openErr: errRemoteTestSSH, serverErr: nil, execErr: nil, wantLog: "Failed to initialize server"},
		{name: "server", openErr: nil, serverErr: errRemoteTestServer, execErr: nil, wantLog: "deployment server"},
		{name: "daemon", openErr: nil, serverErr: nil, execErr: errRemoteTestExec, wantLog: "Failed to destroy app"},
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

			_, stderr := captureCmdStreams(t, func() { err = runDestroy(destroyTestOptions(false, true, ""), deps) })

			wantExitCode(t, err, 1)

			if !strings.Contains(stderr, testCase.wantLog) {
				t.Errorf("log missing %q:\n%s", testCase.wantLog, stderr)
			}
		})
	}
}

func TestRunDestroyServerless(t *testing.T) {
	tests := []struct {
		name       string
		yaml       string
		buildErr   error
		initErr    error
		destroyErr error
		wantCode   int
		wantLog    string
	}{
		{
			name: "cloudflare destroyed", yaml: remoteTestCloudflareYAML, buildErr: nil, initErr: nil, destroyErr: nil,
			wantCode: 0, wantLog: "Serverless resources successfully destroyed",
		},
		{
			name: "aws build fails", yaml: remoteTestAWSYAML, buildErr: errRemoteTestProvider, initErr: nil,
			destroyErr: nil, wantCode: 1, wantLog: "Failed to initialize serverless provider",
		},
		{
			name: "initialize fails", yaml: remoteTestAWSYAML, buildErr: nil, initErr: errRemoteTestProvider,
			destroyErr: nil, wantCode: 1, wantLog: "Failed to initialize serverless provider: provider failed",
		},
		{
			name: "destroy fails", yaml: remoteTestCloudflareYAML, buildErr: nil, initErr: nil,
			destroyErr: errRemoteTestProvider, wantCode: 1, wantLog: "Serverless destruction failed",
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			chdirWithNextDeployYAML(t, testCase.yaml)

			provider := newFakeServerlessProvider()
			provider.initErr = testCase.initErr
			provider.destroyErr = testCase.destroyErr

			deps := failingRemoteDeps(t)
			deps.newProvider = func(string, bool) (serverless.Provider, error) {
				if testCase.buildErr != nil {
					return nil, testCase.buildErr
				}

				return provider, nil
			}

			var err error

			_, stderr := captureCmdStreams(t, func() { err = runDestroy(destroyTestOptions(false, true, "pr-3"), deps) })

			wantExitCode(t, err, testCase.wantCode)

			if !strings.Contains(stderr, testCase.wantLog) {
				t.Errorf("log missing %q:\n%s", testCase.wantLog, stderr)
			}
		})
	}
}

func TestDestroyAppNameIgnoresBadMetadata(t *testing.T) {
	chdirWithNextDeployYAML(t, "")

	err := os.MkdirAll(".nextdeploy", 0o750)
	if err != nil {
		t.Fatal(err)
	}

	err = os.WriteFile(filepath.Clean(destroyMetadataPath), []byte("{not json"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	var got string

	captureCmdStreams(t, func() { got = destroyAppName(newCmdTestLogger(), "from-config") })

	if got != "from-config" {
		t.Errorf("destroyAppName() = %q, want the config name", got)
	}
}

func TestConfirmExact(t *testing.T) {
	withStdinText(t, "demo\n")

	if !confirmExact("demo") {
		t.Error("exact name must confirm")
	}

	withStdinText(t, "")

	if confirmExact("demo") {
		t.Error("no input must not confirm")
	}
}

func TestNewDestroyCmdFlags(t *testing.T) {
	cmd := newDestroyCmd()
	for _, name := range []string{"force", "yes", "environment"} {
		if cmd.Flags().Lookup(name) == nil {
			t.Errorf("flag --%s missing", name)
		}
	}
}
