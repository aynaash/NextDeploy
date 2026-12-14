package cmd

import (
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/aynaash/nextdeploy/v3/cli/internal/serverless"
)

// secretsTestDir chdirs into a project with yaml and, when envFile is not
// empty, a .env file. Doppler detection is switched off so the developer's
// shell can't leak into the local allowlist.
func secretsTestDir(t *testing.T, yaml, envFile string) {
	t.Helper()

	for _, name := range []string{"DOPPLER_PROJECT", "DOPPLER_CONFIG", "DOPPLER_ENVIRONMENT", "DOPPLER_TOKEN"} {
		t.Setenv(name, "")
	}

	chdirWithNextDeployYAML(t, yaml)

	if envFile != "" {
		err := os.WriteFile(secretsDefaultEnvFile, []byte(envFile), 0o600)
		if err != nil {
			t.Fatal(err)
		}
	}
}

func TestRunSecretActionVPS(t *testing.T) {
	secretsTestDir(t, remoteTestVPSYAML, "")

	session := newFakeSSHSession()
	session.replies = map[string]string{"--action=get": "s3cret\n", "--action=list": "A\nB"}
	session.closeErr = errRemoteTestClose

	deps := sshDeps(t, session)

	var err error

	var setErr error

	stdout, stderr := captureCmdStreams(t, func() {
		// A malformed argument fails the command, but the valid ones are
		// still set.
		setErr = runSecretAction(secretsActionSet, []string{"API_KEY=abc=def", "broken"}, "", deps)

		err = runSecretAction(secretsActionGet, []string{"API_KEY"}, "", deps)
		if err != nil {
			return
		}

		err = runSecretAction(secretsActionList, nil, "", deps)
		if err != nil {
			return
		}

		err = runSecretAction(secretsActionUnset, []string{"API_KEY"}, "", deps)
	})

	wantExitCode(t, setErr, 1)
	wantExitCode(t, err, 0)

	wantCommands := []string{
		"sudo /usr/local/bin/nextdeployd secrets --action=set --appName='demo' --key='API_KEY' --stdin",
		"sudo /usr/local/bin/nextdeployd secrets --action=get --appName='demo' --key='API_KEY'",
		"sudo /usr/local/bin/nextdeployd secrets --action=list --appName='demo'",
		"sudo /usr/local/bin/nextdeployd secrets --action=unset --appName='demo' --key='API_KEY'",
	}
	if !slices.Equal(session.commands, wantCommands) {
		t.Errorf("commands = %q\nwant %q", session.commands, wantCommands)
	}

	// The value goes over stdin, never on the command line.
	if !slices.Equal(session.stdins, []string{"abc=def"}) {
		t.Errorf("stdins = %q", session.stdins)
	}

	if !strings.Contains(stdout, "API_KEY=s3cret\n") || !strings.Contains(stdout, "Secrets for demo:\nA\nB") {
		t.Errorf("stdout = %q", stdout)
	}

	if !strings.Contains(stderr, "Invalid format for 'broken'") || session.closed != 4 {
		t.Errorf("closed = %d, stderr = %q", session.closed, stderr)
	}
}

func TestRunSecretActionVPSFailuresAreLogged(t *testing.T) {
	secretsTestDir(t, "version: \"1\"\ntarget_type: vps\napp:\n  name: demo\n", "")

	session := newFakeSSHSession()
	session.execErr = errRemoteTestExec

	deps := sshDeps(t, session)

	for _, run := range []struct {
		action string
		args   []string
		want   string
	}{
		{action: secretsActionSet, args: []string{"K=V"}, want: "Failed to set secret K"},
		{action: secretsActionGet, args: []string{"K"}, want: "Failed to get secret K"},
		{action: secretsActionList, args: nil, want: "Failed to list secrets"},
		{action: secretsActionUnset, args: []string{"K"}, want: "Failed to unset secret K"},
	} {
		var err error

		_, stderr := captureCmdStreams(t, func() { err = runSecretAction(run.action, run.args, "", deps) })

		// Per-key failures are logged, and the command exits 1 so CI sees them.
		wantExitCode(t, err, 1)

		if !strings.Contains(stderr, run.want) {
			t.Errorf("%s: stderr = %q", run.action, stderr)
		}
	}
}

