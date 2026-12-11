package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/aynaash/nextdeploy/v2/cli/internal/fleet"
	"github.com/aynaash/nextdeploy/v2/cli/internal/ingress"
	"github.com/aynaash/nextdeploy/v2/shared/config"
)

// ingressTestYAML is fleetTestYAML behind a Cloudflare load balancer.
const ingressTestYAML = `version: "1"
app:
  name: shop
  port: 3000
  behind_cloudflare: true
  domain:
    name: shop.example.com
ingress:
  type: cloudflare_lb
  health_path: /api/health
  tls_challenge: origin_ca
  zone_id: zone-from-yaml
servers:
  - name: web-01
    host: 203.0.113.11
    username: deploy
  - name: web-02
    host: 203.0.113.12
    username: deploy
  - name: web-03
    host: 203.0.113.13
    username: deploy
`

var errIngressTestAPI = errors.New("cloudflare: 503")

// fakeIngressAPI is Cloudflare in memory.
type fakeIngressAPI struct {
	mu       sync.Mutex
	monitors map[string]*ingress.Monitor
	pools    map[string]*ingress.Pool
	lbs      map[string]*ingress.LB
	issued   [][]string
	failPool bool
	failCert bool
	zoneID   string
	zoneHits []string
}

// FindZone knows one zone, example.com.
func (f *fakeIngressAPI) FindZone(_ context.Context, name string) (*ingress.Zone, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.zoneHits = append(f.zoneHits, name)
	if name != "example.com" {
		return nil, ingress.ErrNotFound
	}

	return &ingress.Zone{ID: "zone-found", Name: name}, nil
}

func (f *fakeIngressAPI) GetZone(_ context.Context, zoneID string) (*ingress.Zone, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.zoneHits = append(f.zoneHits, "get "+zoneID)

	return &ingress.Zone{ID: zoneID, Name: "example.com"}, nil
}

func (f *fakeIngressAPI) UseZone(zoneID string) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.zoneID = zoneID
}

func newFakeIngressAPI() *fakeIngressAPI {
	return &fakeIngressAPI{
		mu: sync.Mutex{}, monitors: map[string]*ingress.Monitor{}, pools: map[string]*ingress.Pool{},
		lbs: map[string]*ingress.LB{}, issued: nil, failPool: false, failCert: false, zoneID: "", zoneHits: nil,
	}
}

func (f *fakeIngressAPI) FindMonitor(_ context.Context, description string) (*ingress.Monitor, error) {
	m, ok := f.monitors[description]
	if ok {
		c := *m

		return &c, nil
	}

	return nil, ingress.ErrNotFound
}

func (f *fakeIngressAPI) CreateMonitor(_ context.Context, m *ingress.Monitor) (string, error) {
	c := *m
	c.ID = "mon1"
	f.monitors[c.Description] = &c

	return c.ID, nil
}

func (f *fakeIngressAPI) UpdateMonitor(_ context.Context, m *ingress.Monitor) error {
	c := *m
	f.monitors[c.Description] = &c

	return nil
}

func (f *fakeIngressAPI) FindPool(_ context.Context, name string) (*ingress.Pool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.failPool {
		return nil, errIngressTestAPI
	}

	p, ok := f.pools[name]
	if ok {
		c := *p
		c.Origins = append([]ingress.Origin(nil), p.Origins...)

		return &c, nil
	}

	return nil, ingress.ErrNotFound
}

func (f *fakeIngressAPI) CreatePool(_ context.Context, p *ingress.Pool) (string, error) {
	c := *p
	c.ID = "pool1"
	f.pools[c.Name] = &c

	return c.ID, nil
}

func (f *fakeIngressAPI) UpdatePool(_ context.Context, p *ingress.Pool) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	c := *p
	f.pools[c.Name] = &c

	return nil
}

