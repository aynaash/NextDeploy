package cmd

import (
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/aynaash/nextdeploy/v2/cli/internal/fleet"
)

// actionsKeyTestSession is a VPS session holding stored as the app's key
// (none when empty).
func actionsKeyTestSession(stored string) *fakeSSHSession {
	session := newFakeSSHSession()
	if stored != "" {
		session.replies[actionsKeyListCmd] = "A\n" + fleet.ActionsKeyEnv + "\n"
		session.replies[actionsKeyGetCmd] = stored + "\n"
	} else {
		session.replies[actionsKeyListCmd] = "A\n"
	}

	return session
}

// TestSecretsSyncKeepsThePinnedActionsKey covers the three cases of a
// Server Actions key in the local secrets, and --replace-actions-key.
func TestSecretsSyncKeepsThePinnedActionsKey(t *testing.T) {
	tests := []struct {
		name       string
		stored     string
		replace    bool
		wantStdins []string
		wantCode   int
		wantLog    string
	}{
		{
			name: "nothing stored: set it", stored: "", replace: false,
			wantStdins: []string{"1", actionsKeyFixture}, wantCode: 0,
			wantLog: "no " + fleet.ActionsKeyEnv + " stored yet; setting it",
		},
		{
			name: "same value: left alone", stored: actionsKeyFixture, replace: false,
			wantStdins: []string{"1"}, wantCode: 0, wantLog: fleet.ActionsKeyEnv + " is unchanged",
		},
		{
			name: "different value: kept, loud warning", stored: actionsKeyOtherFixture, replace: false,
			wantStdins: []string{"1"}, wantCode: 0, wantLog: "NOT replacing " + fleet.ActionsKeyEnv,
		},
		{
			name: "different value with --replace-actions-key", stored: actionsKeyOtherFixture, replace: true,
			wantStdins: []string{"1", actionsKeyFixture}, wantCode: 0,
			wantLog: "replacing the pinned " + fleet.ActionsKeyEnv + " because of --replace-actions-key",
		},
	}

	for _, tcase := range tests {
		t.Run(tcase.name, func(t *testing.T) {
			secretsTestDir(t, remoteTestVPSYAML, "A=1\n"+fleet.ActionsKeyEnv+"="+actionsKeyFixture+"\n")

			session := actionsKeyTestSession(tcase.stored)

			var err error

			_, stderr := captureCmdStreams(t, func() {
				err = runSecretsSync("", secretsWriteOptions{replaceActionsKey: tcase.replace}, sshDeps(t, session))
			})
			wantExitCode(t, err, tcase.wantCode)

			if !slices.Equal(session.stdins, tcase.wantStdins) {
				t.Errorf("written = %q, want %q", session.stdins, tcase.wantStdins)
			}

			if !strings.Contains(stderr, tcase.wantLog) {
				t.Errorf("stderr misses %q:\n%s", tcase.wantLog, stderr)
			}

			if strings.Contains(stderr, actionsKeyFixture) || strings.Contains(stderr, actionsKeyOtherFixture) {
				t.Errorf("a key value was logged:\n%s", stderr)
			}

			changed := tcase.stored != "" && tcase.stored != actionsKeyFixture
			if changed != strings.Contains(stderr, "changes every Server Action ID once") {
				t.Errorf("the effect of a change must be explained exactly when the key differs:\n%s", stderr)
			}
		})
	}
}

