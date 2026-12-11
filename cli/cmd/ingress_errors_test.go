package cmd

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"github.com/aynaash/nextdeploy/v2/cli/internal/ingress"
	"github.com/aynaash/nextdeploy/v2/shared/config"
)

// TestDefaultIngressDepsTalkToCloudflare checks the real wiring: config from
// nextdeploy.yml, the Cloudflare client, and the caller's writer.
func TestDefaultIngressDepsTalkToCloudflare(t *testing.T) {
	var out bytes.Buffer

	deps := defaultIngressDeps(&out)
	if deps.loadConfig == nil || deps.getenv == nil || deps.loadCreds == nil || deps.openSSH == nil {
		t.Fatalf("missing backends: %+v", deps)
	}

	if deps.out != &out {
		t.Error("output must go to the command's writer")
	}

	api := deps.newAPI("token", "account", "zone")
	if _, ok := api.(*ingress.Cloudflare); !ok {
		t.Errorf("newAPI = %T, want *ingress.Cloudflare", api)
	}
}

// TestIngressCommandsReportConfigProblems runs apply, status, drain and
// undrain through cobra with the real dependencies: without nextdeploy.yml,
// with a config that has no load balancer, and without a Cloudflare token.
func TestIngressCommandsReportConfigProblems(t *testing.T) {
	commands := [][]string{{"apply"}, {"status"}, {drainCmdName, "web-01"}, {undrainCmdName, "web-01"}}

	run := func(args []string) error {
		root := newIngressCmd()
		root.AddCommand(newDrainCmd(), newUndrainCmd())
		root.SetArgs(args)
		root.SetOut(new(bytes.Buffer))
		root.SetErr(new(bytes.Buffer))

		return root.ExecuteContext(t.Context())
	}

	chdirWithNextDeployYAML(t, "")

	for _, args := range commands {
		err := run(args)
		if err == nil || !strings.Contains(err.Error(), "load nextdeploy.yml") {
			t.Errorf("%v without nextdeploy.yml: %v", args, err)
		}
	}

	chdirWithNextDeployYAML(t, fleetTestYAML)

	for _, args := range commands {
		err := run(args)
		if !errors.Is(err, errIngressNotLB) {
			t.Errorf("%v without ingress: %v", args, err)
		}
	}

	chdirWithNextDeployYAML(t, ingressTestYAML)
	t.Setenv("CLOUDFLARE_API_TOKEN", "")
	t.Setenv("CLOUDFLARE_ACCOUNT_ID", "")

	for _, args := range commands {
		err := run(args)
		if !errors.Is(err, errIngressToken) {
			t.Errorf("%v without a token: %v", args, err)
		}
	}
}

// TestIngressApplyZoneLookupFails stops before touching the load balancer
// when the zone cannot be found.
func TestIngressApplyZoneLookupFails(t *testing.T) {
	chdirWithNextDeployYAML(t, strings.NewReplacer(
		"  zone_id: zone-from-yaml\n", "", "shop.example.com", "shop.example.org").Replace(ingressTestYAML))

	api := newFakeIngressAPI()
	deps, _, _ := ingressTestDeps(t, api, ingressTestSessions(), map[string]string{"CLOUDFLARE_API_TOKEN": "t"})

	err := runIngressApply(t.Context(), deps, ingressApplyOptions{dryRun: false, rotateCert: false, jsonOut: false})
	if !errors.Is(err, ingress.ErrNoZone) {
		t.Errorf("err = %v", err)
	}

	if len(api.pools) != 0 || len(api.monitors) != 0 {
		t.Error("no zone must mean no load balancer changes")
	}
}