func (f *fakeIngressAPI) FindLB(_ context.Context, name string) (*ingress.LB, error) {
	l, ok := f.lbs[name]
	if ok {
		c := *l

		return &c, nil
	}

	return nil, ingress.ErrNotFound
}

func (f *fakeIngressAPI) CreateLB(_ context.Context, l *ingress.LB) (string, error) {
	c := *l
	c.ID = "lb1"
	f.lbs[c.Name] = &c

	return c.ID, nil
}

func (f *fakeIngressAPI) UpdateLB(_ context.Context, l *ingress.LB) error {
	c := *l
	f.lbs[c.Name] = &c

	return nil
}

func (f *fakeIngressAPI) IssueOriginCert(_ context.Context, hostnames []string) (*ingress.OriginCert, error) {
	if f.failCert {
		return nil, errIngressTestAPI
	}

	f.issued = append(f.issued, hostnames)

	return &ingress.OriginCert{
		CertPEM: "test-certificate\n", KeyPEM: "test-key\n", ExpiresOn: "2041",
	}, nil
}

// ingressTestDeps runs against api and sessions, with no environment and
// an empty credstore.
func ingressTestDeps(
	t *testing.T, api *fakeIngressAPI, sessions map[string]*fakeSSHSession, env map[string]string,
) (ingressDeps, *bytes.Buffer, *ingressCreds) {
	t.Helper()

	var (
		out  bytes.Buffer
		used ingressCreds
	)

	deps := ingressDeps{
		loadConfig: config.Load,
		getenv:     func(key string) string { return env[key] },
		loadCreds: func(string) (map[string]string, error) {
			return map[string]string{"api_token": "stored-token", "account_id": "stored-account"}, nil
		},
		newAPI: func(token, accountID, zoneID string) ingressAPI {
			used = ingressCreds{token: token, accountID: accountID, zoneID: zoneID}

			return api
		},
		openSSH: fleetTestDeps(t, sessions).openSSH,
		out:     &out,
	}

	return deps, &out, &used
}

func ingressTestSessions() map[string]*fakeSSHSession {
	sessions := map[string]*fakeSSHSession{}
	for _, name := range []string{"web-01", "web-02", "web-03"} {
		sessions[name] = fleetTestSession(name, fleetTestReleaseOld)
		sessions[name].replies["test -s"] = "missing\n"
	}

	return sessions
}

func TestIngressApplyCreatesTheLoadBalancerAndInstallsTheCert(t *testing.T) {
	chdirWithNextDeployYAML(t, ingressTestYAML)

	api := newFakeIngressAPI()
	sessions := ingressTestSessions()
	sessions["web-02"].replies["test -s"] = "present\n"

	deps, out, used := ingressTestDeps(t, api, sessions, map[string]string{"CLOUDFLARE_API_TOKEN": "env-token"})

	err := runIngressApply(t.Context(), deps, ingressApplyOptions{dryRun: false, rotateCert: false, jsonOut: true})
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}

	// Token from the environment, account from the credstore, zone from yaml.
	if *used != (ingressCreds{token: "env-token", accountID: "stored-account", zoneID: "zone-from-yaml"}) {
		t.Errorf("credentials = %+v", *used)
	}

	pool := api.pools["nextdeploy-shop"]
	if pool == nil || len(pool.Origins) != 3 || pool.Origins[1].Address != "203.0.113.12" || !pool.Origins[2].Enabled {
		t.Fatalf("pool = %+v", pool)
	}

	m := api.monitors["nextdeploy:shop"]
	if m.Path != "/api/health" || m.Host != "shop.example.com" || m.ProbeZone != "example.com" {
		t.Errorf("monitor = %+v", m)
	}

	// An explicit zone id is only read back, never searched for.
	if api.zoneID != "zone-from-yaml" || len(api.zoneHits) != 1 || api.zoneHits[0] != "get zone-from-yaml" {
		t.Errorf("zone %s after %v", api.zoneID, api.zoneHits)
	}

	var report ingressApplyReport

	err = json.Unmarshal(out.Bytes(), &report)
	if err != nil {
		t.Fatal(err)
	}

	actions := make([]string, 0, len(report.Certificates))
	for _, cert := range report.Certificates {
		actions = append(actions, cert.Server+"="+cert.Action)
	}

	if strings.Join(actions, ",") != "web-01=installed,web-02=present,web-03=installed" || len(report.Changes) != 3 {
		t.Errorf("report = %+v", report)
	}

	if len(api.issued) != 1 || strings.Join(api.issued[0], ",") != "shop.example.com,www.shop.example.com" {
		t.Errorf("one certificate for both hostnames, got %v", api.issued)
	}

	stdins := strings.Join(sessions["web-01"].stdins, "")
	if !strings.Contains(stdins, "test-certificate") || !strings.Contains(stdins, "test-key") || len(sessions["web-02"].stdins) != 0 {
		t.Errorf("web-01 stdins %q, web-02 stdins %q", sessions["web-01"].stdins, sessions["web-02"].stdins)
	}

	install := strings.Join(sessions["web-01"].commands, "\n")
	for _, want := range []string{
		"sudo chgrp caddy '/etc/nextdeploy/tls/shop.key.new'", "sudo chmod 0640 '/etc/nextdeploy/tls/shop.key.new'",
		"sudo mv -f '/etc/nextdeploy/tls/shop.crt.new' '/etc/nextdeploy/tls/shop.crt'",
	} {
		if !strings.Contains(install, want) {
			t.Errorf("install commands miss %q:\n%s", want, install)
		}
	}
}

