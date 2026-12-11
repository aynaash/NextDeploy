package cmd

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/aynaash/nextdeploy/v2/cli/internal/buildflow"
	"github.com/aynaash/nextdeploy/v2/cli/internal/fleet"
	"github.com/aynaash/nextdeploy/v2/shared/config"
	"github.com/aynaash/nextdeploy/v2/shared/nextcore"
)

// fleetRedisYAML is fleetTestYAML with the shared cache turned on.
const fleetRedisYAML = fleetTestYAML + `deployment:
  shared_cache: redis
`

const (
	readinessTestRedisKey   = "--key='" + fleet.RedisURLEnv + "'"
	readinessTestActionsKey = "--key='" + fleet.ActionsKeyEnv + "'"
)

func writeTestFile(t *testing.T, name, body string) {
	t.Helper()

	err := os.MkdirAll(filepath.Dir(name), 0o750)
	if err != nil {
		t.Fatal(err)
	}

	err = os.WriteFile(name, []byte(body), 0o600)
	if err != nil {
		t.Fatal(err)
	}
}

// readinessSessions are three servers on one release whose secret stores
// hold names, every compared key with the same checksum.
func readinessSessions(names string) map[string]*fakeSSHSession {
	const sum = "same"

	sessions := map[string]*fakeSSHSession{}

	for _, name := range []string{"web-01", "web-02", "web-03"} {
		session := fleetTestSession(name, fleetTestReleaseOld)
		session.replies["--action=list"] = names
		session.replies[readinessTestRedisKey] = keyChecksumPrefix + sum
		session.replies[readinessTestActionsKey] = keyChecksumPrefix + sum
		sessions[name] = session
	}

	return sessions
}

func standaloneTestResult() *buildflow.Result {
	result := shipTestResult("app.tar.gz")
	result.Payload.OutputMode = nextcore.OutputModeStandalone
	result.StandaloneDir = ".next/standalone"

	return result
}

// withServerActions marks the build as having Server Actions, as nextcore
// does from Next's server-reference-manifest.json.
func withServerActions(result *buildflow.Result) *buildflow.Result {
	result.Payload.DetectedFeatures = new(nextcore.DetectedFeatures)
	result.Payload.DetectedFeatures.HasServerActions = true

	return result
}

