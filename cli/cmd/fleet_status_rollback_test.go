package cmd

import (
	"context"
	"io"
	"strings"
	"testing"
)

// rollingSession is a fleet server whose `current` link moves to the
// previous release once the daemon is told to roll back, like a real one.
type rollingSession struct {
	*fakeSSHSession

	previous string
}

func (r *rollingSession) ExecuteCommand(ctx context.Context, name, command string, stream io.Writer) (string, error) {
	if strings.Contains(command, "nextdeployd rollback") {
		r.mu.Lock()
		r.replies["readlink"] = "/opt/nextdeploy/apps/shop/releases/" + r.previous + "\n"
		r.mu.Unlock()
	}

	return r.fakeSSHSession.ExecuteCommand(ctx, name, command, stream)
}

// TestRollbackAllMovesEveryServerToOneRelease: the first server rolls back
// by steps through the daemon, the rest follow to the release it landed on.
func TestRollbackAllMovesEveryServerToOneRelease(t *testing.T) {
	chdirWithNextDeployYAML(t, fleetTestYAML)

	sessions := map[string]*rollingSession{}
	for _, name := range []string{"web-01", "web-02", "web-03"} {
		sessions[name] = &rollingSession{
			fakeSSHSession: fleetTestSession(name, fleetTestReleaseNew), previous: fleetTestReleaseOld,
		}
	}

	deps := failingRemoteDeps(t).withAllServers(true)
	deps.openSSH = func(target string) (sshDeploySession, error) { return sessions[target], nil }

	opts := rollbackTestOptions(1, "", "")
	opts.all = true

	var err error

	_, stderr := captureCmdStreams(t, func() { err = runRollback(opts, deps) })
	wantExitCode(t, err, 0)

	first := strings.Join(sessions["web-01"].commands, "\n")
	if !strings.Contains(first, "nextdeployd rollback --appName='shop' --steps=1") {
		t.Errorf("web-01 rolls back by steps:\n%s", first)
	}

	for _, name := range []string{"web-02", "web-03"} {
		joined := strings.Join(sessions[name].commands, "\n")
		if !strings.Contains(joined, "--toRelease='"+fleetTestReleaseOld+"'") {
			t.Errorf("%s follows to the first server's release:\n%s", name, joined)
		}
	}

	for _, want := range []string{
		"web-02: " + fleetTestReleaseNew + " -> " + fleetTestReleaseOld,
		"Rollback successful: every server is on " + fleetTestReleaseOld,
	} {
		if !strings.Contains(stderr, want) {
			t.Errorf("stderr misses %q:\n%s", want, stderr)
		}
	}
}

// TestRollbackAllByCommitAndRefusals: --to goes to the daemon as
// --toCommit, and a bad selection or no servers stop before any SSH.
func TestRollbackAllByCommitAndRefusals(t *testing.T) {
	chdirWithNextDeployYAML(t, fleetTestYAML)

	session := &rollingSession{fakeSSHSession: fleetTestSession("web-01", fleetTestReleaseNew), previous: fleetTestReleaseOld}

	err := newSSHNode("web-01", "shop", func(string) (sshDeploySession, error) { return session, nil }).
		RollbackBy(t.Context(), "shop", 0, "abc1234")
	if err != nil || !strings.Contains(strings.Join(session.commands, "\n"), "--toCommit='abc1234'") {
		t.Errorf("RollbackBy by commit: %v %q", err, session.commands)
	}

	opts := rollbackTestOptions(1, "", "")
	opts.all = true

	_, stderr := captureCmdStreams(t, func() {
		err = runRollback(opts, failingRemoteDeps(t).withServer("web-01").withAllServers(true))
	})
	wantExitCode(t, err, 1)

	if !strings.Contains(stderr, "cannot combine --all with --server") {
		t.Errorf("stderr = %s", stderr)
	}
}

// TestStatusAllPrintsTheFleetTable: one row per server, then the fleet's
// one-line verdict, in text mode.
func TestStatusAllPrintsTheFleetTable(t *testing.T) {
	chdirWithNextDeployYAML(t, fleetTestYAML)

	sessions := map[string]*fakeSSHSession{
		"web-01": fleetTestSession("web-01", fleetTestReleaseNew),
		"web-02": fleetTestSession("web-02", fleetTestReleaseNew),
		"web-03": fleetTestSession("web-03", fleetTestReleaseNew),
	}

	opts := statusOptions{jsonOutput: false, environment: "", server: "", all: true}

	var err error

	stdout, _ := captureCmdStreams(t, func() {
		err = runStatus(t.Context(), opts, fleetTestDeps(t, sessions).withAllServers(true))
	})
	wantExitCode(t, err, 0)

	for _, want := range []string{
		"NextDeploy Status: shop (3 servers)",
		"web-02", fleetTestReleaseNew, "Online",
		"Fleet: Online",
	} {
		if !strings.Contains(stdout, want) {
			t.Errorf("stdout misses %q:\n%s", want, stdout)
		}
	}

	// One server down, one whose daemon can't be asked, one with nothing
	// deployed yet: degraded, and each row says why.
	delete(sessions, "web-01")
	sessions["web-02"].failOn["nextdeployd status"] = errRemoteTestExec
	sessions["web-03"].replies["readlink"] = ""

	stdout, _ = captureCmdStreams(t, func() {
		err = runStatus(t.Context(), opts, fleetTestDeps(t, sessions).withAllServers(true))
	})
	wantExitCode(t, err, 1)

	for _, want := range []string{
		"web-01           UNREACHABLE",
		errRemoteTestExec.Error(),
		"web-03           nothing",
		"Fleet: Mixed releases (, " + fleetTestReleaseNew + ")",
	} {
		if !strings.Contains(stdout, want) {
			t.Errorf("stdout misses %q:\n%s", want, stdout)
		}
	}
}

// TestStatusAllRefusesBadSelection stops before any SSH.
func TestStatusAllRefusesBadSelection(t *testing.T) {
	chdirWithNextDeployYAML(t, fleetTestYAML)

	opts := statusOptions{jsonOutput: false, environment: "", server: "web-01", all: true}

	var err error

	_, stderr := captureCmdStreams(t, func() {
		err = runStatus(t.Context(), opts, failingRemoteDeps(t).withServer("web-01").withAllServers(true))
	})
	wantExitCode(t, err, 1)

	if !strings.Contains(stderr, "cannot combine --all with --server") {
		t.Errorf("stderr = %s", stderr)
	}
}