func TestIngressApplyDryRunChangesNothing(t *testing.T) {
	chdirWithNextDeployYAML(t, ingressTestYAML)

	api := newFakeIngressAPI()
	sessions := ingressTestSessions()
	deps, out, _ := ingressTestDeps(t, api, sessions, map[string]string{})

	err := runIngressApply(t.Context(), deps, ingressApplyOptions{dryRun: true, rotateCert: false, jsonOut: false})
	if err != nil {
		t.Fatal(err)
	}

	if len(api.pools) != 0 || len(api.issued) != 0 || len(sessions["web-01"].stdins) != 0 {
		t.Error("a dry run must not change Cloudflare or any server")
	}

	for _, want := range []string{"Would change: create pool", "web-01: would_install"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output misses %q:\n%s", want, out)
		}
	}
}

func TestIngressApplyCertFailures(t *testing.T) {
	chdirWithNextDeployYAML(t, ingressTestYAML)

	api := newFakeIngressAPI()
	api.failCert = true
	deps, _, _ := ingressTestDeps(t, api, ingressTestSessions(), map[string]string{})

	err := runIngressApply(t.Context(), deps, ingressApplyOptions{dryRun: false, rotateCert: false, jsonOut: true})
	if !errors.Is(err, errIngressTestAPI) || !strings.Contains(err.Error(), "issue the origin certificate") {
		t.Errorf("issue failure: %v", err)
	}

	sessions := ingressTestSessions()
	sessions["web-03"].failOn["chgrp caddy"] = errRemoteTestExec
	deps, _, _ = ingressTestDeps(t, newFakeIngressAPI(), sessions, map[string]string{})

	err = runIngressApply(t.Context(), deps, ingressApplyOptions{dryRun: false, rotateCert: true, jsonOut: true})
	if !errors.Is(err, errCertInstalls) || !strings.Contains(err.Error(), "web-03") {
		t.Errorf("install failure: %v", err)
	}
}

func TestIngressRefusesWithoutALoadBalancer(t *testing.T) {
	chdirWithNextDeployYAML(t, fleetTestYAML)

	deps, _, _ := ingressTestDeps(t, newFakeIngressAPI(), nil, map[string]string{})

	err := runIngressStatus(t.Context(), deps, ingressStatusOptions{jsonOut: false})
	if !errors.Is(err, errIngressNotLB) {
		t.Errorf("err = %v", err)
	}
}