func TestRunSecretActionVPSConnectFailures(t *testing.T) {
	secretsTestDir(t, remoteTestVPSYAML, "")

	session := newFakeSSHSession()
	session.serverErr = errRemoteTestServer

	var err error

	captureCmdStreams(t, func() { err = runSecretAction(secretsActionList, nil, "", sshDeps(t, session)) })
	wantExitCode(t, err, 1)

	if session.closed != 1 {
		t.Errorf("a failed server lookup must still close SSH, closed = %d", session.closed)
	}

	deps := failingRemoteDeps(t)
	deps.openSSH = func(string) (sshDeploySession, error) { return nil, errRemoteTestSSH }

	captureCmdStreams(t, func() { err = runSecretAction(secretsActionList, nil, "", deps) })
	wantExitCode(t, err, 1)
}

func TestRunSecretActionServerless(t *testing.T) {
	secretsTestDir(t, remoteTestCloudflareYAML, "")

	provider := newFakeServerlessProvider()
	provider.secrets = map[string]string{"B": "2", "A": "1"}

	deps := providerDeps(t, provider)

	var err error

	stdout, stderr := captureCmdStreams(t, func() {
		for _, run := range []struct {
			action string
			args   []string
			exit   int
		}{
			// A malformed argument fails the command; NEW is still set.
			{action: secretsActionSet, args: []string{"NEW=v", "bad"}, exit: 1},
			{action: secretsActionGet, args: []string{"A"}, exit: 0},
			{action: secretsActionGet, args: []string{"MISSING"}, exit: 1},
			{action: secretsActionList, args: nil, exit: 0},
			{action: secretsActionUnset, args: []string{"B"}, exit: 0},
		} {
			err = runSecretAction(run.action, run.args, "", deps)
			wantExitCode(t, err, run.exit)
		}
	})

	if !slices.Equal(provider.setCalls, []string{"NEW=v"}) || !slices.Equal(provider.unsetCalls, []string{"B"}) {
		t.Errorf("set = %q, unset = %q", provider.setCalls, provider.unsetCalls)
	}

	if !strings.Contains(stdout, "A=1\n") || !strings.Contains(stdout, "Secrets for demo (Cloudflare Worker secrets):\nA\nB\n") {
		t.Errorf("stdout = %q", stdout)
	}

	for _, want := range []string{"Invalid format for 'bad'", "Secret MISSING not found", "Using Cloud Secrets (Cloudflare"} {
		if !strings.Contains(stderr, want) {
			t.Errorf("stderr missing %q:\n%s", want, stderr)
		}
	}
}

func TestRunSecretActionServerlessFailures(t *testing.T) {
	secretsTestDir(t, remoteTestAWSYAML, "")

	provider := newFakeServerlessProvider()
	provider.secretsErr = errRemoteTestProvider
	provider.setErr = errRemoteTestProvider
	provider.unsetErr = errRemoteTestProvider

	deps := providerDeps(t, provider)

	var err error

	_, stderr := captureCmdStreams(t, func() {
		for _, action := range []string{secretsActionSet, secretsActionGet, secretsActionList, secretsActionUnset} {
			err = runSecretAction(action, []string{"K=V"}, "", deps)
			// It used to log the failure and exit 0, which CI read as success.
			wantExitCode(t, err, 1)
		}
	})

	for _, want := range []string{
		"Failed to set secret K", "Failed to get secrets", "Failed to list secrets", "Failed to unset secret K=V",
		"AWS Secrets Manager",
	} {
		if !strings.Contains(stderr, want) {
			t.Errorf("stderr missing %q:\n%s", want, stderr)
		}
	}
}