// TestIngressApplyReportsUnreachableAndFailingServers: a server that can't
// be reached, can't be checked, or refuses the certificate is a failed
// install in the report, and the rest still get the certificate.
func TestIngressApplyReportsUnreachableAndFailingServers(t *testing.T) {
	chdirWithNextDeployYAML(t, ingressTestYAML)

	sessions := ingressTestSessions()
	delete(sessions, "web-01")
	sessions["web-02"].failOn["test -s"] = errRemoteTestExec
	sessions["web-03"].failOn["install -d"] = errRemoteTestExec
	sessions["web-02"].closeErr = errRemoteTestClose

	api := newFakeIngressAPI()
	deps, out, _ := ingressTestDeps(t, api, sessions, map[string]string{"CLOUDFLARE_API_TOKEN": "t"})

	err := runIngressApply(t.Context(), deps, ingressApplyOptions{dryRun: false, rotateCert: false, jsonOut: false})
	if !errors.Is(err, errCertInstalls) {
		t.Fatalf("err = %v", err)
	}

	for _, want := range []string{
		"web-01: connect: " + errRemoteTestSSH.Error(),
		"web-02: check the certificate: " + errRemoteTestExec.Error(),
		"web-03: write the certificate: " + errRemoteTestExec.Error(),
		"close the SSH connection: " + errRemoteTestClose.Error(),
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error misses %q: %v", want, err)
		}
	}

	if !strings.Contains(out.String(), "Origin certificate on web-01: failed") {
		t.Errorf("output:\n%s", out)
	}

	if strings.Contains(out.String(), "takes effect on the next") {
		t.Error("no server got the certificate, so nothing takes effect")
	}

	if len(api.issued) != 1 {
		t.Errorf("one certificate is issued for web-03, got %d", len(api.issued))
	}
}

// TestIngressApplyKeyWriteFails reports a server whose key could not be written.
func TestIngressApplyKeyWriteFails(t *testing.T) {
	chdirWithNextDeployYAML(t, ingressTestYAML)

	sessions := ingressTestSessions()
	sessions["web-02"].failOn["umask 077"] = errRemoteTestExec

	deps, out, _ := ingressTestDeps(t, newFakeIngressAPI(), sessions, map[string]string{"CLOUDFLARE_API_TOKEN": "t"})

	err := runIngressApply(t.Context(), deps, ingressApplyOptions{dryRun: false, rotateCert: false, jsonOut: false})
	if !errors.Is(err, errCertInstalls) || !strings.Contains(err.Error(), "web-02: write the key") {
		t.Fatalf("err = %v", err)
	}

	// web-01 and web-03 did get it.
	if !strings.Contains(out.String(), "Origin certificate on web-01: installed") ||
		!strings.Contains(out.String(), "takes effect on the next") {
		t.Errorf("output:\n%s", out)
	}
}

// TestIngressOutputWriteFailures surfaces a closed stdout instead of
// reporting success.
func TestIngressOutputWriteFailures(t *testing.T) {
	chdirWithNextDeployYAML(t, ingressTestYAML)

	deps, _, _ := ingressTestDeps(t, newFakeIngressAPI(), ingressTestSessions(), map[string]string{"CLOUDFLARE_API_TOKEN": "t"})
	deps.out = logsTestFailWriter{}

	err := runIngressApply(t.Context(), deps, ingressApplyOptions{dryRun: true, rotateCert: false, jsonOut: false})
	if !errors.Is(err, errLogsTestWrite) || !strings.Contains(err.Error(), "write result") {
		t.Errorf("apply text: %v", err)
	}

	err = runIngressApply(t.Context(), deps, ingressApplyOptions{dryRun: true, rotateCert: false, jsonOut: true})
	if !errors.Is(err, errLogsTestWrite) || !strings.Contains(err.Error(), "write JSON") {
		t.Errorf("apply json: %v", err)
	}

	err = runIngressStatus(t.Context(), deps, ingressStatusOptions{jsonOut: false})
	if !errors.Is(err, errLogsTestWrite) || !strings.Contains(err.Error(), "write status") {
		t.Errorf("status: %v", err)
	}
}