func TestResolveIngressCreds(t *testing.T) {
	cfg := new(config.NextDeployConfig)
	cfg.Ingress = new(config.IngressConfig)
	cfg.Ingress.Type, cfg.Ingress.AccountID = config.IngressCloudflareLB, "yaml-account"

	deps, _, _ := ingressTestDeps(t, nil, nil, map[string]string{})
	deps.loadCreds = func(string) (map[string]string, error) { return nil, os.ErrNotExist }

	_, err := resolveIngressCreds(cfg, deps)
	if !errors.Is(err, errIngressToken) {
		t.Errorf("no token: %v", err)
	}

	deps.getenv = func(key string) string { return map[string]string{"CLOUDFLARE_API_TOKEN": "t"}[key] }

	creds, err := resolveIngressCreds(cfg, deps)
	if err != nil || creds.zoneID != "" {
		t.Errorf("no zone id is fine, it is discovered: %+v %v", creds, err)
	}

	cfg.Ingress.AccountID = ""

	_, err = resolveIngressCreds(cfg, deps)
	if !errors.Is(err, errIngressAccount) {
		t.Errorf("no account: %v", err)
	}
}

func TestIngressStatusAndDrain(t *testing.T) {
	chdirWithNextDeployYAML(t, ingressTestYAML)

	api := newFakeIngressAPI()
	deps, out, _ := ingressTestDeps(t, api, ingressTestSessions(), map[string]string{})

	err := runIngressStatus(t.Context(), deps, ingressStatusOptions{jsonOut: false})
	if err != nil || !strings.Contains(out.String(), "not created yet") {
		t.Fatalf("%v: %s", err, out)
	}

	err = runSetRotation(t.Context(), deps, rotationRequest{target: "web-02", action: drainCmdName, jsonOut: false})
	if !errors.Is(err, ingress.ErrNoPool) {
		t.Errorf("drain before apply: %v", err)
	}

	err = runIngressApply(t.Context(), deps, ingressApplyOptions{dryRun: false, rotateCert: false, jsonOut: false})
	if err != nil {
		t.Fatal(err)
	}

	// By host works as well as by name.
	err = runSetRotation(t.Context(), deps, rotationRequest{target: "203.0.113.12", action: drainCmdName, jsonOut: false})
	if err != nil {
		t.Fatal(err)
	}

	if api.pools["nextdeploy-shop"].Origins[1].Enabled {
		t.Error("web-02 should be drained")
	}

	out.Reset()

	err = runIngressStatus(t.Context(), deps, ingressStatusOptions{jsonOut: true})
	if err != nil {
		t.Fatal(err)
	}

	var status ingressStatusReport

	err = json.Unmarshal(out.Bytes(), &status)
	if err != nil || status.LoadBalancer == nil || status.Pool == nil || status.Pool.Origins[1].Enabled {
		t.Errorf("%v %+v", err, status)
	}

	err = runSetRotation(t.Context(), deps, rotationRequest{target: "web-09", action: drainCmdName, jsonOut: false})
	if !errors.Is(err, config.ErrServerNotFound) {
		t.Errorf("unknown server: %v", err)
	}

	out.Reset()

	err = runSetRotation(t.Context(), deps, rotationRequest{target: "web-02", action: undrainCmdName, jsonOut: true})
	if err != nil || !api.pools["nextdeploy-shop"].Origins[1].Enabled {
		t.Errorf("undrain: %v", err)
	}

	var rotation rotationReport

	err = json.Unmarshal(out.Bytes(), &rotation)
	if err != nil || rotation != (rotationReport{Server: "web-02", InRotation: true}) {
		t.Errorf("undrain --json: %v %s", err, out)
	}
}

