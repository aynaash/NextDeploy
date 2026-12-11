package cmd

import (
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/aynaash/nextdeploy/v2/cli/internal/ingress"
	"github.com/aynaash/nextdeploy/v2/shared/config"
)

// TestSetFleetTrafficUsesTheCloudflareCredentials: behind a load balancer,
// ship --all drains through Cloudflare with the ingress credentials, and
// refuses when there are none.
func TestSetFleetTrafficUsesTheCloudflareCredentials(t *testing.T) {
	chdirWithNextDeployYAML(t, ingressTestYAML)

	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}

	run, _, _ := shipTestRunWith(shipTestJSONOptions())

	t.Setenv("CLOUDFLARE_API_TOKEN", "")
	t.Setenv("CLOUDFLARE_ACCOUNT_ID", "")

	plan := run.fleetPlan(cfg)

	err = run.setFleetTraffic(cfg, plan)
	if !errors.Is(err, errIngressToken) || !strings.HasPrefix(err.Error(), "load balancer: ") || plan.Traffic != nil {
		t.Errorf("no token: %v, traffic %v", err, plan.Traffic)
	}

	t.Setenv("CLOUDFLARE_API_TOKEN", "token")
	t.Setenv("CLOUDFLARE_ACCOUNT_ID", "account")

	err = run.setFleetTraffic(cfg, plan)
	if err != nil {
		t.Fatal(err)
	}

	traffic, ok := plan.Traffic.(lbTraffic)
	if !ok || traffic.app != "shop" {
		t.Fatalf("traffic = %#v", plan.Traffic)
	}

	if _, isCloudflare := traffic.api.(*ingress.Cloudflare); !isCloudflare {
		t.Errorf("traffic api = %T, want the Cloudflare client", traffic.api)
	}
}

// TestShipRecordBuild puts the target and fresh/cached in the report, and
// checks the Server Actions key against the build.
func TestShipRecordBuild(t *testing.T) {
	t.Parallel()

	run, logs, _ := shipTestRunWith(shipTestJSONOptions())
	run.rep.ActionsKey = "pinned"

	result := shipTestResult("app.tar.gz")
	result.Skipped = true

	run.recordBuild(result)

	if run.rep.Target != targetVPS || run.rep.Build != "cached" {
		t.Errorf("report target %q build %q", run.rep.Target, run.rep.Build)
	}

	// The cached build was not made with the pinned key: the report and the
	// log both say so.
	if run.rep.ActionsKey != actionsKeyNone || !strings.Contains(logs.String(), "ship --force") {
		t.Errorf("actions key %q, logs:\n%s", run.rep.ActionsKey, logs)
	}

	fresh, _, _ := shipTestRunWith(shipTestJSONOptions())
	fresh.recordBuild(shipTestResult("app.tar.gz"))

	if fresh.rep.Build != "fresh" {
		t.Errorf("build = %q, want fresh", fresh.rep.Build)
	}
}

// TestShipDeployBuiltServerlessNeedsItsBlock refuses a serverless build
// without a serverless block, and names no provider for telemetry.
func TestShipDeployBuiltServerlessNeedsItsBlock(t *testing.T) {
	t.Parallel()

	run, _, _ := shipTestRunWith(shipTestJSONOptions())

	result := shipTestResult("")
	result.EffectiveTarget = targetServerless

	target, err := run.deployBuilt(t.Context(), shipTestVPSConfig(""), result)
	if err == nil || target != "" || !strings.Contains(run.rep.Error, "'serverless' config block is missing") {
		t.Errorf("target %q, err %v, report error %q", target, err, run.rep.Error)
	}
}

// TestShipDeployBuiltAllGoesToTheFleet: with --all the build goes to every
// server and telemetry records a VPS ship.
func TestShipDeployBuiltAllGoesToTheFleet(t *testing.T) {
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

	target, err := run.deployBuilt(t.Context(), cfg, shipTestResult("app.tar.gz"))
	if err != nil || target != targetVPS {
		t.Fatalf("target %q, err %v", target, err)
	}

	if run.rep.Fleet == nil || len(run.rep.Fleet.Nodes) != 3 {
		t.Fatalf("fleet report = %+v", run.rep.Fleet)
	}

	for name, session := range sessions {
		if len(session.uploads) != 1 {
			t.Errorf("%s uploads = %q", name, session.uploads)
		}
	}
}

// TestShipDeployBuiltOneServer goes to the single-server path, which needs
// nextdeploy.yml to connect: without it the deploy fails at "connect".
func TestShipDeployBuiltOneServer(t *testing.T) {
	chdirWithNextDeployYAML(t, "")

	run, _, _ := shipTestRunWith(shipTestJSONOptions())

	target, err := run.deployBuilt(t.Context(), shipTestVPSConfig(""), shipTestResult("app.tar.gz"))
	if err == nil || target != targetVPS || run.rep.Stage != "connect" {
		t.Errorf("target %q, err %v, stage %q", target, err, run.rep.Stage)
	}
}
