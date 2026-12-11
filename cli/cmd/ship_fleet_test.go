package cmd

import (
	"os"
	"strings"
	"testing"

	"github.com/aynaash/nextdeploy/v2/shared/config"
)

func TestShipAllRollsTheFleetBackOnAFailedGate(t *testing.T) {
	chdirWithNextDeployYAML(t, fleetTestYAML)

	err := os.WriteFile("app.tar.gz", []byte("not really a tarball"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}

	sessions := map[string]*fakeSSHSession{
		"web-01": fleetTestSession("web-01", fleetTestReleaseOld),
		"web-02": fleetTestSession("web-02", fleetTestReleaseOld),
		"web-03": fleetTestSession("web-03", fleetTestReleaseOld),
	}
	sessions["web-03"].failOn["nextdeployd activate"] = errRemoteTestExec

	opts := shipTestJSONOptions()
	opts.all = true

	run, _, jsonBuf := shipTestRunWith(opts)
	run.openSSH = fleetTestDeps(t, sessions).openSSH
	run.rep.GitCommit = "ABCDEF0123"

	err = run.deployFleet(t.Context(), cfg, shipTestResult("app.tar.gz"))
	wantExitCode(t, err, 1)

	rep := decodeShipReport(t, jsonBuf)
	if rep.Stage != "activate" || rep.Fleet == nil || !strings.HasSuffix(rep.Fleet.ReleaseID, "-abcdef0") {
		t.Fatalf("report = %+v", rep)
	}

	states := make([]string, 0, len(rep.Fleet.Nodes))
	for i := range rep.Fleet.Nodes {
		states = append(states, rep.Fleet.Nodes[i].State)
	}

	// Batch size 1: web-01 and web-02 switched, web-03 failed its gate, and
	// the two switched servers were sent back to the old release.
	if strings.Join(states, ",") != "rolled_back,rolled_back,failed" {
		t.Errorf("states = %v", states)
	}

	for name, session := range sessions {
		if len(session.uploads) != 1 {
			t.Errorf("%s uploads = %q", name, session.uploads)
		}
	}

	if !strings.Contains(strings.Join(sessions["web-01"].commands, "\n"), "--toRelease='"+fleetTestReleaseOld+"'") {
		t.Errorf("web-01 was not rolled back: %q", sessions["web-01"].commands)
	}
}

func TestShipAllSucceeds(t *testing.T) {
	chdirWithNextDeployYAML(t, fleetTestYAML)

	err := os.WriteFile("app.tar.gz", []byte("not really a tarball"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}

	sessions := map[string]*fakeSSHSession{
		"web-01": fleetTestSession("web-01", fleetTestReleaseOld),
		"web-02": fleetTestSession("web-02", fleetTestReleaseOld),
		"web-03": fleetTestSession("web-03", fleetTestReleaseOld),
	}

	opts := shipTestJSONOptions()
	opts.all = true

	run, _, _ := shipTestRunWith(opts)
	run.openSSH = fleetTestDeps(t, sessions).openSSH

	err = run.deployFleet(t.Context(), cfg, shipTestResult("app.tar.gz"))
	if err != nil {
		t.Fatal(err)
	}

	for i := range run.rep.Fleet.Nodes {
		if run.rep.Fleet.Nodes[i].State != "live" {
			t.Errorf("%+v", run.rep.Fleet.Nodes[i])
		}
	}

	if !strings.HasSuffix(run.rep.Fleet.ReleaseID, "-nogit") {
		t.Errorf("release id = %q, want the nogit suffix without a commit", run.rep.Fleet.ReleaseID)
	}
}