func TestShipAllDrainsThroughTheLoadBalancer(t *testing.T) {
	chdirWithNextDeployYAML(t, ingressTestYAML)

	err := os.WriteFile("app.tar.gz", []byte("not really a tarball"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}

	cfg.Ingress.DrainSeconds = 0

	api := newFakeIngressAPI()

	_, err = ingress.Reconcile(t.Context(), api, ingressDesired(cfg, "example.com"), false)
	if err != nil {
		t.Fatal(err)
	}

	opts := shipTestJSONOptions()
	opts.all = true

	run, _, _ := shipTestRunWith(opts)
	run.openSSH = fleetTestDeps(t, ingressTestSessions()).openSSH
	run.newTraffic = func(*config.NextDeployConfig) (fleet.Traffic, error) { return lbTraffic{api: api, app: "shop"}, nil }

	err = run.checkFleetTraffic(t.Context(), cfg, run.fleetPlan(cfg), fleet.NewReport(nil, run.fleetPlan(cfg)))
	if err != nil {
		t.Fatal(err)
	}

	err = run.deployFleet(t.Context(), cfg, shipTestResult("app.tar.gz"))
	if err != nil {
		t.Fatal(err)
	}

	for _, origin := range api.pools["nextdeploy-shop"].Origins {
		if !origin.Enabled {
			t.Errorf("%s left drained", origin.Name)
		}
	}
}

func TestShipAllRefusesABatchThatDrainsEveryServer(t *testing.T) {
	chdirWithNextDeployYAML(t, ingressTestYAML+"deployment:\n  batch_size: 3\n")

	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}

	api := newFakeIngressAPI()

	_, err = ingress.Reconcile(t.Context(), api, ingressDesired(cfg, "example.com"), false)
	if err != nil {
		t.Fatal(err)
	}

	run, _, _ := shipTestRunWith(shipTestJSONOptions())
	run.newTraffic = func(*config.NextDeployConfig) (fleet.Traffic, error) {
		return lbTraffic{api: api, app: "shop"}, nil
	}

	plan := run.fleetPlan(cfg)
	rep := reachableReport(plan, "web-01", "web-02", "web-03")

	err = run.checkFleetTraffic(t.Context(), cfg, plan, rep)
	if err == nil || !strings.Contains(run.rep.Error, "every server out of the load balancer") {
		t.Errorf("err %v, report error %q", err, run.rep.Error)
	}
}

// namedNode is a fleet.Node that only has a name: enough for a report.
type namedNode string

func (n namedNode) Name() string { return string(n) }

func (namedNode) ActiveRelease(context.Context, string) (string, error) { return "", nil }

func (namedNode) Stage(context.Context, string, string) error { return nil }

func (namedNode) Activate(context.Context, string, string) error { return nil }

func (namedNode) RollbackTo(context.Context, string, string) error { return nil }

// reachableReport is a fresh report for servers that all answered.
func reachableReport(plan *fleet.Plan, servers ...string) *fleet.Report {
	nodes := make([]fleet.Node, len(servers))
	for i, server := range servers {
		nodes[i] = namedNode(server)
	}

	return fleet.NewReport(nodes, plan)
}

