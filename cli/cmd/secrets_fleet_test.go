package cmd

import (
	"strings"
	"testing"
)

// secretsFleetSessions are the three fleetTestYAML servers, each answering
// the checksum with sum.
func secretsFleetSessions(sum string) map[string]*fakeSSHSession {
	sessions := map[string]*fakeSSHSession{}
	for _, name := range []string{"web-01", "web-02", "web-03"} {
		sessions[name] = fleetTestSession(name, fleetTestReleaseNew)
		sessions[name].replies["checksum"] = sum + "\n"
	}

	return sessions
}

// TestSecretsSyncAllPushesEveryServer writes every local secret to every
// server and passes once all three report the same checksum.
func TestSecretsSyncAllPushesEveryServer(t *testing.T) {
	secretsTestDir(t, fleetTestYAML, "A=1\nB=2\n")

	sessions := secretsFleetSessions(fleetTestChecksumA)

	var err error

	_, stderr := captureCmdStreams(t, func() {
		err = runSecretsSync("", secretsWriteOptions{replaceActionsKey: false}, fleetTestDeps(t, sessions).withAllServers(true))
	})
	wantExitCode(t, err, 0)

	for name, session := range sessions {
		got := strings.Join(session.stdins, ",")
		if got != "1,2" && got != "2,1" {
			t.Errorf("%s stdins = %q", name, session.stdins)
		}

		if session.closed != 1 {
			t.Errorf("%s closed %d times", name, session.closed)
		}
	}

	for _, want := range []string{"Syncing 2 secret(s) to web-03", "every server holds the same set"} {
		if !strings.Contains(stderr, want) {
			t.Errorf("stderr misses %q:\n%s", want, stderr)
		}
	}
}

// TestSecretsSyncAllReportsEveryFailure: an unreachable server, a failed
// write and an old daemon that can't checksum each fail the sync, by name.
func TestSecretsSyncAllReportsEveryFailure(t *testing.T) {
	secretsTestDir(t, fleetTestYAML, "A=1\nB=2\n")

	sessions := secretsFleetSessions(fleetTestChecksumA)
	delete(sessions, "web-01")
	sessions["web-02"].failOn["--key='A'"] = errRemoteTestExec
	sessions["web-03"].replies["checksum"] = "unknown action\n"

	var err error

	_, stderr := captureCmdStreams(t, func() {
		err = runSecretsSync("", secretsWriteOptions{replaceActionsKey: false}, fleetTestDeps(t, sessions).withAllServers(true))
	})
	wantExitCode(t, err, 1)

	for _, want := range []string{
		"web-01: skipped, could not connect",
		"web-02: 1 of 2 secret(s) failed",
		"web-03: checksum unavailable (run `nextdeploy upgrade-daemon --server web-03`)",
	} {
		if !strings.Contains(stderr, want) {
			t.Errorf("stderr misses %q:\n%s", want, stderr)
		}
	}

	if strings.Contains(stderr, "every server holds the same set") {
		t.Error("a failed sync must not claim success")
	}
}

// TestSecretsSyncAllRefusesBadSelections: --all with --server, and --all on
// a serverless target, touch nothing.
func TestSecretsSyncAllRefusesBadSelections(t *testing.T) {
	secretsTestDir(t, fleetTestYAML, "A=1\n")

	var err error

	_, stderr := captureCmdStreams(t, func() {
		err = runSecretsSync("", secretsWriteOptions{replaceActionsKey: false}, fleetTestDeps(t, nil).withServer("web-01").withAllServers(true))
	})
	wantExitCode(t, err, 1)

	if !strings.Contains(stderr, "target server: cannot combine --all with --server") {
		t.Errorf("stderr = %s", stderr)
	}

	secretsTestDir(t, ciTestCloudflareYAML, "A=1\n")

	_, stderr = captureCmdStreams(t, func() {
		err = runSecretsSync("", secretsWriteOptions{replaceActionsKey: false}, failingRemoteDeps(t).withAllServers(true))
	})
	wantExitCode(t, err, 1)

	if !strings.Contains(stderr, errFleetNeedsVPS.Error()) {
		t.Errorf("stderr = %s", stderr)
	}
}

// TestSecretsGetAllFailsOnAnyServer: get --all runs on every server and a
// failure on one fails the command, with no checksum comparison (nothing
// was written).
func TestSecretsGetAllFailsOnAnyServer(t *testing.T) {
	secretsTestDir(t, fleetTestYAML, "")

	sessions := secretsFleetSessions(fleetTestChecksumA)
	sessions["web-02"].failOn["--action=get"] = errRemoteTestExec

	var err error

	_, stderr := captureCmdStreams(t, func() {
		err = runSecretAction(secretsActionGet, []string{"API_KEY"}, "", fleetTestDeps(t, sessions).withAllServers(true))
	})
	wantExitCode(t, err, 1)

	for _, session := range sessions {
		for _, command := range session.commands {
			if strings.Contains(command, secretsActionChecksum) {
				t.Errorf("get must not compare checksums: %q", command)
			}
		}
	}

	if !strings.Contains(stderr, "── web-03 ──") {
		t.Errorf("every server is asked:\n%s", stderr)
	}
}