func TestSecretsOpenStoreFailures(t *testing.T) {
	for _, testCase := range []struct {
		name     string
		buildErr error
		initErr  error
		wantLog  string
	}{
		{name: "build", buildErr: errRemoteTestProvider, initErr: nil, wantLog: "Failed to initialize serverless provider"},
		{name: "init", buildErr: nil, initErr: errRemoteTestProvider, wantLog: "Failed to initialize provider"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			secretsTestDir(t, remoteTestCloudflareYAML, "")

			provider := newFakeServerlessProvider()
			provider.initErr = testCase.initErr

			deps := failingRemoteDeps(t)
			deps.newProvider = func(string, bool) (serverless.Provider, error) {
				if testCase.buildErr != nil {
					return nil, testCase.buildErr
				}

				return provider, nil
			}

			var err error

			_, stderr := captureCmdStreams(t, func() { err = runSecretAction(secretsActionList, nil, "", deps) })
			wantExitCode(t, err, 1)

			if !strings.Contains(stderr, testCase.wantLog) {
				t.Errorf("stderr = %q", stderr)
			}
		})
	}
}

func TestRunSecretActionConfigErrors(t *testing.T) {
	secretsTestDir(t, "", "")

	var err error

	captureCmdStreams(t, func() { err = runSecretAction(secretsActionList, nil, "", failingRemoteDeps(t)) })
	wantExitCode(t, err, 1)

	secretsTestDir(t, remoteTestVPSYAML, "")

	captureCmdStreams(t, func() { err = runSecretAction(secretsActionList, nil, "Nope", failingRemoteDeps(t)) })
	wantExitCode(t, err, 1)
}