// shipAllDrainedByHand is a load balanced fleet whose web-03 an operator has
// taken out of rotation with `nextdeploy drain web-03`.
func shipAllDrainedByHand(t *testing.T, yaml string) (*config.NextDeployConfig, *fakeIngressAPI) {
	t.Helper()
	chdirWithNextDeployYAML(t, yaml)

	err := os.WriteFile("app.tar.gz", []byte("not really a tarball"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}

	cfg.Ingress.DrainSeconds = 0

	api := newFakeIngressAPI()

	_, err = ingress.Reconcile(t.Context(), api, ingressDesired(cfg, "example.com"), false)
	if err != nil {
		t.Fatal(err)
	}

	err = ingress.SetServerEnabled(t.Context(), api, "shop", "web-03", false)
	if err != nil {
		t.Fatal(err)
	}

	return cfg, api
}

// TestShipAllLeavesAServerDrainedByHandOut is finding 5: ship --all used to
// undrain every server after its switch, putting back one the operator had
// taken out on purpose.
func TestShipAllLeavesAServerDrainedByHandOut(t *testing.T) {
	cfg, api := shipAllDrainedByHand(t, ingressTestYAML)

	run, logs, _ := shipTestRunWith(shipTestJSONOptions())
	run.opts.all = true
	run.openSSH = fleetTestDeps(t, ingressTestSessions()).openSSH
	run.newTraffic = func(*config.NextDeployConfig) (fleet.Traffic, error) { return lbTraffic{api: api, app: "shop"}, nil }

	err := run.deployFleet(t.Context(), cfg, shipTestResult("app.tar.gz"))
	if err != nil {
		t.Fatal(err)
	}

	for _, origin := range api.pools["nextdeploy-shop"].Origins {
		if wantIn := origin.Name != "web-03"; origin.Enabled != wantIn {
			t.Errorf("%s in rotation = %v after the deploy, want %v", origin.Name, origin.Enabled, wantIn)
		}
	}

	if !strings.Contains(logs.String(), "web-03 was already out of the load balancer (drained by hand)") {
		t.Errorf("the manually drained server is not reported:\n%s", logs.String())
	}
}

// With web-03 drained by hand, a batch of two would take both serving
// servers out at once: refused before the build, not at the second drain.
func TestShipAllCountsServersInRotationForTheBatch(t *testing.T) {
	cfg, api := shipAllDrainedByHand(t, ingressTestYAML+"deployment:\n  batch_size: 2\n")

	run, _, _ := shipTestRunWith(shipTestJSONOptions())
	run.newTraffic = func(*config.NextDeployConfig) (fleet.Traffic, error) { return lbTraffic{api: api, app: "shop"}, nil }

	plan := run.fleetPlan(cfg)
	rep := reachableReport(plan, "web-01", "web-02", "web-03")

	err := run.checkFleetTraffic(t.Context(), cfg, plan, rep)
	if err == nil || !strings.Contains(run.rep.Error, "every server out of the load balancer") {
		t.Errorf("err %v, report error %q", err, run.rep.Error)
	}
}

// Without a zone id the zone is found from app.domain, walking up to the
// registrable domain.
func TestRunIngressApplyDiscoversTheZone(t *testing.T) {
	chdirWithNextDeployYAML(t, strings.Replace(ingressTestYAML, "  zone_id: zone-from-yaml\n", "", 1))

	api := newFakeIngressAPI()

	deps, out, used := ingressTestDeps(t, api, ingressTestSessions(), map[string]string{"CLOUDFLARE_API_TOKEN": "t"})

	err := runIngressApply(t.Context(), deps, ingressApplyOptions{dryRun: true, rotateCert: false, jsonOut: true})
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}

	if used.zoneID != "" || api.zoneID != "zone-found" ||
		strings.Join(api.zoneHits, ",") != "shop.example.com,example.com" {
		t.Errorf("zone %q after %v (creds %+v)", api.zoneID, api.zoneHits, *used)
	}

	var report ingressApplyReport

	err = json.Unmarshal(out.Bytes(), &report)
	if err != nil || report.Zone == nil || report.Zone.Name != "example.com" {
		t.Errorf("report zone: %+v %v", report.Zone, err)
	}
}

func TestRunIngressStatusNoZone(t *testing.T) {
	chdirWithNextDeployYAML(t, strings.NewReplacer(
		"  zone_id: zone-from-yaml\n", "", "shop.example.com", "shop.example.org").Replace(ingressTestYAML))

	deps, _, _ := ingressTestDeps(t, newFakeIngressAPI(), nil, map[string]string{"CLOUDFLARE_API_TOKEN": "t"})

	err := runIngressStatus(t.Context(), deps, ingressStatusOptions{jsonOut: true})
	if !errors.Is(err, ingress.ErrNoZone) {
		t.Errorf("err = %v", err)
	}
}