// TestSecretsLoadKeepsThePinnedActionsKey: load goes through the same check
// as sync, on one server and with --all.
func TestSecretsLoadKeepsThePinnedActionsKey(t *testing.T) {
	t.Run("one server", func(t *testing.T) {
		secretsTestDir(t, remoteTestVPSYAML, "")
		writeActionsKeyEnvFile(t)

		session := actionsKeyTestSession(actionsKeyOtherFixture)

		var err error

		_, stderr := captureCmdStreams(t, func() {
			err = runSecretsLoad("prod.env", "", secretsWriteOptions{replaceActionsKey: false}, sshDeps(t, session))
		})
		wantExitCode(t, err, 0)

		if !slices.Equal(session.stdins, []string{"1"}) || !strings.Contains(stderr, "NOT replacing") {
			t.Errorf("stdins = %q, stderr = %s", session.stdins, stderr)
		}
	})

	t.Run("every server", func(t *testing.T) {
		secretsTestDir(t, fleetTestYAML, "")
		writeActionsKeyEnvFile(t)

		sessions := secretsFleetSessions(fleetTestChecksumB)
		sessions["web-01"].replies[actionsKeyListCmd] = "A\n"
		sessions["web-02"].replies[actionsKeyListCmd] = fleet.ActionsKeyEnv + "\n"
		sessions["web-02"].replies[actionsKeyGetCmd] = actionsKeyFixture + "\n"
		sessions["web-03"].replies[actionsKeyListCmd] = fleet.ActionsKeyEnv + "\n"
		sessions["web-03"].replies[actionsKeyGetCmd] = actionsKeyOtherFixture + "\n"

		var err error

		captureCmdStreams(t, func() {
			err = runSecretsLoad("prod.env", "", secretsWriteOptions{replaceActionsKey: false},
				fleetTestDeps(t, sessions).withAllServers(true))
		})
		wantExitCode(t, err, 0)

		want := map[string][]string{
			"web-01": {"1", actionsKeyFixture},
			"web-02": {"1"},
			"web-03": {"1"},
		}
		for name, stdins := range want {
			if !slices.Equal(sessions[name].stdins, stdins) {
				t.Errorf("%s wrote %q, want %q", name, sessions[name].stdins, stdins)
			}
		}
	})

	t.Run("invalid key refused before any server", func(t *testing.T) {
		secretsTestDir(t, remoteTestVPSYAML, "")

		err := os.WriteFile("prod.env", []byte(fleet.ActionsKeyEnv+"=short\n"), 0o600)
		if err != nil {
			t.Fatal(err)
		}

		_, stderr := captureCmdStreams(t, func() {
			err = runSecretsLoad("prod.env", "", secretsWriteOptions{replaceActionsKey: false}, failingRemoteDeps(t))
		})
		wantExitCode(t, err, 1)

		if !strings.Contains(stderr, "nothing was set") {
			t.Errorf("stderr = %s", stderr)
		}
	})

	t.Run("serverless sets every line, key included", func(t *testing.T) {
		secretsTestDir(t, remoteTestCloudflareYAML, "")
		writeActionsKeyEnvFile(t)

		provider := newFakeServerlessProvider()

		var err error

		captureCmdStreams(t, func() {
			err = runSecretsLoad("prod.env", "", secretsWriteOptions{replaceActionsKey: false}, providerDeps(t, provider))
		})
		wantExitCode(t, err, 0)

		if !slices.Equal(provider.setCalls, []string{"A=1", fleet.ActionsKeyEnv + "=" + actionsKeyFixture}) {
			t.Errorf("set calls = %q", provider.setCalls)
		}
	})

	t.Run("config missing", func(t *testing.T) {
		secretsTestDir(t, "", "")
		writeActionsKeyEnvFile(t)

		var err error

		captureCmdStreams(t, func() {
			err = runSecretsLoad("prod.env", "", secretsWriteOptions{replaceActionsKey: false}, failingRemoteDeps(t))
		})
		wantExitCode(t, err, 1)
	})
}

// writeActionsKeyEnvFile writes prod.env with A=1 and actionsKeyFixture.
func writeActionsKeyEnvFile(t *testing.T) {
	t.Helper()

	err := os.WriteFile("prod.env", []byte("A=1\n"+fleet.ActionsKeyEnv+"="+actionsKeyFixture+"\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}
}

// TestSecretsSyncActionsKeyUnreadable: a stored key that can't be read is
// not overwritten and fails the run, unless --replace-actions-key is given.
func TestSecretsSyncActionsKeyUnreadable(t *testing.T) {
	for _, replace := range []bool{false, true} {
		secretsTestDir(t, remoteTestVPSYAML, fleet.ActionsKeyEnv+"="+actionsKeyFixture+"\n")

		session := newFakeSSHSession()
		session.failOn[actionsKeyListCmd] = errRemoteTestExec

		var err error

		_, stderr := captureCmdStreams(t, func() {
			err = runSecretsSync("", secretsWriteOptions{replaceActionsKey: replace}, sshDeps(t, session))
		})

		if replace {
			wantExitCode(t, err, 0)

			if len(session.stdins) != 1 || !strings.Contains(stderr, "writing the new one") {
				t.Errorf("replace: stdins = %q, stderr = %s", session.stdins, stderr)
			}

			continue
		}

		wantExitCode(t, err, 1)

		if len(session.stdins) != 0 || !strings.Contains(stderr, "so it was not written") {
			t.Errorf("stdins = %q, stderr = %s", session.stdins, stderr)
		}
	}
}

// TestReadStoredActionsKey covers the stored key's read failures.
func TestReadStoredActionsKey(t *testing.T) {
	store := secretsVPSStore{srv: nil, host: "prod", appName: "shop"}

	session := actionsKeyTestSession("not-a-key")
	store.srv = session

	_, present, err := readStoredActionsKey(t.Context(), store.runDaemon, store.appName)
	if err == nil || present || strings.Contains(err.Error(), "not-a-key") {
		t.Errorf("unusable key: present %v, err %v", present, err)
	}

	session = actionsKeyTestSession(actionsKeyFixture)
	session.failOn[actionsKeyGetCmd] = errRemoteTestExec
	store.srv = session

	_, _, err = readStoredActionsKey(t.Context(), store.runDaemon, store.appName)
	if err == nil || !strings.Contains(err.Error(), "prod") {
		t.Errorf("get fails: err %v", err)
	}
}

// TestSecretsLoadSyncHaveTheReplaceFlag: both commands take the flag, off
// by default.
func TestSecretsLoadSyncHaveTheReplaceFlag(t *testing.T) {
	t.Parallel()

	scope := &secretsScope{environment: "", server: "", all: false}
	for _, cmd := range []*cobra.Command{newSecretsLoadCmd(scope), newSecretsSyncCmd(scope)} {
		flag := cmd.Flags().Lookup(replaceActionsKeyFlag)
		if flag == nil || flag.DefValue != "false" {
			t.Errorf("%s: --%s = %v", cmd.Name(), replaceActionsKeyFlag, flag)
		}

		if !strings.Contains(cmd.Long, "--"+replaceActionsKeyFlag) {
			t.Errorf("%s help does not mention the flag", cmd.Name())
		}
	}
}