func TestRunSecretsLoad(t *testing.T) {
	secretsTestDir(t, remoteTestVPSYAML, "")

	err := os.WriteFile("prod.env", []byte("# comment\n\nA=1\nDOPPLER_TOKEN=x\nnot-a-pair\nB=2\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	err = os.WriteFile("empty.env", []byte("# nothing\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	session := newFakeSSHSession()

	captureCmdStreams(t, func() {
		err = runSecretsLoad("prod.env", "", secretsWriteOptions{replaceActionsKey: false}, sshDeps(t, session))
	})
	wantExitCode(t, err, 0)

	if !slices.Equal(session.stdins, []string{"1", "2"}) {
		t.Errorf("loaded values = %q, want A and B only", session.stdins)
	}

	var stderr string

	_, stderr = captureCmdStreams(t, func() {
		err = runSecretsLoad("empty.env", "", secretsWriteOptions{replaceActionsKey: false}, failingRemoteDeps(t))
	})
	wantExitCode(t, err, 0)

	if !strings.Contains(stderr, "No valid secrets found in empty.env") {
		t.Errorf("stderr = %q", stderr)
	}

	captureCmdStreams(t, func() {
		err = runSecretsLoad("missing.env", "", secretsWriteOptions{replaceActionsKey: false}, failingRemoteDeps(t))
	})
	wantExitCode(t, err, 1)
}

func TestRunSecretsSync(t *testing.T) {
	t.Run("vps", func(t *testing.T) {
		secretsTestDir(t, remoteTestVPSYAML, "A=1\n")

		session := newFakeSSHSession()
		session.execErr = nil

		var err error

		_, stderr := captureCmdStreams(t, func() { err = runSecretsSync("", secretsWriteOptions{replaceActionsKey: false}, sshDeps(t, session)) })
		wantExitCode(t, err, 0)

		if !slices.Equal(session.stdins, []string{"1"}) || !strings.Contains(stderr, "Secret A synced to VPS") {
			t.Errorf("stdins = %q, stderr = %q", session.stdins, stderr)
		}
	})

	t.Run("vps value unchanged", func(t *testing.T) {
		secretsTestDir(t, remoteTestVPSYAML, "A=1\n")

		session := newFakeSSHSession()
		session.replies["--key='A' --stdin"] = "secret A unchanged\n"

		var err error

		_, stderr := captureCmdStreams(t, func() { err = runSecretsSync("", secretsWriteOptions{replaceActionsKey: false}, sshDeps(t, session)) })
		wantExitCode(t, err, 0)

		if !strings.Contains(stderr, "Already up to date on prod (1): A") || strings.Contains(stderr, "Secret A synced") {
			t.Errorf("stderr = %q", stderr)
		}
	})

	t.Run("vps set fails", func(t *testing.T) {
		secretsTestDir(t, remoteTestVPSYAML, "A=1\n")

		session := newFakeSSHSession()
		session.execErr = errRemoteTestExec

		var err error

		_, stderr := captureCmdStreams(t, func() { err = runSecretsSync("", secretsWriteOptions{replaceActionsKey: false}, sshDeps(t, session)) })
		wantExitCode(t, err, 1)

		if !strings.Contains(stderr, "Failed to set secret A") {
			t.Errorf("stderr = %q", stderr)
		}
	})

	t.Run("vps connect fails", func(t *testing.T) {
		secretsTestDir(t, remoteTestVPSYAML, "A=1\n")

		deps := failingRemoteDeps(t)
		deps.openSSH = func(string) (sshDeploySession, error) { return nil, errRemoteTestSSH }

		var err error

		captureCmdStreams(t, func() { err = runSecretsSync("", secretsWriteOptions{replaceActionsKey: false}, deps) })
		wantExitCode(t, err, 1)
	})

	t.Run("serverless", func(t *testing.T) {
		secretsTestDir(t, remoteTestCloudflareYAML, "A=1\nB=2\n")

		provider := newFakeServerlessProvider()
		provider.setErr = nil

		var err error

		captureCmdStreams(t, func() {
			err = runSecretsSync("", secretsWriteOptions{replaceActionsKey: false}, providerDeps(t, provider))
		})
		wantExitCode(t, err, 0)

		slices.Sort(provider.setCalls)

		if !slices.Equal(provider.setCalls, []string{"A=1", "B=2"}) {
			t.Errorf("set calls = %q", provider.setCalls)
		}
	})

	t.Run("serverless set fails", func(t *testing.T) {
		secretsTestDir(t, remoteTestCloudflareYAML, "A=1\n")

		provider := newFakeServerlessProvider()
		provider.setErr = errRemoteTestProvider

		var err error

		_, stderr := captureCmdStreams(t, func() {
			err = runSecretsSync("", secretsWriteOptions{replaceActionsKey: false}, providerDeps(t, provider))
		})
		wantExitCode(t, err, 1)

		if !strings.Contains(stderr, "Failed to set secret A") {
			t.Errorf("stderr = %q", stderr)
		}
	})

	t.Run("serverless store fails", func(t *testing.T) {
		secretsTestDir(t, remoteTestCloudflareYAML, "A=1\n")

		provider := newFakeServerlessProvider()
		provider.initErr = errRemoteTestProvider

		var err error

		captureCmdStreams(t, func() {
			err = runSecretsSync("", secretsWriteOptions{replaceActionsKey: false}, providerDeps(t, provider))
		})
		wantExitCode(t, err, 1)
	})

	t.Run("nothing to sync", func(t *testing.T) {
		secretsTestDir(t, remoteTestVPSYAML, "")

		var err error

		_, stderr := captureCmdStreams(t, func() { err = runSecretsSync("", secretsWriteOptions{replaceActionsKey: false}, failingRemoteDeps(t)) })
		wantExitCode(t, err, 0)

		if !strings.Contains(stderr, "No secrets found to sync") {
			t.Errorf("stderr = %q", stderr)
		}
	})

	t.Run("unsupported target", func(t *testing.T) {
		secretsTestDir(t, "version: \"1\"\ntarget_type: k8s\napp:\n  name: demo\n", "A=1\n")

		var err error

		_, stderr := captureCmdStreams(t, func() { err = runSecretsSync("", secretsWriteOptions{replaceActionsKey: false}, failingRemoteDeps(t)) })
		wantExitCode(t, err, 1)

		if !strings.Contains(stderr, `target_type "k8s" is not valid`) {
			t.Errorf("stderr = %q", stderr)
		}
	})

	t.Run("no config", func(t *testing.T) {
		secretsTestDir(t, "", "")

		var err error

		captureCmdStreams(t, func() { err = runSecretsSync("", secretsWriteOptions{replaceActionsKey: false}, failingRemoteDeps(t)) })
		wantExitCode(t, err, 1)
	})

	t.Run("bad secrets file", func(t *testing.T) {
		secretsTestDir(t, remoteTestVPSYAML+"secrets:\n  files:\n    - path: missing.env\n", "")

		var err error

		_, stderr := captureCmdStreams(t, func() { err = runSecretsSync("", secretsWriteOptions{replaceActionsKey: false}, failingRemoteDeps(t)) })
		wantExitCode(t, err, 1)

		if !strings.Contains(stderr, "Failed to load local secrets") {
			t.Errorf("stderr = %q", stderr)
		}
	})
}

func secretsTestPruneOptions(apply bool) secretsPruneOptions {
	return secretsPruneOptions{apply: apply, environment: ""}
}

func TestRunSecretsPrune(t *testing.T) {
	tests := []struct {
		name       string
		yaml       string
		envFile    string
		remote     map[string]string
		secretsErr error
		unsetErr   error
		apply      bool
		wantCode   int
		wantUnset  []string
		wantLog    string
	}{
		{
			name: "vps target refused", yaml: remoteTestVPSYAML, envFile: "A=1\n", remote: nil, secretsErr: nil,
			unsetErr: nil, apply: false, wantCode: 1, wantUnset: nil, wantLog: "only supported for serverless",
		},
		{
			name: "empty allowlist refused", yaml: remoteTestCloudflareYAML, envFile: "", remote: nil,
			secretsErr: nil, unsetErr: nil, apply: true, wantCode: 1, wantUnset: nil, wantLog: "refusing to prune",
		},
		{
			name: "remote list fails", yaml: remoteTestCloudflareYAML, envFile: "A=1\n", remote: nil,
			secretsErr: errRemoteTestProvider, unsetErr: nil, apply: false, wantCode: 1, wantUnset: nil,
			wantLog: "Failed to list remote secrets",
		},
		{
			name: "nothing leaked", yaml: remoteTestCloudflareYAML, envFile: "A=1\n", remote: map[string]string{"A": ""},
			secretsErr: nil, unsetErr: nil, apply: true, wantCode: 0, wantUnset: nil, wantLog: "No leaked secrets",
		},
		{
			name: "dry run", yaml: remoteTestCloudflareYAML, envFile: "A=1\n",
			remote: map[string]string{"A": "", "KITTY_PID": ""}, secretsErr: nil, unsetErr: nil, apply: false,
			wantCode: 0, wantUnset: nil, wantLog: "Dry-run only",
		},
		{
			name: "apply", yaml: remoteTestCloudflareYAML, envFile: "A=1\n",
			remote: map[string]string{"A": "", "KITTY_PID": "", "WAYLAND_DISPLAY": ""}, secretsErr: nil,
			unsetErr: nil, apply: true, wantCode: 0, wantUnset: []string{"KITTY_PID", "WAYLAND_DISPLAY"},
			wantLog: "Pruned 2 secrets",
		},
		{
			name: "apply with failures", yaml: remoteTestCloudflareYAML, envFile: "A=1\n",
			remote: map[string]string{"KITTY_PID": ""}, secretsErr: nil, unsetErr: errRemoteTestProvider,
			apply: true, wantCode: 1, wantUnset: []string{"KITTY_PID"}, wantLog: "Pruned 0 of 1 secrets; 1 failed",
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			secretsTestDir(t, testCase.yaml, testCase.envFile)

			provider := newFakeServerlessProvider()
			provider.secrets = testCase.remote
			provider.secretsErr = testCase.secretsErr
			provider.unsetErr = testCase.unsetErr

			deps := providerDeps(t, provider)
			if testCase.yaml == remoteTestVPSYAML {
				deps = failingRemoteDeps(t)
			}

			var err error

			_, stderr := captureCmdStreams(t, func() {
				err = runSecretsPrune(secretsTestPruneOptions(testCase.apply), deps)
			})

			wantExitCode(t, err, testCase.wantCode)

			if !slices.Equal(provider.unsetCalls, testCase.wantUnset) {
				t.Errorf("unset = %q, want %q", provider.unsetCalls, testCase.wantUnset)
			}

			if !strings.Contains(stderr, testCase.wantLog) {
				t.Errorf("log missing %q:\n%s", testCase.wantLog, stderr)
			}
		})
	}
}

func TestRunSecretsPruneStoreAndConfigFailures(t *testing.T) {
	secretsTestDir(t, "", "")

	var err error

	captureCmdStreams(t, func() { err = runSecretsPrune(secretsTestPruneOptions(false), failingRemoteDeps(t)) })
	wantExitCode(t, err, 1)

	secretsTestDir(t, remoteTestCloudflareYAML, "A=1\n")

	provider := newFakeServerlessProvider()
	provider.initErr = errRemoteTestProvider

	captureCmdStreams(t, func() { err = runSecretsPrune(secretsTestPruneOptions(false), providerDeps(t, provider)) })
	wantExitCode(t, err, 1)
}

func TestSecretsPrunePrintsCandidates(t *testing.T) {
	stdout, _ := captureCmdStreams(t, func() {
		secretsPrintPruneCandidates(1, 3, []string{"X", "Y"}, newCmdTestLogger())
	})

	if stdout != "  - X\n  - Y\n" {
		t.Errorf("stdout = %q", stdout)
	}
}

func TestSecretsParseEnvLines(t *testing.T) {
	got := secretsParseEnvLines("  # c\nA=1\n\nDOPPLER_CONFIG=dev\n  B = 2 \nnoequals\n" +
		"API_KEY=\"abc\"\nexport C='x y'\nexport DOPPLER_TOKEN=t\nD=plain # note\n")
	if !slices.Equal(got, []string{"A=1", "B=2", "API_KEY=abc", "C=x y", "D=plain"}) {
		t.Errorf("secretsParseEnvLines() = %q", got)
	}
}

// A quoted value spanning lines (a PEM key) arrives whole, not cut at its
// first line as a line-by-line read would.
func TestSecretsParseEnvLinesKeepsMultiLineValue(t *testing.T) {
	t.Parallel()

	got := secretsParseEnvLines("KEY=\"-----BEGIN-----\nabc\n-----END-----\"\nNEXT=2\n")
	if !slices.Equal(got, []string{"KEY=-----BEGIN-----\nabc\n-----END-----", "NEXT=2"}) {
		t.Errorf("secretsParseEnvLines() = %q", got)
	}
}

func TestSecretsProviderAndStoreNames(t *testing.T) {
	cfgNoServerless, cfgCF := statusTestConfig("", "", "", "a"), statusTestConfig("", "", "Cloudflare", "a")

	if secretsProviderName(&cfgNoServerless) != providerAWS || secretsProviderName(&cfgCF) != providerCloudflare {
		t.Error("provider name must default to aws and be lower-cased")
	}

	if secretsStoreName(providerAWS) != "AWS Secrets Manager" {
		t.Error("aws store name")
	}
}

func TestNewSecretsCmdTree(t *testing.T) {
	cmd := newSecretsCmd()

	for _, name := range []string{"set", "get", "list", "unset", "load", "sync", "prune"} {
		sub, _, err := cmd.Find([]string{name})
		if err != nil || sub == cmd {
			t.Errorf("secrets subcommand %q missing: %v", name, err)
		}
	}

	if cmd.PersistentFlags().ShorthandLookup("e") == nil {
		t.Error("--environment/-e must be a persistent flag")
	}
}