// TestIngressStatusPrintsEveryResource prints a created load balancer, its
// monitor and the pool with one drained server.
func TestIngressStatusPrintsEveryResource(t *testing.T) {
	chdirWithNextDeployYAML(t, ingressTestYAML)

	api := newFakeIngressAPI()
	deps, out, _ := ingressTestDeps(t, api, ingressTestSessions(), map[string]string{"CLOUDFLARE_API_TOKEN": "t"})

	err := runIngressApply(t.Context(), deps, ingressApplyOptions{dryRun: false, rotateCert: false, jsonOut: false})
	if err != nil {
		t.Fatal(err)
	}

	err = runSetRotation(t.Context(), deps, rotationRequest{target: "web-03", action: drainCmdName, jsonOut: false})
	if err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(out.String(), "web-03 is out of rotation") {
		t.Errorf("drain output:\n%s", out)
	}

	out.Reset()

	err = runIngressStatus(t.Context(), deps, ingressStatusOptions{jsonOut: false})
	if err != nil {
		t.Fatal(err)
	}

	for _, want := range []string{
		"Load balancer: shop.example.com (proxied true",
		"Health check: GET https://shop.example.com/api/health",
		"Pool nextdeploy-shop:",
		"web-01 (203.0.113.11): in rotation",
		"web-03 (203.0.113.13): drained (put it back with `nextdeploy undrain web-03`)",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("status misses %q:\n%s", want, out)
		}
	}

	deps.out = logsTestFailWriter{}

	err = runSetRotation(t.Context(), deps, rotationRequest{target: "web-03", action: undrainCmdName, jsonOut: false})
	if !errors.Is(err, errLogsTestWrite) {
		t.Errorf("undrain write failure: %v", err)
	}
}

// TestIngressStatusAPIFailure is a Cloudflare error, not "not created yet".
func TestIngressStatusAPIFailure(t *testing.T) {
	chdirWithNextDeployYAML(t, ingressTestYAML)

	api := newFakeIngressAPI()
	api.failPool = true
	deps, out, _ := ingressTestDeps(t, api, ingressTestSessions(), map[string]string{"CLOUDFLARE_API_TOKEN": "t"})

	err := runIngressStatus(t.Context(), deps, ingressStatusOptions{jsonOut: false})
	if !errors.Is(err, errIngressTestAPI) || !strings.Contains(err.Error(), "find pool") {
		t.Errorf("err = %v", err)
	}

	if out.Len() != 0 {
		t.Errorf("a failed lookup prints nothing, got %q", out)
	}

	err = runSetRotation(t.Context(), deps, rotationRequest{target: "web-01", action: drainCmdName, jsonOut: false})
	if !errors.Is(err, errIngressTestAPI) || !strings.HasPrefix(err.Error(), "web-01: ") {
		t.Errorf("drain: %v", err)
	}
}

// TestLBTrafficWrapsPoolErrors names the server and the step in every
// failure `ship --all` reports.
func TestLBTrafficWrapsPoolErrors(t *testing.T) {
	t.Parallel()

	api := newFakeIngressAPI()
	api.failPool = true
	traffic := lbTraffic{api: api, app: "shop"}

	_, err := traffic.Drain(t.Context(), "web-01")
	if !errors.Is(err, errIngressTestAPI) || !strings.HasPrefix(err.Error(), "drain web-01: ") {
		t.Errorf("Drain: %v", err)
	}

	_, err = traffic.InRotation(t.Context())
	if !errors.Is(err, errIngressTestAPI) || !strings.HasPrefix(err.Error(), "load balancer pool: ") {
		t.Errorf("InRotation: %v", err)
	}

	err = traffic.Undrain(t.Context(), "web-01")
	if !errors.Is(err, errIngressTestAPI) || !strings.HasPrefix(err.Error(), "undrain web-01: ") {
		t.Errorf("Undrain: %v", err)
	}
}

// TestIngressDesiredListsEveryServer maps each server to an enabled origin.
func TestIngressDesiredListsEveryServer(t *testing.T) {
	t.Parallel()

	cfg := new(config.NextDeployConfig)
	cfg.App.Name, cfg.App.Domain.Name = "shop", "shop.example.com"
	cfg.Ingress = new(config.IngressConfig)
	cfg.Ingress.Type = config.IngressCloudflareLB
	named, unnamed := new(config.ServerConfig), new(config.ServerConfig)
	named.Name, named.Host, unnamed.Host = "web-01", "203.0.113.11", "203.0.113.12"
	cfg.Servers = []config.ServerConfig{*named, *unnamed}

	desired := ingressDesired(cfg, "example.com")
	if desired.Zone != "example.com" || len(desired.Servers) != 2 || !desired.Servers[1].Enabled ||
		desired.Servers[1].Address != "203.0.113.12" {
		t.Errorf("desired = %+v", desired)
	}
}