func loadTestConfig(t *testing.T) *config.NextDeployConfig {
	t.Helper()

	err := os.WriteFile("app.tar.gz", []byte("not really a tarball"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}

	return cfg
}

func TestShipAllRefusesAnUnsharedCacheBeforeConnecting(t *testing.T) {
	chdirWithNextDeployYAML(t, fleetTestYAML)
	writeTestFile(t, "app/api/revalidate/route.ts",
		"import { revalidatePath } from 'next/cache'\nexport async function POST() { revalidatePath('/') }\n")

	cfg := loadTestConfig(t)

	run, _, jsonBuf := shipTestRunWith(shipTestJSONOptions())
	run.opts.all = true
	run.openSSH = func(string) (sshDeploySession, error) {
		t.Fatal("readiness connected to a server before the build")

		return nil, errRemoteTestSSH
	}

	wantExitCode(t, run.fleetReadinessBeforeBuild(cfg), 1)

	rep := decodeShipReport(t, jsonBuf)
	if rep.Stage != "config" || rep.Server != "all" || len(rep.Readiness) != 1 ||
		rep.Readiness[0].Code != fleet.CodeCacheNotShared ||
		!strings.Contains(rep.Readiness[0].Message, "app/api/revalidate/route.ts") ||
		!strings.Contains(rep.Error, "nothing was changed") {
		t.Fatalf("report = %+v", rep)
	}
}

func TestShipAllBeforeBuildKeepsWarningsForLater(t *testing.T) {
	// A cached app with a cache per server on purpose: LOCAL_CACHE, a warning.
	chdirWithNextDeployYAML(t, fleetTestYAML+"deployment:\n  shared_cache: none\n")
	writeTestFile(t, "app/page.tsx", "'use cache'\nexport default async function P() { return null }\n")

	cfg := loadTestConfig(t)

	run, logBuf, _ := shipTestRunWith(shipTestJSONOptions())
	run.opts.all = true

	err := run.fleetReadinessBeforeBuild(cfg)
	if err != nil || run.rep.Readiness != nil || strings.Contains(logBuf.String(), fleet.CodeLocalCache) {
		t.Fatalf("err = %v, readiness = %+v, log = %s", err, run.rep.Readiness, logBuf.String())
	}
}

func TestShipAllRefusesAMissingRedisURLAndChangesNothing(t *testing.T) {
	chdirWithNextDeployYAML(t, fleetRedisYAML)
	cfg := loadTestConfig(t)

	sessions := readinessSessions("DATABASE_URL\n")
	sessions["web-01"].replies["--action=list"] = "DATABASE_URL\n" + fleet.RedisURLEnv + "\n"

	run, _, jsonBuf := shipTestRunWith(shipTestJSONOptions())
	run.opts.all = true
	run.openSSH = fleetTestDeps(t, sessions).openSSH

	wantExitCode(t, run.deployFleet(t.Context(), cfg, standaloneTestResult()), 1)

	rep := decodeShipReport(t, jsonBuf)
	if rep.Stage != "config" || len(rep.Readiness) != 1 || rep.Readiness[0].Code != fleet.CodeRedisURLMissing ||
		!strings.Contains(rep.Readiness[0].Message, "web-02, web-03") {
		t.Fatalf("report = %+v", rep)
	}

	for name, session := range sessions {
		if len(session.uploads) != 0 || strings.Contains(strings.Join(session.commands, "\n"), "nextdeployd stage") {
			t.Errorf("%s was changed: %q", name, session.commands)
		}

		if strings.Contains(strings.Join(session.commands, "\n"), "--action=get") {
			t.Errorf("%s: readiness read a secret value", name)
		}
	}
}

func TestShipAllRefusesTwoServerActionsKeys(t *testing.T) {
	chdirWithNextDeployYAML(t, fleetTestYAML)
	cfg := loadTestConfig(t)

	sessions := readinessSessions(fleet.ActionsKeyEnv + "\n")
	sessions["web-03"].replies[readinessTestActionsKey] = keyChecksumPrefix + "other"

	run, _, jsonBuf := shipTestRunWith(shipTestJSONOptions())
	run.opts.all = true
	run.openSSH = fleetTestDeps(t, sessions).openSSH

	wantExitCode(t, run.deployFleet(t.Context(), cfg, withServerActions(shipTestResult("app.tar.gz"))), 1)

	rep := decodeShipReport(t, jsonBuf)
	if len(rep.Readiness) != 1 || rep.Readiness[0].Code != fleet.CodeActionsKeyDiffers ||
		!strings.Contains(rep.Readiness[0].Message, "(web-01, web-02 vs web-03)") {
		t.Fatalf("readiness = %+v", rep.Readiness)
	}
}

func TestShipAllDeploysAReadyFleetAndWarns(t *testing.T) {
	chdirWithNextDeployYAML(t, fleetRedisYAML)
	cfg := loadTestConfig(t)
	writeTestFile(t, "app/page.tsx", "export const revalidate = 60\n")

	// Every server has the Redis URL; none has the Server Actions key, and
	// web-02's daemon predates per-key checksums (not a mismatch).
	sessions := readinessSessions(fleet.RedisURLEnv + "\n")
	sessions["web-02"].replies[readinessTestRedisKey] = fleetTestChecksumA

	run, logBuf, _ := shipTestRunWith(shipTestJSONOptions())
	run.opts.all = true
	run.openSSH = fleetTestDeps(t, sessions).openSSH

	result := withServerActions(standaloneTestResult())

	err := run.deployFleet(t.Context(), cfg, result)
	if err != nil {
		t.Fatalf("deployFleet = %v\n%s", err, logBuf.String())
	}

	if len(run.rep.Readiness) != 1 || run.rep.Readiness[0].Code != fleet.CodeActionsKeyNotPinned ||
		!strings.Contains(logBuf.String(), "[ACTIONS_KEY_NOT_PINNED]") {
		t.Fatalf("readiness = %+v\nlog: %s", run.rep.Readiness, logBuf.String())
	}

	for name, session := range sessions {
		if len(session.uploads) != 1 {
			t.Errorf("%s uploads = %q", name, session.uploads)
		}
	}
}

func TestReadinessTargetsLeaveOutSkippedServers(t *testing.T) {
	t.Parallel()

	run, _, _ := shipTestRunWith(shipTestJSONOptions())
	nodes := []*sshNode{
		newSSHNode("web-01", "shop", nil), newSSHNode("web-02", "shop", nil), newSSHNode("web-03", "shop", nil),
	}

	if got := nodeNames(run.readinessTargets(nodes)); !reflect.DeepEqual(got, []string{"web-01", "web-02", "web-03"}) {
		t.Errorf("without a preflight report: %v", got)
	}

	plan := &fleet.Plan{App: "shop", Tarball: "", ReleaseID: "", BatchSize: 1, OnFailure: "", AllowPartial: true, Traffic: nil, DrainWait: 0, Sleep: nil}
	run.rep.Fleet = fleet.NewReport(asFleetNodes(nodes), plan)
	run.rep.Fleet.Nodes[1].Skipped = true

	if got := nodeNames(run.readinessTargets(nodes)); !reflect.DeepEqual(got, []string{"web-01", "web-03"}) {
		t.Errorf("with web-02 skipped: %v", got)
	}
}

func TestParseSecretNamesAndKeyChecksum(t *testing.T) {
	t.Parallel()

	got := parseSecretNames("DATABASE_URL\nNEXTDEPLOY_REDIS_URL\n\nsome log line: x\n9BAD\n_OK\n")
	if !reflect.DeepEqual(got, []string{"DATABASE_URL", "NEXTDEPLOY_REDIS_URL", "_OK"}) {
		t.Errorf("parseSecretNames = %v", got)
	}

	for _, test := range []struct {
		out    string
		digest string
		ok     bool
	}{
		{keyChecksumPrefix + "abc\n", "abc", true},
		{keyChecksumAbsent, "", false},
		{fleetTestChecksumA, "", false}, // An older daemon's whole-file checksum.
		{keyChecksumPrefix, "", false},
		{"", "", false},
	} {
		digest, ok := parseKeyChecksum(test.out)
		if digest != test.digest || ok != test.ok {
			t.Errorf("parseKeyChecksum(%q) = %q, %v", test.out, digest, ok)
		}
	}
}

func TestStaticReadinessReadsTheProject(t *testing.T) {
	chdirWithNextDeployYAML(t, fleetTestYAML+"ssl_config:\n  dns_provider: cloudflare\n")
	writeTestFile(t, "next.config.mjs", "export default { output: 'standalone', cacheHandler: './h.mjs' }\n")
	writeTestFile(t, "lib/data.ts", "export const get = unstable_cache(async () => 1)\n")

	cfg := loadTestConfig(t)

	in := staticReadiness(cfg, configServerNames(cfg))
	if !in.CustomCacheHandler || in.DataCacheFile != "lib/data.ts" || in.DNSProvider != "cloudflare" ||
		!reflect.DeepEqual(in.Servers, []string{"web-01", "web-02", "web-03"}) || in.Secrets != nil {
		t.Errorf("input = %+v", in)
	}
}

func TestShipOneServerOfAFleetWarnsInsteadOfRefusing(t *testing.T) {
	chdirWithNextDeployYAML(t, fleetTestYAML)
	cfg := loadTestConfig(t)
	writeTestFile(t, "app/page.tsx", "export const revalidate = 60\n")

	// web-03 holds another Server Actions key, and web-02 can't be reached.
	sessions := readinessSessions(fleet.ActionsKeyEnv + "\n")
	sessions["web-03"].replies[readinessTestActionsKey] = keyChecksumPrefix + "other"
	delete(sessions, "web-02")

	opts := shipTestJSONOptions()
	opts.server = "web-01"

	run, logBuf, _ := shipTestRunWith(opts)
	run.openSSH = fleetTestDeps(t, sessions).openSSH

	run.oneServerReadiness(t.Context(), cfg, withServerActions(standaloneTestResult()))

	codes := map[string]string{}
	for _, finding := range run.rep.Readiness {
		codes[finding.Code] = finding.Level
	}

	want := map[string]string{
		fleet.CodeCacheNotShared:    fleet.LevelWarn,
		fleet.CodeActionsKeyDiffers: fleet.LevelWarn,
		fleet.CodeServerUnreadable:  fleet.LevelWarn,
	}
	if !reflect.DeepEqual(codes, want) {
		t.Fatalf("readiness = %+v\nlog: %s", run.rep.Readiness, logBuf.String())
	}

	if run.rep.Status == "failed" || !strings.Contains(logBuf.String(), "`ship --server` deploys one") {
		t.Errorf("status %q\nlog: %s", run.rep.Status, logBuf.String())
	}

	for name, session := range sessions {
		for _, command := range session.commands {
			if strings.Contains(command, "--action=get") || strings.Contains(command, "--action=set") {
				t.Errorf("%s: readiness may only read names and checksums, ran %q", name, command)
			}
		}
	}
}

func TestShipOneServerSkipsReadinessOnASingleServerConfig(t *testing.T) {
	chdirWithNextDeployYAML(t, actionsKeyOneServerYAML)
	cfg := loadTestConfig(t)

	run, _, _ := shipTestRunWith(shipTestJSONOptions())
	run.openSSH = func(string) (sshDeploySession, error) {
		t.Fatal("a single-server app needs no fleet readiness")

		return nil, errRemoteTestSSH
	}

	run.oneServerReadiness(t.Context(), cfg, standaloneTestResult())

	if run.rep.Readiness != nil {
		t.Errorf("readiness = %+v", run.rep.Readiness)
	}
}
